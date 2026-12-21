package utils

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.viam.com/utils"
	"go.viam.com/utils/artifact"
)

// AtomicStoreCleanup wraps artifact.AtomicStore and removes the temp file left behind on a
// failed rename.
func AtomicStoreCleanup(path string, r io.Reader, hash string) error {
	err := artifact.AtomicStore(path, r, hash)
	var renameErr *artifact.RenameError
	if errors.As(err, &renameErr) {
		utils.UncheckedError(os.Remove(renameErr.TempPath))
	}
	return err
}

// ResolveFile returns the path of the given file relative to the root
// of the codebase. For example, if this file currently
// lives in utils/file.go and ./foo/bar/baz is given, then the result
// is foo/bar/baz. This is helpful when you don't want to relatively
// refer to files when you're not sure where the caller actually
// lives in relation to the target file.
func ResolveFile(fn string) string {
	//nolint:dogsled
	_, thisFilePath, _, _ := runtime.Caller(0)
	thisDirPath, err := filepath.Abs(filepath.Dir(thisFilePath))
	if err != nil {
		panic(err)
	}
	return filepath.Join(thisDirPath, "..", fn)
}

// RemoveFileNoError will remove the file at the given path if it exists. Any
// errors will be suppressed.
func RemoveFileNoError(path string) {
	utils.UncheckedErrorFunc(func() error {
		if _, err := os.Stat(path); err == nil {
			return os.Remove(path)
		}
		return nil
	})
}

// SafeJoinDir performs a filepath.Join of 'parent' and 'subdir' but returns an error
// if the resulting path points outside of 'parent'. It handles relative parents
// (including ".") and is cross-platform (Windows and POSIX).
// See also https://github.com/cyphar/filepath-securejoin.
func SafeJoinDir(parent, subdir string) (string, error) {
	res := filepath.Join(parent, subdir)
	// Compute the location of the result relative to parent. If that path climbs
	// above parent (i.e. it is ".." or starts with "../"), the join escaped parent
	// and is unsafe. Using filepath.Rel here (instead of a string prefix check)
	// correctly handles relative parents such as ".", which previously produced a
	// spurious error.
	rel, err := filepath.Rel(filepath.Clean(parent), res)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return res, fmt.Errorf("unsafe path join: '%s' with '%s'", parent, subdir)
	}
	return res, nil
}

// ExpandHomeDir expands "~/x/y" to use homedir.
func ExpandHomeDir(path string) (string, error) {
	// note: do not simplify this logic unless you are testing cross platform.
	// Windows supports both kinds of slash, we don't want to only test for "\\" on win.
	if path == "~" ||
		strings.HasPrefix(path, "~/") ||
		(runtime.GOOS == "windows" && strings.HasPrefix(path, "~\\")) {
		usr, err := user.Current()
		if err != nil {
			return "", fmt.Errorf("expanding home dir: %w", err)
		}
		return filepath.Join(usr.HomeDir, path[min(2, len(path)):]), nil
	}
	return path, nil
}

// FileTimes contains the creation and modification times for a file.
type FileTimes struct {
	// CreateTime is the file creation time. Platform-specific:
	// - macOS: birthtime (actual creation time)
	// - Linux: change time (when metadata was last changed)
	// - Windows: creation time
	CreateTime time.Time
	// ModifyTime is the file modification time (when content was last modified).
	ModifyTime time.Time
}

// GetFileTimes returns the creation and modification times for the given file.
// Implementation is platform-specific and found in file_times.go (Unix/macOS)
// and file_times_windows.go (Windows).
func GetFileTimes(path string) (FileTimes, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileTimes{}, err
	}
	return getFileTimes(info)
}
