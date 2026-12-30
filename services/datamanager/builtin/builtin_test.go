package builtin

import (
	"cmp"
	"context"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/pkg/errors"
	"go.uber.org/zap/zapcore"
	v1 "go.viam.com/api/app/datasync/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"google.golang.org/grpc"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/gantry"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/internal/cloud"
	cloudinject "go.viam.com/rdk/internal/testutils/inject"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/rimage"
	"go.viam.com/rdk/services/datamanager"
	"go.viam.com/rdk/services/datamanager/builtin/capture"
	"go.viam.com/rdk/services/datamanager/builtin/shared"
	datasync "go.viam.com/rdk/services/datamanager/builtin/sync"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/utils"
)

var (
	// Robot config which specifies data manager service.
	enabledTabularCollectorConfigPath           = "services/datamanager/data/fake_robot_with_data_manager.json"
	enabledTabularManyCollectorsConfigPath      = "services/datamanager/data/fake_robot_with_many_collectors_data_manager.json"
	disabledTabularCollectorConfigPath          = "services/datamanager/data/fake_robot_with_disabled_collector.json"
	enabledBinaryCollectorConfigPath            = "services/datamanager/data/robot_with_cam_capture.json"
	infrequentCaptureTabularCollectorConfigPath = "services/datamanager/data/fake_robot_with_infrequent_capture.json"
	remoteCollectorConfigPath                   = "services/datamanager/data/fake_robot_with_remote_and_data_manager.json"
	emptyFileBytesSize                          = 90 // a "rounded down" size of leading metadata message
)

type pathologicalAssociatedConfig struct{}

func (p *pathologicalAssociatedConfig) Equals(resource.AssociatedConfig) bool                   { return false }
func (p *pathologicalAssociatedConfig) UpdateResourceNames(func(n resource.Name) resource.Name) {}
func (p *pathologicalAssociatedConfig) Link(conf *resource.Config)                              {}

func TestCollectorRegistry(t *testing.T) {
	rdkComponent := resource.APIType{Namespace: resource.APINamespace("rdk"), Name: "component"}
	rdkService := resource.APIType{Namespace: resource.APINamespace("rdk"), Name: "service"}
	methods := []data.MethodMetadata{
		{API: resource.API{Type: rdkComponent, SubtypeName: "arm"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "arm"}, MethodName: "EndPosition"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "arm"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "arm"}, MethodName: "JointPositions"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "audio_in"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "audio_in"}, MethodName: "GetAudio"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "audio_in"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "audio_out"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "base"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "base"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "board"}, MethodName: "Analogs"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "board"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "board"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "board"}, MethodName: "Gpios"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "button"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "button"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "camera"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "camera"}, MethodName: "GetImages"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "camera"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "camera"}, MethodName: "NextPointCloud"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "camera"}, MethodName: "ReadImage"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "encoder"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "encoder"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "encoder"}, MethodName: "TicksCount"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gantry"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gantry"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gantry"}, MethodName: "Lengths"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gantry"}, MethodName: "Position"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "generic"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "generic"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gripper"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gripper"}, MethodName: "GetPercentOpen"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gripper"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "gripper"}, MethodName: "IsHoldingSomething"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "input_controller"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "input_controller"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "motor"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "motor"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "motor"}, MethodName: "IsPowered"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "motor"}, MethodName: "Position"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "AngularVelocity"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "CompassHeading"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "LinearAcceleration"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "LinearVelocity"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "Orientation"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "Position"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "movement_sensor"}, MethodName: "Readings"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "pose_tracker"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "pose_tracker"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "power_sensor"}, MethodName: "Current"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "power_sensor"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "power_sensor"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "power_sensor"}, MethodName: "Power"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "power_sensor"}, MethodName: "Readings"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "power_sensor"}, MethodName: "Voltage"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "sensor"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "sensor"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "sensor"}, MethodName: "Readings"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "servo"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "servo"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "servo"}, MethodName: "Position"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "switch"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkComponent, SubtypeName: "switch"}, MethodName: "GetWorldPose"},
		{API: resource.API{Type: rdkService, SubtypeName: "base_remote_control"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkService, SubtypeName: "discovery"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkService, SubtypeName: "generic"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkService, SubtypeName: "navigation"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkService, SubtypeName: "shell"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkService, SubtypeName: "slam"}, MethodName: "DoCommand"},
		{API: resource.API{Type: rdkService, SubtypeName: "slam"}, MethodName: "PointCloudMap"},
		{API: resource.API{Type: rdkService, SubtypeName: "slam"}, MethodName: "Position"},
		{API: resource.API{Type: rdkService, SubtypeName: "vision"}, MethodName: "CaptureAllFromCamera"},
		{API: resource.API{Type: rdkService, SubtypeName: "vision"}, MethodName: "DoCommand"},
	}
	collectors := data.DumpRegisteredCollectors()
	test.That(t, len(collectors), test.ShouldEqual, len(methods))
	mds := slices.SortedFunc(maps.Keys(collectors), func(a, b data.MethodMetadata) int {
		return cmp.Compare(a.String(), b.String())
	})
	test.That(t, mds, test.ShouldResemble, methods)
}

func TestNew(t *testing.T) {
	logger := logging.NewTestLogger(t)

	t.Run("returns an error if called with a resource.Config that can't be converted into a builtin.*Config", func(t *testing.T) {
		ctx := context.Background()
		mockDeps := mockDeps(nil, nil)
		_, err := New(ctx, mockDeps, resource.Config{}, datasync.NoOpCloudClientConstructor, logger)

		expErr := errors.New("incorrect config type: NativeConfig expected *builtin.Config but got <nil>. " +
			"Make sure the config type registered to the resource matches the one passed into NativeConfig")
		test.That(t, err, test.ShouldBeError, expErr)
	})

	t.Run("when run in an untrusted environment", func(t *testing.T) {
		ctx, err := utils.WithTrustedEnvironment(context.Background(), false)
		test.That(t, err, test.ShouldBeNil)
		t.Run("returns successfully if config uses the default capture dir", func(t *testing.T) {
			mockDeps := mockDeps(nil, nil)
			c := &Config{}
			test.That(t, c.getCaptureDir(logger), test.ShouldResemble, shared.ViamCaptureDotDir)
			b, err := New(
				ctx,
				mockDeps,
				resource.Config{ConvertedAttributes: c},
				datasync.NoOpCloudClientConstructor,
				logger,
			)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, b, test.ShouldNotBeNil)
			test.That(t, b.Close(context.Background()), test.ShouldBeNil)
		})

		t.Run("returns an error if booted in an untrusted environment with a non default capture_dir", func(t *testing.T) {
			config := resource.Config{ConvertedAttributes: &Config{CaptureDir: "/tmp/sth/else"}}
			_, err = New(ctx, nil, config, datasync.NoOpCloudClientConstructor, logger)
			test.That(t, err, test.ShouldBeError, ErrCaptureDirectoryConfigurationDisabled)
		})
	})

	t.Run("returns an error if deps don't contain the internal cloud service", func(t *testing.T) {
		ctx := context.Background()
		_, err := New(
			ctx,
			resource.Dependencies{},
			resource.Config{ConvertedAttributes: &Config{}}, datasync.NoOpCloudClientConstructor, logger,
		)
		errExp := errors.New("Resource missing from dependencies. " +
			"Resource: " + cloud.InternalServiceName.String())
		test.That(t, err, test.ShouldBeError, errExp)
	})

	t.Run("returns an error if any of the config.AssociatedAttributes "+
		"can't be converted into a *datamanager.AssociatedConfig", func(t *testing.T) {
		ctx := context.Background()
		aa := map[resource.Name]resource.AssociatedConfig{arm.Named("arm1"): &pathologicalAssociatedConfig{}}
		config := resource.Config{ConvertedAttributes: &Config{}, AssociatedAttributes: aa}
		deps := mockDeps(nil, resource.Dependencies{arm.Named("arm1"): &inject.Arm{}})
		_, err := New(ctx, deps, config, datasync.NoOpCloudClientConstructor, logger)
		test.That(t, err, test.ShouldBeError, errors.New("expected *datamanager.AssociatedConfig but got *builtin.pathologicalAssociatedConfig"))
	})

	t.Run("otherwise returns a new builtin and no error", func(t *testing.T) {
		ctx := context.Background()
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
		b, err := New(ctx, deps, config, datasync.NoOpCloudClientConstructor, logger)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, b, test.ShouldNotBeNil)
		test.That(t, b.Close(context.Background()), test.ShouldBeNil)
	})
}

func TestReconfigure(t *testing.T) {
	logger := logging.NewTestLogger(t)
	b, closeFunc := builtinWithEmptyConfig(t, logger)
	defer closeFunc()

	t.Run("returns an error if called with a resource.Config that can't be converted into a builtin.*Config", func(t *testing.T) {
		ctx := context.Background()
		err := b.(resource.BuiltInResource).BuiltInReconfigure(ctx, mockDeps(nil, nil), resource.Config{})
		expErr := errors.New("incorrect config type: NativeConfig expected *builtin.Config but got <nil>. " +
			"Make sure the config type registered to the resource matches the one passed into NativeConfig")
		test.That(t, err, test.ShouldBeError, expErr)
	})

	t.Run("when run in an untrusted environment", func(t *testing.T) {
		ctx, err := utils.WithTrustedEnvironment(context.Background(), false)
		test.That(t, err, test.ShouldBeNil)
		t.Run("returns successfully if config uses the default capture dir", func(t *testing.T) {
			mockDeps := mockDeps(nil, nil)
			c := &Config{}
			test.That(t, c.getCaptureDir(logger), test.ShouldResemble, shared.ViamCaptureDotDir)
			err := b.(resource.BuiltInResource).BuiltInReconfigure(ctx, mockDeps, resource.Config{ConvertedAttributes: c})
			test.That(t, err, test.ShouldBeNil)
		})

		t.Run("returns an error if booted in an untrusted environment with a non default capture_dir", func(t *testing.T) {
			config := resource.Config{ConvertedAttributes: &Config{CaptureDir: "/tmp/sth/else"}}
			err := b.(resource.BuiltInResource).BuiltInReconfigure(ctx, nil, config)
			test.That(t, err, test.ShouldBeError, ErrCaptureDirectoryConfigurationDisabled)
		})
	})

	t.Run("returns an error if deps don't contain the internal cloud service", func(t *testing.T) {
		ctx := context.Background()
		deps := resource.Dependencies{}
		config := resource.Config{ConvertedAttributes: &Config{}}
		err := b.(resource.BuiltInResource).BuiltInReconfigure(ctx, deps, config)
		errExp := errors.New("Resource missing from dependencies. Resource: " +
			cloud.InternalServiceName.String())
		test.That(t, err, test.ShouldBeError, errExp)
	})

	t.Run("returns an error if any of the config.AssociatedAttributes can't"+
		" be converted into a *datamanager.AssociatedConfig", func(t *testing.T) {
		ctx := context.Background()
		aa := map[resource.Name]resource.AssociatedConfig{arm.Named("arm1"): &pathologicalAssociatedConfig{}}
		config := resource.Config{ConvertedAttributes: &Config{}, AssociatedAttributes: aa}
		deps := mockDeps(nil, resource.Dependencies{arm.Named("arm1"): &inject.Arm{}})
		err := b.(resource.BuiltInResource).BuiltInReconfigure(ctx, deps, config)
		test.That(t, err, test.ShouldBeError, errors.New("expected *datamanager.AssociatedConfig but got *builtin.pathologicalAssociatedConfig"))
	})

	t.Run("otherwise succeeds", func(t *testing.T) {
		ctx := context.Background()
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
		err := b.(resource.BuiltInResource).BuiltInReconfigure(ctx, deps, config)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, b, test.ShouldNotBeNil)
		test.That(t, b.Close(context.Background()), test.ShouldBeNil)
	})
}

func TestFileDeletion(t *testing.T) {
	logger := logging.NewTestLogger(t)
	mockClock := clock.NewMock()

	prevClock := clk
	clk = mockClock

	tempDir := t.TempDir()
	ctx := context.Background()

	t.Cleanup(func() {
		clk = prevClock
	})

	r := setupRobot(nil, map[resource.Name]resource.Resource{
		arm.Named("arm1"): &inject.Arm{
			EndPositionFunc: func(
				ctx context.Context,
				extra map[string]interface{},
			) (spatialmath.Pose, error) {
				return spatialmath.NewZeroPose(), nil
			},
			JointPositionsFunc: func(
				ctx context.Context,
				extra map[string]interface{},
			) ([]referenceframe.Input, error) {
				return []referenceframe.Input{1.0, 2.0, 3.0, 4.0}, nil
			},
			KinematicsFunc: func(ctx context.Context) (referenceframe.Model, error) {
				return nil, errors.New("KinematicsFunc unimplemented")
			},
		},
		gantry.Named("gantry1"): &inject.Gantry{
			PositionFunc: func(
				ctx context.Context,
				extra map[string]interface{},
			) ([]float64, error) {
				return []float64{1, 2, 3}, nil
			},
			LengthsFunc: func(
				ctx context.Context,
				extra map[string]interface{},
			) ([]float64, error) {
				return []float64{1, 2, 3}, nil
			},
		},
	})
	config, deps := setupConfig(t, r, enabledTabularManyCollectorsConfigPath)
	timeoutCtx, timeout := context.WithTimeout(ctx, time.Second*5)
	defer timeout()
	// create sync clock so we can control when a single iteration of file deltion happens
	c := config.ConvertedAttributes.(*Config)
	c.CaptureDir = tempDir
	// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
	// and we can confidently read the capture file without it's contents being modified by the collector
	c.MaximumCaptureFileSizeBytes = 1
	c.DiskUsageDeletionThreshold = math.SmallestNonzeroFloat64
	c.CaptureDirDeletionThreshold = math.SmallestNonzeroFloat64
	bSvc, err := New(ctx, deps, config, datasync.NoOpCloudClientConstructor, logger)
	test.That(t, err, test.ShouldBeNil)
	b := bSvc.(*builtIn)
	defer b.Close(context.Background())
	// advance the clock so that the collectors can start
	mockClock.Add(data.GetDurationFromHz(100))

	// Wait for every collector to capture before closing capture. A collector opens its in
	// progress file in the same call that writes its first reading into it, so one in progress
	// file per collector means they have all captured. Closing any earlier discards the readings
	// still in flight, leaving fewer than 4 capture files no matter how long we wait for them.
	test.That(t, waitForInProgressCaptureFilesToEqualNFiles(timeoutCtx, tempDir, 4, logger), test.ShouldBeNil)

	// flush and close collectors to ensure we have exactly 4 files
	// close capture to stop it from writing more files
	b.capture.Close(ctx)

	// number of capture files is based on the number of unique
	// collectors in the robot config used in this test
	test.That(t, waitForCaptureFilesToEqualNFiles(timeoutCtx, tempDir, 4, logger), test.ShouldBeNil)

	filesInfos := getAllFilePaths(tempDir)
	test.That(t, len(filesInfos), test.ShouldEqual, 4)
	t.Log("before")
	for _, f := range filesInfos {
		t.Log(f)
	}
	// since we've written 4 files and hit the threshold, we expect
	// the first to be deleted
	expectedDeletedFile := filesInfos[0]

	// run forward by the CheckDeleteExcessFilesInterval to delete any files
	mockClock.Add(datasync.CheckDeleteExcessFilesInterval)
	test.That(t, waitForCaptureFilesToEqualNFiles(timeoutCtx, tempDir, 3, logger), test.ShouldBeNil)
	newFiles := getAllFilePaths(tempDir)

	t.Log("after")
	for _, fn := range newFiles {
		t.Log(fn)
	}
	test.That(t, len(newFiles), test.ShouldEqual, 3)
	test.That(t, newFiles, test.ShouldNotContain, expectedDeletedFile)
}

func TestSync(t *testing.T) {
	logger := logging.NewTestLogger(t)
	tests := []struct {
		name                 string
		dataType             v1.DataType
		failTransiently      bool
		connStateConstructor func(rpc.ClientConn) rpc.ClientConn
		cloudConnectionErr   error
	}{
		{
			name:                 "manual sync should return success and enqueue captured tabular data to be synced if got ready cloud connection",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			connStateConstructor: NoOpClientConnReady,
			cloudConnectionErr:   nil,
		},
		{
			name:                 "manual sync should return success and enqueue captured binary data to be synced if got ready cloud connection",
			dataType:             v1.DataType_DATA_TYPE_BINARY_SENSOR,
			connStateConstructor: NoOpClientConnReady,
			cloudConnectionErr:   nil,
		},
		{
			name: "manual sync should return success and enqueue captured tabular " +
				"data to be synced if transient errors are encountered",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			failTransiently:      true,
			connStateConstructor: NoOpClientConnReady,
			cloudConnectionErr:   nil,
		},
		{
			name: "manual sync should return success and enqueue captured binary data to be " +
				"synced if transient errors are encountered",
			dataType:             v1.DataType_DATA_TYPE_BINARY_SENSOR,
			failTransiently:      true,
			connStateConstructor: NoOpClientConnReady,
			cloudConnectionErr:   nil,
		},
		{
			name:               "manual sync should return an error and leave captured tabular data on disk if unable to get cloud connection",
			dataType:           v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:               "manual sync should return an error and leave captured binary data on disk if unable to get cloud connection",
			dataType:           v1.DataType_DATA_TYPE_BINARY_SENSOR,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name: "manual sync should return an success and leave captured tabular data on " +
				"disk if cloud connection was created but is currently not ready",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			connStateConstructor: noOpClientConnError,
			cloudConnectionErr:   nil,
		},
		{
			name: "manual sync should return an success and leave captured binary data on " +
				"disk if cloud connection was created but is currently not ready",
			dataType:             v1.DataType_DATA_TYPE_BINARY_SENSOR,
			connStateConstructor: noOpClientConnError,
			cloudConnectionErr:   nil,
		},
	}

	initialWaitTimeMillis := datasync.InitialWaitTimeMillis
	retryExponentialFactor := datasync.RetryExponentialFactor
	t.Cleanup(func() {
		datasync.InitialWaitTimeMillis = initialWaitTimeMillis
		datasync.RetryExponentialFactor = retryExponentialFactor
	})
	datasync.InitialWaitTimeMillis = 50
	datasync.RetryExponentialFactor = 1

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			// Set up data manager.
			imgPng := newImgPng(t)
			var config resource.Config
			var deps resource.Dependencies
			captureInterval := time.Millisecond * 10
			r := setupRobot(tc.cloudConnectionErr, map[resource.Name]resource.Resource{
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

			if tc.dataType == v1.DataType_DATA_TYPE_BINARY_SENSOR {
				r = setupRobot(tc.cloudConnectionErr, map[resource.Name]resource.Resource{
					camera.Named("c1"): &inject.Camera{
						ImagesFunc: func(
							ctx context.Context,
							filterSourceNames []string,
							extra map[string]interface{},
						) ([]camera.NamedImage, resource.ResponseMetadata, error) {
							outBytes, err := rimage.EncodeImage(ctx, imgPng, utils.MimeTypeJPEG)
							if err != nil {
								return nil, resource.ResponseMetadata{}, err
							}
							namedImg, err := camera.NamedImageFromBytes(outBytes, "", utils.MimeTypeJPEG, data.Annotations{})
							if err != nil {
								return nil, resource.ResponseMetadata{}, err
							}
							return []camera.NamedImage{namedImg}, resource.ResponseMetadata{CapturedAt: time.Now()}, nil
						},
					},
				})
				config, deps = setupConfig(t, r, enabledBinaryCollectorConfigPath)
			}

			injectedCloudConn := deps[cloud.InternalServiceName].(*cloudinject.CloudConnectionService)
			if tc.connStateConstructor != nil {
				injectedCloudConn.Conn = tc.connStateConstructor(NewNoOpClientConn())
			}
			// Set up service config with only capture enabled.
			c := config.ConvertedAttributes.(*Config)
			c.CaptureDisabled = false
			c.ScheduledSyncDisabled = true
			c.SyncIntervalMins = syncIntervalMins
			c.CaptureDir = tmpDir

			b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)

			time.Sleep(captureInterval * 20)
			err = b.Close(context.Background())
			test.That(t, err, test.ShouldBeNil)

			// Get all captured data.
			filePaths := getAllFilePaths(tmpDir)
			_, capturedData, err := getCapturedData(filePaths)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, len(capturedData), test.ShouldBeGreaterThan, 0)

			// Turn builtin back on with capture disabled. Collect uploads into an
			// unbounded slice (not a numFiles-sized channel) so neither a retry nor an
			// unexpected extra upload can block a send.
			var uploadMu sync.Mutex
			var uploadedReqs []*v1.DataCaptureUploadRequest

			recordUpload := func(in *v1.DataCaptureUploadRequest) {
				uploadMu.Lock()
				defer uploadMu.Unlock()
				uploadedReqs = append(uploadedReqs, in)
			}

			f := func(
				ctx context.Context,
				in *v1.DataCaptureUploadRequest,
				_ ...grpc.CallOption,
			) (*v1.DataCaptureUploadResponse, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				recordUpload(in)
				return &v1.DataCaptureUploadResponse{}, nil
			}

			// Each capture file maps to exactly one upload request here (tabular batches
			// the file; the binary collector emits one reading per file), and retries
			// re-send identical bytes, so the request is a stable per-file key.
			const failuresPerFile = 3
			var attemptMu sync.Mutex
			attempts := map[string]int{}
			if tc.failTransiently {
				f = func(
					ctx context.Context,
					in *v1.DataCaptureUploadRequest,
					_ ...grpc.CallOption,
				) (*v1.DataCaptureUploadResponse, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					// Fail each file's first failuresPerFile attempts, then let the next
					// retry succeed: exercises retry-until-success for every file without
					// depending on how many files the worker pool happens to have in flight.
					key := requestKey(in)
					attemptMu.Lock()
					attempts[key]++
					attempt := attempts[key]
					attemptMu.Unlock()
					if attempt <= failuresPerFile {
						return nil, errors.New("transient error")
					}
					recordUpload(in)
					return &v1.DataCaptureUploadResponse{}, nil
				}
			}

			dataSyncServiceClientConstructor := func(cc grpc.ClientConnInterface) v1.DataSyncServiceClient {
				return datasync.MockDataSyncServiceClient{
					DataCaptureUploadFunc: f,
				}
			}
			c.CaptureDisabled = true
			c.ScheduledSyncDisabled = true
			c.SyncIntervalMins = syncIntervalMins

			b2Svc, err := New(context.Background(), deps, config, dataSyncServiceClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			b2 := b2Svc.(*builtIn)

			if tc.cloudConnectionErr != nil {
				select {
				case <-time.After(time.Second):
				case <-b2.sync.CloudConnReady():
					t.Fatal("should not happen")
				}

				err = b2.Sync(context.Background(), nil)
				test.That(t, err, test.ShouldBeError, errors.New("not connected to the cloud"))
				err = b2.Close(context.Background())
				test.That(t, err, test.ShouldBeNil)

				// Validate that all previously captured data is still on disk
				_, capturedData2, err := getCapturedData(getAllFilePaths(tmpDir))
				test.That(t, err, test.ShouldBeNil)
				compareSensorData(t, tc.dataType, capturedData2, capturedData)
			} else {
				select {
				case <-time.After(time.Second):
					t.Fatal("timeout")
				case <-b2.sync.CloudConnReady():
				}

				test.That(t, b2.Sync(context.Background(), nil), test.ShouldBeNil)

				// Files are deleted only after a successful upload, so an empty capture
				// dir means everything synced. Generous ceiling trips only on a real hang.
				testutils.WaitForAssertionWithSleep(t, 20*time.Millisecond, 1000, func(tb testing.TB) {
					tb.Helper()
					test.That(tb, len(getAllFileInfos(tmpDir)), test.ShouldEqual, 0)
				})
				// Close joins all sync workers, making uploadedReqs/attempts safe to read.
				err = b2.Close(context.Background())
				test.That(t, err, test.ShouldBeNil)

				// Validate that all captured data was synced.
				uploadMu.Lock()
				syncedData := getUploadedData(uploadedReqs)
				if tc.failTransiently {
					// Every uploaded file must have exhausted its transient failures first.
					attemptMu.Lock()
					test.That(t, len(attempts), test.ShouldBeGreaterThan, 0)
					for _, req := range uploadedReqs {
						test.That(t, attempts[requestKey(req)], test.ShouldEqual, failuresPerFile+1)
					}
					attemptMu.Unlock()
				}
				uploadMu.Unlock()
				compareSensorData(t, tc.dataType, syncedData, capturedData)

				// After all uploads succeed, all files should be deleted.
				test.That(t, len(getAllFileInfos(tmpDir)), test.ShouldEqual, 0)
			}
		})
	}
}

func TestSyncSensorFromDeps(t *testing.T) {
	logger := logging.NewTestLogger(t)
	emptyDeps := mockDeps(nil, nil)
	t.Run("returns (syncSensor=nil, syncSensorEnabled=false) if name is empty", func(t *testing.T) {
		syncSensor, syncSensorEnabled := syncSensorFromDeps("", emptyDeps, logger)
		test.That(t, syncSensor, test.ShouldBeNil)
		test.That(t, syncSensorEnabled, test.ShouldBeFalse)
	})

	t.Run("returns (syncSensor=nil, syncSensorEnabled=true) if name is not found in deps", func(t *testing.T) {
		syncSensor, syncSensorEnabled := syncSensorFromDeps("not in deps", emptyDeps, logger)
		test.That(t, syncSensor, test.ShouldBeNil)
		test.That(t, syncSensorEnabled, test.ShouldBeTrue)
	})

	t.Run("returns (syncSensor=non nil, syncSensorEnabled=true) if name is ound in deps", func(t *testing.T) {
		sensor1 := &inject.Sensor{}
		deps := mockDeps(nil, resource.Dependencies{
			sensor.Named("sensor1"): sensor1,
		})
		syncSensor, syncSensorEnabled := syncSensorFromDeps("sensor1", deps, logger)
		test.That(t, syncSensor, test.ShouldResemble, sensor1)
		test.That(t, syncSensorEnabled, test.ShouldBeTrue)
	})
}

func TestLookupCollectorConfigsByResource(t *testing.T) {
	logger := logging.NewTestLogger(t)
	t.Run("returns an empty capture.CollectorConfigsByResource and nil error when called with an empty config", func(t *testing.T) {
		emptyDeps := mockDeps(nil, nil)
		config := resource.Config{ConvertedAttributes: &Config{}}
		collectorConfigsByResource, err := lookupCollectorConfigsByResource(emptyDeps, config, "/some/capture/dir/path", logger)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(collectorConfigsByResource), test.ShouldEqual, 0)
	})

	armName := arm.Named("arm1")
	arm1 := &inject.Arm{}
	cameraName := arm.Named("camrea1")
	camera1 := &inject.Camera{}
	depsWithoutCamera := mockDeps(nil, resource.Dependencies{
		armName: arm1,
	})
	depsWithCamera := mockDeps(nil, resource.Dependencies{
		armName:    arm1,
		cameraName: camera1,
	})

	t.Run("returns error when AssociatedAttributes of resource is not of type *datamanager.AssociatedConfig", func(t *testing.T) {
		config := resource.Config{
			ConvertedAttributes:  &Config{},
			AssociatedAttributes: map[resource.Name]resource.AssociatedConfig{armName: nil},
		}
		_, err := lookupCollectorConfigsByResource(depsWithoutCamera, config, "/some/capture/dir/path", logger)
		test.That(t, err, test.ShouldBeError, errors.New("expected *datamanager.AssociatedConfig but got <nil>"))
	})

	t.Run("does not add resources from AssociatedAttributwes which don't exist in deps", func(t *testing.T) {
		armCaptureMethods := []datamanager.DataCaptureConfig{
			{
				Name:               armName,
				Method:             "JointPositions",
				CaptureFrequencyHz: 1.0,
				AdditionalParams:   map[string]interface{}{"some": "params"},
			},
			{
				Name:               armName,
				Method:             "CurrentInputs",
				CaptureFrequencyHz: 2.0,
				AdditionalParams:   map[string]interface{}{"some_other": "params"},
			},
		}
		config := resource.Config{
			ConvertedAttributes: &Config{},
			AssociatedAttributes: map[resource.Name]resource.AssociatedConfig{
				armName: &datamanager.AssociatedConfig{
					CaptureMethods: armCaptureMethods,
				},
				cameraName: &datamanager.AssociatedConfig{
					CaptureMethods: []datamanager.DataCaptureConfig{
						{
							Name:               cameraName,
							Method:             "NextPointCloud",
							CaptureFrequencyHz: 3.0,
							AdditionalParams:   map[string]interface{}{"some additional": "params"},
						},
					},
				},
			},
		}
		captureDir := "/some/capture/dir/path"
		collectorConfigsByResource, err := lookupCollectorConfigsByResource(depsWithoutCamera, config, captureDir, logger)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(collectorConfigsByResource), test.ShouldEqual, 1)
		updatedArmCaptureMethods := []datamanager.DataCaptureConfig{}
		for _, acm := range armCaptureMethods {
			acm.CaptureDirectory = captureDir
			updatedArmCaptureMethods = append(updatedArmCaptureMethods, acm)
		}
		test.That(t, configsByResource(collectorConfigsByResource), test.ShouldResemble,
			map[resource.Resource][]datamanager.DataCaptureConfig{arm1: updatedArmCaptureMethods})
	})

	t.Run("adds the capture directory to the collector configs returned of all resources in deps", func(t *testing.T) {
		armCaptureMethods := []datamanager.DataCaptureConfig{
			{
				Name:               armName,
				Method:             "JointPositions",
				CaptureFrequencyHz: 1.0,
				AdditionalParams:   map[string]interface{}{"some": "params"},
			},
			{
				Name:               armName,
				Method:             "CurrentInputs",
				CaptureFrequencyHz: 2.0,
				AdditionalParams:   map[string]interface{}{"some_other": "params"},
			},
		}
		cameraCaptureMethods := []datamanager.DataCaptureConfig{
			{
				Name:               cameraName,
				Method:             "NextPointCloud",
				CaptureFrequencyHz: 3.0,
				AdditionalParams:   map[string]interface{}{"some additional": "params"},
			},
		}
		config := resource.Config{
			ConvertedAttributes: &Config{},
			AssociatedAttributes: map[resource.Name]resource.AssociatedConfig{
				armName: &datamanager.AssociatedConfig{
					CaptureMethods: armCaptureMethods,
				},
				cameraName: &datamanager.AssociatedConfig{
					CaptureMethods: cameraCaptureMethods,
				},
			},
		}
		captureDir := "/some/capture/dir/path"
		collectorConfigsByResource, err := lookupCollectorConfigsByResource(depsWithCamera, config, captureDir, logger)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(collectorConfigsByResource), test.ShouldEqual, 2)
		updatedArmCaptureMethods := []datamanager.DataCaptureConfig{}
		for _, acm := range armCaptureMethods {
			acm.CaptureDirectory = captureDir
			updatedArmCaptureMethods = append(updatedArmCaptureMethods, acm)
		}
		updatedCamereaCaptureMethods := []datamanager.DataCaptureConfig{}
		for _, acm := range cameraCaptureMethods {
			acm.CaptureDirectory = captureDir
			updatedCamereaCaptureMethods = append(updatedCamereaCaptureMethods, acm)
		}
		test.That(t, configsByResource(collectorConfigsByResource), test.ShouldResemble, map[resource.Resource][]datamanager.DataCaptureConfig{
			arm1:    updatedArmCaptureMethods,
			camera1: updatedCamereaCaptureMethods,
		})
	})
}

// configsByResource flattens a CollectorConfigsByResource to its configs for comparison.
func configsByResource(ccbr capture.CollectorConfigsByResource) map[resource.Resource][]datamanager.DataCaptureConfig {
	out := map[resource.Resource][]datamanager.DataCaptureConfig{}
	for res, rcs := range ccbr {
		for _, rc := range rcs {
			out[res] = append(out[res], rc.Config)
		}
	}
	return out
}

func builtinWithEmptyConfig(t *testing.T, logger logging.Logger) (datamanager.Service, func()) {
	mockDeps := mockDeps(nil, nil)
	b, err := New(
		context.Background(),
		mockDeps,
		resource.Config{ConvertedAttributes: &Config{}},
		datasync.NoOpCloudClientConstructor,
		logger,
	)
	test.That(t, err, test.ShouldBeNil)
	return b, func() { test.That(t, b.Close(context.Background()), test.ShouldBeNil) }
}

func mockDeps(acquireConnectionErr error, deps resource.Dependencies) resource.Dependencies {
	if deps == nil {
		deps = make(resource.Dependencies)
	}
	deps[cloud.InternalServiceName] = &cloudinject.CloudConnectionService{
		Named:                cloud.InternalServiceName.AsNamed(),
		Conn:                 NewNoOpClientConn(),
		AcquireConnectionErr: acquireConnectionErr,
	}
	return deps
}

func setupRobot(
	acquireConnectionErr error,
	deps resource.Dependencies,
) *inject.Robot {
	r := &inject.Robot{}
	r.MockResourcesFromMap(mockDeps(acquireConnectionErr, deps))
	return r
}

func setupConfig(t *testing.T, r *inject.Robot, configPath string) (resource.Config, resource.Dependencies) {
	t.Helper()
	logger := logging.NewTestLogger(t)
	cfg, err := config.Read(context.Background(), utils.ResolveFile(configPath), logger, nil)
	test.That(t, err, test.ShouldBeNil)
	return resourceConfigAndDeps(t, cfg, r)
}

func resourceConfigAndDeps(t *testing.T, cfg *config.Config, r *inject.Robot) (resource.Config, resource.Dependencies) {
	t.Helper()
	var config *resource.Config
	deps := resource.Dependencies{}
	// datamanager config should be in the config, if not test is inavlif
	for _, cTmp := range cfg.Services {
		c := cTmp
		if c.API == datamanager.API {
			if config != nil {
				t.Fatal("there should only be one instance of data manager")
			}
			_, ok := c.ConvertedAttributes.(*Config)
			test.That(t, ok, test.ShouldBeTrue)
			for _, assocConf := range c.AssociatedAttributes {
				_, ok := assocConf.(*datamanager.AssociatedConfig)
				test.That(t, ok, test.ShouldBeTrue)
			}
			config = &c
		}
	}
	test.That(t, config, test.ShouldNotBeNil)
	builtinConfig, ok := config.ConvertedAttributes.(*Config)
	test.That(t, ok, test.ShouldBeTrue)

	// The data manager depends on captured resources weakly, so hand it everything the robot advertises
	// rather than deriving deps from the associated-config keys.
	for _, name := range r.ResourceNames() {
		res, err := r.ResourceByName(name)
		test.That(t, err, test.ShouldBeNil)
		deps[name] = res
	}

	ds, _, err := builtinConfig.Validate("")
	test.That(t, err, test.ShouldBeNil)
	for _, d := range ds {
		resName, err := resource.NewFromString(d)
		test.That(t, err, test.ShouldBeNil)
		res, err := r.ResourceByName(resName)
		test.That(t, err, test.ShouldBeNil)
		deps[resName] = res
	}
	return *config, deps
}

func getAllFilePaths(dir string) []string {
	_, paths := getAllFiles(dir)
	return paths
}

func getAllFileInfos(dir string) []os.FileInfo {
	infos, _ := getAllFiles(dir)
	return infos
}

func getAllFiles(dir string) ([]os.FileInfo, []string) {
	var fileInfos []os.FileInfo
	var filePaths []string
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			// ignore errors/unreadable files and directories
			//nolint:nilerr
			return nil
		}
		fileInfos = append(fileInfos, info)
		filePaths = append(filePaths, path)
		return nil
	})
	return fileInfos, filePaths
}

// waitForCaptureFilesToEqualNFiles returns once `captureDir` has exactly `n` completed capture
// files of at least `emptyFileBytesSize` bytes.
func waitForCaptureFilesToEqualNFiles(ctx context.Context, captureDir string, n int, logger logging.Logger) error {
	return waitForMatchingFilesToEqualNFiles(ctx, captureDir, n, logger, func(f fs.FileInfo) bool {
		// Every datamanager file has at least 90 bytes of metadata. Wait for that to be
		// observed before considering the file as "existing".
		return f.Size() > int64(emptyFileBytesSize) && filepath.Ext(f.Name()) == data.CompletedCaptureFileExt
	})
}

// waitForInProgressCaptureFilesToEqualNFiles returns once `captureDir` has exactly `n` in
// progress capture files.
func waitForInProgressCaptureFilesToEqualNFiles(ctx context.Context, captureDir string, n int, logger logging.Logger) error {
	return waitForMatchingFilesToEqualNFiles(ctx, captureDir, n, logger, func(f fs.FileInfo) bool {
		return filepath.Ext(f.Name()) == data.InProgressCaptureFileExt
	})
}

func waitForMatchingFilesToEqualNFiles(
	ctx context.Context,
	captureDir string,
	n int,
	logger logging.Logger,
	matches func(fs.FileInfo) bool,
) error {
	var diagnostics sync.Once
	start := time.Now()
	matchingFiles := 0
	files := []fs.FileInfo{}
	i := 0
	for {
		if err := ctx.Err(); err != nil {
			fNames := []string{}
			for _, f := range files {
				fNames = append(fNames, f.Name())
			}
			logger.Errorf("target: %d, iterations: %d, matchingFiles: %d, files: %v", n, i, matchingFiles, fNames)
			return err
		}
		files = getAllFileInfos(captureDir)
		matchingFiles = 0
		for idx := range files {
			if matches(files[idx]) {
				matchingFiles++
			}
		}

		if matchingFiles == n {
			return nil
		}

		time.Sleep(10 * time.Millisecond)
		i++
		if time.Since(start) > 10*time.Second {
			diagnostics.Do(func() {
				logger.Infow("waitForMatchingFilesToEqualNFiles diagnostics after 10 seconds of waiting", "numFiles", len(files), "expectedFiles", n)
				for idx, file := range files {
					logger.Infow("File information", "idx", idx, "dir", captureDir, "name", file.Name(), "size", file.Size())
				}
			})
		}
	}
}

func TestRenameOrphanedProgFilesToCapture(t *testing.T) {
	logger := logging.NewTestLogger(t)
	dir := t.TempDir()
	orphanTime := processStartTime.Add(-time.Hour)

	// Orphaned .prog files: one at the top level, one nested the way collectors
	// nest them (captureDir/api/name/method/file).
	topOrphan := createTestFileModifiedAt(t, filepath.Join(dir, "top.prog"), orphanTime)
	nestedOrphan := createTestFileModifiedAt(t,
		filepath.Join(dir, "rdk_component_arm", "arm1", "EndPosition", "nested.prog"), orphanTime)

	// A .prog file modified after process start: it may be held open by a live
	// collector, so the mtime guard must leave it alone.
	liveProg := createTestFileModifiedAt(t, filepath.Join(dir, "live.prog"), processStartTime.Add(time.Hour))

	// Files the pass must never touch regardless of mtime: completed capture files,
	// in-progress sequence files, arbitrary files, and anything under the failed/
	// quarantine or datasetUpload/ subtrees.
	completed := createTestFileModifiedAt(t, filepath.Join(dir, "done.capture"), orphanTime)
	progseq := createTestFileModifiedAt(t, filepath.Join(dir, "seq"+data.InProgressSequenceFileExt), orphanTime)
	arbitrary := createTestFileModifiedAt(t, filepath.Join(dir, "notes.txt"), orphanTime)
	quarantined := createTestFileModifiedAt(t, filepath.Join(dir, datasync.FailedDir, "old.prog"), orphanTime)
	dataset := createTestFileModifiedAt(t, filepath.Join(dir, datasync.DatasetDir, "old.prog"), orphanTime)

	renameOrphanedProgFilesToCapture(context.Background(), dir, logger)

	// The orphans were renamed .prog -> .capture.
	testThatProgFileRenamed(t, topOrphan)
	testThatProgFileRenamed(t, nestedOrphan)

	// The mtime guard skipped the recently modified .prog file.
	testThatProgFileUntouched(t, liveProg)

	// Everything else is untouched.
	testThatFileExists(t, completed)
	testThatFileExists(t, progseq)
	testThatFileExists(t, arbitrary)
	testThatProgFileUntouched(t, quarantined)
	testThatProgFileUntouched(t, dataset)

	t.Run("a nonexistent capture dir is a warn-and-continue no-op", func(t *testing.T) {
		renameOrphanedProgFilesToCapture(context.Background(), filepath.Join(t.TempDir(), "does-not-exist"), logger)
	})

	t.Run("a canceled context stops the walk", func(t *testing.T) {
		canceledDir := t.TempDir()
		orphan := createTestFileModifiedAt(t, filepath.Join(canceledDir, "top.prog"), orphanTime)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		renameOrphanedProgFilesToCapture(ctx, canceledDir, logger)

		testThatProgFileUntouched(t, orphan)
	})
}

// TestCloseStopsOrphanedProgFileRenameWorker asserts that the orphaned .prog file
// cleanup cannot outlive the service. Without this the goroutine keeps logging
// through the test logger after the test that created the service has finished.
func TestCloseStopsOrphanedProgFileRenameWorker(t *testing.T) {
	logger := logging.NewTestLogger(t)
	walk := &blockingWalkAppender{entered: make(chan struct{}), release: make(chan struct{})}
	logger.AddAppender(walk)
	captureDir := t.TempDir()
	// A .prog file modified after process start makes the walk log the mtime-guard
	// warning, which blockingWalkAppender holds until released.
	createTestFileModifiedAt(t, filepath.Join(captureDir, "top.prog"), time.Now().Add(time.Hour))

	r := setupRobot(nil, map[resource.Name]resource.Resource{
		arm.Named("arm1"): &inject.Arm{
			EndPositionFunc: func(ctx context.Context, extra map[string]interface{}) (spatialmath.Pose, error) {
				return spatialmath.NewZeroPose(), nil
			},
		},
	})
	config, deps := setupConfig(t, r, disabledTabularCollectorConfigPath)
	c := config.ConvertedAttributes.(*Config)
	c.CaptureDir = captureDir
	c.ScheduledSyncDisabled = true

	bSvc, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
	test.That(t, err, test.ShouldBeNil)
	b := bSvc.(*builtIn)

	select {
	case <-walk.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the orphaned .prog file walk to start")
	}

	closeErr := make(chan error, 1)
	go func() { closeErr <- b.Close(context.Background()) }()

	select {
	case <-closeErr:
		t.Fatal("Close returned while the orphaned .prog file walk was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(walk.release)
	select {
	case err := <-closeErr:
		test.That(t, err, test.ShouldBeNil)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Close to return")
	}
	test.That(t, walk.finished.Load(), test.ShouldBeTrue)
}

// blockingWalkAppender blocks the orphaned .prog file walk on its mtime-guard warning
// until release is closed, and records whether the walk reached its final log line.
type blockingWalkAppender struct {
	entered  chan struct{}
	release  chan struct{}
	finished atomic.Bool
}

func (a *blockingWalkAppender) Write(entry zapcore.Entry, _ []zapcore.Field) error {
	switch {
	case strings.HasPrefix(entry.Message, "skipping .prog file modified after process start"):
		close(a.entered)
		<-a.release
	case strings.HasPrefix(entry.Message, "finished renaming orphaned .prog files"):
		a.finished.Store(true)
	}
	return nil
}

func (a *blockingWalkAppender) Sync() error {
	return nil
}

// createTestFileModifiedAt creates a file (and any missing parent directories) with
// the given mtime and returns its path.
func createTestFileModifiedAt(t *testing.T, path string, mtime time.Time) string {
	t.Helper()
	test.That(t, os.MkdirAll(filepath.Dir(path), 0o700), test.ShouldBeNil)
	test.That(t, os.WriteFile(path, []byte("test-content"), 0o600), test.ShouldBeNil)
	test.That(t, os.Chtimes(path, mtime, mtime), test.ShouldBeNil)
	return path
}

// progToCapturePath returns the path a .prog file would have after being renamed to .capture.
func progToCapturePath(progPath string) string {
	return strings.TrimSuffix(progPath, data.InProgressCaptureFileExt) + data.CompletedCaptureFileExt
}

// testThatFileExists asserts that a file exists at path.
func testThatFileExists(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	test.That(t, err, test.ShouldBeNil)
}

// testThatFileDoesNotExist asserts that no file exists at path.
func testThatFileDoesNotExist(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
}

// testThatProgFileRenamed asserts that the .prog file at progPath was renamed to
// its .capture equivalent.
func testThatProgFileRenamed(t *testing.T, progPath string) {
	t.Helper()
	testThatFileDoesNotExist(t, progPath)
	testThatFileExists(t, progToCapturePath(progPath))
}

// testThatProgFileUntouched asserts that the .prog file at progPath was not renamed:
// it still exists and no .capture equivalent was created.
func testThatProgFileUntouched(t *testing.T, progPath string) {
	t.Helper()
	testThatFileExists(t, progPath)
	testThatFileDoesNotExist(t, progToCapturePath(progPath))
}

func fileSize(tb testing.TB, path string) int64 {
	tb.Helper()
	info, err := os.Stat(path)
	test.That(tb, err, test.ShouldBeNil)
	return info.Size()
}
