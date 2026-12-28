package modmanager

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	modlib "go.viam.com/rdk/module"
	modmanageroptions "go.viam.com/rdk/module/modmanager/options"
	rtestutils "go.viam.com/rdk/testutils"
	rutils "go.viam.com/rdk/utils"
)

const runAsTestUser = "nobody"

// runAsTestEnv is a viam home that only root can enter, with one registry-style module package in it, and a
// redirected run-as-user modules directory.
type runAsTestEnv struct {
	user       *moduleUser
	mgr        *Manager
	moduleRoot string
	conf       config.Module
}

func ownerUID(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Lstat(path)
	test.That(t, err, test.ShouldBeNil)
	return info.Sys().(*syscall.Stat_t).Uid
}

func moduleProcessUID(t *testing.T, mod *module) uint32 {
	t.Helper()
	pid, err := mod.process.UnixPid()
	test.That(t, err, test.ShouldBeNil)
	return ownerUID(t, fmt.Sprintf("/proc/%d", pid))
}

func worldTraversableTempDir(t *testing.T) string {
	t.Helper()
	//nolint:usetesting // t.TempDir is only reachable by the user running the tests
	dir, err := os.MkdirTemp("", "viam-run-as-test-*")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, os.Chmod(dir, 0o755), test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, os.RemoveAll(dir), test.ShouldBeNil) })
	return dir
}

func setupRunAsTestEnv(t *testing.T) *runAsTestEnv {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root to run a module as another user")
	}
	runAs, err := lookupModuleUser(runAsTestUser)
	if err != nil {
		t.Skipf("no %s user", runAsTestUser)
	}

	previousDir := runAsUserModulesDir
	runAsUserModulesDir = filepath.Join(worldTraversableTempDir(t), "run-as-user-modules")
	t.Cleanup(func() { runAsUserModulesDir = previousDir })

	viamHome := filepath.Join(t.TempDir(), ".viam")
	packagesDir := filepath.Join(viamHome, "packages")
	moduleRoot := filepath.Join(packagesDir, "data", "module", "acme_mod-1_0_0")
	test.That(t, os.MkdirAll(filepath.Join(moduleRoot, "bin"), 0o700), test.ShouldBeNil)
	test.That(t, os.MkdirAll(filepath.Join(moduleRoot, "lib"), 0o700), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(moduleRoot, "lib", "asset.txt"), []byte("asset"), 0o600), test.ShouldBeNil)
	test.That(t, os.Symlink("lib/asset.txt", filepath.Join(moduleRoot, "asset-link")), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(moduleRoot, "bin", "run.sh"),
		[]byte("#!/bin/sh\ncat \"$VIAM_MODULE_ROOT/asset-link\" > \"$VIAM_MODULE_DATA/out\"\n"), 0o700), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(moduleRoot, "setup.sh"), []byte(`#!/bin/sh
{ id -u; id -G; pwd; echo "$VIAM_MODULE_ROOT"; echo "$HOME"; } > "$VIAM_MODULE_DATA/first_run_out"
touch "$VIAM_MODULE_ROOT/created_by_first_run"
`), 0o700), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(moduleRoot, "meta.json"),
		[]byte(`{"entrypoint": "bin/run.sh", "first_run": "setup.sh"}`), 0o600), test.ShouldBeNil)

	mgr := &Manager{
		logger:              logging.NewTestLogger(t),
		packagesDir:         packagesDir,
		viamHomeDir:         viamHome,
		moduleDataParentDir: filepath.Join(viamHome, parentModuleDataFolderName, "robot-id"),
	}
	conf := config.Module{
		Name:        "mod",
		ExePath:     filepath.Join(moduleRoot, "bin", "run.sh"),
		Type:        config.ModuleTypeRegistry,
		ModuleID:    "acme:mod",
		RunAsUser:   runAsTestUser,
		Environment: map[string]string{"VIAM_MODULE_ROOT": moduleRoot},
	}
	return &runAsTestEnv{user: runAs, mgr: mgr, moduleRoot: moduleRoot, conf: conf}
}

func (e *runAsTestEnv) runAsUser(layout *runAsModule, name string, args ...string) error {
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.SysProcAttr = e.user.sysProcAttr()
	for key, value := range layout.environment(map[string]string{"VIAM_MODULE_ROOT": e.moduleRoot}, nil) {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	return cmd.Run()
}

func TestRunAsLayout(t *testing.T) {
	env := setupRunAsTestEnv(t)

	layout, err := env.mgr.runAsLayout(env.conf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, layout.sourceRoot, test.ShouldEqual, env.moduleRoot)
	test.That(t, layout.dir, test.ShouldEqual, filepath.Join(runAsUserModulesDir, "robot-id", "mod"))

	t.Run("module running as viam-server's own user needs no layout", func(t *testing.T) {
		current, err := user.Current()
		test.That(t, err, test.ShouldBeNil)
		conf := env.conf
		conf.RunAsUser = current.Username
		layout, err := env.mgr.runAsLayout(conf)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, layout, test.ShouldBeNil)
	})

	t.Run("unknown user", func(t *testing.T) {
		conf := env.conf
		conf.RunAsUser = "viam-user-that-does-not-exist"
		_, err := env.mgr.runAsLayout(conf)
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("executable outside the packages directory is run in place", func(t *testing.T) {
		exePath := filepath.Join(t.TempDir(), "run.sh")
		test.That(t, os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o700), test.ShouldBeNil)
		conf := config.Module{Name: "local", ExePath: exePath, Type: config.ModuleTypeLocal, RunAsUser: runAsTestUser}
		layout, err := env.mgr.runAsLayout(conf)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, layout.sourceRoot, test.ShouldEqual, "")
		test.That(t, layout.translate(exePath), test.ShouldEqual, exePath)
	})
}

func TestRunAsPrepare(t *testing.T) {
	env := setupRunAsTestEnv(t)

	layout, err := env.mgr.prepareRunAs(env.conf)
	test.That(t, err, test.ShouldBeNil)
	exePath := layout.translate(env.conf.ExePath)

	t.Run("user owns its package copy and data but not the directory holding them", func(t *testing.T) {
		test.That(t, ownerUID(t, layout.dir), test.ShouldEqual, 0)
		for _, path := range []string{
			layout.packageDir(), exePath, filepath.Join(layout.packageDir(), "lib", "asset.txt"),
			filepath.Join(layout.packageDir(), "asset-link"), layout.dataDir(),
		} {
			test.That(t, ownerUID(t, path), test.ShouldEqual, env.user.uid)
		}
		test.That(t, env.runAsUser(layout, "/bin/sh", "-c", "touch "+filepath.Join(layout.dir, "planted")), test.ShouldNotBeNil)
		test.That(t, env.runAsUser(layout, "/bin/sh", "-c", "mv "+layout.dataDir()+" "+layout.dataDir()+"2"), test.ShouldNotBeNil)
	})

	t.Run("user can run the module from the copy but not from viam-server's home", func(t *testing.T) {
		test.That(t, env.runAsUser(layout, env.conf.ExePath), test.ShouldNotBeNil)
		test.That(t, env.runAsUser(layout, exePath), test.ShouldBeNil)
		out, err := os.ReadFile(filepath.Join(layout.dataDir(), "out"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(out), test.ShouldEqual, "asset")
	})

	t.Run("preparing again never follows what the user planted in its directories", func(t *testing.T) {
		secret := filepath.Join(t.TempDir(), "secret")
		test.That(t, os.WriteFile(secret, []byte("secret"), 0o600), test.ShouldBeNil)
		for _, dir := range []string{layout.dataDir(), layout.packageDir()} {
			test.That(t, os.Symlink(secret, filepath.Join(dir, "planted-link")), test.ShouldBeNil)
			test.That(t, os.Lchown(filepath.Join(dir, "planted-link"), int(env.user.uid), int(env.user.gid)), test.ShouldBeNil)
		}

		_, err := env.mgr.prepareRunAs(env.conf)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, ownerUID(t, secret), test.ShouldEqual, 0)
		content, err := os.ReadFile(secret)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(content), test.ShouldEqual, "secret")
	})

	t.Run("package is copied again only when it changes", func(t *testing.T) {
		sentinel := filepath.Join(layout.packageDir(), "sentinel")
		test.That(t, os.WriteFile(sentinel, nil, 0o600), test.ShouldBeNil)
		test.That(t, os.WriteFile(layout.firstRunMarker(), nil, 0o600), test.ShouldBeNil)

		_, err := env.mgr.prepareRunAs(env.conf)
		test.That(t, err, test.ShouldBeNil)
		_, err = os.Stat(sentinel)
		test.That(t, err, test.ShouldBeNil)

		newer := time.Now().Add(time.Hour)
		test.That(t, os.Chtimes(env.moduleRoot, newer, newer), test.ShouldBeNil)
		_, err = env.mgr.prepareRunAs(env.conf)
		test.That(t, err, test.ShouldBeNil)
		_, err = os.Stat(sentinel)
		test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
		_, err = os.Stat(layout.firstRunMarker())
		test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
		test.That(t, ownerUID(t, exePath), test.ShouldEqual, env.user.uid)
		_, err = os.Stat(filepath.Join(layout.dataDir(), "out"))
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("a different run-as user starts from an empty directory", func(t *testing.T) {
		test.That(t, os.WriteFile(filepath.Join(layout.dir, runAsOwnerFileName), []byte("12345"), 0o600), test.ShouldBeNil)
		_, err := env.mgr.prepareRunAs(env.conf)
		test.That(t, err, test.ShouldBeNil)
		_, err = os.Stat(filepath.Join(layout.dataDir(), "out"))
		test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
		test.That(t, ownerUID(t, layout.dataDir()), test.ShouldEqual, env.user.uid)
		test.That(t, ownerUID(t, exePath), test.ShouldEqual, env.user.uid)
	})

	t.Run("refuses a modules directory that others can write to", func(t *testing.T) {
		test.That(t, os.Chmod(filepath.Dir(layout.dir), 0o777), test.ShouldBeNil)
		_, err := env.mgr.prepareRunAs(env.conf)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, os.Chmod(filepath.Dir(layout.dir), 0o755), test.ShouldBeNil)
	})
}

func TestRunAsFirstRun(t *testing.T) {
	env := setupRunAsTestEnv(t)
	ctx := context.Background()

	test.That(t, env.mgr.FirstRun(ctx, env.conf), test.ShouldBeNil)
	layout, err := env.mgr.runAsLayout(env.conf)
	test.That(t, err, test.ShouldBeNil)

	outPath := filepath.Join(layout.dataDir(), "first_run_out")
	out, err := os.ReadFile(outPath)
	test.That(t, err, test.ShouldBeNil)
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	test.That(t, lines, test.ShouldHaveLength, 5)
	test.That(t, lines[0], test.ShouldEqual, fmt.Sprint(env.user.uid))
	wantGroups := make([]string, 0, len(env.user.groups))
	for _, gid := range env.user.groups {
		wantGroups = append(wantGroups, fmt.Sprint(gid))
	}
	test.That(t, strings.Fields(lines[1]), test.ShouldResemble, wantGroups)
	test.That(t, lines[2], test.ShouldEqual, layout.packageDir())
	test.That(t, lines[3], test.ShouldEqual, layout.packageDir())
	test.That(t, lines[4], test.ShouldEqual, env.user.homeDir)

	test.That(t, ownerUID(t, filepath.Join(layout.packageDir(), "created_by_first_run")), test.ShouldEqual, env.user.uid)
	_, err = os.Stat(filepath.Join(env.moduleRoot, "created_by_first_run"))
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)

	test.That(t, ownerUID(t, layout.firstRunMarker()), test.ShouldEqual, 0)
	_, err = os.Stat(filepath.Join(env.moduleRoot, "bin"+config.FirstRunSuccessSuffix))
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)

	test.That(t, os.Remove(outPath), test.ShouldBeNil)
	test.That(t, env.mgr.FirstRun(ctx, env.conf), test.ShouldBeNil)
	_, err = os.Stat(outPath)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
}

func TestCleanRunAsUserDirs(t *testing.T) {
	env := setupRunAsTestEnv(t)

	layout, err := env.mgr.prepareRunAs(env.conf)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, env.mgr.cleanRunAsUserDirs([]config.Module{env.conf}), test.ShouldBeNil)
	_, err = os.Stat(layout.dir)
	test.That(t, err, test.ShouldBeNil)

	asServerUser := env.conf
	asServerUser.RunAsUser = ""
	test.That(t, env.mgr.cleanRunAsUserDirs([]config.Module{asServerUser}), test.ShouldBeNil)
	_, err = os.Stat(layout.dir)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)

	layout, err = env.mgr.prepareRunAs(env.conf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, env.mgr.cleanRunAsUserDirs(nil), test.ShouldBeNil)
	_, err = os.Stat(layout.dir)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
}

func TestModManagerRunsModuleAsUser(t *testing.T) {
	env := setupRunAsTestEnv(t)
	t.Setenv(rutils.ViamTCPSocketsEnvVar, "false")

	builtPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
	binary, err := os.ReadFile(builtPath)
	test.That(t, err, test.ShouldBeNil)
	exePath := filepath.Join(env.moduleRoot, "simplemodule")
	test.That(t, os.WriteFile(exePath, binary, 0o700), test.ShouldBeNil)
	test.That(t, os.Remove(filepath.Join(env.moduleRoot, "meta.json")), test.ShouldBeNil)

	// viam-server keeps its module sockets in a directory every user can reach; see robot/web.
	socketDir := worldTraversableTempDir(t)
	test.That(t, os.Chmod(socketDir, 0o777), test.ShouldBeNil)
	parentAddr, err := modlib.CreateSocketAddress(socketDir, "parent")
	test.That(t, err, test.ShouldBeNil)
	rtestutils.MakeRobotForModuleLogging(t, parentAddr)
	test.That(t, os.Chmod(parentAddr, 0o776), test.ShouldBeNil)

	ctx := context.Background()
	mgr := setupModManager(t, ctx, parentAddr, logging.NewTestLogger(t), modmanageroptions.Options{
		ViamHomeDir: env.mgr.viamHomeDir,
		PackagesDir: env.mgr.packagesDir,
	})
	conf := env.conf
	conf.Name = "simple-module"
	conf.ExePath = exePath
	test.That(t, mgr.FirstRun(ctx, conf), test.ShouldBeNil)
	test.That(t, mgr.Add(ctx, conf), test.ShouldBeNil)

	mod, ok := mgr.modules.Load(conf.Name)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, mod.isRunningInTCPMode(), test.ShouldBeFalse)
	pid, err := mod.process.UnixPid()
	test.That(t, err, test.ShouldBeNil)
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err == nil {
		test.That(t, string(status), test.ShouldContainSubstring, fmt.Sprintf("\nUid:\t%d\t", env.user.uid))
		// cmdline rather than the exe link: reading that link needs ptrace access, which root lacks in some containers.
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		test.That(t, err, test.ShouldBeNil)
		exe, _, _ := strings.Cut(string(cmdline), "\x00")
		test.That(t, exe, test.ShouldEqual, filepath.Join(mod.runAs.packageDir(), "simplemodule"))

		// Device access for a module usually comes from the user's supplementary groups.
		var processGroups []string
		for _, line := range strings.Split(string(status), "\n") {
			if rest, ok := strings.CutPrefix(line, "Groups:"); ok {
				processGroups = strings.Fields(rest)
			}
		}
		wantGroups := make([]string, 0, len(env.user.groups))
		for _, gid := range env.user.groups {
			wantGroups = append(wantGroups, fmt.Sprint(gid))
		}
		slices.Sort(processGroups)
		slices.Sort(wantGroups)
		test.That(t, processGroups, test.ShouldResemble, wantGroups)
	}
	test.That(t, mod.dataDir, test.ShouldEqual, mod.runAs.dataDir())
	test.That(t, ownerUID(t, mod.dataDir), test.ShouldEqual, env.user.uid)

	asServerUser := conf
	asServerUser.RunAsUser = ""
	_, err = mgr.Reconfigure(ctx, asServerUser)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mod.runAs, test.ShouldBeNil)
	test.That(t, moduleProcessUID(t, mod), test.ShouldEqual, uint32(os.Geteuid()))

	_, err = mgr.Reconfigure(ctx, conf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mod.runAs, test.ShouldNotBeNil)
	test.That(t, mod.dataDir, test.ShouldEqual, mod.runAs.dataDir())
	test.That(t, moduleProcessUID(t, mod), test.ShouldEqual, env.user.uid)

	moduleDir := mod.runAs.dir
	_, err = mgr.Remove(conf.Name)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mgr.cleanRunAsUserDirs(nil), test.ShouldBeNil)
	_, err = os.Stat(moduleDir)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
}
