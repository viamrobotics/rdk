package builtin

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	v1 "go.viam.com/api/app/datasync/v1"
	"go.viam.com/test"
	rgrpc "go.viam.com/utils/grpchelpers"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/protobuf/proto"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/internal/cloud"
	cloudinject "go.viam.com/rdk/internal/testutils/inject"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/rimage"
	datasync "go.viam.com/rdk/services/datamanager/builtin/sync"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/utils"
)

const (
	syncIntervalMins = 0.0008
	syncInterval     = time.Millisecond * 48
	waitTime         = syncInterval * 4
	// syncWaitTime bounds waits for a sync which is expected to happen. Capture and sync can be
	// stalled for seconds at a time on a loaded CI machine, so waiting only waitTime for them
	// makes the assertion that the sync happened flaky. Waits end as soon as the sync happens,
	// so a healthy run never waits this long.
	syncWaitTime = time.Second * 30
)

// TODO DATA-849: Add a test that validates that the sync interval is accurately respected.
func TestSyncEnabled(t *testing.T) {
	tests := []struct {
		name                 string
		syncStartDisabled    bool
		syncEndDisabled      bool
		connStateConstructor func(rpc.ClientConn) rpc.ClientConn
		cloudConnectionErr   error
	}{
		{
			name:                 "config with sync disabled while online should sync nothing",
			syncStartDisabled:    true,
			syncEndDisabled:      true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "config with sync enabled while online should sync",
			syncStartDisabled:    false,
			syncEndDisabled:      false,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "disabling sync while online should stop syncing",
			syncStartDisabled:    false,
			syncEndDisabled:      true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "enabling sync while online should trigger syncing to start",
			syncStartDisabled:    true,
			syncEndDisabled:      false,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:               "config with sync disabled while offline should sync nothing",
			syncStartDisabled:  true,
			syncEndDisabled:    true,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:               "config with sync enabled while offline should sync nothing",
			syncStartDisabled:  false,
			syncEndDisabled:    false,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:               "disabling sync while offline should sync nothing",
			syncStartDisabled:  false,
			syncEndDisabled:    true,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:               "enabling sync while offline sync nothing",
			syncStartDisabled:  true,
			syncEndDisabled:    false,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:                 "config with sync disabled while connection is not ready should sync nothing",
			syncStartDisabled:    true,
			syncEndDisabled:      true,
			connStateConstructor: noOpClientConnError,
		},
		{
			name:                 "config with sync enabled while connection is not ready should sync nothing",
			syncStartDisabled:    false,
			syncEndDisabled:      false,
			connStateConstructor: noOpClientConnError,
		},
		{
			name:                 "disabling sync while connection is not ready should sync nothing",
			syncStartDisabled:    false,
			syncEndDisabled:      true,
			connStateConstructor: noOpClientConnError,
		},
		{
			name:                 "enabling sync while connection is not ready sync nothing",
			syncStartDisabled:    true,
			syncEndDisabled:      false,
			connStateConstructor: noOpClientConnError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger := logging.NewTestLogger(t)
			tmpDir := t.TempDir()

			var secondReconfigure atomic.Bool
			firstCalledCtx, firstCalledFn := context.WithCancel(context.Background())
			secondCalledCtx, secondCalledFn := context.WithCancel(context.Background())
			dataSyncServiceClientConstructor := func(cc grpc.ClientConnInterface) v1.DataSyncServiceClient {
				return datasync.MockDataSyncServiceClient{
					T: t,
					DataCaptureUploadFunc: func(
						ctx context.Context,
						in *v1.DataCaptureUploadRequest,
						opts ...grpc.CallOption,
					) (*v1.DataCaptureUploadResponse, error) {
						t.Log("called")
						if err := ctx.Err(); err != nil {
							t.Log(err.Error())
							return nil, err
						}
						firstCalledFn()
						if secondReconfigure.Load() {
							secondCalledFn()
						}
						return &v1.DataCaptureUploadResponse{}, nil
					},
				}
			}

			imgPng := newImgPng(t)
			r := setupRobot(tc.cloudConnectionErr, map[resource.Name]resource.Resource{
				camera.Named("c1"): newMockCameraWithImages(t, imgPng),
			})

			config, deps := setupConfig(t, r, enabledBinaryCollectorConfigPath)
			injectedCloudConn := deps[cloud.InternalServiceName].(*cloudinject.CloudConnectionService)
			if tc.connStateConstructor != nil {
				injectedCloudConn.Conn = tc.connStateConstructor(NewNoOpClientConn())
			}

			c := config.ConvertedAttributes.(*Config)
			c.CaptureDisabled = false
			c.ScheduledSyncDisabled = tc.syncStartDisabled
			c.CaptureDir = tmpDir
			c.SyncIntervalMins = syncIntervalMins
			// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
			// and we can confidently read the capture file without it's contents being modified by the collector
			c.MaximumCaptureFileSizeBytes = 1

			offline := tc.connStateConstructor == nil || tc.connStateConstructor(nil).(rgrpc.ConnectivityState).GetState() != connectivity.Ready
			canSync := !offline && tc.cloudConnectionErr == nil

			b, err := New(context.Background(), deps, config, dataSyncServiceClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			defer b.Close(context.Background())
			t.Logf("waiting for data capture to write a data capture file %s", time.Now())
			waitForCaptureFilesToExceedNFiles(tmpDir, 0, logger)
			t.Logf("got a file %s", time.Now())
			shouldSyncAtStart := !tc.syncStartDisabled && canSync
			firstWaitTime := waitTime
			if shouldSyncAtStart {
				firstWaitTime = syncWaitTime
			}
			t.Logf("waiting up to %s for a file to be uploaded", firstWaitTime)
			select {
			case <-time.After(firstWaitTime):
			case <-firstCalledCtx.Done():
			}

			if shouldSyncAtStart {
				test.That(t, firstCalledCtx.Err(), test.ShouldBeError, context.Canceled)
			} else {
				test.That(t, firstCalledCtx.Err(), test.ShouldBeNil)
			}

			// Set up service end config.
			c.ScheduledSyncDisabled = tc.syncEndDisabled
			err = b.(resource.BuiltInResource).BuiltInReconfigure(context.Background(), deps, config)
			test.That(t, err, test.ShouldBeNil)
			secondReconfigure.Store(true)

			waitForCaptureFilesToExceedNFiles(tmpDir, 0, logger)
			shouldSyncAtEnd := !tc.syncEndDisabled && canSync
			secondWaitTime := waitTime
			if shouldSyncAtEnd {
				secondWaitTime = syncWaitTime
			}
			t.Logf("waiting up to %s for a file to be uploaded", secondWaitTime)
			select {
			case <-time.After(secondWaitTime):
			case <-secondCalledCtx.Done():
			}

			if shouldSyncAtEnd {
				test.That(t, secondCalledCtx.Err(), test.ShouldBeError, context.Canceled)
			} else {
				test.That(t, secondCalledCtx.Err(), test.ShouldBeNil)
			}
		})
	}
}

// TODO DATA-849: Test concurrent capture and sync more thoroughly.
func TestDataCaptureUploadIntegration(t *testing.T) {
	logger := logging.NewTestLogger(t)
	tests := []struct {
		name                  string
		dataType              v1.DataType
		manualSync            bool
		scheduledSyncDisabled bool
		failTransiently       bool
		emptyFile             bool
		connStateConstructor  func(rpc.ClientConn) rpc.ClientConn
		cloudConnectionErr    error
	}{
		{
			name:                 "previously captured tabular data should be synced at start up if online",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "previously captured binary data should be synced at start up if online",
			dataType:             v1.DataType_DATA_TYPE_BINARY_SENSOR,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                  "manual sync should successfully sync captured tabular data if online",
			dataType:              v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			manualSync:            true,
			scheduledSyncDisabled: true,
			connStateConstructor:  NoOpClientConnReady,
		},
		{
			name:                  "manual sync should successfully sync captured binary data if online",
			dataType:              v1.DataType_DATA_TYPE_BINARY_SENSOR,
			manualSync:            true,
			scheduledSyncDisabled: true,
			connStateConstructor:  NoOpClientConnReady,
		},
		{
			name:                 "running manual and scheduled sync concurrently should not cause data races or duplicate uploads if online",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			manualSync:           true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "if tabular uploads fail transiently, they should be retried until they succeed if online",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			failTransiently:      true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "if binary uploads fail transiently, they should be retried until they succeed if online",
			dataType:             v1.DataType_DATA_TYPE_BINARY_SENSOR,
			failTransiently:      true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "files with no sensor data should not be synced if online",
			emptyFile:            true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:               "previously captured tabular data should not be synced at start up if offline",
			dataType:           v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:               "previously captured binary data should not be synced at start up if offline",
			dataType:           v1.DataType_DATA_TYPE_BINARY_SENSOR,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			//
			name:               "running manual and scheduled sync concurrently should not cause data races or duplicate uploads if offline",
			dataType:           v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			manualSync:         true,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:               "files with no sensor data should not be synced if offline",
			emptyFile:          true,
			cloudConnectionErr: errors.New("dial error"),
		},
		{
			name:                 "previously captured tabular data should not be synced at start up if connection is not ready",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			connStateConstructor: noOpClientConnError,
		},
		{
			name:                 "previously captured binary data should not be synced at start up if connection is not ready",
			dataType:             v1.DataType_DATA_TYPE_BINARY_SENSOR,
			connStateConstructor: noOpClientConnError,
		},
		{
			name: "running manual and scheduled sync concurrently should not " +
				"cause data races or duplicate uploads if connection is not ready",
			dataType:             v1.DataType_DATA_TYPE_TABULAR_SENSOR,
			manualSync:           true,
			connStateConstructor: noOpClientConnError,
		},
		{
			name:                 "files with no sensor data should not be synced if connection is not ready",
			emptyFile:            true,
			connStateConstructor: noOpClientConnError,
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
						return spatialmath.NewPoseFromPoint(r3.Vector{X: 1, Y: 2, Z: 3}), nil
					},
				},
			})

			if tc.emptyFile {
				config, deps = setupConfig(t, r, infrequentCaptureTabularCollectorConfigPath)
			} else {
				if tc.dataType == v1.DataType_DATA_TYPE_TABULAR_SENSOR {
					config, deps = setupConfig(t, r, enabledTabularCollectorConfigPath)
				} else {
					r := setupRobot(tc.cloudConnectionErr, map[resource.Name]resource.Resource{
						camera.Named("c1"): newMockCameraWithImages(t, imgPng),
					})
					config, deps = setupConfig(t, r, enabledBinaryCollectorConfigPath)
				}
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
			if tc.emptyFile {
				test.That(t, len(capturedData), test.ShouldEqual, 0)
			} else {
				test.That(t, len(capturedData), test.ShouldBeGreaterThan, 0)
			}

			// Turn builtin back on with capture disabled. Collect uploads into an
			// unbounded slice (not a numFiles-sized channel) so the test asserts on end
			// state, and an unexpected extra upload fails a length check instead of
			// blocking a send.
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
			var failMu sync.Mutex
			failedOnce := map[string]bool{}
			if tc.failTransiently {
				f = func(
					ctx context.Context,
					in *v1.DataCaptureUploadRequest,
					_ ...grpc.CallOption,
				) (*v1.DataCaptureUploadResponse, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					// Fail each file's first attempt exactly once, then let the retry
					// succeed: exercises retry-until-success for every file with no timing
					// dependency.
					key := requestKey(in)
					failMu.Lock()
					firstFailure := !failedOnce[key]
					failedOnce[key] = true
					failMu.Unlock()
					if firstFailure {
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
			c.ScheduledSyncDisabled = tc.scheduledSyncDisabled
			c.SyncIntervalMins = syncIntervalMins

			b2Svc, err := New(context.Background(), deps, config, dataSyncServiceClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			b2 := b2Svc.(*builtIn)

			// Manual Sync uploads whenever a cloud connection exists (it ignores
			// connectivity state); scheduled sync also requires a Ready connection.
			canGetCloudConn := tc.cloudConnectionErr == nil
			connReady := tc.connStateConstructor != nil &&
				tc.connStateConstructor(nil).(rgrpc.ConnectivityState).GetState() == connectivity.Ready
			expectUpload := canGetCloudConn && (connReady || tc.manualSync)

			// If testing manual sync, call sync. Call it multiple times to ensure concurrent calls are safe.
			if tc.manualSync {
				if canGetCloudConn {
					// Wait for the connection (hang-detector timeout), then sync.
					select {
					case <-b2.sync.CloudConnReady():
					case <-time.After(time.Minute):
						t.Fatal("timed out waiting for cloud connection to become ready")
					}
					test.That(t, b2.Sync(context.Background(), nil), test.ShouldBeNil)
					test.That(t, b2.Sync(context.Background(), nil), test.ShouldBeNil)
				} else {
					// Offline: no connection, so manual sync must fail fast.
					test.That(t, b2.Sync(context.Background(), nil), test.ShouldNotBeNil)
				}
			}

			if expectUpload {
				// Files are deleted only after a successful upload, so an empty capture
				// dir means everything synced. Generous ceiling trips only on a real hang.
				testutils.WaitForAssertionWithSleep(t, 20*time.Millisecond, 1000, func(tb testing.TB) {
					tb.Helper()
					test.That(tb, len(getAllFileInfos(tmpDir)), test.ShouldEqual, 0)
				})
				// Close joins all sync workers, making uploadedReqs/failedOnce safe to read.
				err = b2.Close(context.Background())
				test.That(t, err, test.ShouldBeNil)

				uploadMu.Lock()
				syncedData := getUploadedData(uploadedReqs)
				if tc.failTransiently {
					// Every uploaded file must have failed at least once first.
					failMu.Lock()
					test.That(t, len(failedOnce), test.ShouldBeGreaterThan, 0)
					for _, req := range uploadedReqs {
						test.That(t, failedOnce[requestKey(req)], test.ShouldBeTrue)
					}
					failMu.Unlock()
				}
				uploadMu.Unlock()
				compareSensorData(t, tc.dataType, syncedData, capturedData)

				test.That(t, len(getAllFileInfos(tmpDir)), test.ShouldEqual, 0)
			} else {
				// Bounded settle then assert nothing uploaded. A longer wait only
				// strengthens the negative check, so this isn't a timing dependency.
				time.Sleep(waitTime)
				err = b2.Close(context.Background())
				test.That(t, err, test.ShouldBeNil)

				uploadMu.Lock()
				test.That(t, len(uploadedReqs), test.ShouldEqual, 0)
				uploadMu.Unlock()

				// Captured data should remain on disk, intact.
				_, capturedData2, err := getCapturedData(getAllFilePaths(tmpDir))
				test.That(t, err, test.ShouldBeNil)
				compareSensorData(t, tc.dataType, capturedData2, capturedData)
			}
		})
	}
}

func TestArbitraryFileUpload(t *testing.T) {
	logger := logging.NewTestLogger(t)
	fileName := "some_file_name.txt"
	fileExt := ".txt"
	emptyFileTestName := "error due to empty file, local files should not be deleted"
	// Disable the check to see if the file was modified recently,
	// since we are testing instanteous arbitrary file uploads.
	tests := []struct {
		name                 string
		manualSync           bool
		scheduleSyncDisabled bool
		uploadToDataset      bool
		serviceFail          bool
		connStateConstructor func(rpc.ClientConn) rpc.ClientConn
		cloudConnectionErr   error
	}{
		{
			name:                 "scheduled sync of arbitrary files should work",
			manualSync:           false,
			scheduleSyncDisabled: false,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "manual sync of arbitrary files should work",
			manualSync:           true,
			scheduleSyncDisabled: true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "running manual and scheduled sync concurrently should work and not lead to duplicate uploads",
			manualSync:           true,
			scheduleSyncDisabled: false,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "if an error response is received from the backend, local files should not be deleted",
			manualSync:           false,
			scheduleSyncDisabled: false,
			serviceFail:          true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 emptyFileTestName,
			manualSync:           false,
			scheduleSyncDisabled: false,
			serviceFail:          true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "uploading an image to a dataset with scheduled sync of arbitrary files should work",
			manualSync:           false,
			scheduleSyncDisabled: false,
			uploadToDataset:      true,
			connStateConstructor: NoOpClientConnReady,
		},
		{
			name:                 "uploading an image to a dataset with manual sync of arbitrary files should work",
			manualSync:           true,
			scheduleSyncDisabled: true,
			uploadToDataset:      true,
			connStateConstructor: NoOpClientConnReady,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			additionalPathsDir := t.TempDir()
			captureDir := t.TempDir()

			rs := []*v1.FileUploadRequest{}
			closeCtx, closeFn := context.WithCancel(context.Background())
			var uploadCount atomic.Uint64
			mockClient := datasync.MockDataSyncServiceClient{
				T: t,
				FileUploadFunc: func(ctx context.Context, opts ...grpc.CallOption) (v1.DataSyncService_FileUploadClient, error) {
					return &datasync.ClientStreamingMock[*v1.FileUploadRequest, *v1.FileUploadResponse]{
						SendFunc: func(r *v1.FileUploadRequest) error {
							if err := ctx.Err(); err != nil {
								return err
							}
							rs = append(rs, r)
							return nil
						},
						CloseAndRecvFunc: func() (*v1.FileUploadResponse, error) {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
							if tc.serviceFail {
								return nil, errors.New("CloseAndRecv")
							}
							closeFn()
							uploadCount.Add(1)
							return &v1.FileUploadResponse{BinaryDataId: "some binary data id"}, nil
						},
					}, nil
				},
			}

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
			dataSyncServiceClientConstructor := func(cc grpc.ClientConnInterface) v1.DataSyncServiceClient { return mockClient }
			config, deps := setupConfig(t, r, disabledTabularCollectorConfigPath)
			injectedCloudConn := deps[cloud.InternalServiceName].(*cloudinject.CloudConnectionService)
			if tc.connStateConstructor != nil {
				injectedCloudConn.Conn = tc.connStateConstructor(NewNoOpClientConn())
			}
			c := config.ConvertedAttributes.(*Config)
			c.ScheduledSyncDisabled = tc.scheduleSyncDisabled
			c.SyncIntervalMins = syncIntervalMins
			c.AdditionalSyncPaths = []string{additionalPathsDir}
			c.CaptureDir = captureDir
			c.FileLastModifiedMillis = 1
			t.Logf("cfg.AdditionalSyncPaths: %s, cfg.CaptureDir: %s", additionalPathsDir, c.CaptureDir)

			b, err := New(context.Background(), deps, config, dataSyncServiceClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			defer b.Close(context.Background())

			// Write file to the path.
			var fileContents []byte
			if tc.name != emptyFileTestName {
				t.Log("populating FileContents")
				fileContents = populateFileContents(fileContents)
			}
			tmpFile, err := os.Create(filepath.Join(additionalPathsDir, fileName))
			test.That(t, err, test.ShouldBeNil)
			_, err = tmpFile.Write(fileContents)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, tmpFile.Close(), test.ShouldBeNil)
			t.Logf("tmpfilepath: %s", filepath.Join(additionalPathsDir, fileName))
			time.Sleep(time.Millisecond * time.Duration(c.FileLastModifiedMillis) * 2)

			// Call manual sync.
			if tc.manualSync {
				t.Log("calling manual sync")
				timeoutCtx, timeoutFn := context.WithTimeout(context.Background(), time.Second*5)
				defer timeoutFn()
				for {
					if err = b.Sync(context.Background(), nil); err == nil {
						break
					}

					if timeoutCtx.Err() != nil {
						t.Log("timed out waiting for mocked cloud connection")
						t.FailNow()
					}
					time.Sleep(time.Millisecond * 50)
				}
			}

			// Wait for upload requests.
			// Get the successful requests
			wait := time.After(waitTime)
			select {
			case <-wait:
				if !tc.serviceFail {
					t.Fatalf("timed out waiting for sync request")
				}
			case <-closeCtx.Done():
			}

			// Call upload to dataset.
			datasetBytes := []byte("hi")
			datasetsMetadata := []string{"dataset1"}
			tagsMetadata := []string{"tag1"}
			mimeType := v1.MimeType_MIME_TYPE_IMAGE_PNG
			if tc.uploadToDataset {
				t.Log("calling upload to a dataset")
				// Add the bytes to the file contents.
				fileContents = append(fileContents, datasetBytes...)
				timeoutCtx, timeoutFn := context.WithTimeout(context.Background(), time.Second*5)
				defer timeoutFn()
				for {
					if err = b.UploadBinaryDataToDatasets(context.Background(), datasetBytes, datasetsMetadata, tagsMetadata, mimeType, nil); err == nil {
						break
					}

					if timeoutCtx.Err() != nil {
						t.Log("timed out waiting for mocked cloud connection")
						t.FailNow()
					}
					time.Sleep(time.Millisecond * 50)
				}
			}

			waitUntilNoFiles(additionalPathsDir)
			waitUntilNoFiles(filepath.Join(captureDir, datasync.DatasetDir))
			if !tc.serviceFail {
				// Validate first metadata message.
				expectedUploadedCount := 1
				if tc.uploadToDataset {
					expectedUploadedCount++
				}
				test.That(t, uploadCount.Load(), test.ShouldEqual, expectedUploadedCount)
				test.That(t, len(rs), test.ShouldBeGreaterThan, 0)
				actMD := rs[0].GetMetadata()
				test.That(t, actMD, test.ShouldNotBeNil)
				test.That(t, actMD.Type, test.ShouldEqual, v1.DataType_DATA_TYPE_FILE)
				test.That(t, filepath.Base(actMD.FileName), test.ShouldEqual, fileName)
				test.That(t, actMD.FileExtension, test.ShouldEqual, fileExt)
				test.That(t, actMD.PartId, test.ShouldNotBeBlank)

				// Validate metadata for dataset upload.
				if tc.uploadToDataset {
					datasetMD := rs[2].GetMetadata()
					test.That(t, datasetMD.Type, test.ShouldEqual, v1.DataType_DATA_TYPE_FILE)
					test.That(t, filepath.Base(datasetMD.FileName), test.ShouldNotBeBlank)
					test.That(t, datasetMD.FileExtension, test.ShouldEqual, ".png")
					test.That(t, datasetMD.PartId, test.ShouldNotBeBlank)
					test.That(t, datasetMD.Tags, test.ShouldResemble, tagsMetadata)
					test.That(t, datasetMD.DatasetIds, test.ShouldResemble, datasetsMetadata)
				}
				// Validate ensuing data messages.
				dataRequests := rs[1:]
				var actData []byte
				for _, d := range dataRequests {
					actData = append(actData, d.GetFileContents().GetData()...)
				}
				test.That(t, actData, test.ShouldResemble, fileContents)

				// Validate file no longer exists.
				test.That(t, len(getAllFileInfos(additionalPathsDir)), test.ShouldEqual, 0)
				test.That(t, b.Close(context.Background()), test.ShouldBeNil)

				// Validate file in dataset directory no longer exists.
				test.That(t, len(getAllFileInfos(filepath.Join(captureDir, datasync.DatasetDir))), test.ShouldEqual, 0)
				test.That(t, b.Close(context.Background()), test.ShouldBeNil)
			} else {
				// Validate no files were successfully uploaded.
				test.That(t, uploadCount.Load(), test.ShouldEqual, 0)
				// Validate file still exists.
				test.That(t, len(getAllFileInfos(additionalPathsDir)), test.ShouldEqual, 1)
			}
		})
	}
}

func TestStreamingDCUpload(t *testing.T) {
	// Set max unary file size to 1 byte, so it uses the streaming rpc. Reset the original
	// value such that other tests take the correct code paths.
	origSize := datasync.MaxUnaryFileSize
	datasync.MaxUnaryFileSize = 1
	t.Cleanup(func() {
		datasync.MaxUnaryFileSize = origSize
	})

	tests := []struct {
		name        string
		serviceFail bool
	}{
		{
			name: "A data capture file greater than MaxUnaryFileSize should be successfully uploaded" +
				"via the streaming rpc.",
			serviceFail: false,
		},
		{
			name:        "if an error response is received from the backend, local files should not be deleted",
			serviceFail: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger := logging.NewTestLogger(t)
			tmpDir := t.TempDir()

			// Set up data manager.
			imgPng := newImgPng(t)
			r := setupRobot(nil, map[resource.Name]resource.Resource{
				camera.Named("c1"): newMockCameraWithImages(t, imgPng),
			})
			config, deps := setupConfig(t, r, enabledBinaryCollectorConfigPath)
			c := config.ConvertedAttributes.(*Config)

			// Set up service config with just capture enabled.
			c.CaptureDisabled = false
			c.ScheduledSyncDisabled = true
			c.SyncIntervalMins = syncIntervalMins
			c.CaptureDir = tmpDir
			// MaximumCaptureFileSizeBytes is set to 1 so that each reading becomes its own capture file
			// and we can confidently read the capture file without it's contents being modified by the collector
			c.MaximumCaptureFileSizeBytes = 1
			// Fix the number of sync threads. For 1. consistency when running on different machines
			// and 2. so we can ensure the file count doesn't exceed it. If there are more files than workers Sync() may block.
			const numSyncThreads = 2
			c.MaximumNumSyncThreads = numSyncThreads
			b, err := New(context.Background(), deps, config, datasync.NoOpCloudClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)

			// Capture an image, then close.
			waitForCaptureFilesToExceedNFiles(tmpDir, numSyncThreads, logger)
			err = b.Close(context.Background())
			test.That(t, err, test.ShouldBeNil)

			// Get all captured data and trim to at most numSyncThreads files
			// so that Sync won't block on the unbuffered filesToSync channel.
			filePaths := getAllFilePaths(tmpDir)
			for len(filePaths) > numSyncThreads {
				logger.Info("Too many files generated, deleting some to match sync count.")
				err = os.Remove(filePaths[len(filePaths)-1])
				test.That(t, err, test.ShouldBeNil)
				filePaths = filePaths[:len(filePaths)-1]
			}
			_, capturedData, err := getCapturedData(filePaths)
			test.That(t, err, test.ShouldBeNil)
			t.Logf("capturedData len: %d", len(capturedData))

			// Turn builtin back on with capture disabled.
			type streamingState struct {
				mu               sync.Mutex
				streamingClients []*datasync.ClientStreamingMock[
					*v1.StreamingDataCaptureUploadRequest,
					*v1.StreamingDataCaptureUploadResponse,
				]
				requests [][]*v1.StreamingDataCaptureUploadRequest
				contexts []context.Context
			}
			ss := streamingState{
				streamingClients: []*datasync.ClientStreamingMock[
					*v1.StreamingDataCaptureUploadRequest,
					*v1.StreamingDataCaptureUploadResponse]{},
				requests: [][]*v1.StreamingDataCaptureUploadRequest{},
				contexts: []context.Context{},
			}

			firstSuccesssfulClientCreatedCtx,
				firstSuccesssfulClientCreatedFn := context.WithCancel(context.Background())
			streamingDataCaptureUploadFunc := func(
				ctx context.Context,
				_ ...grpc.CallOption,
			) (v1.DataSyncService_StreamingDataCaptureUploadClient, error) {
				if tc.serviceFail {
					return nil, errors.New("oh no error")
				}
				cancelCtx, cancelFn := context.WithCancel(context.Background())
				ss.mu.Lock()
				idx := len(ss.streamingClients)
				mockStreamingClient := &datasync.ClientStreamingMock[
					*v1.StreamingDataCaptureUploadRequest,
					*v1.StreamingDataCaptureUploadResponse,
				]{
					T: t,
					SendFunc: func(in *v1.StreamingDataCaptureUploadRequest) error {
						ss.mu.Lock()
						ss.requests[idx] = append(ss.requests[idx], in)
						ss.mu.Unlock()
						return nil
					},
					CloseAndRecvFunc: func() (*v1.StreamingDataCaptureUploadResponse, error) {
						cancelFn()
						return &v1.StreamingDataCaptureUploadResponse{}, nil
					},
				}
				ss.streamingClients = append(ss.streamingClients, mockStreamingClient)
				ss.contexts = append(ss.contexts, cancelCtx)
				ss.requests = append(ss.requests, []*v1.StreamingDataCaptureUploadRequest{})
				ss.mu.Unlock()
				firstSuccesssfulClientCreatedFn()
				return mockStreamingClient, nil
			}
			mockClient := datasync.MockDataSyncServiceClient{
				T:                              t,
				StreamingDataCaptureUploadFunc: streamingDataCaptureUploadFunc,
			}

			dataSyncServiceClientConstructor := func(cc grpc.ClientConnInterface) v1.DataSyncServiceClient { return mockClient }
			c.CaptureDisabled = true
			c.ScheduledSyncDisabled = true

			b2Svc, err := New(context.Background(), deps, config, dataSyncServiceClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			b2 := b2Svc.(*builtIn)
			defer b2.Close(context.Background())
			select {
			case <-time.After(waitTime):
				t.Fatal("timeout")
			case <-b2.sync.CloudConnReady():
			}

			// Call sync.
			err = b2.Sync(context.Background(), nil)
			test.That(t, err, test.ShouldBeNil)

			// Wait for upload requests.
			wait := time.After(waitTime)
			var reqCtx context.Context
			select {
			case <-wait:
				if !tc.serviceFail {
					t.Fatalf("timed out waiting for sync request")
				}
			case <-firstSuccesssfulClientCreatedCtx.Done():
				ss.mu.Lock()
				reqCtx = ss.contexts[0]
				ss.mu.Unlock()
				select {
				case <-wait:
					if !tc.serviceFail {
						t.Fatalf("timed out waiting for sync request")
					}
				case <-reqCtx.Done():
				}
			}
			waitUntilNoFiles(tmpDir)

			// Validate error and URs.
			if tc.serviceFail {
				// Validate no files were successfully uploaded.
				test.That(t, firstSuccesssfulClientCreatedCtx.Err(), test.ShouldBeNil)
				_, capturedData2, err := getCapturedData(getAllFilePaths(tmpDir))
				test.That(t, err, test.ShouldBeNil)
				// Error case, data capture data should should be unchanged (aka not deleted)
				test.That(t, capturedData2, test.ShouldResemble, capturedData)
			} else {
				// Validate first metadata message.
				ss.mu.Lock()
				requests := ss.requests[0]
				ss.mu.Unlock()
				test.That(t, len(requests), test.ShouldBeGreaterThan, 0)
				actMD := requests[0].GetMetadata()
				test.That(t, actMD, test.ShouldNotBeNil)
				test.That(t, actMD.GetUploadMetadata(), test.ShouldNotBeNil)
				test.That(t, actMD.GetSensorMetadata(), test.ShouldNotBeNil)
				test.That(t, actMD.GetUploadMetadata().Type, test.ShouldEqual, v1.DataType_DATA_TYPE_BINARY_SENSOR)
				test.That(t, actMD.GetUploadMetadata().PartId, test.ShouldNotBeBlank)

				// Validate ensuing data messages.
				dataRequests := requests[1:]
				var uploadedData []byte
				for _, d := range dataRequests {
					uploadedData = append(uploadedData, d.GetData()...)
				}
				test.That(t, uploadedData, test.ShouldResemble, capturedData[0].GetBinary())

				// Validate file no longer exists.
				test.That(t, len(getAllFileInfos(tmpDir)), test.ShouldEqual, 0)
			}
			test.That(t, b.Close(context.Background()), test.ShouldBeNil)
		})
	}
}

func TestSyncConfigUpdateBehavior(t *testing.T) {
	tests := []struct {
		name                 string
		initSyncDisabled     bool
		initSyncIntervalMins float64
		newSyncDisabled      bool
		newSyncIntervalMins  float64
		newMaxSyncThreads    int
	}{
		{
			name:                 "all sync config stays the same, syncer should not cancel, ticker stays the same",
			initSyncDisabled:     false,
			initSyncIntervalMins: syncIntervalMins,
			newSyncDisabled:      false,
			newSyncIntervalMins:  syncIntervalMins,
		},
		{
			name:                 "sync config changes, new ticker should be created for sync",
			initSyncDisabled:     false,
			initSyncIntervalMins: syncIntervalMins,
			newSyncDisabled:      false,
			newSyncIntervalMins:  0.009,
		},
		{
			name:                 "sync gets disabled, syncer should be nil",
			initSyncDisabled:     false,
			initSyncIntervalMins: syncIntervalMins,
			newSyncDisabled:      true,
			newSyncIntervalMins:  syncIntervalMins,
		},
		{
			name:                 "sync gets new number of background threads, should update",
			initSyncDisabled:     false,
			initSyncIntervalMins: syncIntervalMins,
			newSyncDisabled:      false,
			newSyncIntervalMins:  syncIntervalMins,
			newMaxSyncThreads:    10,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			logger := logging.NewTestLogger(t)

			// Set up data manager.
			dataSyncServiceClientConstructor := func(cc grpc.ClientConnInterface) v1.DataSyncServiceClient {
				return datasync.MockDataSyncServiceClient{
					T: t,
					StreamingDataCaptureUploadFunc: func(
						ctx context.Context,
						_ ...grpc.CallOption,
					) (v1.DataSyncService_StreamingDataCaptureUploadClient, error) {
						return &datasync.ClientStreamingMock[
							*v1.StreamingDataCaptureUploadRequest,
							*v1.StreamingDataCaptureUploadResponse,
						]{
							T: t,
							SendFunc: func(in *v1.StreamingDataCaptureUploadRequest) error {
								return nil
							},
							CloseAndRecvFunc: func() (*v1.StreamingDataCaptureUploadResponse, error) {
								return &v1.StreamingDataCaptureUploadResponse{}, nil
							},
						}, nil
					},
				}
			}

			imgPng := newImgPng(t)
			r := setupRobot(nil, map[resource.Name]resource.Resource{
				camera.Named("c1"): newMockCameraWithImages(t, imgPng),
			})
			config, deps := setupConfig(t, r, enabledBinaryCollectorConfigPath)
			c := config.ConvertedAttributes.(*Config)

			// Set up service config.
			c.CaptureDisabled = false
			c.ScheduledSyncDisabled = tc.initSyncDisabled
			c.CaptureDir = tmpDir
			c.SyncIntervalMins = tc.initSyncIntervalMins

			bSvc, err := New(context.Background(), deps, config, dataSyncServiceClientConstructor, logger)
			test.That(t, err, test.ShouldBeNil)
			b := bSvc.(*builtIn)
			defer b.Close(context.Background())

			initTicker := b.sync.ScheduledTicker

			// Reconfigure the builtin with new sync configs
			c.ScheduledSyncDisabled = tc.newSyncDisabled
			c.SyncIntervalMins = tc.newSyncIntervalMins
			c.MaximumNumSyncThreads = tc.newMaxSyncThreads

			err = b.BuiltInReconfigure(context.Background(), deps, config)
			test.That(t, err, test.ShouldBeNil)

			newTicker := b.sync.ScheduledTicker
			scheduler := b.sync.Scheduler
			test.That(t, b.sync.FileDeletingWorkers.Context().Err(), test.ShouldBeNil)
			if tc.newSyncDisabled {
				test.That(t, scheduler.Context().Err(), test.ShouldBeError, context.Canceled)
			}
			if tc.initSyncIntervalMins != tc.newSyncIntervalMins {
				test.That(t, initTicker, test.ShouldNotEqual, newTicker)
			}
			if tc.newMaxSyncThreads != 0 {
				test.That(t, b.sync.MaxSyncThreads, test.ShouldEqual, tc.newMaxSyncThreads)
			}
		})
	}
}

func getCapturedData(filePaths []string) (int, []*v1.SensorData, error) {
	var ret []*v1.SensorData
	var numFiles int
	for _, f := range filePaths {
		readings, err := readCaptureFileReadings(f)
		if err != nil {
			return 0, nil, err
		}
		if len(readings) > 0 {
			numFiles++
		}
		ret = append(ret, readings...)
	}
	return numFiles, ret, nil
}

func readCaptureFileReadings(path string) ([]*v1.SensorData, error) {
	osFile, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer osFile.Close()
	dcFile, err := data.ReadCaptureFile(osFile)
	if err != nil {
		return nil, err
	}
	var ret []*v1.SensorData
	for {
		next, err := dcFile.ReadNext()
		if errors.Is(err, io.EOF) {
			return ret, nil
		}
		if err != nil {
			return nil, err
		}
		ret = append(ret, next)
	}
}

// requestKey returns a stable content key for an upload request; distinct capture
// files differ by their sensor-data timestamps. Deterministic marshaling keeps the
// bytes stable across retries regardless of proto map ordering.
func requestKey(r *v1.DataCaptureUploadRequest) string {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
	if err != nil {
		return r.String()
	}
	return string(b)
}

func getUploadedData(urs []*v1.DataCaptureUploadRequest) []*v1.SensorData {
	var syncedData []*v1.SensorData
	for _, ur := range urs {
		sd := ur.GetSensorContents()
		syncedData = append(syncedData, sd...)
	}
	return syncedData
}

func compareSensorData(t *testing.T, dataType v1.DataType, act, exp []*v1.SensorData) {
	t.Helper()
	if len(act) == 0 && len(exp) == 0 {
		return
	}

	// Sort both by time requested.
	sort.SliceStable(act, func(i, j int) bool {
		diffRequested := act[j].GetMetadata().GetTimeRequested().AsTime().Sub(act[i].GetMetadata().GetTimeRequested().AsTime())
		switch {
		case diffRequested > 0:
			return true
		case diffRequested == 0:
			return act[j].GetMetadata().GetTimeReceived().AsTime().Sub(act[i].GetMetadata().GetTimeReceived().AsTime()) > 0
		default:
			return false
		}
	})
	sort.SliceStable(exp, func(i, j int) bool {
		diffRequested := exp[j].GetMetadata().GetTimeRequested().AsTime().Sub(exp[i].GetMetadata().GetTimeRequested().AsTime())
		switch {
		case diffRequested > 0:
			return true
		case diffRequested == 0:
			return exp[j].GetMetadata().GetTimeReceived().AsTime().Sub(exp[i].GetMetadata().GetTimeReceived().AsTime()) > 0
		default:
			return false
		}
	})

	test.That(t, len(act), test.ShouldEqual, len(exp))

	for i := range act {
		test.That(t, act[i].GetMetadata(), test.ShouldResemble, exp[i].GetMetadata())
		if dataType == v1.DataType_DATA_TYPE_TABULAR_SENSOR {
			test.That(t, act[i].GetStruct(), test.ShouldResemble, exp[i].GetStruct())
		} else {
			test.That(t, act[i].GetBinary(), test.ShouldResemble, exp[i].GetBinary())
		}
	}
}

func waitUntilNoFiles(dir string) {
	totalWait := waitTime * 3
	waitPerCheck := time.Millisecond * 10
	iterations := int(totalWait / waitPerCheck)
	files := getAllFileInfos(dir)
	for i := 0; i < iterations; i++ {
		if len(files) == 0 {
			return
		}
		time.Sleep(waitPerCheck)
		files = getAllFileInfos(dir)
	}
}

func populateFileContents(fileContents []byte) []byte {
	for i := 0; i < 1000; i++ {
		fileContents = append(fileContents, []byte("happy cows come from california\n")...)
	}

	return fileContents
}

// newMockCameraWithImages creates a mock camera that implements ImagesFunc.
// ImagesFunc returns a single JPEG image.
func newMockCameraWithImages(t *testing.T, imgPng image.Image) *inject.Camera {
	return &inject.Camera{
		ImagesFunc: func(
			ctx context.Context,
			filterSourceNames []string,
			extra map[string]interface{},
		) ([]camera.NamedImage, resource.ResponseMetadata, error) {
			t.Helper()
			imgBytes, err := rimage.EncodeImage(ctx, imgPng, utils.MimeTypeJPEG)
			test.That(t, err, test.ShouldBeNil)
			namedImg, err := camera.NamedImageFromBytes(imgBytes, "", utils.MimeTypeJPEG, data.Annotations{})
			test.That(t, err, test.ShouldBeNil)
			return []camera.NamedImage{namedImg}, resource.ResponseMetadata{CapturedAt: time.Now()}, nil
		},
	}
}

func newImgPng(t *testing.T) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	var imgBuf bytes.Buffer
	test.That(t, png.Encode(&imgBuf, img), test.ShouldBeNil)
	imgPng, err := png.Decode(bytes.NewReader(imgBuf.Bytes()))
	test.That(t, err, test.ShouldBeNil)
	return imgPng
}
