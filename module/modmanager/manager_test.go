package modmanager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pion/rtp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	v1 "go.viam.com/api/module/v1"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/base"
	"go.viam.com/rdk/components/camera"
	fakeCamera "go.viam.com/rdk/components/camera/fake"
	"go.viam.com/rdk/components/camera/rtppassthrough"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/motor"
	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/config"
	gizmoapi "go.viam.com/rdk/examples/customresources/apis/gizmoapi"
	"go.viam.com/rdk/ftdc"
	"go.viam.com/rdk/ftdc/sys"
	"go.viam.com/rdk/logging"
	modlib "go.viam.com/rdk/module"
	modmanageroptions "go.viam.com/rdk/module/modmanager/options"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/web"
	rtestutils "go.viam.com/rdk/testutils"
	rutils "go.viam.com/rdk/utils"
)

func setupSocketWithRobot(t *testing.T) string {
	t.Helper()

	var socketAddress string
	var err error
	if use, _ := rutils.OnlyUseViamTCPSockets(); use {
		socketAddress = "127.0.0.1:" + strconv.Itoa(web.TCPParentPort)
	} else {
		socketAddress, err = modlib.CreateSocketAddress(t.TempDir(), "parent")
		test.That(t, err, test.ShouldBeNil)
	}

	server := rtestutils.MakeRobotForModuleLogging(t, socketAddress)
	if use, _ := rutils.OnlyUseViamTCPSockets(); use {
		return server.InternalAddr().String()
	}
	return socketAddress
}

func setupModManager(
	t *testing.T,
	ctx context.Context,
	parentAddr string,
	logger logging.Logger,
	options modmanageroptions.Options,
) *Manager {
	t.Helper()
	var parentAddrs config.ParentSockAddrs
	if strings.HasPrefix(parentAddr, "127.0.0.1:") {
		parentAddrs.TCPAddr = parentAddr
	} else {
		parentAddrs.UnixAddr = parentAddr
	}
	if options.HandleOrphanedResources == nil {
		options.HandleOrphanedResources = func(_ context.Context, _ []resource.Name) {}
	}
	mgr, err := NewManager(ctx, parentAddrs, logger, options)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() {
		// Wait for module recovery processes here because modmanager.Close does not.
		// Do so by grabbing a copy of the modules and then waiting after
		// mgr.Close() completes, which cancels all contexts relating to module
		// recovery.
		modules := []*module{}
		for _, mod := range mgr.modules.Range {
			modules = append(modules, mod)
		}
		test.That(t, mgr.Close(ctx), test.ShouldBeNil)
		for _, m := range modules {
			// stopProcess stops both OUE from trying to restart and also calls managedProcess.Stop,
			// which will wait on the process lock and for all longging to end before returning.
			err = m.stopProcess()

			// wait for any modules' managedProcesses goroutines to complete.
			m.wait()
		}
	})
	return mgr
}

// Test that if a module crashes shortly after startup, in UNIX mode we get "module exited too quickly" and
// in TCP mode we get "module process exited unexpectedly", without waiting for the full ModuleStartupTimeout
func TestCrashShortCircuit(t *testing.T) {
	modPath := rtestutils.BuildTempModule(t, "module/testmodule_crash")

	for _, mode := range []string{"unix", "tcp"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			// This test is known to have an OUE that logs after the test completes ("Restart
			// context canceled; abandoning restart attempt"). We want a "silent after complete"
			// logger here.
			logger := logging.NewTestLoggerSilentAfterComplete(t)

			if mode == "tcp" {
				//nolint: usetesting
				os.Setenv("VIAM_TCP_SOCKETS", "yes")
				t.Cleanup(func() { os.Unsetenv("VIAM_TCP_SOCKETS") })
			}

			parentAddr := setupSocketWithRobot(t)

			viamHomeTemp := t.TempDir()
			mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
				UntrustedEnv:            false,
				ViamHomeDir:             viamHomeTemp,
				HandleOrphanedResources: func(_ context.Context, _ []resource.Name) {},
			})

			err := mgr.Add(context.Background(), config.Module{
				Name:     "test",
				ExePath:  modPath,
				Type:     config.ModuleTypeLocal,
				ModuleID: "will:crash",
			})
			test.That(t, err, test.ShouldNotBeNil)
			if mode == "unix" {
				// exits with err from startModuleProcess
				test.That(t, err.Error(), test.ShouldContainSubstring, "module test exited too quickly after attempted startup")
			} else {
				// exits with err from checkReady (short circuit after detecting module crashed)
				//
				// If this flakes with "exited too quickly" or with an Unimplemented "unknown service
				// viam.module.v1.ModuleService" error, the likely cause is another process taking the
				// module's port. viam-server picks a free port and releases it before the module
				// binds it, so a gRPC server started in that gap (e.g. by a test in another package)
				// can end up on it. The module then fails to bind (it logs "testmodule_crash: failed
				// to listen") or the ready request is answered by that other server.
				test.That(t, err.Error(), test.ShouldContainSubstring,
					"error while waiting for module to be ready test: module process exited unexpectedly")
			}
		})
	}
}

func TestModManagerFunctions(t *testing.T) {
	// Precompile module copies to avoid timeout issues when building takes too long.
	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
	modPath2 := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")

	for _, mode := range []string{"tcp", "unix"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			logger := logging.NewTestLogger(t)

			if mode == "tcp" {
				//nolint: usetesting
				os.Setenv("VIAM_TCP_SOCKETS", "yes")
				t.Cleanup(func() { os.Unsetenv("VIAM_TCP_SOCKETS") })
			}

			myCounterModel := resource.NewModel("acme", "demo", "mycounter")
			rNameCounter1 := resource.NewName(generic.API, "counter1")
			cfgCounter1 := resource.Config{
				Name:  "counter1",
				API:   generic.API,
				Model: myCounterModel,
			}
			_, _, err := cfgCounter1.Validate("test", resource.APITypeComponentName)
			test.That(t, err, test.ShouldBeNil)

			parentAddr := setupSocketWithRobot(t)

			t.Log("test Helpers")
			viamHomeTemp := t.TempDir()
			mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false, ViamHomeDir: viamHomeTemp})

			mod := &module{
				cfg: config.Module{
					Name:        "test",
					ExePath:     modPath,
					Type:        config.ModuleTypeRegistry,
					ModuleID:    "new:york",
					Environment: map[string]string{"SMART": "MACHINES"},
				},
				dataDir: "module-data-dir",
				logger:  logger,
			}

			err = mod.startProcess(ctx, parentAddr, nil, viamHomeTemp, filepath.Join(viamHomeTemp, "packages"))
			test.That(t, err, test.ShouldBeNil)

			err = mod.dial()
			test.That(t, err, test.ShouldBeNil)

			err = mod.checkReady(ctx, parentAddr)
			test.That(t, err, test.ShouldBeNil)

			mod.registerResourceModels(mgr)
			reg, ok := resource.LookupRegistration(generic.API, myCounterModel)
			test.That(t, ok, test.ShouldBeTrue)
			test.That(t, reg, test.ShouldNotBeNil)
			test.That(t, reg.Constructor, test.ShouldNotBeNil)

			mod.deregisterResourceModels()
			_, ok = resource.LookupRegistration(generic.API, myCounterModel)
			test.That(t, ok, test.ShouldBeFalse)

			test.That(t, mod.process.Stop(), test.ShouldBeNil)

			modEnv := mod.getFullEnvironment(viamHomeTemp, filepath.Join(viamHomeTemp, "packages"))
			test.That(t, modEnv[rutils.HomeEnvVar], test.ShouldEqual, viamHomeTemp)
			test.That(t, modEnv["VIAM_MODULE_DATA"], test.ShouldEqual, "module-data-dir")
			test.That(t, modEnv["VIAM_MODULE_ID"], test.ShouldEqual, "new:york")
			test.That(t, modEnv["SMART"], test.ShouldEqual, "MACHINES")

			// Test that VIAM_MODULE_ID is unset and VIAM_MODULE_ROOT is set correctly for local modules
			mod.cfg.Type = config.ModuleTypeLocal
			modEnv = mod.getFullEnvironment(viamHomeTemp, filepath.Join(viamHomeTemp, "packages"))
			_, ok = modEnv["VIAM_MODULE_ID"]
			test.That(t, ok, test.ShouldBeFalse)
			test.That(t, modEnv["VIAM_MODULE_ROOT"], test.ShouldNotBeEmpty)

			originalPath := mod.cfg.ExePath
			mod.cfg.ExePath = filepath.Join(originalPath, "fake.tar.gz")
			modEnv = mod.getFullEnvironment(viamHomeTemp, filepath.Join(viamHomeTemp, "packages"))
			test.That(t, strings.Contains(modEnv["VIAM_MODULE_ROOT"], filepath.Join(viamHomeTemp, "packages-local")), test.ShouldBeTrue)
			mod.cfg.ExePath = originalPath

			// Make a copy of addr and client to test that connections are properly remade
			oldAddr := mod.addr
			oldClient := mod.client

			err = mod.startProcess(ctx, parentAddr, nil, viamHomeTemp, filepath.Join(viamHomeTemp, "packages"))
			test.That(t, err, test.ShouldBeNil)
			err = mod.dial()
			test.That(t, err, test.ShouldBeNil)
			err = mod.checkReady(ctx, parentAddr)
			test.That(t, err, test.ShouldBeNil)

			if mode == "unix" {
				// make sure mod.addr has changed
				test.That(t, mod.addr, test.ShouldNotEqual, oldAddr)

				// check that we're still able to use the old client
				_, err = oldClient.Ready(ctx, &v1.ReadyRequest{RawParentAddress: parentAddr})
				test.That(t, err, test.ShouldBeNil)
			}

			test.That(t, mod.process.Stop(), test.ShouldBeNil)

			t.Log("test AddModule")
			mgr = setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false})
			test.That(t, err, test.ShouldBeNil)

			modCfg := config.Module{
				Name:    "simple-module",
				ExePath: modPath,
			}
			err = mgr.Add(ctx, modCfg)
			test.That(t, err, test.ShouldBeNil)

			reg, ok = resource.LookupRegistration(generic.API, myCounterModel)
			test.That(t, ok, test.ShouldBeTrue)
			test.That(t, reg.Constructor, test.ShouldNotBeNil)

			t.Log("test AllModels")
			modCfg2 := config.Module{
				Name:    "simple-module2",
				ExePath: modPath2,
				Type:    config.ModuleTypeLocal,
			}
			err = mgr.Add(ctx, modCfg2)
			test.That(t, err, test.ShouldBeNil)
			models := mgr.AllModels()

			type expectedModel struct {
				model resource.Model
				api   resource.API
			}

			expectedMod2Models := []expectedModel{
				{resource.NewModel("acme", "demo", "mycounter"), resource.NewAPI("rdk", "component", "generic")},
				{resource.NewModel("acme", "demo", "mygizmo"), resource.NewAPI("acme", "component", "gizmo")},
				{resource.NewModel("acme", "demo", "mysum"), resource.NewAPI("acme", "service", "summation")},
				{resource.NewModel("acme", "demo", "mynavigation"), resource.NewAPI("rdk", "service", "navigation")},
				{resource.NewModel("acme", "demo", "mybase"), resource.NewAPI("rdk", "component", "base")},
			}

			for _, model := range models {
				switch model.ModuleName {
				case "simple-module":
					test.That(t, model.FromLocalModule, test.ShouldEqual, false)
					test.That(t, model.Model, test.ShouldResemble, resource.NewModel("acme", "demo", "mycounter"))
					test.That(t, model.API, test.ShouldResemble, resource.NewAPI("rdk", "component", "generic"))
				case "simple-module2":
					test.That(t, model.FromLocalModule, test.ShouldEqual, true)
					test.That(t, expectedModel{model.Model, model.API}, test.ShouldBeIn, expectedMod2Models)
				default:
					t.Fail()
					t.Logf("test AllModels failure: unrecoginzed moduleName %v", model.ModuleName)
				}
			}
			names, err := mgr.Remove(modCfg2.Name)
			test.That(t, names, test.ShouldBeEmpty)
			test.That(t, err, test.ShouldBeNil)

			t.Log("test Provides")
			ok = mgr.Provides(cfgCounter1)
			test.That(t, ok, test.ShouldBeTrue)

			cfg2 := resource.Config{
				API:   motor.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
			}
			ok = mgr.Provides(cfg2)
			test.That(t, ok, test.ShouldBeFalse)

			t.Log("test AddResource")
			counter, err := mgr.AddResource(ctx, cfgCounter1, nil)
			test.That(t, err, test.ShouldBeNil)

			ret, err := counter.DoCommand(ctx, map[string]interface{}{"command": "get"})
			test.That(t, err, test.ShouldBeNil)
			test.That(t, ret["total"], test.ShouldEqual, 0)

			t.Log("test IsModularResource")
			ok = mgr.IsModularResource(rNameCounter1)
			test.That(t, ok, test.ShouldBeTrue)

			ok = mgr.IsModularResource(resource.NewName(generic.API, "missing"))
			test.That(t, ok, test.ShouldBeFalse)

			t.Log("test ValidateConfig")
			// ValidateConfig for cfgCounter1 will not actually call any Validate functionality,
			// as the mycounter model does not have a configuration object with Validate.
			// Assert that ValidateConfig does not fail in this case (allows unimplemented
			// validation).
			deps, _, err := mgr.ValidateConfig(ctx, cfgCounter1)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, deps, test.ShouldBeNil)

			t.Log("test RemoveResource")
			err = mgr.RemoveResource(ctx, rNameCounter1)
			test.That(t, err, test.ShouldBeNil)

			ok = mgr.IsModularResource(rNameCounter1)
			test.That(t, ok, test.ShouldBeFalse)

			err = mgr.RemoveResource(ctx, rNameCounter1)
			test.That(t, err, test.ShouldNotBeNil)

			_, err = counter.DoCommand(ctx, map[string]interface{}{"command": "get"})
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, "not found")

			t.Log("test ReconfigureModule")
			// Re-add counter1.
			_, err = mgr.AddResource(ctx, cfgCounter1, nil)
			test.That(t, err, test.ShouldBeNil)
			// Add 24 to counter and ensure 'total' gets reset after reconfiguration.
			ret, err = counter.DoCommand(ctx, map[string]interface{}{"command": "add", "value": 24})
			test.That(t, err, test.ShouldBeNil)
			test.That(t, ret["total"], test.ShouldEqual, 24)

			// Reconfigure module with duplicate ExePath.
			err = mgr.Add(ctx, modCfg2)
			test.That(t, err, test.ShouldBeNil)

			modCfg.ExePath = modPath2
			_, err = mgr.Reconfigure(ctx, modCfg)
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring,
				"An existing module simple-module2 already exists with the same executable path as module simple-module")

			_, err = mgr.Remove(modCfg2.Name)
			test.That(t, err, test.ShouldBeNil)

			// Change underlying binary path of module to be a different copy of the same module
			modCfg.ExePath = modPath2

			// Reconfigure module with new ExePath.
			orphanedResourceNames, err := mgr.Reconfigure(ctx, modCfg)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, orphanedResourceNames, test.ShouldResemble, []resource.Name{rNameCounter1})

			t.Log("test RemoveModule")
			orphanedResourceNames, err = mgr.Remove("simple-module")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, orphanedResourceNames, test.ShouldBeNil)

			ok = mgr.IsModularResource(rNameCounter1)
			test.That(t, ok, test.ShouldBeFalse)
			_, err = counter.DoCommand(ctx, map[string]interface{}{"command": "get"})
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, "not connected")

			err = counter.Close(ctx)
			test.That(t, err, test.ShouldBeNil)

			t.Log("test UntrustedEnv")
			mgr = setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: true})

			modCfg = config.Module{
				Name:    "simple-module",
				ExePath: modPath,
			}
			err = mgr.Add(ctx, modCfg)
			test.That(t, err, test.ShouldEqual, errModularResourcesDisabled)

			t.Log("test empty dir for CleanModuleDataDirectory")
			mgr = setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false, ViamHomeDir: ""})
			err = mgr.CleanModuleDataDirectory(nil)
			test.That(t, fmt.Sprint(err), test.ShouldContainSubstring, "cannot clean a root level module data directory")

			t.Log("test CleanModuleDataDirectory")
			viamHomeTemp = t.TempDir()
			robotCloudID := "a-b-c-d"
			expectedDataDir := filepath.Join(viamHomeTemp, parentModuleDataFolderName, robotCloudID)
			mgr = setupModManager(
				t,
				ctx,
				parentAddr,
				logger,
				modmanageroptions.Options{UntrustedEnv: false, ViamHomeDir: viamHomeTemp, RobotCloudID: robotCloudID},
			)
			// check that premature clean is okay
			err = mgr.CleanModuleDataDirectory(nil)
			test.That(t, err, test.ShouldBeNil)
			// create a module and add it to the modmanager
			modCfg = config.Module{
				Name:    "simple-module",
				ExePath: modPath,
			}
			err = mgr.Add(ctx, modCfg)
			test.That(t, err, test.ShouldBeNil)
			// check that we created the expected directory
			moduleDataDir := filepath.Join(expectedDataDir, modCfg.Name)
			_, err = os.Stat(moduleDataDir)
			test.That(t, err, test.ShouldBeNil)
			// make unwanted / unexpected directory
			litterDataDir := filepath.Join(expectedDataDir, "litter")
			err = os.MkdirAll(litterDataDir, os.ModePerm)
			test.That(t, err, test.ShouldBeNil)
			// clean
			err = mgr.CleanModuleDataDirectory(nil)
			test.That(t, err, test.ShouldBeNil)
			// check that the module directory still exists
			_, err = os.Stat(moduleDataDir)
			test.That(t, err, test.ShouldBeNil)
			// check that the litter directory is removed
			_, err = os.Stat(litterDataDir)
			test.That(t, err, test.ShouldBeError)
			// remove the module and verify that the entire directory is removed
			_, err = mgr.Remove("simple-module")
			test.That(t, err, test.ShouldBeNil)
			// clean
			err = mgr.CleanModuleDataDirectory(nil)
			test.That(t, err, test.ShouldBeNil)
			_, err = os.Stat(expectedDataDir)
			test.That(t, err, test.ShouldBeError)
		})
	}
}

func TestModManagerKill(t *testing.T) {
	// this test will not pass on windows as it relies on the UnixPid of the managed process
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/simplemodule")
	logger, logs := logging.NewObservedTestLogger(t)
	parentAddr := setupSocketWithRobot(t)

	ctx := context.Background()
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{})
	modCfg := config.Module{
		Name:    "simple-module",
		ExePath: modPath,
	}
	err := mgr.Add(ctx, modCfg)
	test.That(t, err, test.ShouldBeNil)

	// get the module from the module map
	mod, ok := mgr.modules.Load(modCfg.Name)
	test.That(t, ok, test.ShouldBeTrue)

	mgr.Kill()

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		test.That(tb, logs.FilterMessageSnippet("Killing module").Len(),
			test.ShouldEqual, 1)
	})

	// in CI, we have to send another signal to make sure the cmd.Wait() in
	// the manage goroutine actually returns.
	// We do not care about the error if it is expected.
	// maybe related to https://github.com/golang/go/issues/18874
	pid, err := mod.process.UnixPid()
	test.That(t, err, test.ShouldBeNil)
	if err := kill(pid, syscall.SIGTERM); err != nil {
		test.That(t, errors.Is(err, os.ErrProcessDone), test.ShouldBeFalse)
	}
}

// A restart that fails after spawning must stop the new process, not the one already running.
func TestFailedRestartStopsNewProcess(t *testing.T) {
	// TCP mode so the failed process's address is still dialable if it leaks.
	t.Setenv("VIAM_TCP_SOCKETS", "yes")
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	parentAddr := setupSocketWithRobot(t)
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{})

	modCfg := config.Module{Name: "test-module", ExePath: rtestutils.BuildTempModule(t, "module/testmodule")}
	test.That(t, mgr.Add(ctx, modCfg), test.ShouldBeNil)
	mod, ok := mgr.modules.Load(modCfg.Name)
	test.That(t, ok, test.ShouldBeTrue)
	running := mod.process

	// A canceled context fails checkReady after the new process has started.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	mgr.mu.Lock()
	err := mgr.attemptRestart(canceledCtx, mod)
	failedAddr := mod.addr
	mgr.mu.Unlock()
	test.That(t, err, test.ShouldNotBeNil)

	test.That(t, mod.process, test.ShouldEqual, running)
	test.That(t, running.Status(), test.ShouldBeNil)
	//nolint:noctx
	if conn, err := net.Dial("tcp", failedAddr); err == nil {
		test.That(t, conn.Close(), test.ShouldBeNil)
		t.Fatal("failed restart's process is still running")
	}
}

func TestModManagerValidation(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	// Precompile module to avoid timeout issues when building takes too long.
	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexmodule")

	myBaseModel := resource.NewModel("acme", "demo", "mybase")
	cfgMyBase1 := resource.Config{
		Name:  "mybase1",
		API:   base.API,
		Model: myBaseModel,
		Attributes: map[string]interface{}{
			"motorL": "motor1",
			"motorR": "motor2",
		},
	}
	_, _, err := cfgMyBase1.Validate("test", resource.APITypeComponentName)
	test.That(t, err, test.ShouldBeNil)
	// cfgMyBase2 is missing required attributes "motorL" and "motorR" and should
	// cause module Validation error.
	cfgMyBase2 := resource.Config{
		Name:  "mybase2",
		API:   base.API,
		Model: myBaseModel,
	}
	_, _, err = cfgMyBase2.Validate("test", resource.APITypeComponentName)
	test.That(t, err, test.ShouldBeNil)

	parentAddr := setupSocketWithRobot(t)

	t.Log("adding complex module")
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false})

	modCfg := config.Module{
		Name:    "complex-module",
		ExePath: modPath,
	}
	err = mgr.Add(ctx, modCfg)
	test.That(t, err, test.ShouldBeNil)

	reg, ok := resource.LookupRegistration(base.API, myBaseModel)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, reg.Constructor, test.ShouldNotBeNil)

	t.Log("test ValidateConfig")
	deps, _, err := mgr.ValidateConfig(ctx, cfgMyBase1)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, deps, test.ShouldNotBeNil)
	test.That(t, deps[0], test.ShouldResemble, "motor1")
	test.That(t, deps[1], test.ShouldResemble, "motor2")

	_, _, err = mgr.ValidateConfig(ctx, cfgMyBase2)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldResemble,
		`rpc error: code = Unknown desc = error validating resource: expected "motorL" attribute for mybase "mybase2"`)

	// Test that ValidateConfig respects validateConfigTimeout by artificially
	// lowering it to an impossibly small duration. Restore it afterward so the global
	// does not leak into later tests in this package.
	origValidateConfigTimeout := validateConfigTimeout
	defer func() { validateConfigTimeout = origValidateConfigTimeout }()
	validateConfigTimeout = 1 * time.Nanosecond
	_, _, err = mgr.ValidateConfig(ctx, cfgMyBase1)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldResemble,
		"rpc error: code = DeadlineExceeded desc = context deadline exceeded")

	modCfg = config.Module{
		Name:    "second-module",
		ExePath: modPath,
	}
	err = mgr.Add(ctx, modCfg)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldResemble,
		"An existing module complex-module already exists with the same executable path as module second-module")
}

func TestModuleReloading(t *testing.T) {
	ctx := context.Background()

	myHelperModel := resource.NewModel("rdk", "test", "helper")
	rNameMyHelper := generic.Named("myhelper")
	cfgMyHelper := resource.Config{
		Name:  "myhelper",
		API:   generic.API,
		Model: myHelperModel,
	}
	_, _, err := cfgMyHelper.Validate("test", resource.APITypeComponentName)
	test.That(t, err, test.ShouldBeNil)

	parentAddr := setupSocketWithRobot(t)

	modCfg := config.Module{Name: "test-module"}

	t.Run("successful restart", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)

		// Precompile module to avoid timeout issues when building takes too long.
		modCfg.ExePath = rtestutils.BuildTempModule(t, "module/testmodule")

		// This test neither uses a resource manager nor asserts anything about
		// the existence of resources in the graph. Use a dummy
		// HandleOrphanedResources function so orphaned resource logic does not
		// panic.
		var dummyHandleOrphanedResourcesCallCount atomic.Uint64
		dummyHandleOrphanedResources := func(_ context.Context, orphanedResourceNames []resource.Name) {
			dummyHandleOrphanedResourcesCallCount.Add(1)
			for _, oRes := range orphanedResourceNames {
				logger.Infow("handleOrphanedResources would re-add", "orphanedResName", oRes.String())
			}
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv:            false,
			HandleOrphanedResources: dummyHandleOrphanedResources,
		})
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		// Add helper resource and ensure "echo" works correctly.
		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		resp, err := h.DoCommand(ctx, map[string]any{"command": "echo"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		test.That(t, resp["command"], test.ShouldEqual, "echo")

		// Run 'kill_module' command through helper resource to cause module to exit
		// with error. Assert that after module is restarted, helper is modularly
		// managed again and remains functional.
		_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("Module resources to be re-added after module restart").Len(),
				test.ShouldEqual, 1)
		})

		// with a real handleOrphanedResources, resource manager would call into modmanager to re-add (tested in module_lifecycle_test)
		h, err = mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)

		resp, err = h.DoCommand(ctx, map[string]any{"command": "echo"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		test.That(t, resp["command"], test.ShouldEqual, "echo")

		// Assert that logs reflect that test-module crashed and there were no
		// errors during restart.
		test.That(t, logs.FilterMessageSnippet("Module has unexpectedly exited").Len(),
			test.ShouldEqual, 1)
		test.That(t, logs.FilterMessageSnippet("Error while restarting crashed module").Len(),
			test.ShouldEqual, 0)

		// Assert that HandleOrphanedResources was not called (successful restart and re-addition of
		// modular resources should not require removal of any orphans).
		test.That(t, dummyHandleOrphanedResourcesCallCount.Load(), test.ShouldEqual, 1)
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("handleOrphanedResources would re-add").Len(),
				test.ShouldEqual, 1)
		})
	})
	t.Run("unsuccessful restart", func(t *testing.T) {
		// limit to 1 OUE restart attempt for this test
		originalInterval := oueRestartInterval
		t.Cleanup(func() {
			oueRestartInterval = originalInterval
		})
		oueRestartInterval = time.Hour

		logger, logs := logging.NewObservedTestLogger(t)

		// Precompile module to avoid timeout issues when building takes too long.
		modCfg.ExePath = rtestutils.BuildTempModule(t, "module/testmodule")

		// This test neither uses a resource manager nor asserts anything about
		// the existence of resources in the graph. Use a dummy
		// HandleOrphanedResources function so orphaned resource logic does not
		// panic.
		var dummyHandleOrphanedResourcesCallCount atomic.Uint64
		dummyHandleOrphanedResources := func(context.Context, []resource.Name) {
			dummyHandleOrphanedResourcesCallCount.Add(1)
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv:            false,
			HandleOrphanedResources: dummyHandleOrphanedResources,
		})
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		// Add helper resource and ensure "echo" works correctly.
		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		resp, err := h.DoCommand(ctx, map[string]interface{}{"command": "echo"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		test.That(t, resp["command"], test.ShouldEqual, "echo")

		// Remove testmodule binary, so process cannot be successfully restarted
		// after crash.
		err = os.Remove(modCfg.ExePath)
		test.That(t, err, test.ShouldBeNil)

		// Run 'kill_module' command through helper resource to cause module to
		// exit with error. Assert that after the first restart attempt, helper is
		// still modularly managed and commands return error.
		_, err = h.DoCommand(ctx, map[string]interface{}{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

		// wait for OUE launch
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("Module has unexpectedly exited").Len(),
				test.ShouldEqual, 1)
		})

		// wait for OUE -> attemptRestart error
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("Error while restarting crashed module").Len(),
				test.ShouldEqual, 1)
		})

		ok = mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)
		_, err = h.DoCommand(ctx, map[string]interface{}{"command": "echo"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "not connected")

		// Assert that logs reflect that test-module crashed and was not
		// successfully restarted.
		test.That(t, logs.FilterMessageSnippet("Module successfully restarted").Len(),
			test.ShouldEqual, 0)

		// Assert that HandleOrphanedResources was not called
		test.That(t, dummyHandleOrphanedResourcesCallCount.Load(), test.ShouldEqual, 0)
	})
	t.Run("do not restart if context canceled", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)

		// Precompile module to avoid timeout issues when building takes too long.
		modCfg.ExePath = rtestutils.BuildTempModule(t, "module/testmodule")

		// This test neither uses a resource manager nor asserts anything about
		// the existence of resources in the graph. Use a dummy
		// HandleOrphanedResources function so orphaned resource logic does not
		// panic.
		var dummyHandleOrphanedResourcesCallCount atomic.Uint64
		dummyHandleOrphanedResources := func(context.Context, []resource.Name) {
			dummyHandleOrphanedResourcesCallCount.Add(1)
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv:            false,
			HandleOrphanedResources: dummyHandleOrphanedResources,
		})
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		// Add helper resource and ensure "echo" works correctly.
		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		mgr.restartCtxCancel()

		// Run 'kill_module' command through helper resource to cause module to
		// exit with error. Assert that we do not restart the module if context is cancelled.
		_, err = h.DoCommand(ctx, map[string]interface{}{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("Restart context canceled, abandoning restart attempt").Len(),
				test.ShouldEqual, 1)
		})

		ok = mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)
		_, err = h.DoCommand(ctx, map[string]interface{}{"command": "echo"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "connection refused")

		// Assert that logs reflect that test-module crashed and was not
		// restarted.
		test.That(t, logs.FilterMessageSnippet("Module has unexpectedly exited").Len(),
			test.ShouldEqual, 1)
		test.That(t, logs.FilterMessageSnippet("Module successfully restarted").Len(),
			test.ShouldEqual, 0)
		test.That(t, logs.FilterMessageSnippet("Restart context canceled, abandoning restart attempt").Len(),
			test.ShouldEqual, 1)
		// Call Stop on the module's ManagedProcess here to absorb the error from
		// the non-zero exit, otherwise it will end up in the return of mgr.Close
		// and fail the test during cleanup.
		mod, _ := mgr.modules.Load(modCfg.Name)
		err = mod.process.Stop()
		test.That(t, err, test.ShouldBeNil)
	})
	t.Run("do not restart module if pexec context is cancelled", func(t *testing.T) {
		// Lower restart interval so the test runs faster
		originalInterval := oueRestartInterval
		t.Cleanup(func() {
			oueRestartInterval = originalInterval
		})
		oueRestartInterval = 50 * time.Millisecond

		logger, logs := logging.NewObservedTestLogger(t)

		// Precompile module to avoid timeout issues when building takes too long.
		modCfg.ExePath = rtestutils.BuildTempModule(t, "module/testmodule")

		// This test neither uses a resource manager nor asserts anything about
		// the existence of resources in the graph. Use a dummy
		// HandleOrphanedResources function so orphaned resource logic does not
		// panic.
		var dummyHandleOrphanedResourcesCallCount atomic.Uint64
		dummyHandleOrphanedResources := func(context.Context, []resource.Name) {
			dummyHandleOrphanedResourcesCallCount.Add(1)
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv:            false,
			HandleOrphanedResources: dummyHandleOrphanedResources,
		})
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		// Add helper resource and ensure "echo" works correctly.
		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		// Remove testmodule binary, so process cannot be successfully restarted
		// after crash.
		err = os.Remove(modCfg.ExePath)
		test.That(t, err, test.ShouldBeNil)

		// Grab a copy of the original managed process before the modmanager
		// overwrites it during restart attempts.
		mod, ok := mgr.modules.Load(modCfg.Name)
		test.That(t, ok, test.ShouldBeTrue)
		modProc := mod.process

		// Run 'kill_module' command through helper resource to cause module to
		// exit with error. Assert that we do not restart the module if context is cancelled.
		_, err = h.DoCommand(ctx, map[string]interface{}{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("Module has unexpectedly exited.").Len(),
				test.ShouldEqual, 1)
		})

		ok = mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)
		_, err = h.DoCommand(ctx, map[string]interface{}{"command": "echo"})
		test.That(t, err, test.ShouldNotBeNil)

		// Stop the module managed process manually and make sure the OUE handler
		// stops trying to restart it.
		err = modProc.Stop()
		test.That(t, err, test.ShouldBeNil)
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			matching := logs.FilterMessageSnippet("pexec context canceled, abandoning restart attempt").Len()
			test.That(tb, matching, test.ShouldEqual, 1)
		})
	})
	t.Run("timed out module process is stopped", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)

		modCfg.ExePath = rutils.ResolveFile("module/testmodule/fakemodule.sh")

		// Lower module startup timeout to avoid waiting for 5 mins.
		t.Setenv(rutils.ModuleStartupTimeoutEnvVar, "10ms")

		// This test neither uses a resource manager nor asserts anything about
		// the existence of resources in the graph. Use a dummy
		// HandleOrphanedResources function so orphaned resource logic does not
		// panic.
		dummyHandleOrphanedResources := func(context.Context, []resource.Name) {}
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv:            false,
			HandleOrphanedResources: dummyHandleOrphanedResources,
		})
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring,
			"module test-module timed out after 10ms during startup")

		// Assert that number of "fakemodule is running" messages does not increase
		// over time (the process was stopped).
		msgNum := logs.FilterMessageSnippet("fakemodule is running").Len()
		time.Sleep(100 * time.Millisecond)
		test.That(t, logs.FilterMessageSnippet("fakemodule is running").Len(), test.ShouldEqual, msgNum)

		// Assert that manager removes module.
		test.That(t, len(mgr.Configs()), test.ShouldEqual, 0)
	})

	t.Run("cancelled module process is stopped", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)

		modCfg.ExePath = rutils.ResolveFile("module/testmodule/fakemodule.sh")

		// Lower module startup timeout to avoid waiting for 5 mins.
		t.Setenv(rutils.ModuleStartupTimeoutEnvVar, "30s")

		// This test neither uses a resource manager nor asserts anything about
		// the existence of resources in the graph. Use a dummy
		// HandleOrphanedResources function so orphaned resource logic does not
		// panic.
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		dummyHandleOrphanedResources := func(context.Context, []resource.Name) {}
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv:            false,
			HandleOrphanedResources: dummyHandleOrphanedResources,
		})
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "context canceled")

		// Assert that number of "fakemodule is running" messages does not increase
		// over time (the process was stopped).
		msgNum := logs.FilterMessageSnippet("fakemodule is running").Len()
		time.Sleep(100 * time.Millisecond)
		test.That(t, logs.FilterMessageSnippet("fakemodule is running").Len(), test.ShouldEqual, msgNum)

		// Assert that manager removes module.
		test.That(t, len(mgr.Configs()), test.ShouldEqual, 0)
	})
}

func TestDebugModule(t *testing.T) {
	ctx := context.Background()

	// Precompile module to avoid timeout issues when building takes too long.
	modPath := rtestutils.BuildTempModule(t, "module/testmodule")

	parentAddr := setupSocketWithRobot(t)

	testCases := []struct {
		name                   string
		managerDebugEnabled    bool
		moduleLogLevel         string
		debugStatementExpected bool
	}{
		{
			"manager false debug/module empty log",
			false,
			"",
			false,
		},
		{
			"manager false debug/module info log",
			false,
			"info",
			false,
		},
		{
			"manager false debug/module debug log",
			false,
			"debug",
			true,
		},
		{
			"manager true debug/module empty log",
			true,
			"",
			true,
		},
		{
			"manager true debug/module info log",
			true,
			"info",
			false,
		},
		{
			"manager true debug/module debug log",
			true,
			"debug",
			true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var logger logging.Logger
			var logs *observer.ObservedLogs
			if tc.managerDebugEnabled {
				logger, logs = logging.NewObservedTestLogger(t)
			} else {
				logger, logs = rtestutils.NewInfoObservedTestLogger(t)
			}
			mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false})

			modCfg := config.Module{
				Name:     "test-module",
				ExePath:  modPath,
				LogLevel: tc.moduleLogLevel,
			}

			err := mgr.Add(ctx, modCfg)
			test.That(t, err, test.ShouldBeNil)

			if tc.debugStatementExpected {
				testutils.WaitForAssertion(t, func(tb testing.TB) {
					test.That(tb, logs.FilterMessageSnippet("debug mode enabled").Len(),
						test.ShouldEqual, 1)
				})
				return
			}

			// Assert that after two seconds, "debug mode enabled" debug log is not
			// printed by testmodule
			time.Sleep(2 * time.Second)
			test.That(t, logs.FilterMessageSnippet("debug mode enabled").Len(),
				test.ShouldEqual, 0)
		})
	}
}

func TestModuleMisc(t *testing.T) {
	ctx := context.Background()

	parentAddr := setupSocketWithRobot(t)

	// Build the testmodule
	modPath := rtestutils.BuildTempModule(t, "module/testmodule")
	modCfg := config.Module{
		Name:    "test-module",
		ExePath: modPath,
		Type:    config.ModuleTypeLocal,
	}

	testViamHomeDir := t.TempDir()
	// Add a component that uses the module
	myHelperModel := resource.NewModel("rdk", "test", "helper")
	rNameMyHelper := generic.Named("myhelper")
	cfgMyHelper := resource.Config{
		Name:  "myhelper",
		API:   generic.API,
		Model: myHelperModel,
	}

	t.Run("data directory fullstack", func(t *testing.T) {
		logger, logs := logging.NewObservedTestLogger(t)
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv: false,
			ViamHomeDir:  testViamHomeDir,
		})
		// Test that cleaning the data directory before it has been created does not produce log messages
		err := mgr.CleanModuleDataDirectory(nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, logs.FilterMessageSnippet("Removing module data").Len(), test.ShouldEqual, 0)

		// Add the module
		err = mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		_, _, err = cfgMyHelper.Validate("test", resource.APITypeComponentName)
		test.That(t, err, test.ShouldBeNil)

		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		// Create a file in the modules data directory and then verify that it was written
		resp, err := h.DoCommand(ctx, map[string]interface{}{
			"command":  "write_data_file",
			"filename": "data.txt",
			"contents": "hello, world!",
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		dataFullPath, ok := resp["fullpath"].(string)
		test.That(t, ok, test.ShouldBeTrue)
		// Assert that file path for module data is believable. Because we are in a test
		// environment, the path will be in an unknown temporary directory and there will be a
		// random string in the middle to avoid collisions with other tests.
		test.That(t, strings.Contains(dataFullPath, filepath.Join("module-data", "local-testing-")), test.ShouldBeTrue)
		test.That(t, strings.HasSuffix(dataFullPath, filepath.Join("test-module", "data.txt")), test.ShouldBeTrue)
		dataFileContents, err := os.ReadFile(dataFullPath)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(dataFileContents), test.ShouldEqual, "hello, world!")

		err = mgr.RemoveResource(ctx, rNameMyHelper)
		test.That(t, err, test.ShouldBeNil)
		_, err = mgr.Remove("test-module")
		test.That(t, err, test.ShouldBeNil)
		// test that the data directory is cleaned up
		err = mgr.CleanModuleDataDirectory(nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, logs.FilterMessageSnippet("Removing module data").Len(), test.ShouldEqual, 1)
		_, err = os.Stat(filepath.Join(testViamHomeDir, "module-data", "local"))
		test.That(t, fmt.Sprint(err), test.ShouldContainSubstring, "no such file or directory")
	})
	t.Run("data directory survives failed reconfigure", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		viamHomeDir := t.TempDir()
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv: false,
			ViamHomeDir:  viamHomeDir,
			RobotCloudID: "a-b-c-d",
		})
		modCfg := modCfg
		test.That(t, mgr.Add(ctx, modCfg), test.ShouldBeNil)

		robotDataDir := filepath.Join(viamHomeDir, parentModuleDataFolderName, "a-b-c-d")
		dataFile := filepath.Join(robotDataDir, modCfg.Name, "state.json")
		test.That(t, os.WriteFile(dataFile, []byte("state"), 0o600), test.ShouldBeNil)
		litterDir := filepath.Join(robotDataDir, "litter")
		test.That(t, os.MkdirAll(litterDir, 0o750), test.ShouldBeNil)

		// Reconfigure to a process that never responds to the ready request.
		t.Setenv(rutils.ModuleStartupTimeoutEnvVar, "10ms")
		modCfg.ExePath = rutils.ResolveFile("module/testmodule/fakemodule.sh")
		_, err := mgr.Reconfigure(ctx, modCfg)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, mgr.Configs(), test.ShouldBeEmpty)

		test.That(t, mgr.CleanModuleDataDirectory([]config.Module{modCfg}), test.ShouldBeNil)
		contents, err := os.ReadFile(dataFile)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(contents), test.ShouldEqual, "state")
		_, err = os.Stat(litterDir)
		test.That(t, err, test.ShouldNotBeNil)
	})
	t.Run("module working directory", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv: false,
			ViamHomeDir:  testViamHomeDir,
		})

		// Add the module with a user-specified VIAM_MODULE_ROOT
		modCfg := config.Module{
			Name:        "test-module",
			ExePath:     modPath,
			Environment: map[string]string{"VIAM_MODULE_ROOT": "/"},
			Type:        config.ModuleTypeLocal,
		}
		err := mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		_, _, err = cfgMyHelper.Validate("test", resource.APITypeComponentName)
		test.That(t, err, test.ShouldBeNil)

		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		// Create a file in the modules data directory and then verify that it was written
		resp, err := h.DoCommand(ctx, map[string]interface{}{
			"command": "get_working_directory",
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		modWorkingDirectory, ok := resp["path"].(string)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, modWorkingDirectory, test.ShouldEqual, "/")
	})
	t.Run("module working directory fallback", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv: false,
			ViamHomeDir:  testViamHomeDir,
		})
		// Add the module
		err := mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		_, _, err = cfgMyHelper.Validate("test", resource.APITypeComponentName)
		test.That(t, err, test.ShouldBeNil)

		h, err := mgr.AddResource(ctx, cfgMyHelper, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(rNameMyHelper)
		test.That(t, ok, test.ShouldBeTrue)

		// Create a file in the modules data directory and then verify that it was written
		resp, err := h.DoCommand(ctx, map[string]interface{}{
			"command": "get_working_directory",
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		modWorkingDirectory, ok := resp["path"].(string)
		test.That(t, ok, test.ShouldBeTrue)
		// MacOS prepends "/private/" to the filepath so we check the end of the path to account for this
		// i.e.  '/private/var/folders/p1/nl3sq7jn5nx8tfkdwpz2_g7r0000gn/T/TestModuleMisc1764175663/002'
		test.That(t, modWorkingDirectory, test.ShouldEndWith, filepath.Dir(modPath))
	})

	t.Run("only viam namespace is allowed in untrusted environment", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
			UntrustedEnv: true,
			ViamHomeDir:  testViamHomeDir,
		})
		// confirm that nothing is added when all modules are not in the allowedList
		err := mgr.Add(ctx, modCfg)
		test.That(t, err, test.ShouldBeError, errModularResourcesDisabled)

		allowedCfg := config.Module{
			Name:     "test-module",
			ExePath:  modPath,
			Type:     config.ModuleTypeLocal,
			ModuleID: "viam:raspberry-pi",
		}

		allowedCfg2 := config.Module{
			Name:     "test-module-2",
			ExePath:  modPath,
			Type:     config.ModuleTypeLocal,
			ModuleID: "viam:tflite_cpu",
		}

		// this currently logs and does not return an error
		err = mgr.Add(ctx, allowedCfg, allowedCfg2, modCfg)
		test.That(t, err, test.ShouldBeNil)

		// confirm only the raspberry-pi and tflite_cpu modules were added
		test.That(t, len(mgr.Configs()), test.ShouldEqual, 2)
		for _, conf := range mgr.Configs() {
			test.That(t, conf.ModuleID, test.ShouldContainSubstring, "viam")
			test.That(t, conf.ModuleID, test.ShouldNotContainSubstring, "testmodule")
		}
	})
}

func TestTwoModulesRestart(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	modCfgs := []config.Module{
		{
			Name:    "test-module",
			ExePath: rtestutils.BuildTempModule(t, "module/testmodule"),
			Type:    config.ModuleTypeLocal,
		},
		{
			Name:    "test-module2",
			ExePath: rtestutils.BuildTempModule(t, "module/testmodule2"),
			Type:    config.ModuleTypeLocal,
		},
	}

	// Lower global timeout early to avoid race with actual restart code.
	defer func(oriOrigVal time.Duration) {
		oueRestartInterval = oriOrigVal
	}(oueRestartInterval)
	oueRestartInterval = 10 * time.Millisecond

	parentAddr := setupSocketWithRobot(t)

	var dummyHandleOrphanedResourcesCallCount atomic.Uint64
	dummyHandleOrphanedResources := func(_ context.Context, orphanedResourceNames []resource.Name) {
		dummyHandleOrphanedResourcesCallCount.Add(1)

		for _, oRes := range orphanedResourceNames {
			logger.Infow("handleOrphanedResources would re-add", "orphanedResName", oRes.String())
		}
	}
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
		UntrustedEnv:            false,
		HandleOrphanedResources: dummyHandleOrphanedResources,
	})
	err := mgr.Add(ctx, modCfgs...)
	test.That(t, err, test.ShouldBeNil)

	// Add resources and ensure "echo" works correctly.
	models := map[string]resource.Model{
		"myhelper":  resource.NewModel("rdk", "test", "helper"),
		"myhelper2": resource.NewModel("rdk", "test", "helper2"),
	}
	for name, model := range models {
		resName := generic.Named(name)
		resCfg := resource.Config{
			Name:  name,
			API:   generic.API,
			Model: model,
		}
		_, _, err = resCfg.Validate("test", resource.APITypeComponentName)
		test.That(t, err, test.ShouldBeNil)

		res, err := mgr.AddResource(ctx, resCfg, nil)
		test.That(t, err, test.ShouldBeNil)
		ok := mgr.IsModularResource(resName)
		test.That(t, ok, test.ShouldBeTrue)

		resp, err := res.DoCommand(ctx, map[string]any{"command": "echo"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldNotBeNil)
		test.That(t, resp["command"], test.ShouldEqual, "echo")

		// Run 'kill_module' command through helper resource to cause module to exit
		// with error. Assert that after module is restarted, helper is modularly
		// managed again and remains functional.
		_, err = res.DoCommand(ctx, map[string]any{"command": "kill_module"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")
	}

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessageSnippet("handleOrphanedResources would re-add").Len(),
			test.ShouldEqual, 2)
	})

	// Assert that logs reflect that test-module crashed and there were no
	// errors during restart.
	test.That(t, logs.FilterMessageSnippet("Module has unexpectedly exited").Len(),
		test.ShouldEqual, 2)
	test.That(t, logs.FilterMessageSnippet("Error while restarting crashed module").Len(),
		test.ShouldEqual, 0)

	// Assert that HandleOrphanedResources was not called for either module
	// (successful restart and re-addition of modular resources should not
	// require removal of any orphans).
	test.That(t, dummyHandleOrphanedResourcesCallCount.Load(), test.ShouldEqual, 2)
}

var (
	Green = "\033[32m"
	Reset = "\033[0m"
)

// this helps make the test case much easier to read.
func greenLog(t *testing.T, msg string) {
	t.Log(Green + msg + Reset)
}

func TestRTPPassthrough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile module copies to avoid timeout issues when building takes too long.
	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/rtppassthrough")
	modPath2 := rtestutils.BuildTempModule(t, "examples/customresources/demos/rtppassthrough")

	// configs
	noPassConf := resource.Config{
		Name:  "no_rtp_passthrough_camera",
		API:   camera.API,
		Model: resource.NewModel("acme", "camera", "fake"),
	}
	_, _, err := noPassConf.Validate("test", resource.APITypeComponentName)
	test.That(t, err, test.ShouldBeNil)

	passConf := resource.Config{
		Name:       "rtp_passthrough_camera",
		API:        camera.API,
		Model:      resource.NewModel("acme", "camera", "fake"),
		Attributes: map[string]interface{}{"rtp_passthrough": true},
	}
	_, _, err = passConf.Validate("test", resource.APITypeComponentName)
	test.That(t, err, test.ShouldBeNil)

	// robot config
	parentAddr := setupSocketWithRobot(t)

	greenLog(t, "test AddModule")
	mgr, err := NewManager(ctx, config.ParentSockAddrs{UnixAddr: parentAddr}, logger, modmanageroptions.Options{
		UntrustedEnv:            false,
		HandleOrphanedResources: func(_ context.Context, _ []resource.Name) {},
	})
	test.That(t, err, test.ShouldBeNil)

	// add module executable
	modCfg := config.Module{
		Name:    "rtp-passthrough-module",
		ExePath: modPath,
	}
	err = mgr.Add(ctx, modCfg)
	test.That(t, err, test.ShouldBeNil)

	// confirm registered
	reg, ok := resource.LookupRegistration(camera.API, passConf.Model)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, reg.Constructor, test.ShouldNotBeNil)

	greenLog(t, "Camera that does not support rtp_passthrough returns errors from rtppassthrough.Source methods")
	noPassCam, err := mgr.AddResource(ctx, noPassConf, nil)
	test.That(t, err, test.ShouldBeNil)

	noPassSource, ok := noPassCam.(rtppassthrough.Source)
	test.That(t, ok, test.ShouldBeTrue)

	subCtx := context.Background()
	sub, err := noPassSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {
		t.Log("should not happen")
		t.FailNow()
	})
	test.That(t, err, test.ShouldBeError)
	test.That(t, err.Error(), test.ShouldContainSubstring, fakeCamera.ErrRTPPassthroughNotEnabled.Error())
	test.That(t, sub, test.ShouldResemble, rtppassthrough.NilSubscription)

	err = noPassSource.Unsubscribe(context.Background(), sub.ID)
	test.That(t, err, test.ShouldBeError)
	test.That(t, err, test.ShouldBeError, camera.ErrUnknownSubscriptionID)

	greenLog(t, "Camera that supports rtp_passthrough")
	passCam, err := mgr.AddResource(ctx, passConf, nil)
	test.That(t, err, test.ShouldBeNil)

	passSource, ok := passCam.(rtppassthrough.Source)
	test.That(t, ok, test.ShouldBeTrue)

	// SubscribeRTP succeeds
	calledCtx, calledFn := context.WithCancel(context.Background())
	sub, err = passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {
		test.That(t, len(pkts), test.ShouldBeGreaterThan, 0)
		calledFn()
	})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, sub.ID, test.ShouldNotResemble, rtppassthrough.NilSubscription)
	test.That(t, sub.Terminated.Err(), test.ShouldBeNil)
	<-calledCtx.Done()

	// Unsubscribe succeeds and terminates the subscription
	greenLog(t, "Unsubscribe immediately terminates the relevant subscription")
	err = passSource.Unsubscribe(context.Background(), sub.ID)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, sub.Terminated.Err(), test.ShouldBeError, context.Canceled)

	greenLog(t, "The first SubscribeRTP call receives rtp packets")
	calledCtx1, calledFn1 := context.WithCancel(context.Background())
	sub1, err := passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {
		test.That(t, len(pkts), test.ShouldBeGreaterThan, 0)
		calledFn1()
	})
	test.That(t, err, test.ShouldBeNil)

	greenLog(t, "The second SubscribeRTP call receives rtp packets concurrently")
	calledCtx2, calledFn2 := context.WithCancel(context.Background())
	sub2, err := passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {
		test.That(t, len(pkts), test.ShouldBeGreaterThan, 0)
		calledFn2()
	})
	test.That(t, err, test.ShouldBeNil)
	<-calledCtx1.Done()
	<-calledCtx2.Done()
	test.That(t, sub1.Terminated.Err(), test.ShouldBeNil)
	test.That(t, sub2.Terminated.Err(), test.ShouldBeNil)

	greenLog(t, "camera.Close immediately terminates all subscriptions")
	err = passCam.Close(ctx)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, sub1.Terminated.Err(), test.ShouldBeError, context.Canceled)
	test.That(t, sub2.Terminated.Err(), test.ShouldBeError, context.Canceled)

	// reset passthrough
	err = mgr.RemoveResource(ctx, passConf.ResourceName())
	test.That(t, err, test.ShouldBeNil)

	passCam, err = mgr.AddResource(ctx, passConf, nil)
	test.That(t, err, test.ShouldBeNil)

	passSource, ok = passCam.(rtppassthrough.Source)
	test.That(t, ok, test.ShouldBeTrue)

	greenLog(t, "RemoveResource eventually terminates all subscriptions")
	// create 2 sub
	sub1, err = passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {})
	test.That(t, err, test.ShouldBeNil)

	sub2, err = passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {})
	test.That(t, err, test.ShouldBeNil)

	test.That(t, sub1.Terminated.Err(), test.ShouldBeNil)
	test.That(t, sub2.Terminated.Err(), test.ShouldBeNil)

	// remove resource
	err = mgr.RemoveResource(ctx, passConf.ResourceName())
	test.That(t, err, test.ShouldBeNil)

	// subs are canceled
	test.That(t, utils.SelectContextOrWait(sub1.Terminated, time.Second), test.ShouldBeFalse)
	test.That(t, utils.SelectContextOrWait(sub2.Terminated, time.Second), test.ShouldBeFalse)
	test.That(t, sub1.Terminated.Err(), test.ShouldBeError, context.Canceled)
	test.That(t, sub2.Terminated.Err(), test.ShouldBeError, context.Canceled)

	// reset passthrough
	passCam, err = mgr.AddResource(ctx, passConf, nil)
	test.That(t, err, test.ShouldBeNil)

	passSource, ok = passCam.(rtppassthrough.Source)
	test.That(t, ok, test.ShouldBeTrue)

	greenLog(t, "replacing a module binary eventually cancels subscriptions")
	// add a subscription
	sub, err = passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, sub.Terminated.Err(), test.ShouldBeNil)

	// Change underlying binary path of module to be a different copy of the same module
	modCfg.ExePath = modPath2

	// Reconfigure module with new ExePath.
	orphanedResourceNames, err := mgr.Reconfigure(ctx, modCfg)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(orphanedResourceNames), test.ShouldEqual, 2)
	test.That(t, orphanedResourceNames, test.ShouldContain, noPassConf.ResourceName())
	test.That(t, orphanedResourceNames, test.ShouldContain, passConf.ResourceName())
	// the subscription from the previous module instance should be terminated
	test.That(t, utils.SelectContextOrWait(sub.Terminated, time.Second), test.ShouldBeFalse)
	test.That(t, sub.Terminated.Err(), test.ShouldBeError, context.Canceled)

	greenLog(t, "modmanager Close eventually cancels subscriptions")
	// reset passthrough
	passCam, err = mgr.AddResource(ctx, passConf, nil)
	test.That(t, err, test.ShouldBeNil)
	passSource, ok = passCam.(rtppassthrough.Source)
	test.That(t, ok, test.ShouldBeTrue)

	// add a subscription
	sub, err = passSource.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, sub.Terminated.Err(), test.ShouldBeNil)

	// close the mod manager
	err = mgr.Close(ctx)
	test.That(t, err, test.ShouldBeNil)

	// the subscription should be terminated
	test.That(t, utils.SelectContextOrWait(sub.Terminated, time.Second), test.ShouldBeFalse)
	test.That(t, sub.Terminated.Err(), test.ShouldBeError, context.Canceled)
}

func TestAddStreamMaxTrackErr(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile module copies to avoid timeout issues when building takes too long.
	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/rtppassthrough")
	logger.Info(modPath)

	api := camera.API
	model := resource.NewModel("acme", "camera", "fake")
	confs := []resource.Config{}
	for i := 0; i < 10; i++ {
		conf := resource.Config{
			Name:       fmt.Sprintf("fake-%d", i),
			API:        api,
			Model:      model,
			Attributes: map[string]interface{}{"rtp_passthrough": true},
		}
		_, _, err := conf.Validate("test", resource.APITypeComponentName)
		confs = append(confs, conf)
		test.That(t, err, test.ShouldBeNil)
	}

	parentAddr := setupSocketWithRobot(t)

	greenLog(t, "test AddModule")
	mgr, err := NewManager(ctx, config.ParentSockAddrs{UnixAddr: parentAddr}, logger, modmanageroptions.Options{
		UntrustedEnv:            false,
		HandleOrphanedResources: func(_ context.Context, _ []resource.Name) {},
	})
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		test.That(t, mgr.Close(ctx), test.ShouldBeNil)
	}()
	// close the mod manager

	modCfg := config.Module{
		Name:    "rtp-passthrough-module",
		ExePath: modPath,
	}
	err = mgr.Add(ctx, modCfg)
	test.That(t, err, test.ShouldBeNil)

	reg, ok := resource.LookupRegistration(camera.API, model)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, reg.Constructor, test.ShouldNotBeNil)

	greenLog(t, "add 10 cameras")
	cams := []resource.Resource{}
	for _, conf := range confs {
		cam, err := mgr.AddResource(ctx, conf, nil)
		test.That(t, err, test.ShouldBeNil)
		cams = append(cams, cam)
	}

	sources := []rtppassthrough.Source{}
	for _, cam := range cams {
		source, ok := cam.(rtppassthrough.Source)
		test.That(t, ok, test.ShouldBeTrue)
		sources = append(sources, source)
	}

	first9Sources := sources[1:]

	test.That(t, len(first9Sources), test.ShouldEqual, 9)

	greenLog(t, "the first 9's SubscribeRTP calls succeed")
	subCtx := context.Background()
	for _, source := range first9Sources {
		calledCtx, calledFn := context.WithCancel(context.Background())
		// SubscribeRTP succeeds
		sub, err := source.SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {
			test.That(t, len(pkts), test.ShouldBeGreaterThan, 0)
			calledFn()
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, sub.ID, test.ShouldNotResemble, rtppassthrough.NilSubscription)
		test.That(t, sub.Terminated.Err(), test.ShouldBeNil)
		<-calledCtx.Done()
	}

	greenLog(t, "the 10th returns an error")
	sub, err := sources[0].SubscribeRTP(subCtx, 512, func(pkts []*rtp.Packet) {
		t.Log("should not happen")
		t.FailNow()
	})
	test.That(t, err, test.ShouldBeError)
	test.That(t, err.Error(), test.ShouldContainSubstring, "only 9 WebRTC tracks are supported per peer connection")
	test.That(t, sub, test.ShouldResemble, rtppassthrough.NilSubscription)
}

func TestBadModuleFailsFast(t *testing.T) {
	t.Setenv("VIAM_TESTMODULE_PANIC", "1")
	logger := logging.NewTestLogger(t)

	modCfgs := []config.Module{
		{
			Name:    "test-module",
			ExePath: rtestutils.BuildTempModule(t, "module/testmodule"),
			Type:    config.ModuleTypeLocal,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	parentAddr := setupSocketWithRobot(t)
	opts := modmanageroptions.Options{UntrustedEnv: false}
	mgr := setupModManager(t, ctx, parentAddr, logger, opts)

	err := mgr.Add(ctx, modCfgs...)

	test.That(t, err.Error(), test.ShouldContainSubstring, "module test-module exited too quickly after attempted startup")
}

// TestFTDCAfterModuleCrash is to give confidence that the FTDC sections devoted to tracking module
// process information (e.g: CPU usage) is in sync with the Process IDs (PIDs) that are actually
// running.
func TestFTDCAfterModuleCrash(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip(t.Name(), "only runs on Linux due to a dependency on the /proc filesystem")
	}
	if runtime.GOARCH == "arm" {
		// Flaky under qemu-emulated 32-bit arm: FTDC samples module process stats on a 1s
		// background interval while the module is repeatedly killed and restarted. Emulated
		// userspace runs several times slower, widening the window in which the sampler queries a
		// stale/dead PID and reads ElapsedTimeSecs == 0, failing the ShouldBeGreaterThan assertion.
		t.Skip(t.Name(), "flaky under qemu-emulated 32-bit arm due to FTDC sampling timing")
	}

	logger, logs := logging.NewObservedTestLogger(t)
	modCfgs := []config.Module{
		{
			Name: "test-module",
			// testmodule2 has a `kill_module` DoCommand to force a module/process crash.
			ExePath: rtestutils.BuildTempModule(t, "module/testmodule2"),
			Type:    config.ModuleTypeLocal,
		},
	}

	ctx := context.Background()
	parentAddr := setupSocketWithRobot(t)
	opts := modmanageroptions.Options{UntrustedEnv: false}

	// Start up a mod manager with FTDC enabled. We will inspect the FTDC output for the
	// `ElapsedTimeSecs` to assert the "pid tracking code" is working correctly.
	ftdcData := bytes.NewBuffer(nil)
	opts.FTDC = ftdc.NewWithWriter(ftdcData, logger)
	// Normally a test would explicitly call `constructDatum` to control/guarantee FTDC gets
	// data. But as a short-cut to avoid exposing methods that are currently private, we just run
	// FTDC in the background. And sleep long enough between testing events (killing the module) to
	// assert the right behavior.
	opts.FTDC.Start()

	// Set up a mod manager. Currently there are zero modules running.
	mgr := setupModManager(t, ctx, parentAddr, logger, opts)

	// Add a module, this will register an FTDC "section" for that module process.
	err := mgr.Add(ctx, modCfgs...)
	test.That(t, err, test.ShouldBeNil)

	// Add a resource -- this is simply to invoke the `kill_module` command.
	resCfg := resource.Config{
		Name:  "foo",
		API:   generic.API,
		Model: resource.NewModel("rdk", "test", "helper2"),
	}
	res, err := mgr.AddResource(ctx, resCfg, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mgr.IsModularResource(generic.Named("foo")), test.ShouldBeTrue)

	// Kill the module a few times for good measure. Remember when the module was last seen coming
	// back up: FTDC samples that land while a module process is dead report zeroed out stats, so
	// only readings taken after the final restart are expected to be positive.
	var lastRestart int64
	for idx := 0; idx < 3; idx++ {
		_, _ = res.DoCommand(ctx, map[string]interface{}{"command": "kill_module"})

		testutils.WaitForAssertionWithSleep(t, 100*time.Millisecond, 200, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, logs.FilterMessageSnippet("Module resources to be re-added after module restart").Len(),
				test.ShouldEqual, idx+1)
		})
		lastRestart = time.Now().UnixNano()

		// The crash severed the connection this resource was using. Re-add it such that the next
		// iteration can kill the module again. On a real robot the resource manager does this via
		// the `handleOrphanedResources` callback.
		res, err = mgr.AddResource(ctx, resCfg, nil)
		test.That(t, err, test.ShouldBeNil)

		// FTDC is running in the background with a one second interval. So we sleep for two seconds
		// such that it takes at least one sample of the restarted module process.
		time.Sleep(2 * time.Second)
	}

	// Stop FTDC before closing the mod manager. Otherwise FTDC can sample a module process that
	// mod manager is in the middle of shutting down.
	opts.FTDC.StopAndJoin(ctx)
	mgr.Close(ctx)

	datums, _ /*variable lastTimestampRead*/, err := ftdc.Parse(ftdcData)
	test.That(t, err, test.ShouldBeNil)
	logger.Info("Num ftdc datums:", len(datums))

	// Keep count of the `ElapsedTimeSecs` readings taken after the module came back up for the last
	// time. Those readings must all be positive -- a zero means FTDC was querying the PID of a
	// process that is no longer running.
	numReadingsAfterLastRestart := 0
	for _, datum := range datums {
		for _, reading := range datum.Readings {
			if reading.MetricName != "proc.modules.test-module.ElapsedTimeSecs" {
				continue
			}

			logger.Infow("Reading", "timestamp", datum.Time, "elapsedTimeSecs", reading.Value)
			if datum.Time <= lastRestart {
				continue
			}

			numReadingsAfterLastRestart++
			test.That(t, reading.Value, test.ShouldBeGreaterThan, 0)
		}
	}

	// It is a testing bug if we don't see any process FTDC metrics for the restarted module.
	test.That(t, numReadingsAfterLastRestart, test.ShouldBeGreaterThan, 0)
}

// TestProcessMetricsAfterModuleCrash asserts that a module's OTel process metrics follow the
// module's running process across a crash, and stop once the module is removed.
func TestProcessMetricsAfterModuleCrash(t *testing.T) {
	// Use TCP sockets so the long test name does not overflow the Unix-socket path limit.
	t.Setenv(rutils.ViamTCPSocketsEnvVar, "true")

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		test.That(t, provider.Shutdown(context.Background()), test.ShouldBeNil)
	}()

	// moduleUptimes returns the reported uptime of every process labeled as the test module.
	moduleUptimes := func(tb testing.TB) []float64 {
		tb.Helper()
		var rm metricdata.ResourceMetrics
		test.That(tb, reader.Collect(context.Background(), &rm), test.ShouldBeNil)
		var uptimes []float64
		for _, scope := range rm.ScopeMetrics {
			for _, m := range scope.Metrics {
				if m.Name != "process.uptime" {
					continue
				}
				gauge, ok := m.Data.(metricdata.Gauge[float64])
				test.That(tb, ok, test.ShouldBeTrue)
				for _, dp := range gauge.DataPoints {
					if name, _ := dp.Attributes.Value(sys.ModuleNameAttribute); name.AsString() == "test-module" {
						uptimes = append(uptimes, dp.Value)
					}
				}
			}
		}
		return uptimes
	}

	logger := logging.NewTestLogger(t)
	ctx := context.Background()
	parentAddr := setupSocketWithRobot(t)
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{MeterProvider: provider})

	err := mgr.Add(ctx, config.Module{
		Name: "test-module",
		// testmodule2 has a `kill_module` DoCommand to force a module/process crash.
		ExePath: rtestutils.BuildTempModule(t, "module/testmodule2"),
		Type:    config.ModuleTypeLocal,
	})
	test.That(t, err, test.ShouldBeNil)
	res, err := mgr.AddResource(ctx, resource.Config{
		Name:  "foo",
		API:   generic.API,
		Model: resource.NewModel("rdk", "test", "helper2"),
	}, nil)
	test.That(t, err, test.ShouldBeNil)

	uptimes := moduleUptimes(t)
	test.That(t, len(uptimes), test.ShouldEqual, 1)
	firstUptime, firstReadAt := uptimes[0], time.Now()

	// Let the first process age, so that its uptime is clearly ahead of its replacement's.
	const minAge = 2 * time.Second
	time.Sleep(minAge)
	_, _ = res.DoCommand(ctx, map[string]interface{}{"command": "kill_module"})

	// The crashed process reports nothing, and had it kept running its uptime would be the first
	// reading plus the time since. Its replacement started at least minAge later.
	testutils.WaitForAssertionWithSleep(t, 100*time.Millisecond, 300, func(tb testing.TB) {
		tb.Helper()
		uptimes := moduleUptimes(tb)
		test.That(tb, len(uptimes), test.ShouldEqual, 1)
		if len(uptimes) == 1 {
			firstProcessUptime := firstUptime + time.Since(firstReadAt).Seconds()
			test.That(tb, uptimes[0], test.ShouldBeLessThan, firstProcessUptime-minAge.Seconds()/2)
		}
	})

	test.That(t, mgr.Close(ctx), test.ShouldBeNil)
	test.That(t, moduleUptimes(t), test.ShouldBeEmpty)
}

func TestFirstRun(t *testing.T) {
	t.Run("fails", func(t *testing.T) {
		ctx := context.Background()
		logger, logs := logging.NewObservedTestLogger(t)

		exePath := rtestutils.BuildTempModuleWithFirstRun(t, "module/testmodule")
		modCfg := config.Module{
			Name:    "test-module",
			ExePath: exePath,
		}
		parentAddr := setupSocketWithRobot(t)
		opts := modmanageroptions.Options{
			UntrustedEnv: false,
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, opts)

		t.Setenv("VIAM_TEST_FAIL_RUN_FIRST", "1")

		err := mgr.FirstRun(ctx, modCfg)
		test.That(t, err, test.ShouldNotBeNil)

		test.That(t, logs.FilterMessage("executing first run script").Len(), test.ShouldEqual, 1)

		stdio := logs.FilterMessage("got stdio").FilterLevelExact(zapcore.InfoLevel)
		test.That(t, stdio.Len(), test.ShouldEqual, 1)
		expectedStdio := map[string]struct{}{
			"failed!": {},
		}
		for _, msg := range stdio.All() {
			line := msg.ContextMap()["output"].(string)
			delete(expectedStdio, line)
		}
		test.That(t, expectedStdio, test.ShouldBeEmpty)

		stderr := logs.FilterMessage("got stderr").FilterLevelExact(zapcore.WarnLevel)
		test.That(t, stderr.Len(), test.ShouldEqual, 2)
		expectedStderr := map[string]struct{}{
			"erroring... 1": {},
			"erroring... 2": {},
		}
		for _, msg := range stderr.All() {
			line := msg.ContextMap()["output"].(string)
			delete(expectedStderr, line)
		}
		test.That(t, expectedStderr, test.ShouldBeEmpty)

		test.That(t, logs.FilterMessage("first run script failed").Len(), test.ShouldEqual, 1)
	})

	t.Run("succeeds once", func(t *testing.T) {
		ctx := context.Background()
		logger, logs := logging.NewObservedTestLogger(t)

		exePath := rtestutils.BuildTempModuleWithFirstRun(t, "module/testmodule")
		modCfg := config.Module{
			Name:    "test-module",
			ExePath: exePath,
		}
		parentAddr := setupSocketWithRobot(t)
		opts := modmanageroptions.Options{
			UntrustedEnv: false,
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, opts)

		t.Log("=== FIRST RUN SUCCEEDS ===")

		err := mgr.FirstRun(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		test.That(t, logs.FilterMessage("executing first run script").Len(), test.ShouldEqual, 1)

		stdio := logs.FilterMessage("got stdio").FilterLevelExact(zapcore.InfoLevel)
		test.That(t, stdio.Len(), test.ShouldEqual, 4)
		expectedStdio := map[string]struct{}{
			"running... 1": {},
			"running... 2": {},
			"running... 3": {},
			"done!":        {},
		}
		for _, msg := range stdio.All() {
			line := msg.ContextMap()["output"].(string)
			delete(expectedStdio, line)
		}
		test.That(t, expectedStdio, test.ShouldBeEmpty)

		stderr := logs.FilterMessage("got stderr").FilterLevelExact(zapcore.WarnLevel)
		test.That(t, stderr.Len(), test.ShouldEqual, 2)
		expectedStderr := map[string]struct{}{
			"hiccup 1": {},
			"hiccup 2": {},
		}
		for _, msg := range stderr.All() {
			line := msg.ContextMap()["output"].(string)
			delete(expectedStderr, line)
		}
		test.That(t, expectedStderr, test.ShouldBeEmpty)

		test.That(t, logs.FilterMessage("first run script succeeded").Len(), test.ShouldEqual, 1)

		t.Log("=== FIRST RUN SKIPPED AFTER SUCCESS ===")

		logs.TakeAll() // remove logs observed up to this point

		err = mgr.FirstRun(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		test.That(t, logs.FilterMessage("first run already ran").Len(), test.ShouldEqual, 1)

		t.Log("FIRST RUN SKIPPED AFTER SUCCESS AND MODULE MANAGER RESTART")

		logs.TakeAll() // remove logs observed up to this point

		err = mgr.Close(context.Background())
		test.That(t, err, test.ShouldBeNil)

		opts = modmanageroptions.Options{
			UntrustedEnv: false,
		}
		mgr = setupModManager(t, ctx, parentAddr, logger, opts)

		err = mgr.FirstRun(ctx, modCfg)
		test.That(t, err, test.ShouldBeNil)

		test.That(t, logs.FilterMessage("first run already ran").Len(), test.ShouldEqual, 1)
	})

	t.Run("with timeout", func(t *testing.T) {
		ctx := context.Background()
		logger := logging.NewTestLogger(t)
		exePath := rtestutils.BuildTempModuleWithFirstRun(t, "module/testmodule")
		parentAddr := setupSocketWithRobot(t)
		opts := modmanageroptions.Options{
			UntrustedEnv: false,
		}
		mgr := setupModManager(t, ctx, parentAddr, logger, opts)

		// set a timeout that is slow enough to allow a process to start
		// but expires before the process finishes. this should result
		// in the process getting killed.
		modCfg := config.Module{
			Name:            "test-module",
			ExePath:         exePath,
			FirstRunTimeout: utils.Duration(100 * time.Millisecond),
		}
		err := mgr.FirstRun(ctx, modCfg)
		test.That(t, err, test.ShouldNotBeNil)

		var errExit *exec.ExitError
		test.That(t, errors.As(err, &errExit), test.ShouldBeTrue)
		// This error message might be different on a non-unix platform.
		// Feel free to adjust this assertion if it ever fails on a
		// newly-tested platform (e.g. Windows).
		test.That(t, errExit.String(), test.ShouldContainSubstring, "signal: killed")

		// set a timeout that expires before the process can even start.
		// this should result in a [context.DeadlineExceeded] error.
		modCfg.FirstRunTimeout = utils.Duration(1 * time.Nanosecond)
		err = mgr.FirstRun(ctx, modCfg)
		test.That(t, err, test.ShouldResemble, context.DeadlineExceeded)
	})
}

func TestCleanWindowsSocketPath(t *testing.T) {
	// uppercase and lowercase
	//nolint:staticcheck
	clean, err := rutils.CleanWindowsSocketPath("windows", "C:\\x\\y.sock")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, clean, test.ShouldResemble, "/x/y.sock")
	//nolint:staticcheck
	clean, err = rutils.CleanWindowsSocketPath("windows", "c:\\x\\y.sock")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, clean, test.ShouldResemble, "/x/y.sock")

	// no disk
	//nolint:staticcheck
	clean, err = rutils.CleanWindowsSocketPath("windows", "\\x\\y.sock")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, clean, test.ShouldResemble, "/x/y.sock")
	//nolint:staticcheck
	clean, err = rutils.CleanWindowsSocketPath("windows", "/x/y.sock")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, clean, test.ShouldResemble, "/x/y.sock")

	// linux
	//nolint:staticcheck
	clean, err = rutils.CleanWindowsSocketPath("linux", "/x/y.sock")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, clean, test.ShouldResemble, "/x/y.sock")
}

func TestHangModuleSIGQUIT(t *testing.T) {
	// Verifies that a Golang module gets SIGQUIT and dumps its goroutines.
	if runtime.GOOS == "windows" {
		t.Skip("unix-only feature")
	}

	modPath := rtestutils.BuildTempModule(t, "module/testmodule_hang")

	// Use a "blank" logger and just observe logs from it. The test will otherwise produce a
	// long stack trace in test output.
	observerCore, logs := observer.New(zapcore.DebugLevel)
	logger := logging.NewBlankLogger(t.Name())
	logger.AddAppender(observerCore)

	parentAddr := setupSocketWithRobot(t)

	ctx := context.Background()
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false})

	modCfg := config.Module{
		Name:    "hang-module",
		ExePath: modPath,
	}
	test.That(t, mgr.Add(ctx, modCfg), test.ShouldBeNil)

	_, err := mgr.Remove("hang-module")
	test.That(t, err, test.ShouldBeNil)

	// Prove the goroutine whole dump arrived by waiting for markers that land at different
	// points in the output:
	//   - "testmodule_hang: ignoring"            escalation reached our SIGTERM handler
	//   - "goroutine "                           runtime started the dump
	//   - "main.hangingGoroutine"                user-code frames landed (not just runtime)
	//   - "Stopped module did not exit cleanly"  pexec logs this after cmd.Wait() returns
	//                                            i.e. the goroutine dump has finished
	markers := []string{
		"testmodule_hang: ignoring",
		"goroutine ",
		"main.hangingGoroutine",
		"Stopped module did not exit cleanly",
	}
	testutils.WaitForAssertion(t, func(tb testing.TB) {
		for _, m := range markers {
			test.That(tb, logs.FilterMessageSnippet(m).Len(), test.ShouldBeGreaterThan, 0)
		}
	})

	// Each of the three hangingGoroutine goroutines should appear in the dump.
	test.That(t, logs.FilterMessageSnippet("main.hangingGoroutine").Len(),
		test.ShouldBeGreaterThanOrEqualTo, 3)
}

// TestModularCompositeRemoveClearsAllState verifies that removing a modular composite fully clears the
// module manager's state for it: every per-API sub-client is closed, every route is dropped from rMap,
// and no addedResource entry lingers, so the module can be torn down. The combodevice composite serves
// camera, movement_sensor, and the custom gizmo API.
func TestModularCompositeRemoveClearsAllState(t *testing.T) {
	// Use TCP sockets so the long test name does not overflow the Unix-socket path limit.
	t.Setenv(rutils.ViamTCPSocketsEnvVar, "true")
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	parentAddr := setupSocketWithRobot(t)

	modCfg := config.Module{
		Name:    "combo-module",
		ExePath: rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule"),
	}
	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{UntrustedEnv: false})
	test.That(t, mgr.Add(ctx, modCfg), test.ShouldBeNil)

	comboModel := resource.NewModel("acme", "demo", "combodevice")
	cfgCombo := resource.Config{Name: "combo", API: camera.API, Model: comboModel}

	res, err := mgr.AddResource(ctx, cfgCombo, nil)
	test.That(t, err, test.ShouldBeNil)
	// The wrapper carries the configured api (camera), matching the graph node and mod.resources keys,
	// not the canonical (gizmo) api.
	test.That(t, res.Name().API, test.ShouldResemble, camera.API)

	// Reachable under each api before removal.
	test.That(t, mgr.IsModularResource(camera.Named("combo")), test.ShouldBeTrue)
	test.That(t, mgr.IsModularResource(movementsensor.Named("combo")), test.ShouldBeTrue)
	test.That(t, mgr.IsModularResource(gizmoapi.Named("combo")), test.ShouldBeTrue)

	// Removing the composite by its single name must drop all the APIs it served.
	test.That(t, mgr.RemoveResource(ctx, res.Name()), test.ShouldBeNil)

	// No ghost addedResource remains (so the module can be torn down), and no route lingers.
	mgr.modules.Range(func(_ string, mod *module) bool {
		test.That(t, mod.resources, test.ShouldBeEmpty)
		return true
	})
	test.That(t, mgr.IsModularResource(camera.Named("combo")), test.ShouldBeFalse)
	test.That(t, mgr.IsModularResource(movementsensor.Named("combo")), test.ShouldBeFalse)
	test.That(t, mgr.IsModularResource(gizmoapi.Named("combo")), test.ShouldBeFalse)
}

// TestModuleReloadingComposite asserts that after a composite module crashes and restarts, the composite
// is modularly managed again under every one of its APIs, with no stale route left behind.
func TestModuleReloadingComposite(t *testing.T) {
	ctx := context.Background()
	comboModel := resource.NewModel("acme", "demo", "combodevice")
	comboCfg := resource.Config{Name: "combo", API: camera.API, Model: comboModel}
	_, _, err := comboCfg.Validate("test", resource.APITypeComponentName)
	test.That(t, err, test.ShouldBeNil)

	parentAddr := setupSocketWithRobot(t)
	logger, logs := logging.NewObservedTestLogger(t)
	modCfg := config.Module{
		Name:    "combo-module",
		ExePath: rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule"),
	}

	mgr := setupModManager(t, ctx, parentAddr, logger, modmanageroptions.Options{
		HandleOrphanedResources: func(_ context.Context, _ []resource.Name) {},
	})
	test.That(t, mgr.Add(ctx, modCfg), test.ShouldBeNil)

	h, err := mgr.AddResource(ctx, comboCfg, nil)
	test.That(t, err, test.ShouldBeNil)
	// The composite is modularly managed under every API.
	test.That(t, mgr.IsModularResource(camera.Named("combo")), test.ShouldBeTrue)
	test.That(t, mgr.IsModularResource(movementsensor.Named("combo")), test.ShouldBeTrue)
	test.That(t, mgr.IsModularResource(gizmoapi.Named("combo")), test.ShouldBeTrue)

	// Crash the module via the canonical sub's DoCommand.
	_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
	test.That(t, err, test.ShouldNotBeNil)

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessageSnippet("Module resources to be re-added after module restart").Len(),
			test.ShouldEqual, 1)
	})

	// The crash dropped every route, not just the configured one, so none stays routed to the dead module.
	test.That(t, mgr.IsModularResource(camera.Named("combo")), test.ShouldBeFalse)
	test.That(t, mgr.IsModularResource(movementsensor.Named("combo")), test.ShouldBeFalse)
	test.That(t, mgr.IsModularResource(gizmoapi.Named("combo")), test.ShouldBeFalse)

	// Re-add after restart; every API is modularly managed again.
	h, err = mgr.AddResource(ctx, comboCfg, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, mgr.IsModularResource(camera.Named("combo")), test.ShouldBeTrue)
	test.That(t, mgr.IsModularResource(movementsensor.Named("combo")), test.ShouldBeTrue)
	test.That(t, mgr.IsModularResource(gizmoapi.Named("combo")), test.ShouldBeTrue)
	test.That(t, logs.FilterMessageSnippet("Error while restarting crashed module").Len(), test.ShouldEqual, 0)

	// A movement_sensor call round-trips, so a non-canonical API routes to the live restarted module.
	ms, err := resource.AsType[movementsensor.MovementSensor](h)
	test.That(t, err, test.ShouldBeNil)
	_, _, err = ms.Position(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
}
