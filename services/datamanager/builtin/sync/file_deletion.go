package sync

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/benbjohnson/clock"
	"github.com/pkg/errors"

	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/utils/diskusage"
)

var errAtSizeThreshold = errors.New("capture directory has reached or exceeded disk usage threshold for deletion")

func deleteExcessFilesOnSchedule(
	ctx context.Context,
	fileTracker *fileTracker,
	captureDir string,
	deleteEveryNth int,
	diskUsageThreshold float64,
	captureDirThreshold float64,
	clock clock.Clock,
	logger logging.Logger,
	syncStats *syncStats,
) {
	if runtime.GOOS == "android" {
		logger.CDebug(ctx, "file deletion if disk is full is not currently supported on Android")
		return
	}
	t := clock.Ticker(CheckDeleteExcessFilesInterval)
	defer t.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-t.C:
			maybeDeleteExcessFiles(
				ctx, fileTracker, captureDir, deleteEveryNth, diskUsageThreshold, captureDirThreshold, clock, logger, syncStats,
			)
		}
	}
}

func maybeDeleteExcessFiles(
	ctx context.Context,
	fileTracker *fileTracker,
	captureDir string,
	deleteEveryNth int,
	diskUsageThreshold float64,
	captureDirThreshold float64,
	clock clock.Clock,
	logger logging.Logger,
	syncStats *syncStats,
) {
	start := clock.Now()
	usage, err := diskusage.Statfs(captureDir)
	if err != nil {
		logger.CError(ctx, errors.Wrap(err, "error checking file system stats"))
		return
	}

	if usage.SizeBytes == 0 {
		logger.CError(ctx, "captureDir partition has size zero")
		return
	}
	count, err := deleteExcessFiles(
		ctx,
		fileTracker,
		usage,
		captureDir,
		deleteEveryNth,
		diskUsageThreshold,
		captureDirThreshold,
		logger,
	)
	duration := clock.Since(start)
	syncStats.filesDeletedToFreeSpace.Add(int64(count))

	if err != nil {
		logger.CErrorw(ctx, "error deleting cached datacapture files",
			"captureDir", captureDir, "error", err, "execution time", duration.String())
	} else if count > 0 {
		logger.CInfow(ctx, "Performed delete excess files round",
			"captureDir", captureDir, "count", count, "execution time", duration.String())
	}
}

func deleteExcessFiles(
	ctx context.Context,
	fileTracker *fileTracker,
	usage diskusage.DiskUsage,
	captureDir string,
	deleteEveryNth int,
	diskUsageThreshold float64,
	captureDirToFSThreshold float64,
	logger logging.Logger,
) (int, error) {
	shouldDelete, err := shouldDeleteBasedOnDiskUsage(
		ctx,
		usage,
		captureDir,
		diskUsageThreshold,
		captureDirToFSThreshold,
		logger,
	)
	if err != nil {
		return 0, errors.Wrap(err, "error checking file system stats")
	}

	if !shouldDelete {
		return 0, nil
	}

	logger.CWarnf(ctx, "current disk usage of the data capture directory exceeds threshold (%f)", captureDirToFSThreshold)
	return deleteFiles(ctx, fileTracker, deleteEveryNth, captureDir, logger)
}

func shouldDeleteBasedOnDiskUsage(
	ctx context.Context,
	usage diskusage.DiskUsage,
	captureDirPath string,
	diskUsageThreshold float64,
	captureDirToFSThreshold float64,
	logger logging.Logger,
) (bool, error) {
	usedSpace := 1.0 - usage.AvailablePercent()
	if usedSpace < diskUsageThreshold {
		logger.CDebugf(ctx, "disk not full enough. Threshold: %s, Used space: %s, %s",
			fmt.Sprintf("%.2f", diskUsageThreshold*100)+"%",
			fmt.Sprintf("%.2f", usedSpace*100)+"%",
			usage)
		return false, nil
	}
	// Walk the dir to get capture stats
	shouldDelete, err := exceedsDeletionThreshold(
		ctx,
		captureDirPath,
		float64(usage.SizeBytes),
		captureDirToFSThreshold,
	)
	if !shouldDelete {
		logger.CWarnf(ctx, "Disk nearing capacity but data capture directory is below %f of that size, file deletion will not run",
			captureDirToFSThreshold)
	}
	return shouldDelete, err
}

// returns false, nil if the threshold is not exceeded
// returns false, error if an IO error was encountered
// returns true, nil if the threshold is exceeded.
func exceedsDeletionThreshold(
	ctx context.Context,
	captureDirPath string,
	fileSystemSizeBytes float64,
	captureDirToFSUsageRatio float64,
) (bool, error) {
	var dirSize float64
	readSize := func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}

		if d.IsDir() {
			return nil
		}

		fileInfo, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		dirSize += float64(fileInfo.Size())
		if dirSize/fileSystemSizeBytes >= captureDirToFSUsageRatio {
			return errAtSizeThreshold
		}
		return nil
	}

	err := filepath.WalkDir(captureDirPath, readSize)
	if err != nil {
		if errors.Is(err, errAtSizeThreshold) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func deleteFiles(
	ctx context.Context,
	fileTracker *fileTracker,
	deleteEveryNth int,
	captureDirPath string,
	logger logging.Logger,
) (int, error) {
	index := 0
	deletedFileCount := 0
	logger.CInfof(ctx, "Deleting every %dth capture file", deleteEveryNth)
	fileDeletion := func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// this can happen if after we start walking the dir, the file changes from .prog to .capture
			// which throws a file not found error when we try to get the fileinfo. If we hit this, just
			// swallow the error and continue walking
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}

		if d.IsDir() {
			return nil
		}
		fileInfo, err := d.Info()
		if err != nil {
			// same reason as above
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}

		// if at nth file and the file is not currently being written, mark as in progress if possible
		if filepath.Ext(fileInfo.Name()) == data.CompletedCaptureFileExt {
			if index%deleteEveryNth == 0 {
				// Atomically claim the file so a concurrent sync won't pick it up mid-delete,
				// and so we don't delete a file mid-sync.
				if !fileTracker.markInProgress(path) {
					logger.Debugw("Tried to mark file as in progress but lock already held", "file", d.Name())
					return nil
				}
				// don't memory leak the in-progress tracking
				defer fileTracker.unmarkInProgress(path)

				if err = os.Remove(path); err != nil {
					logger.Warnw("error deleting file", "error", err)
					return err
				}
				logger.Infof("successfully deleted %s", d.Name())
				deletedFileCount++
			}

			// Increment for every completed file unless we bailed early. We don't want to
			// skip deleting a file just because a given Nth file happened to be in progress.
			index++
		}
		return nil
	}
	err := filepath.WalkDir(captureDirPath, fileDeletion)
	return deletedFileCount, err
}
