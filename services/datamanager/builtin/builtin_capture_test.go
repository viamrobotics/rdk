package builtin

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/golang/geo/r3"
	v1 "go.viam.com/api/app/datasync/v1"
	"go.viam.com/test"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/gantry"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/datamanager/builtin/capture"
	datasync "go.viam.com/rdk/services/datamanager/builtin/sync"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
)

func TestDataCaptureEnabled(t *testing.T) {
	tests := []struct {
		name                          string
		initialServiceDisableStatus   bool
		newServiceDisableStatus       bool
		initialCollectorDisableStatus bool
		newCollectorDisableStatus     bool
		remoteCollector               bool
	}{
		{
			name:                          "data capture service disabled, should capture nothing",
			initialServiceDisableStatus:   true,
			newServiceDisableStatus:       true,
			initialCollectorDisableStatus: true,
			newCollectorDisableStatus:     true,
		},
		{
			name:                          "data capture service enabled and a configured collector, should capture data",
			initialServiceDisableStatus:   false,
			newServiceDisableStatus:       false,
			initialCollectorDisableStatus: false,
			newCollectorDisableStatus:     false,
		},

		{
			name:                          "disabling data capture service should cause all data capture to stop",
			initialServiceDisableStatus:   false,
			newServiceDisableStatus:       true,
			initialCollectorDisableStatus: false,
			newCollectorDisableStatus:     false,
		},
		{
			name:                          "enabling data capture should cause all enabled collectors to start capturing data",
			initialServiceDisableStatus:   true,
			newServiceDisableStatus:       false,
			initialCollectorDisableStatus: false,
			newCollectorDisableStatus:     false,
		},
		{
			name:                          "enabling a collector should not trigger data capture if the service is disabled",
			initialServiceDisableStatus:   true,
			newServiceDisableStatus:       true,
			initialCollectorDisableStatus: true,
			newCollectorDisableStatus:     false,
		},
		{
			name:                          "disabling an individual collector should stop it",
			initialServiceDisableStatus:   false,
			newServiceDisableStatus:       false,
			initialCollectorDisableStatus: false,
			newCollectorDisableStatus:     true,
		},
		{
			name:                          "enabling an individual collector should start it",
			initialServiceDisableStatus:   false,
			newServiceDisableStatus:       false,
			initialCollectorDisableStatus: true,
			newCollectorDisableStatus:     false,
		},
		{
			name:            "capture should work for remotes too",
			remoteCollector: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger := logging.NewTestLogger(t)
			// Set up capture directories.
			initCaptureDir := t.TempDir()
			updatedCaptureDir := t.TempDir()

			// Set up robot config.
			var config resource.Config
			var deps resource.Dependencies
			var r *inject.Robot

			switch {
			case tc.remoteCollector:
				injectedRemoteArm := &inject.Arm{}
				injectedRemoteArm.EndPositionFunc = func(ctx context.Context, extra map[string]interface{}) (spatialmath.Pose, error) {
					return spatialmath.NewZeroPose(), nil
				}
				r = setupRobot(nil, map[resource.Name]resource.Resource{
					arm.Named("arm1"): &inject.Arm{
						EndPositionFunc: func(
							ctx context.Context,
							extra map[string]interface{},
						) (spatialmath.Pose, error) {
							return spatialmath.NewZeroPose(), nil
						},
					},
					arm.Named("remoteArm"): injectedRemoteArm,
				})
				config, deps = setupConfig(t, r, remoteCollectorConfigPath)
			case tc.initialCollectorDisableStatus:
				r = setupRobot(nil, map[resource.Name]resource.Resource{
					arm.Named("arm1"): &inject.Arm{
						EndPositionFunc: func(
							ctx context.Context,
							extra map[string]interface{},
						) (spatialmath.Pose, error) {
							return spatialmath.NewZeroPose(), nil
						},
					},
				})
				config, deps = setupConfig(t, r, disabledTabularCollectorConfigPath)
			default:
				r = setupRobot(nil, map[resource.Name]resource.Resource{
					arm.Named("arm1"): &inject.Arm{
						EndPositionFunc: func(
							ctx context.Context,
							extra map[string]interface{},
						) (spatialmath.Pose, error) {
							return spatialmath.NewZeroPose(), nil
						},
					},
				})
				config, deps = setupConfig(t, r, enabledTabularCollectorConfigPath)
			}
			c := config.ConvertedAttributes.(*Config)
			// further set up service config.
			c.CaptureDir = initCaptureDir
			c.CaptureDisabled = tc.initialServiceDisableStatus
			c.ScheduledSyncDisabled = true
			// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
			// and we can confidently read the capture file without it's contents being modified by the collector
			c.MaximumCaptureFileSizeBytes = 1

			// Build and start data manager.
			b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			defer func() { test.That(t, b.Close(context.Background()), test.ShouldBeNil) }()

			logger.Warnf("calling waitForCaptureFilesToExceedNFiles with dir: %s", initCaptureDir)
			if !tc.initialServiceDisableStatus && !tc.initialCollectorDisableStatus {
				waitForCaptureFilesToExceedNFiles(initCaptureDir, 0, logger)
				testFilesContainSensorData(t, initCaptureDir)
			} else {
				initialCaptureFiles := getAllFileInfos(initCaptureDir)
				test.That(t, len(initialCaptureFiles), test.ShouldEqual, 0)
			}

			// Set up updated robot config.
			var updatedConfig resource.Config
			if tc.newCollectorDisableStatus {
				updatedConfig, deps = setupConfig(t, r, disabledTabularCollectorConfigPath)
			} else {
				updatedConfig, deps = setupConfig(t, r, enabledTabularCollectorConfigPath)
			}
			c2 := updatedConfig.ConvertedAttributes.(*Config)

			// further set up updated service config.
			c2.CaptureDisabled = tc.newServiceDisableStatus
			c2.ScheduledSyncDisabled = true
			c2.CaptureDir = updatedCaptureDir
			// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
			// and we can confidently read the capture file without it's contents being modified by the collector
			c2.MaximumCaptureFileSizeBytes = 1

			// Update to new config and let it run for a bit.
			err = b.(resource.BuiltInResource).BuiltInReconfigure(context.Background(), deps, updatedConfig)
			test.That(t, err, test.ShouldBeNil)
			oldCaptureDirFiles := getAllFileInfos(initCaptureDir)

			if !tc.newServiceDisableStatus && !tc.newCollectorDisableStatus {
				waitForCaptureFilesToExceedNFiles(updatedCaptureDir, 0, logger)
				testFilesContainSensorData(t, updatedCaptureDir)
			} else {
				updatedCaptureFiles := getAllFileInfos(updatedCaptureDir)
				test.That(t, len(updatedCaptureFiles), test.ShouldEqual, 0)
				oldCaptureDirFilesAfterWait := getAllFileInfos(initCaptureDir)
				test.That(t, len(oldCaptureDirFilesAfterWait), test.ShouldEqual, len(oldCaptureDirFiles))
				for i := range oldCaptureDirFiles {
					test.That(t, oldCaptureDirFiles[i].Size(), test.ShouldEqual, oldCaptureDirFilesAfterWait[i].Size())
				}
			}
		})
	}
}

func TestReconfigureResource(t *testing.T) {
	logger := logging.NewTestLogger(t)
	captureDir := t.TempDir()

	// Set up robot config.
	r := setupRobot(nil, map[resource.Name]resource.Resource{
		arm.Named("arm1"): &inject.Arm{
			EndPositionFunc: func(
				ctx context.Context,
				extra map[string]interface{},
			) (spatialmath.Pose, error) {
				return spatialmath.NewZeroPose(), nil
			},
		},
	})
	config, deps := setupConfig(t, r, enabledTabularCollectorConfigPath)
	c := config.ConvertedAttributes.(*Config)
	c.CaptureDisabled = false
	c.ScheduledSyncDisabled = true
	c.CaptureDir = captureDir
	// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
	// and we can confidently read the capture file without it's contents being modified by the collector
	c.MaximumCaptureFileSizeBytes = 1

	// Build and start data manager.
	b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		test.That(t, b.Close(context.Background()), test.ShouldBeNil)
	}()

	waitForCaptureFilesToExceedNFiles(captureDir, 0, logger)
	testFilesContainSensorData(t, captureDir)

	// Change the resource named arm1 to show that the data manager recognizes that the collector has changed with no other config changes.
	r2 := setupRobot(nil, map[resource.Name]resource.Resource{
		arm.Named("arm1"): &inject.Arm{
			EndPositionFunc: func(
				ctx context.Context,
				extra map[string]interface{},
			) (spatialmath.Pose, error) {
				return spatialmath.NewPoseFromPoint(r3.Vector{X: 888, Y: 888, Z: 888}), nil
			},
		},
	})
	_, deps2 := setupConfig(t, r2, enabledTabularCollectorConfigPath)

	err = b.(resource.BuiltInResource).BuiltInReconfigure(context.Background(), deps2, config)
	test.That(t, err, test.ShouldBeNil)

	// wait for all the files on disk to
	waitForCaptureFilesToExceedNFiles(captureDir, len(getAllFileInfos(captureDir)), logger)
	testFilesContainSensorData(t, captureDir)

	// Test that sensor data is captured from the new collector.
	var (
		captureDataHasZeroReadings    bool
		captureDataHasNonZeroReadings bool
	)

	for _, fp := range getAllFilePaths(captureDir) {
		// ignore in progress files
		if filepath.Ext(fp) == data.InProgressCaptureFileExt {
			continue
		}
		initialData, err := data.SensorDataFromCaptureFilePath(fp)
		test.That(t, err, test.ShouldBeNil)
		for _, d := range initialData {
			// Each resource's mocked capture method outputs a different value.
			// Assert that we see the expected data captured by the initial arm1 resource.
			pose := d.GetStruct().GetFields()["pose"].GetStructValue().GetFields()
			if pose["x"].GetNumberValue() == 0 && pose["y"].GetNumberValue() == 0 && pose["z"].GetNumberValue() == 0 {
				captureDataHasZeroReadings = true
			}

			if pose["x"].GetNumberValue() == 888 && pose["y"].GetNumberValue() == 888 && pose["z"].GetNumberValue() == 888 {
				captureDataHasNonZeroReadings = true
			}
		}
	}

	// Assert that both the sensor data from the first instance of `arm1` was captured as well as data from the second instance
	test.That(t, captureDataHasZeroReadings, test.ShouldBeTrue)
	test.That(t, captureDataHasNonZeroReadings, test.ShouldBeTrue)
}

func TestClockSource(t *testing.T) {
	t.Run("capture runs on the clock source's simulated time", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		captureDir := t.TempDir()

		// The wall clock stands still, so any time that moves is the simulation's.
		wallStarted := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
		mockClock := clock.NewMock()
		mockClock.Set(wallStarted)
		prevClock := clk
		clk = mockClock
		t.Cleanup(func() { clk = prevClock })

		// A simulation that reaches any time it is asked to pause at right away.
		const simStarted = 3210 * time.Millisecond
		var simMu sync.Mutex
		simTime := simStarted
		world := inject.NewGenericComponent("world")
		world.DoFunc = func(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
			simMu.Lock()
			defer simMu.Unlock()
			if cmd[capture.SimCommandKey] == capture.PauseAtSimTimeCommand {
				target := time.Duration(math.Round(cmd[capture.SimTimeKey].(float64) * float64(time.Second)))
				simTime = max(simTime, target)
			}
			return map[string]interface{}{capture.SimTimeKey: simTime.Seconds(), capture.PausedKey: true}, nil
		}

		positions := func(context.Context, map[string]interface{}) ([]float64, error) {
			return []float64{1, 2, 3}, nil
		}
		r := setupRobot(nil, map[resource.Name]resource.Resource{
			generic.Named("world"): world,
			arm.Named("arm1"): &inject.Arm{
				// The pose carries the simulated time it was read at.
				EndPositionFunc: func(context.Context, map[string]interface{}) (spatialmath.Pose, error) {
					simMu.Lock()
					defer simMu.Unlock()
					return spatialmath.NewPoseFromPoint(r3.Vector{X: float64(simTime.Milliseconds())}), nil
				},
				JointPositionsFunc: func(context.Context, map[string]interface{}) ([]referenceframe.Input, error) {
					return []referenceframe.Input{1.0, 2.0, 3.0, 4.0}, nil
				},
				KinematicsFunc: func(context.Context) (referenceframe.Model, error) {
					return nil, errors.New("KinematicsFunc unimplemented")
				},
			},
			gantry.Named("gantry1"): &inject.Gantry{PositionFunc: positions, LengthsFunc: positions},
		})
		config, deps := setupConfig(t, r, enabledTabularManyCollectorsConfigPath)
		c := config.ConvertedAttributes.(*Config)
		c.ScheduledSyncDisabled = true
		c.CaptureDir = captureDir
		// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
		c.MaximumCaptureFileSizeBytes = 1
		c.ClockSource = "world"

		b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
		test.That(t, err, test.ShouldBeNil)
		waitForCaptureFilesToExceedNFiles(captureDir, 100, logger)
		test.That(t, b.Close(context.Background()), test.ShouldBeNil)

		simTimesByCollector := map[string][]time.Duration{}
		for _, fp := range getAllFilePaths(captureDir) {
			if filepath.Ext(fp) == data.InProgressCaptureFileExt {
				continue
			}
			readings, err := data.SensorDataFromCaptureFilePath(fp)
			test.That(t, err, test.ShouldBeNil)
			for _, reading := range readings {
				md := reading.GetMetadata()
				test.That(t, md.GetTimeRequested().AsTime(), test.ShouldEqual, md.GetTimeReceived().AsTime())
				simAt := md.GetTimeReceived().AsTime().Sub(wallStarted) + simStarted
				simTimesByCollector[filepath.Dir(fp)] = append(simTimesByCollector[filepath.Dir(fp)], simAt)
				if pose, ok := reading.GetStruct().GetFields()["pose"]; ok {
					readAtMs := pose.GetStructValue().GetFields()["x"].GetNumberValue()
					test.That(t, readAtMs, test.ShouldEqual, float64(simAt.Milliseconds()))
				}
			}
		}

		// Every collector captures at 100Hz: a reading every 10ms of simulated time, at
		// instants the collectors share.
		interval := data.GetDurationFromHz(100)
		test.That(t, len(simTimesByCollector), test.ShouldEqual, 4)
		for _, simTimes := range simTimesByCollector {
			slices.Sort(simTimes)
			test.That(t, simTimes[0]%interval, test.ShouldEqual, 0)
			for i := 1; i < len(simTimes); i++ {
				test.That(t, simTimes[i]-simTimes[i-1], test.ShouldEqual, interval)
			}
		}
	})

	t.Run("nothing is captured while the clock source is missing", func(t *testing.T) {
		captureDir := t.TempDir()
		r := setupRobot(nil, map[resource.Name]resource.Resource{
			arm.Named("arm1"): &inject.Arm{
				EndPositionFunc: func(context.Context, map[string]interface{}) (spatialmath.Pose, error) {
					return spatialmath.NewZeroPose(), nil
				},
			},
		})
		config, deps := setupConfig(t, r, enabledTabularCollectorConfigPath)
		c := config.ConvertedAttributes.(*Config)
		c.ScheduledSyncDisabled = true
		c.CaptureDir = captureDir
		c.ClockSource = "world"

		b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logging.NewTestLogger(t))
		test.That(t, err, test.ShouldBeNil)
		defer func() {
			test.That(t, b.Close(context.Background()), test.ShouldBeNil)
		}()

		// On the wall clock this collector would have written a reading every 10ms.
		time.Sleep(100 * time.Millisecond)
		test.That(t, getAllFileInfos(captureDir), test.ShouldBeEmpty)
	})
}

func getSensorData(dir string) ([]*v1.SensorData, error) {
	var sd []*v1.SensorData
	filePaths := getAllFilePaths(dir)
	for _, path := range filePaths {
		if filepath.Ext(path) == data.InProgressCaptureFileExt {
			continue
		}
		d, err := data.SensorDataFromCaptureFilePath(path)
		if err != nil {
			return nil, err
		}
		sd = append(sd, d...)
	}
	return sd, nil
}

// testFilesContainSensorData verifies that the files in `dir` contain sensor data.
func testFilesContainSensorData(t *testing.T, dir string) {
	t.Helper()

	sd, err := getSensorData(dir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(sd), test.ShouldBeGreaterThan, 0)
	for _, d := range sd {
		test.That(t, d.GetStruct(), test.ShouldNotBeNil)
		test.That(t, d.GetMetadata(), test.ShouldNotBeNil)
	}
}

// waitForCaptureFilesToExceedNFiles returns once `captureDir` contains more than `n` files of at
// least `emptyFileBytesSize` bytes. This is not suitable for waiting for file deletion to happen.
func waitForCaptureFilesToExceedNFiles(captureDir string, n int, logger logging.Logger) {
	var diagnostics sync.Once
	start := time.Now()
	for {
		files := getAllFileInfos(captureDir)
		captureFiles := 0
		for idx := range files {
			if files[idx].Size() > int64(emptyFileBytesSize) && filepath.Ext(files[idx].Name()) == data.CompletedCaptureFileExt {
				// Every datamanager file has at least 90 bytes of metadata. Wait for that to be
				// observed before considering the file as "existing".
				captureFiles++
			}

			// We have N+1 files. No need to count any more.
			if captureFiles > n {
				return
			}
		}

		time.Sleep(10 * time.Millisecond)
		if time.Since(start) > 10*time.Second {
			diagnostics.Do(func() {
				logger.Infow("waitForCaptureFilesToEqualNFiles diagnostics after 10 seconds of waiting", "numFiles", len(files), "expectedFiles", n)
				for idx, file := range files {
					logger.Infow("File information", "idx", idx, "dir", captureDir, "name", file.Name(), "size", file.Size())
				}
			})
		}
	}
}

func TestOrphanedProgFilesRenamedOnStartupOnlyIntegration(t *testing.T) {
	logger := logging.NewTestLogger(t)
	captureDir := t.TempDir()
	orphanTime := processStartTime.Add(-time.Hour)

	// Simulate a crashed previous viam-server process: create a real capture file,
	// complete it (Close renames it to .capture), rename it back to .prog, and
	// backdate its mtime to before this process started.
	f, err := data.NewCaptureFile(captureDir, &v1.DataCaptureMetadata{Type: v1.DataType_DATA_TYPE_TABULAR_SENSOR})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, f.Close(), test.ShouldBeNil)
	orphanCapturePath := f.GetPath()
	orphanProgPath := strings.TrimSuffix(orphanCapturePath, data.CompletedCaptureFileExt) + data.InProgressCaptureFileExt
	test.That(t, os.Rename(orphanCapturePath, orphanProgPath), test.ShouldBeNil)
	test.That(t, os.Chtimes(orphanProgPath, orphanTime, orphanTime), test.ShouldBeNil)

	// Boot the data manager with capture enabled and scheduled sync disabled. The
	// default (large) max capture file size keeps the live collector's file in the
	// .prog state for the duration of the test.
	r := setupRobot(nil, map[resource.Name]resource.Resource{
		arm.Named("arm1"): &inject.Arm{
			EndPositionFunc: func(ctx context.Context, extra map[string]interface{}) (spatialmath.Pose, error) {
				return spatialmath.NewZeroPose(), nil
			},
		},
	})
	config, deps := setupConfig(t, r, enabledTabularCollectorConfigPath)
	c := config.ConvertedAttributes.(*Config)
	c.CaptureDir = captureDir
	c.ScheduledSyncDisabled = true

	b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, b.Close(context.Background()), test.ShouldBeNil) }()

	// The orphan is renamed asynchronously on startup; wait for it to complete.
	testutils.WaitForAssertionWithSleep(t, 10*time.Millisecond, 500, func(tb testing.TB) {
		tb.Helper()
		_, statErr := os.Stat(orphanProgPath)
		test.That(tb, os.IsNotExist(statErr), test.ShouldBeTrue)
		_, statErr = os.Stat(orphanCapturePath)
		test.That(tb, statErr, test.ShouldBeNil)
	})
	_, err = data.SensorDataFromCaptureFilePath(orphanCapturePath)
	test.That(t, err, test.ShouldBeNil)

	// Wait for the live collector to open its own .prog file.
	liveProgPath := waitForProgFileToExist(t, captureDir)

	// Seed another backdated orphan before reconfiguring. Even though its mtime
	// makes it eligible for renaming, the cleanup must not run again, proving the
	// once-per-instance gating independently of the mtime guard.
	lateOrphan := createTestFileModifiedAt(t, filepath.Join(captureDir, "late.prog"), orphanTime)

	// Reconfigure with an unchanged config: collectors are left running with their
	// .prog files open.
	err = b.(resource.BuiltInResource).BuiltInReconfigure(context.Background(), deps, config)
	test.That(t, err, test.ShouldBeNil)

	// The live collector's .prog file was not renamed out from under it, and the
	// late orphan was not touched either.
	testThatProgFileUntouched(t, liveProgPath)
	testThatProgFileUntouched(t, lateOrphan)

	// Capture is still healthy after the reconfigure: the live collector keeps
	// writing to its file.
	initialSize := fileSize(t, liveProgPath)
	testutils.WaitForAssertionWithSleep(t, 10*time.Millisecond, 1000, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, fileSize(tb, liveProgPath), test.ShouldBeGreaterThan, initialSize)
	})
}

// waitForProgFileToExist waits until a .prog file appears in dir and returns its path.
func waitForProgFileToExist(t *testing.T, dir string) string {
	t.Helper()
	var progPath string
	testutils.WaitForAssertionWithSleep(t, 10*time.Millisecond, 1000, func(tb testing.TB) {
		tb.Helper()
		var found bool
		for _, p := range getAllFilePaths(dir) {
			if filepath.Ext(p) == data.InProgressCaptureFileExt {
				progPath = p
				found = true
				break
			}
		}
		test.That(tb, found, test.ShouldBeTrue)
	})
	return progPath
}
