package robotimpl

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	apppb "go.viam.com/api/app/v1"
	robotpb "go.viam.com/api/robot/v1"
	"go.viam.com/test"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	modulestatus "go.viam.com/rdk/module/status"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	rtestutils "go.viam.com/rdk/testutils"
	rutils "go.viam.com/rdk/utils"
)

func TestApplyModulePackageVersions(t *testing.T) {
	pkgs := []config.PackageConfig{
		{Name: "m_reg", Package: "org/reg", Version: "1.2.3", Type: config.PackageTypeModule},
		{Name: "m_local", Package: "org/local", Version: "9.9.9", Type: config.PackageTypeModule},
		{Name: "m_no-pkg", Package: "org/model", Version: "4.0.0", Type: config.PackageTypeMlModel},
	}
	exePath := func(i int) string {
		return filepath.Join(pkgs[i].LocalDataDirectory(config.DefaultPackagesDir()), "bin", "run")
	}
	cfg := &config.Config{
		Modules: []config.Module{
			{Name: "reg", Type: config.ModuleTypeRegistry, ModuleID: "viam:reg", ExePath: exePath(0)},
			{Name: "local", Type: config.ModuleTypeLocal, ExePath: exePath(1)},
			{Name: "no-pkg", Type: config.ModuleTypeRegistry, ModuleID: "viam:no-pkg", ExePath: exePath(2)},
			{Name: "reloaded", Type: config.ModuleTypeLocal, ModuleID: "viam:reloaded", ExePath: "/home/dev/cam/bin/run"},
		},
		Packages: pkgs,
	}
	applyModulePackageVersions(cfg)
	test.That(t, cfg.Modules[0].PackageVersion, test.ShouldEqual, "1.2.3")
	test.That(t, cfg.Modules[1].PackageVersion, test.ShouldEqual, localVersion)
	test.That(t, cfg.Modules[2].PackageVersion, test.ShouldBeEmpty)
	test.That(t, cfg.Modules[3].PackageVersion, test.ShouldEqual, localVersion)

	t.Run("registry module outside any package directory gets no version", func(t *testing.T) {
		cfg.Modules[0].ExePath = "/home/dev/cam/bin/run"
		applyModulePackageVersions(cfg)
		test.That(t, cfg.Modules[0].PackageVersion, test.ShouldBeEmpty)
	})

	t.Run("ExePath is matched after cleaning, including the package directory itself", func(t *testing.T) {
		dir := pkgs[0].LocalDataDirectory(config.DefaultPackagesDir())
		for _, p := range []string{dir, dir + "/", dir + "/./bin//run"} {
			cfg.Modules[0].ExePath = p
			applyModulePackageVersions(cfg)
			test.That(t, cfg.Modules[0].PackageVersion, test.ShouldEqual, "1.2.3")
		}
	})

	t.Run("package directory must contain the ExePath, not just prefix it", func(t *testing.T) {
		other := config.PackageConfig{Name: "m_reg", Package: "org/reg", Version: "1.2.30", Type: config.PackageTypeModule}
		cfg.Modules[0].ExePath = filepath.Join(other.LocalDataDirectory(config.DefaultPackagesDir()), "bin", "run")
		applyModulePackageVersions(cfg)
		test.That(t, cfg.Modules[0].PackageVersion, test.ShouldBeEmpty)
	})
}

func TestModuleVersionInfos(t *testing.T) {
	now := time.Now()
	readyAt := now.Add(-time.Hour)

	registry := func(name, version string) config.Module {
		return config.Module{Name: name, Type: config.ModuleTypeRegistry, ModuleID: "viam:" + name, PackageVersion: version}
	}
	status := func(name string, state modulestatus.State, version string) modulestatus.Status {
		return modulestatus.Status{Name: name, State: state, LastUpdated: readyAt, Version: version}
	}

	t.Run("ready module reports running version and duration", func(t *testing.T) {
		infos := moduleVersionInfos(
			[]config.Module{registry("cam", "1.0.0")},
			nil,
			[]modulestatus.Status{status("cam", modulestatus.ModuleStateReady, "1.0.0")},
			now,
		)
		test.That(t, infos, test.ShouldHaveLength, 1)
		test.That(t, infos[0], test.ShouldResembleProto, &apppb.ModuleVersionInfo{
			ModuleId:       "viam:cam",
			ModuleName:     "cam",
			RunningVersion: "1.0.0",
			RunningFor:     durationpb.New(time.Hour),
			State:          robotpb.ModuleStatus_STATE_READY,
		})
	})

	t.Run("module that is not running reports empty version and unset duration", func(t *testing.T) {
		for _, state := range []modulestatus.State{
			modulestatus.ModuleStateUnknown,
			modulestatus.ModuleStatePending,
			modulestatus.ModuleStateStarting,
			modulestatus.ModuleStateUnhealthy,
			modulestatus.ModuleStateClosing,
		} {
			s := status("cam", state, "1.0.0")
			infos := moduleVersionInfos(nil, []config.Module{registry("cam", "1.0.0")}, []modulestatus.Status{s}, now)
			test.That(t, infos, test.ShouldHaveLength, 1)
			test.That(t, infos[0], test.ShouldResembleProto, &apppb.ModuleVersionInfo{
				ModuleId:   "viam:cam",
				ModuleName: "cam",
				State:      s.ToProto().State,
			})
		}
	})

	t.Run("module without a status is not reported", func(t *testing.T) {
		infos := moduleVersionInfos(nil, []config.Module{registry("cam", "1.0.0")}, nil, now)
		test.That(t, infos, test.ShouldBeEmpty)
	})

	t.Run("blocked config change does not add or drop modules", func(t *testing.T) {
		// "old" was removed and "new" added in the last config received, but the maintenance sensor
		// blocked the reconfigure, so "old" is still running and "new" never got a status.
		infos := moduleVersionInfos(
			[]config.Module{registry("old", "1.0.0")},
			[]config.Module{registry("new", "1.0.0")},
			[]modulestatus.Status{status("old", modulestatus.ModuleStateReady, "1.0.0")},
			now,
		)
		test.That(t, infos, test.ShouldHaveLength, 1)
		test.That(t, infos[0].ModuleId, test.ShouldEqual, "viam:old")
		test.That(t, infos[0].RunningVersion, test.ShouldEqual, "1.0.0")
	})

	t.Run("module that never started is identified from the last config received", func(t *testing.T) {
		s := status("cam", modulestatus.ModuleStateUnhealthy, "")
		s.ConsecutiveFailures = 1
		infos := moduleVersionInfos(nil, []config.Module{registry("cam", "1.0.0")}, []modulestatus.Status{s}, now)
		test.That(t, infos, test.ShouldHaveLength, 1)
		test.That(t, infos[0], test.ShouldResembleProto, &apppb.ModuleVersionInfo{
			ModuleId:            "viam:cam",
			ModuleName:          "cam",
			State:               robotpb.ModuleStatus_STATE_UNHEALTHY,
			ConsecutiveFailures: 1,
		})
	})

	t.Run("status without a module config is not reported", func(t *testing.T) {
		infos := moduleVersionInfos(
			nil, nil, []modulestatus.Status{status("cam", modulestatus.ModuleStateReady, "1.0.0")}, now,
		)
		test.That(t, infos, test.ShouldBeEmpty)
	})

	t.Run("module status is reported", func(t *testing.T) {
		s := status("cam", modulestatus.ModuleStateUnhealthy, "1.0.0")
		s.ConsecutiveFailures = 3
		s.ReadyCount = 4
		infos := moduleVersionInfos([]config.Module{registry("cam", "1.0.0")}, nil, []modulestatus.Status{s}, now)
		test.That(t, infos, test.ShouldHaveLength, 1)
		test.That(t, infos[0], test.ShouldResembleProto, &apppb.ModuleVersionInfo{
			ModuleId:            "viam:cam",
			ModuleName:          "cam",
			State:               robotpb.ModuleStatus_STATE_UNHEALTHY,
			ConsecutiveFailures: 3,
			ReadyCount:          4,
		})
	})

	t.Run("update in flight reports the version that is still running", func(t *testing.T) {
		infos := moduleVersionInfos(
			[]config.Module{registry("cam", "1.0.0")},
			[]config.Module{registry("cam", "2.0.0")},
			[]modulestatus.Status{status("cam", modulestatus.ModuleStateReady, "1.0.0")},
			now,
		)
		test.That(t, infos, test.ShouldHaveLength, 1)
		test.That(t, infos[0].RunningVersion, test.ShouldEqual, "1.0.0")
	})

	t.Run("local modules and local path reloads are reported", func(t *testing.T) {
		infos := moduleVersionInfos(
			[]config.Module{
				{Name: "local", Type: config.ModuleTypeLocal, ExePath: "/bin/local", PackageVersion: localVersion},
				{Name: "reloaded", Type: config.ModuleTypeLocal, ModuleID: "viam:reloaded", PackageVersion: localVersion},
				registry("cam", "1.0.0"),
			},
			nil,
			[]modulestatus.Status{
				status("local", modulestatus.ModuleStateReady, localVersion),
				status("reloaded", modulestatus.ModuleStateReady, localVersion),
				status("cam", modulestatus.ModuleStateReady, "1.0.0"),
			},
			now,
		)
		test.That(t, infos, test.ShouldHaveLength, 3)
		test.That(t, infos[0].ModuleId, test.ShouldEqual, "viam:cam")
		test.That(t, infos[1], test.ShouldResembleProto, &apppb.ModuleVersionInfo{
			ModuleName:     "local",
			RunningVersion: localVersion,
			RunningFor:     durationpb.New(time.Hour),
			State:          robotpb.ModuleStatus_STATE_READY,
		})
		test.That(t, infos[2].ModuleId, test.ShouldEqual, "viam:reloaded")
		test.That(t, infos[2].RunningVersion, test.ShouldEqual, localVersion)
	})

	t.Run("cloud reload builds report their reload version", func(t *testing.T) {
		for _, version := range []string{
			"reload-part-123-1700000000",
			"reload-source-part-123-1700000000",
		} {
			infos := moduleVersionInfos(
				[]config.Module{registry("cam", version)},
				nil,
				[]modulestatus.Status{status("cam", modulestatus.ModuleStateReady, version)},
				now,
			)
			test.That(t, infos, test.ShouldHaveLength, 1)
			test.That(t, infos[0], test.ShouldResembleProto, &apppb.ModuleVersionInfo{
				ModuleId:       "viam:cam",
				ModuleName:     "cam",
				RunningVersion: version,
				RunningFor:     durationpb.New(time.Hour),
				State:          robotpb.ModuleStatus_STATE_READY,
			})
		}
	})
}

func TestModuleStatusVersionRegistry(t *testing.T) {
	ctx := context.Background()
	origDotDir := rutils.ViamDotDir
	rutils.ViamDotDir = t.TempDir()
	t.Cleanup(func() { rutils.ViamDotDir = origDotDir })

	exe, err := os.ReadFile(rtestutils.BuildTempModule(t, "module/testmodule"))
	test.That(t, err, test.ShouldBeNil)
	// The no-op package manager doesn't download, so stage each version's package directory.
	pkg := func(version string) config.PackageConfig {
		return config.PackageConfig{Name: "m_org_test", Package: "org/test", Version: version, Type: config.PackageTypeModule}
	}
	mod := func(version string) config.Module {
		p := pkg(version)
		exePath := filepath.Join(p.LocalDataDirectory(config.DefaultPackagesDir()), "bin", "run")
		test.That(t, os.MkdirAll(filepath.Dir(exePath), 0o700), test.ShouldBeNil)
		test.That(t, os.WriteFile(exePath, exe, 0o700), test.ShouldBeNil)
		return config.Module{Name: "org_test", ModuleID: "org:test", Type: config.ModuleTypeRegistry, ExePath: exePath}
	}

	model, allowed := registerToggleMaintenanceSensor(t)
	maintSensor := resource.Config{Name: "maint", API: sensor.API, Model: model}
	cfg := func(version string) *config.Config {
		return &config.Config{
			Modules:           []config.Module{mod(version)},
			Packages:          []config.PackageConfig{pkg(version)},
			Components:        []resource.Config{maintSensor},
			MaintenanceConfig: &config.MaintenanceConfig{SensorName: "rdk:component:sensor/maint", MaintenanceAllowedKey: "allowed"},
		}
	}
	r := setupLocalRobot(t, ctx, cfg("1.0.0"), logging.NewInMemoryLogger(t))
	versionOf := func() string {
		t.Helper()
		mStatus, err := r.MachineStatus(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, mStatus.Modules, test.ShouldHaveLength, 1)
		test.That(t, mStatus.Modules[0].State, test.ShouldEqual, modulestatus.ModuleStateReady)
		return mStatus.Modules[0].Version
	}

	test.That(t, versionOf(), test.ShouldEqual, "1.0.0")

	test.That(t, r.RestartModule(ctx, robot.RestartModuleRequest{ModuleName: "org_test"}), test.ShouldBeNil)
	test.That(t, versionOf(), test.ShouldEqual, "1.0.0")

	allowed.Store(false)
	r.Reconfigure(ctx, cfg("2.0.0"))
	test.That(t, versionOf(), test.ShouldEqual, "1.0.0")

	allowed.Store(true)
	r.Reconfigure(ctx, cfg("2.0.0"))
	test.That(t, versionOf(), test.ShouldEqual, "2.0.0")
}
