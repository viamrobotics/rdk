//go:build !windows

package modmanager

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/pkg/errors"
	goutils "go.viam.com/utils"

	"go.viam.com/rdk/logging"
)

func lookupModuleUser(username string) (*moduleUser, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return nil, errors.Wrapf(err, "cannot run module as user %q", username)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, err
	}
	groupIDs, err := u.GroupIds()
	if err != nil {
		return nil, errors.Wrapf(err, "cannot list groups of user %q", username)
	}
	out := &moduleUser{name: u.Username, homeDir: u.HomeDir, uid: uint32(uid), gid: uint32(gid)}
	for _, groupID := range groupIDs {
		id, err := strconv.ParseUint(groupID, 10, 32)
		if err != nil {
			return nil, err
		}
		out.groups = append(out.groups, uint32(id))
		name := groupID
		if group, err := user.LookupGroupId(groupID); err == nil {
			name = group.Name
		}
		out.groupNames = append(out.groupNames, name)
	}
	return out, nil
}

func (u *moduleUser) sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: u.uid, Gid: u.gid, Groups: u.groups},
	}
}

// prepare creates or refreshes the module's directory. Everything viam-server does inside the directories
// the user owns happens either before the user can reach them or without following symlinks, because the
// user could otherwise redirect a privileged operation to a file of its choosing.
func (r *runAsModule) prepare(logger logging.Logger) error {
	if err := mkdirAllTraversable(runAsUserModulesDir); err != nil {
		return err
	}
	for _, dir := range []string{runAsUserModulesDir, filepath.Dir(r.dir), r.dir} {
		if err := ensureRootOwnedDir(dir); err != nil {
			return err
		}
	}
	if err := r.resetIfOwnerChanged(logger); err != nil {
		return err
	}
	if err := r.ensureDataDir(); err != nil {
		return err
	}
	return r.syncPackage(logger)
}

// mkdirAllTraversable is os.MkdirAll with mode 0755 regardless of the umask.
func mkdirAllTraversable(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if parent := filepath.Dir(path); parent != path {
		if err := mkdirAllTraversable(parent); err != nil {
			return err
		}
	}
	return mkdirTraversable(path)
}

// Other users must be able to traverse to the module directories they own, hence 0755.
func mkdirTraversable(path string) error {
	//nolint:gosec
	if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	//nolint:gosec
	return os.Chmod(path, 0o755)
}

// ensureRootOwnedDir creates dir if needed and verifies only root can change its entries.
func ensureRootOwnedDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := mkdirTraversable(dir); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		return errors.Errorf("%q must be a directory that only root can write to", dir)
	}
	return nil
}

// resetIfOwnerChanged empties the module's directory when it was set up for a different user, so nothing the
// previous user owns or planted is handed to the new one.
func (r *runAsModule) resetIfOwnerChanged(logger logging.Logger) error {
	ownerFile := filepath.Join(r.dir, runAsOwnerFileName)
	want := strconv.FormatUint(uint64(r.user.uid), 10)
	//nolint:gosec // path is built from constants inside a root-owned directory
	got, err := os.ReadFile(ownerFile)
	if err == nil && string(got) == want {
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		logger.Infow("Module's run-as user changed; removing the previous user's package copy and data",
			"dir", r.dir, "user", r.user.name)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(r.dir, entry.Name())); err != nil {
			return err
		}
	}
	//nolint:gosec // not a secret, and root-owned
	return os.WriteFile(ownerFile, []byte(want), 0o644)
}

func (r *runAsModule) ensureDataDir() error {
	dataDir := r.dataDir()
	info, err := os.Lstat(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(dataDir, 0o750); err != nil {
			return err
		}
		//nolint:gosec // matches the mode of other module data directories
		if err := os.Chmod(dataDir, 0o750); err != nil {
			return err
		}
		return os.Lchown(dataDir, int(r.user.uid), int(r.user.gid))
	}
	if err != nil {
		return err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !info.IsDir() || !ok || stat.Uid != r.user.uid {
		return errors.Errorf("%q must be a directory owned by user %q", dataDir, r.user.name)
	}
	return nil
}

// syncPackage copies the module's package for the user unless the existing copy was made from the same package.
func (r *runAsModule) syncPackage(logger logging.Logger) error {
	if r.sourceRoot == "" {
		return nil
	}
	source, err := filepath.EvalSymlinks(r.sourceRoot)
	if err != nil {
		return err
	}
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return err
	}
	stamp := fmt.Sprintf("%s\n%d\n", source, sourceInfo.ModTime().UnixNano())
	stampFile := filepath.Join(r.dir, runAsPackageSourceFileName)
	packageDir := r.packageDir()
	//nolint:gosec // path is built from constants inside a root-owned directory
	if got, err := os.ReadFile(stampFile); err == nil && string(got) == stamp {
		if _, err := os.Lstat(packageDir); err == nil {
			return nil
		}
	}

	logger.Infow("Copying module package for its run-as user", "from", source, "to", packageDir, "user", r.user.name)
	for _, stale := range []string{stampFile, r.firstRunMarker(), packageDir} {
		if err := os.RemoveAll(stale); err != nil {
			return err
		}
	}
	staleStagings, err := filepath.Glob(filepath.Join(r.dir, runAsStagingPrefix+"*"))
	if err != nil {
		return err
	}
	for _, stale := range staleStagings {
		if err := os.RemoveAll(stale); err != nil {
			return err
		}
	}

	// MkdirTemp creates the staging directory with mode 0700, so the user cannot reach the copy while
	// viam-server is still changing its ownership.
	staging, err := os.MkdirTemp(r.dir, runAsStagingPrefix)
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			logger.Warnw("failed to remove staging directory", "dir", staging, "error", err)
		}
	}()
	staged := filepath.Join(staging, runAsPackageDirName)
	if err := copyTreeForUser(source, staged, r.user); err != nil {
		return err
	}
	if err := os.Rename(staged, packageDir); err != nil {
		return err
	}
	//nolint:gosec // not a secret, and root-owned
	return os.WriteFile(stampFile, []byte(stamp), 0o644)
}

// copyTreeForUser copies src to dst and gives the copy to the user. dst must not be reachable by the user yet.
func copyTreeForUser(src, dst string, owner *moduleUser) error {
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			mode := info.Mode().Perm() | 0o700
			if err := os.Mkdir(target, mode); err != nil {
				return err
			}
			if err := os.Chmod(target, mode); err != nil {
				return err
			}
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFile(path, target, info.Mode().Perm()|0o600); err != nil {
				return err
			}
		default:
			return nil
		}
		return os.Lchown(target, int(owner.uid), int(owner.gid))
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	//nolint:gosec // src is inside a package viam-server manages
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer goutils.UncheckedErrorFunc(in.Close)
	//nolint:gosec // dst is inside a staging directory only root can reach
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		goutils.UncheckedError(out.Close())
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}
