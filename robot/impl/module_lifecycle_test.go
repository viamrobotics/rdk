//nolint:dupl
package robotimpl

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap/zaptest/observer"
	pb "go.viam.com/api/robot/v1"
	"go.viam.com/test"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	modulestatus "go.viam.com/rdk/module/status"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	rtestutils "go.viam.com/rdk/testutils"
	rutils "go.viam.com/rdk/utils"
)

// create an in-process testing robot with a basic modules config, return the client.
func setupModuleTest(t *testing.T, ctx context.Context, failOnFirst bool, logger logging.Logger) (robot.LocalRobot, config.Config) {
	t.Helper()

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")
	test2Path := rtestutils.BuildTempModule(t, "module/testmodule2")

	// Manually define models, as importing them can cause double registration.
	helperModel := resource.NewModel("rdk", "test", "helper")
	helper2Model := resource.NewModel("rdk", "test", "helper2")

	// VIAM_TESTMODULE_FAIL_ON_FIRST will make it so that resource 'h' will always fail on the first
	// construction and succeed on the second.
	env := make(map[string]string)
	if failOnFirst {
		env["VIAM_TESTMODULE_FAIL_ON_FIRST"] = "1"
	}

	// Config has two working modules and one failing module.
	cfg := config.Config{
		Modules: []config.Module{
			{
				Name:        "mod",
				ExePath:     testPath,
				Environment: env,
			},
			{
				Name:    "mod2",
				ExePath: test2Path,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
			{
				Name:      "h2",
				Model:     helper2Model,
				API:       generic.API,
				DependsOn: []string{"h"},
			},
			{
				Name:      "h3",
				Model:     fakeModel,
				API:       generic.API,
				DependsOn: []string{"h"},
			},
			{
				Name:      "h4",
				Model:     resource.DefaultModelFamily.WithModel("nonexistent"),
				API:       generic.API,
				DependsOn: []string{"h"},
			},
		},
	}

	r := setupLocalRobot(t, ctx, &cfg, logger, WithDisableCompleteConfigWorker())

	// Assert that if failOnFirst is false, resources are all available after the first pass.
	if !failOnFirst {
		h, err := r.ResourceByName(generic.Named("h"))
		test.That(t, err, test.ShouldBeNil)
		_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
		test.That(t, err, test.ShouldBeNil)

		h2, err := r.ResourceByName(generic.Named("h2"))
		test.That(t, err, test.ShouldBeNil)
		resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

		_, err = r.ResourceByName(generic.Named("h3"))
		test.That(t, err, test.ShouldBeNil)
	} else {
		// Assert that if failOnFirst is true, none of the resources are available after the first attempt.
		_, err := r.ResourceByName(generic.Named("h"))
		test.That(t, err, test.ShouldNotBeNil)

		_, err = r.ResourceByName(generic.Named("h2"))
		test.That(t, err, test.ShouldNotBeNil)

		_, err = r.ResourceByName(generic.Named("h3"))
		test.That(t, err, test.ShouldNotBeNil)

		// Assert that retrying resource construction creates all of the resources.
		anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
		test.That(t, anyChanges, test.ShouldBeTrue)

		_, err = r.ResourceByName(generic.Named("h"))
		test.That(t, err, test.ShouldBeNil)

		h2, err := r.ResourceByName(generic.Named("h2"))
		test.That(t, err, test.ShouldBeNil)
		resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

		_, err = r.ResourceByName(generic.Named("h3"))
		test.That(t, err, test.ShouldBeNil)
	}

	logger.Info("module setup finished")
	return r, cfg
}

func unhealthyModules(r robot.LocalRobot) []string {
	modFailures := r.(*localRobot).manager.moduleManager.UnhealthyModules()
	// guarantee order for test assertions
	slices.Sort(modFailures)
	return modFailures
}

// getModuleStatus helper
func getModuleStatus(t testing.TB, r robot.LocalRobot, modName string) modulestatus.Status {
	t.Helper()
	ms, err := r.MachineStatus(context.Background())
	test.That(t, err, test.ShouldBeNil)
	for _, m := range ms.Modules {
		if m.Name == modName {
			return m
		}
	}
	// if we can't find the module, just fail, this should never happen in test
	test.That(t, fmt.Sprintf("module %s is not known to local robot", modName), test.ShouldBeNil)
	return modulestatus.Status{}
}

func TestRenamedModuleDependentRecovery(t *testing.T) {
	// on module 1 'mod' rename, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r, cfg := setupModuleTest(t, ctx, false, logger)

	// rename 'mod' to 'mod1'.
	cfg.Modules[0].Name = "mod1"
	r.Reconfigure(ctx, &cfg)

	// Assert that after a module rename, 'h', 'h2', and 'h3' continue to exist and work.
	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestRenamedModuleDependentRecoveryAfterFailedFirstConstruction(t *testing.T) {
	// on module 1 'mod' rename, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	//
	// 'h' is setup to always fail on the its first construction on the module.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r, cfg := setupModuleTest(t, ctx, true, logger)

	// rename 'mod' to 'mod1'.
	cfg.Modules[0].Name = "mod1"
	r.Reconfigure(ctx, &cfg)

	// Assert that 'h', 'h2', and 'h3' are all not available because 'h' failed construction,
	// meaning 'h2' and 'h3' will also get removed.
	_, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)

	_, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldNotBeNil)

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldNotBeNil)

	// Assert that retrying resource construction creates all of the resources.
	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestReconfiguredModuleDependentRecovery(t *testing.T) {
	// on module 1 'mod' reconfigure, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r, cfg := setupModuleTest(t, ctx, false, logger)

	// reconfigure 'mod'
	cfg.Modules[0].LocalVersion = "1"
	r.Reconfigure(ctx, &cfg)

	// Assert that after a module rename, 'h', 'h2', and 'h3' continue to exist and work.
	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestReconfiguredModuleDependentRecoveryAfterFailedFirstConstruction(t *testing.T) {
	// on module 1 'mod' reconfigure, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	//
	// 'h' is setup to always fail on the its first construction on the module.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r, cfg := setupModuleTest(t, ctx, true, logger)

	// reconfigure 'mod'
	cfg.Modules[0].LocalVersion = "1"
	r.Reconfigure(ctx, &cfg)

	// Assert that 'h', 'h2', and 'h3' are all not available because 'h' failed construction,
	// meaning 'h2' and 'h3' will also get removed.
	_, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)

	_, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldNotBeNil)

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldNotBeNil)

	// Assert that retrying resource construction creates all of the resources.
	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestRestartModuleDependentRecovery(t *testing.T) {
	// on module 1 'mod' restart, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r, _ := setupModuleTest(t, ctx, false, logger)

	r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: "mod"})

	// Assert that h is not available, but h2 and h3 are.
	// h2 and h3 should fail any requests that depends on h.
	_, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)

	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)

	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	// h2 and h3 should also continue to exist and requests that go to h should not fail.
	h2, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestRestartModuleDependentRecoveryAfterFailedFirstConstruction(t *testing.T) {
	// on module 1 'mod' restart, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	//
	// 'h' is setup to always fail on the its first construction on the module.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)
	r, _ := setupModuleTest(t, ctx, true, logger)

	r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: "mod"})

	// Assert that 'h' is not available, but 'h2' and 'h3' are. This happens because RestartModule reconfigures
	// the module, removing resources ('h') on 'mod', and marks any dependents as needing updates.
	// However, those updates are not processed until updateRemotesAndRetryResourceConfigure().
	//
	// 'h2' and 'h3' should fail any requests that depends on 'h'.
	_, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)

	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)

	// Assert that after the first attempt at configuring resources, 'h' still is uninitialized
	// (because the first construction attempt failed), and 'h2' and 'h3' have also been removed
	// because 'h' is down.
	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	_, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)

	_, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldNotBeNil)

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldNotBeNil)

	// Assert that after the second attempt at configuring resources, 'h' now exists,
	// and 'h2' and 'h3' have also succeeded construction.
	anyChanges = r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	h2, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]interface{}{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]interface{}{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestCrashedModuleDependentRecovery(t *testing.T) {
	// on module 1 'mod' crash and recovery, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)
	r, cfg := setupModuleTest(t, ctx, false, logger)

	// Assert that removing testmodule binary and killing testmodule
	// doesn't remove 'h' but commands fail.
	testPath := cfg.Modules[0].ExePath
	err := os.Rename(testPath, testPath+".disabled")
	test.That(t, err, test.ShouldBeNil)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	// Wait for crash and check if module is added to unhealthyModules.
	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Module has unexpectedly exited.").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 1)
		test.That(tb, unhealthyModules(r), test.ShouldResemble, []string{"mod"})
		// MachineStatus should report the crashed module as unhealthy while its
		// sibling module remains ready.
		test.That(tb, getModuleStatus(tb, r, "mod").State, test.ShouldEqual, modulestatus.ModuleStateUnhealthy)
		test.That(tb, getModuleStatus(tb, r, "mod2").State, test.ShouldEqual, modulestatus.ModuleStateReady)
	})

	// Wait for restart attempt in logs.
	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Error while restarting crashed module").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 1)
	})

	r.Reconfigure(ctx, &cfg)
	// Verify module is still in unhealthyModules after reconfigure
	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, getModuleStatus(tb, r, "mod").State, test.ShouldEqual, modulestatus.ModuleStateUnhealthy)
		test.That(tb, unhealthyModules(r), test.ShouldResemble, []string{"mod"})
	})

	// Check that 'h' is still present but commands fail.
	h, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldNotBeNil)

	// 'h2' and 'h3' should also continue to exist, but fail any requests that depends on 'h'.
	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h2.DoCommand(ctx, map[string]any{"command": "echo_dep"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)

	// Assert that restoring the testmodule binary makes 'h' start working again
	// after the auto-restart code succeeds. The background restart loop only
	// retries every oueRestartInterval and a single restart (process start plus
	// the WebRTC ready handshake) can itself take several seconds, so wait
	// generously for the module to recover before asserting its resources are
	// re-added.
	err = os.Rename(testPath+".disabled", testPath)
	test.That(t, err, test.ShouldBeNil)
	testutils.WaitForAssertionWithSleep(t, time.Second, 60, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Module resources to be re-added after module restart").Len(),
			test.ShouldEqual, 1)
	})
	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	h, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	// Test that restored module is removed from unhealthyModules
	test.That(t, unhealthyModules(r), test.ShouldBeEmpty)
	// MachineStatus should report the recovered module as ready again.
	test.That(t, getModuleStatus(t, r, "mod").State, test.ShouldEqual, modulestatus.ModuleStateReady)
	test.That(t, getModuleStatus(t, r, "mod2").State, test.ShouldEqual, modulestatus.ModuleStateReady)

	// 'h2' and 'h3' should also continue to exist and requests that go to 'h' should no longer fail.
	h2, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]any{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestCrashedModuleDependentRecoveryAfterFailedFirstConstruction(t *testing.T) {
	// on module 1 'mod' crash and recovery, test that a modular resource ('h2') on module 2 'mod2'
	// and a builtin resource ('h3') that depends on a modular resource ('h') on 'mod'
	// continues to exist and work.
	//
	// 'h' is setup to always fail on the first construction on the module.
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)
	activityLogs := logging.NewObservedActivityLogger(t, logger)
	r, cfg := setupModuleTest(t, ctx, true, logger)

	// Assert that removing testmodule binary and killing testmodule
	// doesn't remove 'h' but commands fail.
	testPath := cfg.Modules[0].ExePath
	err := os.Rename(testPath, testPath+".disabled")
	test.That(t, err, test.ShouldBeNil)

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "kill_module"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	// Wait for restart attempt in logs.
	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Error while restarting crashed module").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 1)
	})

	// Check that 'h' is still present but commands fail.
	h, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldNotBeNil)

	// 'h2' and 'h3' should also continue to exist, but fail any requests that depends on 'h'.
	h2, err := r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h2.DoCommand(ctx, map[string]any{"command": "echo_dep"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error")

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)

	test.That(t, countActivityEvents(activityLogs, "resource_construct", "complete"), test.ShouldEqual, 3)

	// Assert that restoring the testmodule binary restores the module but not 'h'.
	// The background restart loop only retries every oueRestartInterval and a
	// single restart (process start plus the WebRTC ready handshake) can itself
	// take several seconds, so wait generously for the module to recover.
	err = os.Rename(testPath+".disabled", testPath)
	test.That(t, err, test.ShouldBeNil)
	testutils.WaitForAssertionWithSleep(t, time.Second, 60, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessage("Module resources to be re-added after module restart").Len(),
			test.ShouldEqual, 1)
	})

	// Before 'h' is rebuilt, assert that 'h' is not available, but 'h2' and 'h3' are.
	// 'h2' and 'h3' should continue to fail any requests that depends on 'h'.
	_, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "resource rdk:component:generic/h not available; "+
		"reason=resource not initialized yet")

	_, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)

	// test reusing previous handle of h2
	_, err = h2.DoCommand(ctx, map[string]any{"command": "echo_dep"})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "rpc error: code = Unknown "+
		"desc = resource rdk:component:generic/h not available; reason=resource not initialized yet")

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)

	// Assert that after an attempt at configuring resources, 'h' now exists,
	// and commands on 'h2' and 'h3' that depend on 'h' succeed.
	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)
	// do this twice because 'h' will fail to build the first time (failOnFirst).
	anyChanges = r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	testutils.WaitForAssertionWithSleep(t, time.Second, 20, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, countActivityEvents(activityLogs, "resource_construct", "complete"), test.ShouldEqual, 6)
	})

	h, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	h2, err = r.ResourceByName(generic.Named("h2"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h2.DoCommand(ctx, map[string]any{"command": "echo_dep"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"command": "echo"})

	_, err = r.ResourceByName(generic.Named("h3"))
	test.That(t, err, test.ShouldBeNil)
}

func TestFailedModuleTrackingIntegration(t *testing.T) {
	// test that failing modules are properly tracked in unhealthyModules by breaking
	// and fixing modules and making sure unhealthyModules is updated accordingly.
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)
	r, cfg := setupModuleTest(t, ctx, false, logger)

	// TEST: user adds module with invalid exec path and it fails to validate
	mod3 := config.Module{
		Name:    "mod3",
		ExePath: "/nonexistent/path/to/module1",
	}
	cfg.Modules = append(cfg.Modules, mod3)
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod3" gets added to unhealthyModules
	test.That(t, unhealthyModules(r), test.ShouldResemble, []string{"mod3"})
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`May be in failing module: [mod3]; There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)

	// TEST: user adds module with valid exec path but exits immediately by injecting a panic
	panicEnv := map[string]string{
		"VIAM_TESTMODULE_PANIC": "1",
	}
	execFailPath := rtestutils.BuildTempModule(t, "module/testmodule")
	mod4 := config.Module{
		Name:        "mod4",
		ExePath:     execFailPath,
		Environment: panicEnv,
	}
	cfg.Modules = append(cfg.Modules, mod4)
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod4" gets added to unhealthyModules.
	test.That(t, unhealthyModules(r), test.ShouldResemble, []string{"mod3", "mod4"})
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`May be in failing module: [mod3 mod4]; There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)

	// TEST: user reconfigures module with invalid exec path and it fails to validate
	cfg.Modules[0].ExePath = "/nonexistent/path/to/invalid"
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod" gets added to unhealthyModules
	test.That(t, unhealthyModules(r), test.ShouldResemble, []string{"mod", "mod3", "mod4"})
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`May be in failing module: [mod mod3 mod4]; There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)

	// TEST: user reconfigures module with valid exec path but exits immediately by injecting a panic
	cfg.Modules[1].ExePath = execFailPath
	cfg.Modules[1].Environment = panicEnv
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod2" gets added to unhealthyModules
	test.That(t, unhealthyModules(r), test.ShouldResemble, []string{"mod", "mod2", "mod3", "mod4"})
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`May be in failing module: [mod mod2 mod3 mod4]; There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)

	// TEST: user fixes broken module's panic by removing VIAM_TESTMODULE_PANIC.
	cfg.Modules[1].Environment = nil
	cfg.Modules[3].Environment = nil
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod2" is removed from unhealthyModules.
	test.That(t, unhealthyModules(r), test.ShouldResemble, []string{"mod", "mod3"})
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`May be in failing module: [mod mod3]; There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)

	// TEST: user renames module and it is added to unhealthyModules
	cfg.Modules[0].Name = "mod5"
	r.Reconfigure(ctx, &cfg)
	test.That(t, unhealthyModules(r), test.ShouldResemble, []string{"mod3", "mod5"})
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`May be in failing module: [mod3 mod5]; There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)

	// TEST: user fixes broken module's broken exec by providing valid exec paths.
	cfg.Modules[0].ExePath = execFailPath
	cfg.Modules[2].ExePath = rtestutils.BuildTempModule(t, "module/testmodule2")
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod3" is removed from unhealthyModules and empty unhealthyModules log is called.
	test.That(t, logs.FilterMessage(`resource build error: unknown resource type: `+
		`API rdk:component:generic with model rdk:builtin:nonexistent not registered; `+
		`There may be no module in config that provides this model`).Len(),
		test.ShouldBeGreaterThanOrEqualTo, 1)
}

// countActivityEvents returns how many observed activity events match activity and event.
func countActivityEvents(activityLogs *observer.ObservedLogs, activity, event string) int {
	count := 0
	for _, entry := range activityLogs.All() {
		fields := entry.ContextMap()
		if fields["activity"] == activity && fields["event"] == event {
			count++
		}
	}
	return count
}

func TestImplicitDependencyUpdatesAfterModuleStartupCrash(t *testing.T) {
	// on module 1 'mod' crash and then modifying 'mod' to no longer crash,
	// test that implicit dependencies are added correctly if resource config
	// is unchanged.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	sensorModel := resource.NewModel("rdk", "test", "sensordep")

	// Config has one failing module.
	cfg := config.Config{
		Modules: []config.Module{
			{
				Name:        "mod",
				ExePath:     testPath,
				Environment: map[string]string{"VIAM_TESTMODULE_PANIC": "1"},
			},
		},
		Components: []resource.Config{
			{
				Name:       "mod-s",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "s"},
			},
			{
				Name:  "s",
				Model: fakeModel,
				API:   sensor.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, &cfg, logger, WithDisableCompleteConfigWorker())

	// Assert that "mod" is in unhealthyModules and that "mod-s" is not reachable while "s" is.
	test.That(t, r.(*localRobot).manager.moduleManager.UnhealthyModules(), test.ShouldResemble, []string{"mod"})

	_, err := sensor.FromProvider(r, "mod-s")
	test.That(t, err, test.ShouldNotBeNil)

	s, err := sensor.FromProvider(r, "s")
	test.That(t, err, test.ShouldBeNil)
	resp, err := s.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1, "b": 2, "c": 3})

	// Reconfigure so that the "mod" is no longer panicking
	cfg.Modules[0].Environment = nil
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod-s" is now online, "s" is still reachable and we validated the config twice,
	// once for resolving implicit dependencies and once right before building.
	modS, err := sensor.FromProvider(r, "mod-s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = modS.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	resp, err = modS.DoCommand(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"validate_calls": 2.0})

	s, err = sensor.FromProvider(r, "s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1, "b": 2, "c": 3})
}

func TestImplicitDependencyUpdatesAfterModuleStartupCrashAndConfigMod(t *testing.T) {
	// on module 1 'mod' crash and then modifying 'mod' to no longer crash,
	// test that implicit dependencies are added correctly even if the resource config
	// was modified.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	sensorModel := resource.NewModel("rdk", "test", "sensordep")

	// Config has one failing module.
	cfg := config.Config{
		Modules: []config.Module{
			{
				Name:        "mod",
				ExePath:     testPath,
				Environment: map[string]string{"VIAM_TESTMODULE_PANIC": "1"},
			},
		},
		Components: []resource.Config{
			{
				Name:       "mod-s",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "s"},
			},
			{
				Name:  "s",
				Model: fakeModel,
				API:   sensor.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, &cfg, logger, WithDisableCompleteConfigWorker())

	// Assert that "mod" is in unhealthyModules and that "mod-s" is not reachable while "s" is.
	test.That(t, r.(*localRobot).manager.moduleManager.UnhealthyModules(), test.ShouldResemble, []string{"mod"})

	_, err := sensor.FromProvider(r, "mod-s")
	test.That(t, err, test.ShouldNotBeNil)

	s, err := sensor.FromProvider(r, "s")
	test.That(t, err, test.ShouldBeNil)
	resp, err := s.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1, "b": 2, "c": 3})

	// Reconfigure so that the "mod" is no longer panicking and add additional field to "mod-s" attributes
	cfg.Modules[0].Environment = nil
	cfg.Components[0].Attributes = rutils.AttributeMap{"sensor": "s", "hello": "world"}
	r.Reconfigure(ctx, &cfg)

	// Assert that "mod-s" is now online, "s" is still reachable and we validated the config twice,
	// once for resolving implicit dependencies and once right before building.
	modS, err := sensor.FromProvider(r, "mod-s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = modS.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	resp, err = modS.DoCommand(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"validate_calls": 2.0})

	s, err = sensor.FromProvider(r, "s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1, "b": 2, "c": 3})
}

func TestImplicitDependencyUpdatesAfterModuleRestart(t *testing.T) {
	// on module 1 'mod' restart with a different underlying binary,
	// test that implicit dependencies are added correctly if the resource config
	// is unchanged.
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	// testmodule2's sensor does not have implicit deps while testmodule's does
	testPath2 := rtestutils.BuildTempModule(t, "module/testmodule2")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// create a symlink - the test will later replace the module using this symlink
	newLoc := t.TempDir() + "testmod"

	err := os.Symlink(testPath2, newLoc)
	test.That(t, err, test.ShouldBeNil)

	// Manually define models, as importing them can cause double registration.
	sensorModel := resource.NewModel("rdk", "test", "sensordep")

	// Config has one failing module.
	cfg := config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: newLoc,
			},
		},
		Components: []resource.Config{
			{
				Name:       "mod-s",
				Model:      sensorModel,
				API:        sensor.API,
				Attributes: rutils.AttributeMap{"sensor": "s"},
			},
			{
				Name:  "s",
				Model: fakeModel,
				API:   sensor.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, &cfg, logger, WithDisableCompleteConfigWorker())

	// Assert that "mod-s" and "s" are both healthy.
	modS, err := sensor.FromProvider(r, "mod-s")
	test.That(t, err, test.ShouldBeNil)
	resp, err := modS.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"hello": "world"})

	s, err := sensor.FromProvider(r, "s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1, "b": 2, "c": 3})

	// Replace symlink point to testmodule instead. Restart "mod" and force a robot reconfiguration
	// (since module restarts do not automatically build resources).
	err = os.Remove(newLoc)
	test.That(t, err, test.ShouldBeNil)
	err = os.Symlink(testPath, newLoc)
	test.That(t, err, test.ShouldBeNil)
	err = r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: "mod"})
	test.That(t, err, test.ShouldBeNil)
	// Assert that retrying resource construction creates all of the resources.
	anyChanges := r.(*localRobot).updateRemotesAndRetryResourceConfigure()
	test.That(t, anyChanges, test.ShouldBeTrue)

	// Assert that "mod-s" is now online, "s" is still reachable and we validated the config twice,
	// once for resolving implicit dependencies and once right before building.
	modS, err = sensor.FromProvider(r, "mod-s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = modS.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1.0, "b": 2.0, "c": 3.0})

	resp, err = modS.DoCommand(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"validate_calls": 2.0})

	s, err = sensor.FromProvider(r, "s")
	test.That(t, err, test.ShouldBeNil)
	resp, err = s.Readings(ctx, map[string]any{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp, test.ShouldResemble, map[string]any{"a": 1, "b": 2, "c": 3})
}

func TestModuleAndResourceRemoval(t *testing.T) {
	// on module 1 "mod" and "h" removal, test that if both module and resource
	// are removed at the same time, the machine does not attempt to re-construct the
	// resource.
	ctx := context.Background()
	logger, obs := logging.NewObservedTestLogger(t)

	// Precompile modules to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define models, as importing them can cause double registration.
	helperModel := resource.NewModel("rdk", "test", "helper")

	// Config has one failing module.
	cfg := config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, &cfg, logger, WithDisableCompleteConfigWorker())

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	_, err = h.DoCommand(ctx, map[string]any{"command": "get_num_reconfigurations"})
	test.That(t, err, test.ShouldBeNil)

	obs.TakeAll() // clear logs

	// Reconfigure so that the "mod" and "h" are both removed.
	cfg = config.Config{}
	r.Reconfigure(ctx, &cfg)

	// Assert that "h" is no longer available and that we never attempted to build it.
	_, err = r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, obs.FilterMessageSnippet("Now constructing resource").Len(), test.ShouldEqual, 0)
}

func TestModuleDataSurvivesFailedReconfigure(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	// Manually define model, as importing it can cause double registration.
	helperModel := resource.NewModel("rdk", "test", "helper")

	cfg := config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
		Components: []resource.Config{
			{
				Name:  "h",
				Model: helperModel,
				API:   generic.API,
			},
		},
	}
	r := setupLocalRobot(t, ctx, &cfg, logger, WithViamHomeDir(t.TempDir()), WithDisableCompleteConfigWorker())

	h, err := r.ResourceByName(generic.Named("h"))
	test.That(t, err, test.ShouldBeNil)
	resp, err := h.DoCommand(ctx, map[string]any{
		"command":  "write_data_file",
		"filename": "state.json",
		"contents": "state",
	})
	test.That(t, err, test.ShouldBeNil)
	dataFile, ok := resp["fullpath"].(string)
	test.That(t, ok, test.ShouldBeTrue)

	// Reconfigure the module to a process that never responds to the ready request.
	t.Setenv(rutils.ModuleStartupTimeoutEnvVar, "100ms")
	cfg.Modules[0].ExePath = rutils.ResolveFile("module/testmodule/fakemodule.sh")
	r.Reconfigure(ctx, &cfg)
	test.That(t, getModuleStatus(t, r, "mod").State, test.ShouldEqual, modulestatus.ModuleStateUnhealthy)

	contents, err := os.ReadFile(dataFile)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, string(contents), test.ShouldEqual, "state")

	cfg = config.Config{}
	r.Reconfigure(ctx, &cfg)
	_, err = os.Stat(dataFile)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
}

func TestModuleStatus(t *testing.T) {
	if runtime.GOARCH == "arm" {
		// Skipped on qemu-emulated 32-bit arm, where userspace runs several times slower and two
		// of this test's timing assumptions break down:
		//   - It sets a 500ms module startup timeout; a healthy module's cold start can exceed
		//     that under emulation and be wrongly reported unhealthy.
		//   - It expects a status timestamp to fall between two wall-clock reads taken around an
		//     async Reconfigure; the update can instead land after the second read.
		t.Skip(t.Name(), "flaky under qemu-emulated 32-bit arm due to timing-sensitive assertions")
	}

	ctx := context.Background()

	logger, _ := logging.NewObservedTestLogger(t)

	// Precompile module to avoid timeout issues when building takes too long.
	testPath := rtestutils.BuildTempModuleWithFirstRun(t, "module/testmodule")

	// startup timeout used only to make fakemodule, which never starts, fail fast
	slowTime := "500ms"
	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
	}

	// A module that fails the first run script should stay in the pending state.
	t.Setenv("VIAM_TEST_FAIL_RUN_FIRST", "1")
	r := setupLocalRobot(t, ctx, cfg, logger)

	// type alias so the test can wrap the enum values and print the names of states when there is a mismatch
	type p = pb.ModuleStatus_State

	modStatus := getModuleStatus(t, r, "mod")
	test.That(t, modStatus.State, test.ShouldEqual, p(modulestatus.ModuleStatePending))
	test.That(t, modStatus.ConsecutiveFailures, test.ShouldEqual, 0)

	// Allowing the first run script to succeed should let the module reach the ready state.
	t.Setenv("VIAM_TEST_FAIL_RUN_FIRST", "")
	reconfigureStart := time.Now()
	r.Reconfigure(ctx, cfg)
	reconfigureEnd := time.Now()
	modStatus = getModuleStatus(t, r, "mod")

	test.That(t, p(modStatus.State), test.ShouldEqual, p(modulestatus.ModuleStateReady))
	test.That(t, modStatus.ConsecutiveFailures, test.ShouldEqual, 0)
	// The status should have been last updated between reconfigure start and reconfigure end
	test.That(t, modStatus.LastUpdated, test.ShouldHappenAfter, reconfigureStart)
	test.That(t, modStatus.LastUpdated, test.ShouldHappenBefore, reconfigureEnd)

	// set up a listener so we can communicate with the blocked module
	//nolint: noctx
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	defer ln.Close()

	// Reconfigure testmodule so it will block during start until it hears back over localhost
	cfg.Modules = []config.Module{
		{
			Name:        "blocked",
			ExePath:     testPath,
			Environment: map[string]string{"VIAM_TESTMODULE_BLOCK_START": ln.Addr().String()},
		},
	}

	// Reconfigure in a goroutine so we can observe ModuleStateStarting while the module is starting
	reconfigureDone := make(chan struct{})

	go func() {
		defer close(reconfigureDone)
		r.Reconfigure(ctx, cfg)
	}()

	// blocks until the module has reached the barrier, meaning it is starting
	conn, err := ln.Accept()
	test.That(t, err, test.ShouldBeNil)

	test.That(t, p(getModuleStatus(t, r, "blocked").State), test.ShouldEqual, p(modulestatus.ModuleStateStarting))

	// releases the module so it can finish starting
	conn.Close()

	<-reconfigureDone

	test.That(t, p(getModuleStatus(t, r, "blocked").State), test.ShouldEqual, p(modulestatus.ModuleStateReady))

	// remove the start block from testMod and let it start with the default startup timeout.
	// The short timeout set below is process-wide, so a good module cold starting under it
	// would flake on a loaded or slow machine.
	cfg.Modules = []config.Module{
		{
			Name:    "mod",
			ExePath: testPath,
		},
	}

	r.Reconfigure(ctx, cfg)
	test.That(t, p(getModuleStatus(t, r, "mod").State), test.ShouldEqual, p(modulestatus.ModuleStateReady))

	// add fakemodule, a module that will never finish starting. This time, set the startup
	// timeout to be very short so that we can observe fakemodule failing. The already running
	// testMod is not part of this diff, so it is unaffected by the short timeout.
	t.Setenv("VIAM_MODULE_STARTUP_TIMEOUT", slowTime)
	cfg.Modules = append(cfg.Modules, config.Module{
		Name:    "fake",
		ExePath: rutils.ResolveFile("module/testmodule/fakemodule.sh"),
	})

	r.Reconfigure(ctx, cfg)

	fakeModStatus := getModuleStatus(t, r, "fake")
	test.That(t, p(fakeModStatus.State), test.ShouldEqual, p(modulestatus.ModuleStateUnhealthy))
	// a failure should only increment the counter once
	test.That(t, fakeModStatus.ConsecutiveFailures, test.ShouldEqual, 1)
	test.That(t, fakeModStatus.Error.Error(), test.ShouldEqual,
		fmt.Sprintf("error adding module fake: error while starting module fake: module fake timed out after %s during startup", slowTime))

	// But good modules should still be ready
	test.That(t, p(getModuleStatus(t, r, "mod").State), test.ShouldEqual, p(modulestatus.ModuleStateReady))

	r.Reconfigure(ctx, cfg)
	fakeModStatus = getModuleStatus(t, r, "fake")
	// Fail again without ever starting to see the failure count increment by 1
	test.That(t, fakeModStatus.ConsecutiveFailures, test.ShouldEqual, 2)
	// There should still be an error set
	test.That(t, fakeModStatus.Error, test.ShouldNotBeNil)

	// add a local module with a bad path to test config validation failure
	cfg.Modules = append(cfg.Modules, config.Module{
		Name:    "doesnotexist",
		ExePath: rutils.ResolveFile("doesnotexist"),
		Type:    config.ModuleTypeLocal,
	})

	r.Reconfigure(ctx, cfg)
	dneStatus := getModuleStatus(t, r, "doesnotexist")
	test.That(t, dneStatus.Error.Error(), test.ShouldContainSubstring,
		"module config validation error; skipping; module: doesnotexist, error: module  executable path error")
	test.That(t, dneStatus.ConsecutiveFailures, test.ShouldEqual, 1)
	test.That(t, p(dneStatus.State), test.ShouldEqual, p(modulestatus.ModuleStateUnhealthy))

	// A module that crashes and restarts should leave the unhealthy state with its
	// failure counter and error cleared.
	cfg.Modules = []config.Module{{
		Name:        "mod",
		ExePath:     testPath,
		Environment: map[string]string{"VIAM_TESTMODULE_PANIC": "1"},
	}}
	r.Reconfigure(ctx, cfg)

	// the crash and failed restart should hold mod unhealthy with a failure and error
	s := getModuleStatus(t, r, "mod")
	test.That(t, p(s.State), test.ShouldEqual, p(modulestatus.ModuleStateUnhealthy))
	test.That(t, s.ConsecutiveFailures, test.ShouldBeGreaterThanOrEqualTo, 1)
	test.That(t, s.Error, test.ShouldNotBeNil)

	// set up a close socket
	//nolint: noctx
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	defer ln.Close()

	// clear the bad env so the module can start successfully. Restore the default startup
	// timeout so this cold start is not raced by the short fakemodule timeout.
	t.Setenv("VIAM_MODULE_STARTUP_TIMEOUT", "")
	cfg.Modules = []config.Module{{
		Name:        "mod",
		ExePath:     testPath,
		Environment: map[string]string{"VIAM_TESTMODULE_BLOCK_CLOSE": ln.Addr().String()},
	}}
	r.Reconfigure(ctx, cfg)

	// after a successful restart the counter and error should be cleared
	s = getModuleStatus(t, r, "mod")
	test.That(t, p(s.State), test.ShouldEqual, p(modulestatus.ModuleStateReady))
	test.That(t, s.ConsecutiveFailures, test.ShouldEqual, 0)
	test.That(t, s.Error, test.ShouldBeNil)

	// bring fakemodule back under the short timeout so it remains tracked while never starting
	t.Setenv("VIAM_MODULE_STARTUP_TIMEOUT", slowTime)
	cfg.Modules = append(cfg.Modules, config.Module{
		Name:    "fake",
		ExePath: rutils.ResolveFile("module/testmodule/fakemodule.sh"),
	})
	r.Reconfigure(ctx, cfg)

	// reconfigure to a config without testmodule
	cfg.Modules = []config.Module{{
		Name:    "fake",
		ExePath: rutils.ResolveFile("module/testmodule/fakemodule.sh"),
	}}

	reconfigureDone = make(chan struct{})

	go func() {
		defer close(reconfigureDone)
		r.Reconfigure(ctx, &config.Config{})
	}()

	// blocks until the module has reached the barrier, meaning it is closing
	conn, err = ln.Accept()
	test.That(t, err, test.ShouldBeNil)

	test.That(t, p(getModuleStatus(t, r, "mod").State), test.ShouldEqual, p(modulestatus.ModuleStateClosing))

	// releases the module so it can finish starting
	conn.Close()

	<-reconfigureDone

	// After reconfiguring to an empty config, testModule should be gone
	// but fakeModule should still be tracked (and stuck in Starting)
	ms, err := r.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)
	for _, m := range ms.Modules {
		switch m.Name {
		case "mod":
			test.That(t, "mod still present in status map after removing from config", test.ShouldBeNil)
		case "fakeMod":
			test.That(t, p(m.State), test.ShouldEqual, p(modulestatus.ModuleStateStarting))
		}
	}
	// reset the module startup timeout so it doesn't interfere with other tests
	t.Setenv("VIAM_MODULE_STARTUP_TIMEOUT", "")
}

func TestModuleCrashOnBuildRestartRateLimited(t *testing.T) {
	ctx := context.Background()
	logger, logs := logging.NewObservedTestLogger(t)

	cfg := &config.Config{
		Modules: []config.Module{{
			Name:        "mod",
			ExePath:     rtestutils.BuildTempModule(t, "module/testmodule"),
			Environment: map[string]string{"VIAM_TESTMODULE_CRASH_ON_BUILD": "1"},
		}},
		Components: []resource.Config{{
			Name:  "h",
			API:   generic.API,
			Model: resource.NewModel("rdk", "test", "helper"),
		}},
	}
	setupLocalRobot(t, ctx, cfg, logger)

	const msg = "Attempting to restart crashed module"
	testutils.WaitForAssertionWithSleep(t, 100*time.Millisecond, 200, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessageSnippet(msg).Len(), test.ShouldBeGreaterThanOrEqualTo, 2)
	})
	restarts := logs.FilterMessageSnippet(msg).All()
	test.That(t, restarts[1].Time.Sub(restarts[0].Time), test.ShouldBeGreaterThanOrEqualTo, 5*time.Second)
}
