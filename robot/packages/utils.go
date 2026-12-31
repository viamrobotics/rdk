package packages

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	errw "github.com/pkg/errors"
	"go.viam.com/utils"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	rutils "go.viam.com/rdk/utils"
	"go.viam.com/rdk/utils/diskusage"
)

const partialsDirName = "part"

// cleanup partial downloads that were started this long ago
const maxPartialAge = 72 * time.Hour

// diskSpaceBlockingEnabled reports whether viam-server should refuse an operation (download,
// local copy, or unpack) when space is low. Default (unset) is false: low space is logged but the
// operation proceeds (log-only). CheckDiskSpace takes this as an argument so each caller sets its
// own policy; viam-server's comes from the environment.
func diskSpaceBlockingEnabled() bool {
	return rutils.GetenvBool(rutils.ViamEnableDiskSpaceBlockEnvVar, false)
}

// isTransientDiskSpaceError reports whether err is a low-space failure that should be retried
// rather than marked syncStatusFailed. Two paths reach here: blocking mode refuses the op up front
// with diskusage.ErrInsufficientDiskSpace, and log-only mode proceeds past the warning but then the write
// genuinely exhausts the disk (a raw syscall.ENOSPC wrapped by os/io). Both are the same transient
// condition, so treat them alike so the next sync retries once space frees.
func isTransientDiskSpaceError(err error) bool {
	return errors.Is(err, diskusage.ErrInsufficientDiskSpace) || errors.Is(err, syscall.ENOSPC)
}

// create a partials folder for this URL and return a destination path for the file.
func partialDownloadPath(parentDir, rawURL string) (string, error) {
	var filename string
	if parsed, err := url.Parse(rawURL); err != nil {
		filename = "UNPARSED"
	} else {
		filename = rutils.RIndex(strings.Split(parsed.Path, "/"), -1, "UNPARSED")
	}

	partialsDir := filepath.Join(parentDir, partialsDirName, rutils.HashString(rawURL, 7))
	if err := os.MkdirAll(parentDir, 0o750); err != nil {
		return "", err
	}
	return filepath.Join(partialsDir, filename+".part"), nil
}

// installCallback is the function signature that gets passed to installPackage.
type installCallback func(ctx context.Context, url, dstPath string) (checksum, contentType string, err error)

// the common logic that wraps an `installCallback` function across different package managers.
// when `supportsPartial` is true, this goes to `partialDownloadPath` instead of `LocalDownloadPath`.
func installPackage(
	ctx context.Context,
	logger logging.Logger,
	packagesDir string,
	url string,
	p config.PackageConfig,
	supportsPartial bool,
	installFn installCallback,
) error {
	// Disk guarding happens where bytes are written: installFn pre-filters when it knows the
	// artifact size (skip an obviously-too-big download or local copy), and unpackFile checks the
	// floor incrementally as it extracts (the unpacked size isn't known up front).

	// Create the parent directory for the package type if it doesn't exist
	if err := os.MkdirAll(p.LocalDataParentDirectory(packagesDir), 0o700); err != nil {
		return err
	}

	// Force redownload of package archive.
	if err := cleanup(packagesDir, p); err != nil {
		logger.CDebug(ctx, err)
	}

	if p.Type == config.PackageTypeMlModel {
		symlinkPath, err := rutils.SafeJoinDir(packagesDir, p.Name)
		if err == nil {
			if err := os.Remove(symlinkPath); err != nil {
				utils.UncheckedError(err)
			}
		}
	}

	// The paths here are:
	// LocalDownloadPath: the destination of the download
	// PartialDownloadPath: the download destination for partials, which have different cleanup logic
	// tmpDataPath: a successful download is unpacked into here
	// renameDest: after unpacking, we rename atomically to the final location

	parentDir := p.LocalDataParentDirectory(packagesDir)
	var dstPath string
	if supportsPartial {
		var err error
		if dstPath, err = partialDownloadPath(parentDir, url); err != nil {
			return errw.Wrap(err, "creating partials dir")
		}
	} else {
		dstPath = p.LocalDownloadPath(packagesDir)
	}
	checksum, contentType, err := installFn(ctx, url, dstPath)
	if err != nil {
		return err
	}

	if contentType != allowedContentType {
		utils.UncheckedError(cleanup(packagesDir, p))
		return fmt.Errorf("unknown content-type for package %s", contentType)
	}

	// unpack to temp directory to ensure we do an atomic rename once finished.
	tmpDataPath, err := os.MkdirTemp(parentDir, "*.tmp")
	if err != nil {
		return err
	}

	defer func() {
		// cleanup archive file.
		if err := os.Remove(dstPath); err != nil {
			logger.CDebug(ctx, err)
		}
		if err := os.RemoveAll(tmpDataPath); err != nil {
			logger.CDebug(ctx, err)
		}
	}()

	unpackStart := time.Now()
	// unzip archive.
	err = unpackFile(ctx, logger, dstPath, tmpDataPath)
	if err != nil {
		// A low-space failure is transient, not a bad archive: don't write syncStatusFailed
		// (packageIsSynced treats "failed" as synced to avoid retrying forever, which would block
		// re-download until the version changes). Without it the next sync retries once there's
		// space. Surface as-is, not as "try a different version".
		if isTransientDiskSpaceError(err) {
			utils.UncheckedError(cleanup(packagesDir, p))
			return err
		}
		statusFile := packageSyncFile{
			PackageID:       p.Package,
			Version:         p.Version,
			ModifiedTime:    time.Now(),
			Status:          syncStatusFailed,
			TarballChecksum: "",
		}
		utils.UncheckedError(writeStatusFile(p, statusFile, packagesDir))
		utils.UncheckedError(cleanup(packagesDir, p))
		return fmt.Errorf("failed to unzip archive, please try a different version: %w", err)
	}
	logger.CDebugf(ctx, "Package %s:%s decompression and extraction complete after %v", p.Package, p.Version, time.Since(unpackStart))

	renameDest := p.LocalDataDirectory(packagesDir)
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(renameDest); err == nil {
			logger.CDebug(ctx, "package rename destination exists, deleting")
			// Windows can't rename onto an existing directory, so delete it first. If that fails,
			// return here rather than falling through to os.Rename, which would only fail again with
			// a misleading "Access is denied".
			if err := os.RemoveAll(renameDest); err != nil {
				utils.UncheckedError(cleanup(packagesDir, p))
				return describeReplaceDirError(renameDest, err)
			}
		}
	}
	err = os.Rename(tmpDataPath, renameDest)
	if err != nil {
		utils.UncheckedError(cleanup(packagesDir, p))
		return err
	}

	statusFile := packageSyncFile{
		PackageID:       p.Package,
		Version:         p.Version,
		ModifiedTime:    time.Now(),
		Status:          syncStatusDone,
		TarballChecksum: checksum,
	}

	err = writeStatusFile(p, statusFile, packagesDir)
	if err != nil {
		utils.UncheckedError(cleanup(packagesDir, p))
		return err
	}

	return nil
}

// ERROR_SHARING_VIOLATION is the Windows error os.RemoveAll returns when the directory is in use by
// another process. Declared as syscall.Errno so errors.Is matches directly (no string parsing).
const errWindowsSharingViolation = syscall.Errno(32)

// describeReplaceDirError explains why removing the existing package directory at path failed. An
// ERROR_SHARING_VIOLATION means a process is holding the directory open; any other error stays
// neutral rather than asserting a cause we can't confirm.
func describeReplaceDirError(path string, err error) error {
	if errors.Is(err, errWindowsSharingViolation) {
		return errw.Wrapf(err,
			"cannot replace module package directory %s: it is held open by another process. If it's "+
				"the directory itself (not a file inside it), a subprocess likely spawned by the module "+
				"is using it as its current working directory, and it will recur on every restart until "+
				"that process exits", path)
	}
	return errw.Wrapf(err,
		"cannot replace module package directory %s: could not remove the existing copy", path)
}

func cleanup(packagesDir string, p config.PackageConfig) error {
	return errors.Join(
		os.RemoveAll(p.LocalDataDirectory(packagesDir)),
		os.Remove(p.LocalDownloadPath(packagesDir)),
	)
}

// unpackDiskCheckInterval batches the free-space re-check during unpack so we don't statfs per
// file: a run of small files is checked once per interval of accumulated data, while any file
// larger than the interval is checked on its own (its size is folded into the required floor).
const unpackDiskCheckInterval = 8 * 1024 * 1024

// Limits on what a single archive may unpack to. Variables so tests can lower them.
var (
	// Matches app's decompressed size limit, which it only enforces for modules that have apps.
	maxUnpackedBytes int64 = 250 * 1000 * 1000 * 1000
	// Bounds inode use, which the byte limit misses because empty files, directories, and links add no bytes.
	// Counts archive entries plus the parent directories they imply.
	maxUnpackedEntries = 1_000_000
)

type archiveLink struct {
	path   string
	target string
	hard   bool
}

// unpackFile extracts a tgz to a directory. Archives are untrusted, so every write goes through an
// os.Root that cannot reach outside toDir.
func unpackFile(ctx context.Context, logger logging.Logger, fromFile, toDir string) error {
	if err := os.MkdirAll(toDir, 0o700); err != nil {
		return err
	}

	//nolint:gosec // safe
	f, err := os.Open(fromFile)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(f.Close)

	archive, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(archive.Close)

	root, err := os.OpenRoot(toDir)
	if err != nil {
		return err
	}
	// Closed before the caller renames toDir; Windows can't rename a directory with an open handle.
	defer utils.UncheckedErrorFunc(root.Close)

	links := []archiveLink{}
	entries := 0
	seenDirs := map[string]bool{".": true}
	remainingBytes := maxUnpackedBytes

	// Seeded at the interval so the first regular file is checked before we write it. The unpacked
	// size is unknown up front (gzip compression hides it), so this incremental floor check — not
	// an up-front reservation — is what keeps unpack from filling the disk.
	bytesSinceDiskCheck := uint64(unpackDiskCheckInterval)
	// In log-only mode we'd re-warn every interval; free space only drops during unpack and we
	// proceed regardless, so latch after the first warning and stop checking. Blocking mode returns
	// on the first low result below, so the latch is moot there.
	loggedLowSpace := false

	tarReader := tar.NewReader(archive)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		header, err := tarReader.Next()

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return fmt.Errorf("read tar %w", err)
		}

		entries++
		if entries > maxUnpackedEntries {
			return tooManyEntriesError()
		}

		if header.Name == "" || header.Name == "./" {
			continue
		}

		path, err := pathInRoot(toDir, header.Name)
		if err != nil {
			return err
		}

		if header.Typeflag == tar.TypeDir {
			seenDirs[path] = true
		}
		for dir := filepath.Dir(path); !seenDirs[dir]; dir = filepath.Dir(dir) {
			seenDirs[dir] = true
			entries++
			if entries > maxUnpackedEntries {
				return tooManyEntriesError()
			}
		}

		info := header.FileInfo()

		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(path, info.Mode().Perm()); err != nil {
				return fmt.Errorf("failed to create directory %q %w", path, err)
			}

		case tar.TypeReg:
			if header.Size > remainingBytes {
				return fmt.Errorf("archive unpacks to more than the maximum of %s", rutils.FormatBytes(uint64(maxUnpackedBytes)))
			}
			remainingBytes -= header.Size

			// Re-check headroom before writing this file. Require room for the file itself plus the
			// reserved floor, so even a single large member can't push the volume below MinFreeBytes.
			// Runs of small files are batched (one statfs per ~interval of data) to avoid a syscall
			// per tiny file; a file larger than the interval trips the check on its own. The caller's
			// defer cleans up a partial unpack, so aborting leaves no debris.
			bytesSinceDiskCheck += uint64(header.Size)
			if !loggedLowSpace && bytesSinceDiskCheck >= unpackDiskCheckInterval {
				bytesSinceDiskCheck = 0
				required := diskusage.MinFreeBytes + uint64(header.Size)
				low, err := diskusage.CheckDiskSpace(logger, toDir, "unpacking package", required, diskSpaceBlockingEnabled())
				if err != nil {
					return err
				}
				// log-only mode: warned once; don't re-check for the rest of this unpack.
				loggedLowSpace = low
			}

			// This is required because it is possible create tarballs without a directory entry
			// but whose files names start with a new directory prefix
			// Ex: tar -czf package.tar.gz ./bin/module.exe
			parent := filepath.Dir(path)
			if err := root.MkdirAll(parent, 0o700); err != nil {
				return fmt.Errorf("failed to create directory %q %w", parent, err)
			}
			outFile, err := root.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600|info.Mode().Perm())
			if err != nil {
				return fmt.Errorf("failed to create file %q %w", path, err)
			}
			if _, err := io.Copy(outFile, tarReader); err != nil && !errors.Is(err, io.EOF) { //nolint:gosec
				utils.UncheckedError(outFile.Close())
				return fmt.Errorf("failed to copy file %q %w", path, err)
			}
			if err := outFile.Sync(); err != nil {
				utils.UncheckedError(outFile.Close())
				return fmt.Errorf("failed to sync %q %w", path, err)
			}
			utils.UncheckedError(outFile.Close())

		case tar.TypeLink:
			target, err := pathInRoot(toDir, header.Linkname)
			if err != nil {
				return err
			}
			links = append(links, archiveLink{path: path, target: target, hard: true})
		case tar.TypeSymlink:
			target, err := safeLink(toDir, path, header.Linkname)
			if err != nil {
				return err
			}
			links = append(links, archiveLink{path: path, target: target})
		}
	}

	return createAndVerifyLinks(ctx, root, links)
}

func tooManyEntriesError() error {
	return fmt.Errorf("archive has more than the maximum of %d entries", maxUnpackedEntries)
}

// pathInRoot returns name relative to toDir, or an error if it lexically escapes toDir.
func pathInRoot(toDir, name string) (string, error) {
	joined, err := rutils.SafeJoinDir(toDir, name)
	if err != nil {
		return "", err
	}
	return filepath.Rel(toDir, joined)
}

// createAndVerifyLinks runs after all files are written, so that no file is written through a link.
func createAndVerifyLinks(ctx context.Context, root *os.Root, links []archiveLink) (err error) {
	if len(links) == 0 {
		return nil
	}

	// On Windows, os.Root methods panic on a path whose last element is a link to its own directory,
	// such as "d/s" -> ".". verifyLink avoids that for the link itself, but Root.Symlink also
	// resolves its target internally. An archive must not be able to crash the server.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic creating links: %v", r)
		}
	}()

	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := createLink(root, link); err != nil {
			return fmt.Errorf("failed to create link %q %w", link.path, err)
		}
	}

	// Resolved because toDir may itself be reached through a symlink.
	realRoot, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return err
	}

	// os.Root doesn't validate symlink targets on creation, and a chain only resolves once every link
	// in it exists, so check them all at the end.
	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := verifyLink(root, realRoot, link.path); err != nil {
			return fmt.Errorf("invalid link %q to %q %w", link.path, link.target, err)
		}
	}
	return nil
}

// verifyLink returns an error if the link at path resolves outside root, whose symlink-free path is
// realRoot. A link that dangles inside root is harmless.
func verifyLink(root *os.Root, realRoot, path string) error {
	resolved, err := filepath.EvalSymlinks(filepath.Join(realRoot, path))
	if errors.Is(err, fs.ErrNotExist) {
		// EvalSymlinks doesn't say where a dangling link leads, but Root.Stat distinguishes a missing
		// target from an escaping one.
		if _, err := root.Stat(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}

	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil {
		return err
	}
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("link resolves outside the package to %q", resolved)
	}
	return nil
}

func createLink(root *os.Root, link archiveLink) error {
	if err := root.MkdirAll(filepath.Dir(link.path), 0o700); err != nil {
		return err
	}

	if link.hard {
		err := root.Link(link.target, link.path)
		if errors.Is(err, fs.ErrExist) && isSameFile(root, link.target, link.path) {
			return nil
		}
		return err
	}

	err := root.Symlink(link.target, link.path)
	if errors.Is(err, fs.ErrExist) {
		if existing, readErr := root.Readlink(link.path); readErr == nil && existing == link.target {
			return nil
		}
	}
	return err
}

func isSameFile(root *os.Root, a, b string) bool {
	aInfo, aErr := root.Lstat(a)
	bInfo, bErr := root.Lstat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}

// commonCleanup is a helper for the various ManagerSyncer.Cleanup functions.
func commonCleanup(logger logging.Logger, expectedPackageEntries map[string]bool, packagesDataDir string) error {
	topLevelFiles, err := os.ReadDir(packagesDataDir)
	if err != nil {
		if os.IsNotExist(err) {
			// Directory doesn't exist. Nothing to clean up.
			return nil
		}

		return err
	}

	var allErrors error

	// A packageTypeDir is a directory that contains all of the packages for the specified type. ex: data/ml_model
	for _, packageTypeDir := range topLevelFiles {
		packageTypeDirName, err := rutils.SafeJoinDir(packagesDataDir, packageTypeDir.Name())
		if err != nil {
			allErrors = errors.Join(allErrors, err)
			continue
		}

		// Delete any non-directory files in the packages/data dir except for those with suffixes:
		//
		// `.status.json` - these files contain download status infomration.
		// `.first_run_succeeded` - these mark successful setup phase runs.
		if packageTypeDir.Type()&os.ModeDir != os.ModeDir && !strings.HasSuffix(packageTypeDirName, statusFileExt) {
			allErrors = errors.Join(allErrors, os.Remove(packageTypeDirName))
			continue
		}
		// read all of the packages in the directory and delete those that aren't in expectedPackageEntries
		packageDirs, err := os.ReadDir(packageTypeDirName)
		if err != nil {
			allErrors = errors.Join(allErrors, err)
			continue
		}
		for _, entry := range packageDirs {
			if entry.Name() == partialsDirName {
				continue
			}
			entryPath, err := rutils.SafeJoinDir(packageTypeDirName, entry.Name())
			if err != nil {
				allErrors = errors.Join(allErrors, err)
				continue
			}
			if shouldDeletePackageEntry(expectedPackageEntries, entryPath) {
				logger.Debugf("Removing old package file(s) %s", entryPath)
				allErrors = errors.Join(allErrors, os.RemoveAll(entryPath))
			}
		}

		partialsFolder := filepath.Join(packageTypeDirName, partialsDirName)
		now := time.Now()
		if _, err := os.Stat(partialsFolder); err == nil {
			entries, err := os.ReadDir(partialsFolder)
			if err != nil {
				allErrors = errors.Join(err)
				continue
			}
			for _, entry := range entries {
				info, err := entry.Info()
				if err != nil {
					allErrors = errors.Join(err)
					continue
				}
				age := now.Sub(info.ModTime())
				if age >= maxPartialAge {
					logger.Debugf("deleting partial %q with age %s >= %s", entry.Name(), age, maxPartialAge)
					allErrors = errors.Join(allErrors, os.RemoveAll(filepath.Join(partialsFolder, entry.Name())))
				}
			}
		}

		// re-read the directory, if there is nothing left in it, delete the directory
		packageDirs, err = os.ReadDir(packageTypeDirName)
		if err != nil {
			allErrors = errors.Join(allErrors, err)
			continue
		}
		if len(packageDirs) == 0 {
			allErrors = errors.Join(allErrors, os.RemoveAll(packageTypeDirName))
		}
	}
	return allErrors
}

// shouldDeletePackageEntry checks if a file or directory in the modules data directory should be deleted or not.
func shouldDeletePackageEntry(expectedPackageEntries map[string]bool, entryPath string) bool {
	// check if directory corresponds to a module version that is still managed by the package
	// manager - if so DO NOT delete it.
	if _, ok := expectedPackageEntries[entryPath]; ok {
		return false
	}
	// check if directory corresponds to a module version download status file - if so DO NOT delete it.
	if _, ok := expectedPackageEntries[strings.TrimSuffix(entryPath, statusFileExt)]; ok {
		return false
	}
	// check if directory corresponds to a first run success marker file - if so DO NOT delete it.
	if _, ok := expectedPackageEntries[strings.TrimSuffix(entryPath, config.FirstRunSuccessSuffix)]; ok {
		return false
	}

	// if we reached this point then this directory or file does not correspond to an actively-managed
	// module version, and it can safely be deleted.
	return true
}

type syncStatus string

const (
	// note: there is no syncStatus for resumable downloads; the stored state for a resumable download is the `.part` file.
	syncStatusDownloading syncStatus = "downloading"
	syncStatusDone        syncStatus = "done"
	syncStatusFailed      syncStatus = "failed"

	statusFileExt = ".status.json"
)

type packageSyncFile struct {
	PackageID       string     `json:"package_id"`
	Version         string     `json:"version"`
	ModifiedTime    time.Time  `json:"modified_time"`
	Status          syncStatus `json:"sync_status"`
	TarballChecksum string     `json:"tarball_checksum"`
}

func packageIsSynced(pkg config.PackageConfig, packagesDir string, logger logging.Logger) bool {
	syncFile, err := readStatusFile(pkg, packagesDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		logger.Infow("New package to download detected", "name", pkg.Name, "version", pkg.Version, "id", pkg.Package)
		return false
	case err != nil:
		logger.Warnw("Error reading status file for package",
			// We prefix log output with "package" to avoid ambiguity. E.g: `name` could mean
			// filename given the log line context.
			"packageName", pkg.Name, "packageVersion", pkg.Version, "packageId", pkg.Package, "packagesDir", packagesDir, "err", err)
		return false
	case syncFile.PackageID == pkg.Package && syncFile.Version == pkg.Version && syncFile.Status == syncStatusDone:
		logger.Debugf("Package already downloaded at %s, skipping.", pkg.LocalDataDirectory(packagesDir))
		return true
	case syncFile.PackageID == pkg.Package && syncFile.Version == pkg.Version && syncFile.Status == syncStatusFailed:
		// packageIsSynced returns true here because we don't want to infinitely retry. This will fail
		// later in reconfigure + get cleaned up when you upgrade the package. See PR 5260 for more info.
		logger.Debugf("Package failed to unzip at %s.", pkg.LocalDataDirectory(packagesDir))
		return true
	default:
		logger.Infof("Package is not in sync for %s: status of '%s' (file) != '%s' (expected) and version of '%s' (file) != '%s' (expected)",
			pkg.Package, syncFile.Status, syncStatusDone, syncFile.Version, pkg.Version)
		return false
	}
}

func packagesAreSynced(packages []config.PackageConfig, packagesDir string, logger logging.Logger) bool {
	for _, pkg := range packages {
		if !packageIsSynced(pkg, packagesDir, logger) {
			return false
		}
	}
	return true
}

func getSyncFileName(packageLocalDataDirectory string) string {
	return packageLocalDataDirectory + statusFileExt
}

func readStatusFile(pkg config.PackageConfig, packagesDir string) (packageSyncFile, error) {
	syncFileName := getSyncFileName(pkg.LocalDataDirectory(packagesDir))
	//nolint:gosec // safe
	syncFileBytes, err := os.ReadFile(syncFileName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return packageSyncFile{}, fmt.Errorf("cannot find %q %w", syncFileName, err)
		}
		return packageSyncFile{}, err
	}
	var syncFile packageSyncFile
	if err := json.Unmarshal(syncFileBytes, &syncFile); err != nil {
		return packageSyncFile{}, err
	}
	return syncFile, nil
}

func writeStatusFile(pkg config.PackageConfig, statusFile packageSyncFile, packagesDir string) error {
	syncFileName := getSyncFileName(pkg.LocalDataDirectory(packagesDir))
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(pkg.LocalDataDirectory(packagesDir), os.ModeDir); err != nil {
			return err
		}
	}

	statusFileBytes, err := json.MarshalIndent(statusFile, "", "  ")
	if err != nil {
		return err
	}
	//nolint:gosec
	syncFile, err := os.Create(syncFileName)
	if err != nil {
		return fmt.Errorf("failed to create %q %w", syncFileName, err)
	}
	defer utils.UncheckedErrorFunc(syncFile.Close)
	if _, err := syncFile.Write(statusFileBytes); err != nil {
		return fmt.Errorf("failed to write syncfile to %q %w", syncFileName, err)
	}
	if err := syncFile.Sync(); err != nil {
		return fmt.Errorf("failed to sync %q %w", syncFileName, err)
	}
	return syncFile.Close()
}

// starts a goroutine that watches `dest` file size, logs progress until `dest` no longer exists or `done` is closed.
// If onProgress is non-nil it is invoked with the current file size on every tick.
func fileSizeProgress(ctx context.Context, logger logging.Logger, dest string, length int64, onProgress func(curSize int64)) {
	if length <= 0 {
		logger.CInfo(ctx, "download has no Content-Length, not logging progress")
	}

	writer := newLogProgressWriter(logger, dest, length)

	ticker := time.NewTicker(writer.logFrequency)
	for {
		select {
		case <-ticker.C:
			stat, err := os.Stat(dest)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					// we don't warn if the file is missing because that means completion
					logger.CWarnw(ctx, "progress bar stat error", "err", err)
				}
				return
			}
			writer.Update(stat.Size())
			if onProgress != nil {
				onProgress(stat.Size())
			}
		case <-ctx.Done():
			return
		}
	}
}
