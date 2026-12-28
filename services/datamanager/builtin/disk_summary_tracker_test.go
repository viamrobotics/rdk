package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	datasync "go.viam.com/rdk/services/datamanager/builtin/sync"
)

func alwaysSync(_ context.Context) bool { return true }
func neverSync(_ context.Context) bool  { return false }

func TestCheckAndLogStaleData(t *testing.T) {
	ctx := context.Background()

	t.Run("no warning when earliestTime is nil", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 0.1,
		}
		tracker.checkAndLogStaleData(ctx, nil, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 0)
	})

	t.Run("no warning when shouldSync is nil", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			syncIntervalMins: 0.1,
		}
		oldTime := time.Now().Add(-1 * time.Hour)
		tracker.checkAndLogStaleData(ctx, &oldTime, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 0)
	})

	t.Run("no warning when data is fresh", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 0.1,
		}
		recentTime := time.Now().Add(-30 * time.Second)
		tracker.checkAndLogStaleData(ctx, &recentTime, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 0)
	})

	t.Run("WARN when data is stale and shouldSync returns true", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 0.1, // threshold = max(60s, 3min) = 3min
		}
		staleTime := time.Now().Add(-5 * time.Minute)
		tracker.checkAndLogStaleData(ctx, &staleTime, 42, 5*1024*1024)
		warnLogs := logs.FilterMessageSnippet("Capture data may not be syncing")
		test.That(t, warnLogs.Len(), test.ShouldEqual, 1)
		test.That(t, warnLogs.All()[0].Level.String(), test.ShouldEqual, "warn")
		test.That(t, warnLogs.All()[0].Message, test.ShouldContainSubstring, "42 files")
	})

	t.Run("DEBUG when data is stale and shouldSync returns false", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       neverSync,
			syncIntervalMins: 0.1,
		}
		staleTime := time.Now().Add(-5 * time.Minute)
		tracker.checkAndLogStaleData(ctx, &staleTime, 10, 1024)
		staleLogs := logs.FilterMessageSnippet("Capture data may not be syncing")
		test.That(t, staleLogs.Len(), test.ShouldEqual, 1)
		test.That(t, staleLogs.All()[0].Level.String(), test.ShouldEqual, "debug")
	})

	t.Run("warning respects stale threshold based on sync interval", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		// With 2 min sync interval, threshold = 10 * 2 = 20 minutes.
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 2.0,
		}

		// 15 min old - under 20 min threshold, no warning.
		justUnder := time.Now().Add(-15 * time.Minute)
		tracker.checkAndLogStaleData(ctx, &justUnder, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 0)

		// 25 min old - over 20 min threshold, warning.
		over := time.Now().Add(-25 * time.Minute)
		tracker.checkAndLogStaleData(ctx, &over, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 1)
	})

	t.Run("warning is rate-limited", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 0.1,
		}
		staleTime := time.Now().Add(-5 * time.Minute)

		// First call should log.
		tracker.checkAndLogStaleData(ctx, &staleTime, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 1)

		// Second call immediately after should be rate-limited.
		tracker.checkAndLogStaleData(ctx, &staleTime, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 1)
	})

	t.Run("warning fires again after rate limit expires", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 0.1,
		}
		staleTime := time.Now().Add(-5 * time.Minute)

		// First call should log.
		tracker.checkAndLogStaleData(ctx, &staleTime, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 1)

		// Simulate that staleWarningInterval has passed.
		tracker.lastStaleWarning = time.Now().Add(-staleWarningInterval - time.Second)

		// Should log again.
		tracker.checkAndLogStaleData(ctx, &staleTime, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 2)
	})

	t.Run("minStaleThreshold applies for short sync intervals", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		// With 0.1 min (6s) sync interval, 10 * 0.1 = 1 min.
		// But minStaleThreshold is 3 min, so threshold should be 3 min.
		tracker := &diskSummaryTracker{
			logger:           logger,
			shouldSync:       alwaysSync,
			syncIntervalMins: 0.1,
		}

		// 2 min old - over 1 min but under 3 min minimum, no warning.
		twoMinOld := time.Now().Add(-2 * time.Minute)
		tracker.checkAndLogStaleData(ctx, &twoMinOld, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 0)

		// 4 min old - over 3 min minimum, warning.
		fourMinOld := time.Now().Add(-4 * time.Minute)
		tracker.checkAndLogStaleData(ctx, &fourMinOld, 10, 1024)
		test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len(), test.ShouldEqual, 1)
	})
}

// captureFileName returns a capture-style filename for the given time and extension.
func captureFileName(t time.Time, ext string) string {
	return strings.ReplaceAll(t.Format(time.RFC3339Nano), ":", "_") + ext
}

func TestDiskSummaryArbitraryFiles(t *testing.T) {
	ctx := context.Background()

	t.Run("arbitrary file populates time ranges from filesystem create time", func(t *testing.T) {
		dir := t.TempDir()
		before := time.Now()
		err := os.WriteFile(filepath.Join(dir, "arbitrary.txt"), []byte("data"), 0o644)
		test.That(t, err, test.ShouldBeNil)

		summaries := DiskSummary(ctx, dir)
		test.That(t, len(summaries), test.ShouldEqual, 1)
		s := summaries[0]
		test.That(t, s.FileCount, test.ShouldEqual, 1)
		// Arbitrary files have no time in their name, so the range comes from the
		// filesystem creation time, which is around now.
		test.That(t, s.DataTimeRange, test.ShouldNotBeNil)
		test.That(t, s.SyncableFileTimeRange, test.ShouldNotBeNil)
		test.That(t, s.DataTimeRange.Start.Before(before.Add(-time.Hour)), test.ShouldBeFalse)
	})

	t.Run("in-progress files are excluded from syncable range but counted in data range", func(t *testing.T) {
		dir := t.TempDir()
		progTime := time.Now().Add(-10 * time.Minute)
		err := os.WriteFile(filepath.Join(dir, captureFileName(progTime, data.InProgressCaptureFileExt)), []byte("data"), 0o644)
		test.That(t, err, test.ShouldBeNil)

		summaries := DiskSummary(ctx, dir)
		test.That(t, len(summaries), test.ShouldEqual, 1)
		s := summaries[0]
		test.That(t, s.DataTimeRange, test.ShouldNotBeNil)
		test.That(t, s.SyncableFileTimeRange, test.ShouldBeNil)
	})

	t.Run("the capture clock's state file is not data waiting to sync", func(t *testing.T) {
		dir := t.TempDir()
		err := os.WriteFile(filepath.Join(dir, data.CaptureClockStateFile), []byte("2026-01-02T03:04:05Z"), 0o600)
		test.That(t, err, test.ShouldBeNil)

		test.That(t, DiskSummary(ctx, dir), test.ShouldBeEmpty)
	})
}

func TestCalculateAndSetSummaryStaleWarningOnlyCaptureFiles(t *testing.T) {
	ctx := context.Background()
	staleTime := time.Now().Add(-10 * time.Minute)
	freshTime := time.Now().Add(-30 * time.Second)

	type testFile struct {
		time time.Time
		ext  string
	}

	tests := []struct {
		name          string
		files         []testFile
		expectWarning bool
	}{
		{"stale .prog only, no warning", []testFile{{staleTime, data.InProgressCaptureFileExt}}, false},
		{"stale .capture, warning", []testFile{{staleTime, data.CompletedCaptureFileExt}}, true},
		{"stale .prog and fresh .capture, no warning", []testFile{
			{staleTime, data.InProgressCaptureFileExt},
			{freshTime, data.CompletedCaptureFileExt},
		}, false},
		{"stale .prog and stale .capture, warning", []testFile{
			{staleTime, data.InProgressCaptureFileExt},
			{staleTime, data.CompletedCaptureFileExt},
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				err := os.WriteFile(filepath.Join(dir, captureFileName(f.time, f.ext)), []byte("data"), 0o644)
				test.That(t, err, test.ShouldBeNil)
			}

			logger, logs := logging.NewObservedTestLogger(t)
			tracker := &diskSummaryTracker{
				logger:           logger,
				shouldSync:       alwaysSync,
				syncIntervalMins: 0.1,
			}
			tracker.calculateAndSetSummary(ctx, []string{dir})
			test.That(t, logs.FilterMessageSnippet("Capture data may not be syncing").Len() > 0, test.ShouldEqual, tc.expectWarning)
		})
	}
}

func TestDiskSummaryExcludedFromSync(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	quarantinedTime := time.Now().Add(-2 * time.Hour)
	freshTime := time.Now().Add(-30 * time.Second)

	failedDir := filepath.Join(dir, datasync.FailedDir, "sub")
	test.That(t, os.MkdirAll(failedDir, 0o700), test.ShouldBeNil)
	err := os.WriteFile(filepath.Join(failedDir, captureFileName(quarantinedTime, data.CompletedCaptureFileExt)), []byte("data"), 0o644)
	test.That(t, err, test.ShouldBeNil)
	err = os.WriteFile(filepath.Join(dir, captureFileName(freshTime, data.CompletedCaptureFileExt)), []byte("data"), 0o644)
	test.That(t, err, test.ShouldBeNil)

	summaries := DiskSummary(ctx, dir)
	test.That(t, len(summaries), test.ShouldEqual, 2)

	root := summaries[0]
	test.That(t, root.Path, test.ShouldEqual, dir)
	test.That(t, root.ExcludedFromSync, test.ShouldBeFalse)
	test.That(t, root.SyncableFileTimeRange, test.ShouldNotBeNil)
	test.That(t, root.SyncableFileTimeRange.Start.Equal(freshTime), test.ShouldBeTrue)

	quarantined := summaries[1]
	test.That(t, quarantined.Path, test.ShouldEqual, failedDir)
	test.That(t, quarantined.ExcludedFromSync, test.ShouldBeTrue)
	test.That(t, quarantined.FileCount, test.ShouldEqual, 1)
	test.That(t, quarantined.DataTimeRange, test.ShouldNotBeNil)
	test.That(t, quarantined.SyncableFileTimeRange, test.ShouldBeNil)
}

func TestCalculateAndSetSummaryStaleWarningSkipsExcludedDirs(t *testing.T) {
	ctx := context.Background()
	quarantinedTime := time.Now().Add(-2 * time.Hour)
	staleTime := time.Now().Add(-10 * time.Minute)
	freshTime := time.Now().Add(-30 * time.Second)

	type testFile struct {
		dir  string
		time time.Time
	}

	tests := []struct {
		name          string
		files         []testFile
		expectWarning bool
	}{
		{"old file in failed/ only, no warning", []testFile{{datasync.FailedDir, quarantinedTime}}, false},
		{"old file in datasetUpload/ only, no warning", []testFile{{datasync.DatasetDir, quarantinedTime}}, false},
		{"old file in nested failed/ only, no warning", []testFile{{filepath.Join("extra", datasync.FailedDir), quarantinedTime}}, false},
		{"old file in failed/ and fresh .capture, no warning", []testFile{
			{datasync.FailedDir, quarantinedTime},
			{"", freshTime},
		}, false},
		{"old file in failed/ and stale .capture, warning", []testFile{
			{datasync.FailedDir, quarantinedTime},
			{"", staleTime},
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				fileDir := filepath.Join(dir, f.dir)
				test.That(t, os.MkdirAll(fileDir, 0o700), test.ShouldBeNil)
				err := os.WriteFile(filepath.Join(fileDir, captureFileName(f.time, data.CompletedCaptureFileExt)), []byte("data"), 0o644)
				test.That(t, err, test.ShouldBeNil)
			}

			logger, logs := logging.NewObservedTestLogger(t)
			tracker := &diskSummaryTracker{
				logger:           logger,
				shouldSync:       alwaysSync,
				syncIntervalMins: 0.1,
			}
			tracker.calculateAndSetSummary(ctx, []string{dir})

			staleLogs := logs.FilterMessageSnippet("Capture data may not be syncing")
			test.That(t, staleLogs.Len() > 0, test.ShouldEqual, tc.expectWarning)
			if tc.expectWarning {
				msg := staleLogs.All()[0].Message
				test.That(t, msg, test.ShouldContainSubstring, "oldest file is 10m")
				test.That(t, msg, test.ShouldContainSubstring, "There are 1 files")
			}
			test.That(t, tracker.getSummary().SyncPaths.TotalFiles, test.ShouldEqual, int64(len(tc.files)))
		})
	}
}
