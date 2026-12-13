package modmanager

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/pkg/errors"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/robot/packages"
	rutils "go.viam.com/rdk/utils"
)

// runAsUserModulesDir holds, for each module that runs as another user, a copy of its package and its data
// directory, both owned by that user. It is outside viam-server's home so those users need no access to
// the home. Tests redirect it.
var runAsUserModulesDir = "/var/lib/viam/run-as-user-modules"

const (
	runAsPackageDirName        = "package"
	runAsDataDirName           = "data"
	runAsOwnerFileName         = "owner"
	runAsPackageSourceFileName = "package_source"
	runAsFirstRunMarkerName    = "first_run_succeeded"
	runAsStagingPrefix         = ".staging-"
)

type moduleUser struct {
	name    string
	homeDir string
	uid     uint32
	gid     uint32
	// groups are the user's supplementary groups, which is what grants access to devices such as cameras.
	groups     []uint32
	groupNames []string
}

func (u *moduleUser) describe() string {
	return u.name + " (groups: " + strings.Join(u.groupNames, ", ") + ")"
}

// runAsModule is where a module that runs as another user keeps its files. dir itself belongs to root so the
// user cannot replace the entries viam-server operates on; only the package copy and data directory inside
// it belong to the user.
type runAsModule struct {
	user *moduleUser
	dir  string
	// sourceRoot is the module's package directory as viam-server manages it. It is empty when the executable
	// lives outside viam-server's packages directories, in which case it is run in place.
	sourceRoot string
}

func (r *runAsModule) packageDir() string {
	return filepath.Join(r.dir, runAsPackageDirName)
}

func (r *runAsModule) dataDir() string {
	return filepath.Join(r.dir, runAsDataDirName)
}

func (r *runAsModule) firstRunMarker() string {
	return filepath.Join(r.dir, runAsFirstRunMarkerName)
}

// translate maps a path inside the module's original package to the same path inside the user's copy.
func (r *runAsModule) translate(path string) string {
	if r.sourceRoot == "" || !isWithinDir(path, r.sourceRoot) {
		return path
	}
	rel, err := filepath.Rel(r.sourceRoot, path)
	if err != nil {
		return path
	}
	return filepath.Join(r.packageDir(), rel)
}

// environment returns env adjusted for the module's user. Variables the module config sets explicitly are
// left alone.
func (r *runAsModule) environment(env, configured map[string]string) map[string]string {
	out := make(map[string]string, len(env)+3)
	for key, value := range env {
		out[key] = value
	}
	if root, ok := out["VIAM_MODULE_ROOT"]; ok {
		out["VIAM_MODULE_ROOT"] = r.translate(root)
	}
	out["VIAM_MODULE_DATA"] = r.dataDir()
	for key, value := range map[string]string{"HOME": r.user.homeDir, "USER": r.user.name, "LOGNAME": r.user.name} {
		if _, ok := configured[key]; !ok {
			out[key] = value
		}
	}
	return out
}

func isWithinDir(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (mgr *Manager) runAsRobotDir() string {
	robotID := "local"
	if mgr.moduleDataParentDir != "" {
		robotID = filepath.Base(mgr.moduleDataParentDir)
	}
	return filepath.Join(runAsUserModulesDir, robotID)
}

// runAsLayout returns where a module that runs as another user keeps its files. It returns nil for a module
// that runs as viam-server's own user. It does not touch the filesystem.
func (mgr *Manager) runAsLayout(conf config.Module) (*runAsModule, error) {
	if conf.RunAsUser == "" {
		return nil, nil
	}
	user, err := lookupModuleUser(conf.RunAsUser)
	if err != nil {
		return nil, err
	}
	euid := os.Geteuid()
	if int(user.uid) == euid {
		return nil, nil
	}
	if euid != 0 {
		return nil, errors.Errorf("viam-server must run as root to run module %s as user %q", conf.Name, conf.RunAsUser)
	}

	dir, err := rutils.SafeJoinDir(mgr.runAsRobotDir(), conf.Name)
	if err != nil {
		return nil, err
	}
	layout := &runAsModule{user: user, dir: dir}

	exePath, err := conf.EvaluateExePath(packages.LocalPackagesDir(mgr.packagesDir))
	if err != nil {
		return nil, err
	}
	codeDir := filepath.Dir(exePath)
	moduleRoot := getFullEnvironment(conf, mgr.packagesDir, "", mgr.viamHomeDir)["VIAM_MODULE_ROOT"]
	if moduleRoot != "" && isWithinDir(exePath, moduleRoot) {
		codeDir = moduleRoot
	}
	if mgr.packagesDir != "" {
		for _, packagesDir := range []string{mgr.packagesDir, packages.LocalPackagesDir(mgr.packagesDir)} {
			if isWithinDir(codeDir, packagesDir) && filepath.Clean(codeDir) != filepath.Clean(packagesDir) {
				layout.sourceRoot = filepath.Clean(codeDir)
				break
			}
		}
	}
	return layout, nil
}

// prepareRunAs creates or refreshes the files of a module that runs as another user. Like runAsLayout, it
// returns nil for a module that runs as viam-server's own user.
func (mgr *Manager) prepareRunAs(conf config.Module) (*runAsModule, error) {
	layout, err := mgr.runAsLayout(conf)
	if err != nil || layout == nil {
		return nil, err
	}
	if err := layout.prepare(mgr.logger); err != nil {
		return nil, errors.WithMessagef(err, "cannot set up module %s to run as user %q", conf.Name, conf.RunAsUser)
	}
	return layout, nil
}

func (mgr *Manager) firstRunAs(ctx context.Context, conf config.Module, layout *runAsModule, env map[string]string) error {
	if layout.sourceRoot == "" {
		// Only packages viam-server manages have a first run script.
		return nil
	}
	return conf.FirstRunRelocated(ctx, packages.LocalPackagesDir(mgr.packagesDir), env, mgr.logger, config.FirstRunRelocation{
		SourceRoot:  layout.sourceRoot,
		TargetRoot:  layout.packageDir(),
		MarkerPath:  layout.firstRunMarker(),
		ScriptEnv:   layout.environment(env, conf.Environment),
		SysProcAttr: layout.user.sysProcAttr(),
	})
}

// cleanRunAsUserDirs removes the directories of modules that no longer run as another user: ones removed
// from the config and ones switched back to viam-server's user.
func (mgr *Manager) cleanRunAsUserDirs(confs []config.Module) error {
	if os.Geteuid() != 0 {
		return nil
	}
	robotDir := mgr.runAsRobotDir()
	entries, err := os.ReadDir(robotDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	expected := map[string]bool{}
	for _, conf := range confs {
		// A failed lookup keeps the directory: the user may only be temporarily unresolvable.
		if layout, err := mgr.runAsLayout(conf); err != nil || layout != nil {
			expected[conf.Name] = true
		}
	}
	mgr.modules.Range(func(_ string, m *module) bool {
		if m.runAs != nil {
			expected[filepath.Base(m.runAs.dir)] = true
		}
		return true
	})

	for _, entry := range entries {
		if expected[entry.Name()] {
			continue
		}
		dir := filepath.Join(robotDir, entry.Name())
		mgr.logger.Infow("Removing directory of a module that no longer runs as another user", "dir", dir)
		if err := os.RemoveAll(dir); err != nil {
			return errors.Wrapf(err, "failed to clean run-as-user module directory %q", dir)
		}
	}
	return nil
}
