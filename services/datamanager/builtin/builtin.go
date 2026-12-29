// Package builtin captures data from a robot's components, persists the captured data to disk and sync it to the cloud
// when possible.
package builtin

// Design note:
// Builtin is a thin wrapper around builtin.capture and builtin.sync packages which manage data capture and data sync (respectively).
// Builtin can operate with either sync, capture, both or neither enabled.
// The main responsibility of the builtin package is to collect the dependencies required by sync and capture from resource graph
// and to provide a thread safe interface for resource graph to call into the datasync and data capture during initialization,
// reconfiguration, and shutdown.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	v1 "go.viam.com/api/app/datasync/v1"
	goutils "go.viam.com/utils"
	"google.golang.org/grpc"

	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/internal/cloud"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/services/datamanager"
	"go.viam.com/rdk/services/datamanager/builtin/capture"
	"go.viam.com/rdk/services/datamanager/builtin/shared"
	datasync "go.viam.com/rdk/services/datamanager/builtin/sync"
	"go.viam.com/rdk/services/slam"
	"go.viam.com/rdk/services/vision"
	"go.viam.com/rdk/utils"
)

var (
	// ErrCaptureDirectoryConfigurationDisabled happens when the viam-server is run with
	// `-untrusted-env` and the capture directory is not `~/.viam/capture`.
	ErrCaptureDirectoryConfigurationDisabled = errors.New("changing the capture directory is prohibited in this environment")
	// This clock only exists for tests.
	// At time of writing only a single test depends on it.
	// We should endevor to not add more tests that depend on it unless absolutiely necessary.
	clk = clock.New()

	// processStartTime is recorded at package init, which is guaranteed to happen before
	// any collector can be created and therefore before this process can open any .prog
	// file. renameOrphanedProgFilesToCapture uses it to distinguish orphaned .prog files
	// from live ones.
	processStartTime = time.Now()
)

const capturePollFrequency = 100 * time.Millisecond

// A clock source answers two DoCommands with {"sim_time_s": <seconds on its own clock>}:
// {"get_sim_time": {}} at once, and {"wait_for_sim_time": <seconds>} once it has run to that
// time, where it then holds until the next wait. A wait that gives up early (a paused or
// reset simulator) also carries "reached": false.
const (
	getSimTimeCommand     = "get_sim_time"
	waitForSimTimeCommand = "wait_for_sim_time"
	simTimeSecondsKey     = "sim_time_s"
	simTimeReachedKey     = "reached"
	// clockIdlePollInterval is how often the capture clock is refreshed while no collector
	// is waiting on it, and how long a failing clock source is left alone.
	clockIdlePollInterval = 100 * time.Millisecond
	// markTolerance is how far, in seconds, a simulator may stop past the time asked for
	// and still count as on it: its time is a float sum of physics steps.
	markTolerance = 1e-6
)

// In order for a collector to be captured by Data Capture, it must be included as a weak dependency.
func init() {
	constructor := func(
		ctx context.Context,
		deps resource.Dependencies,
		conf resource.Config,
		logger logging.Logger,
	) (datamanager.Service, error) {
		// we inject v1.NewDataSyncServiceClient and datasync.ConnToConnectivityStateEnabled as dependencies for tests
		return New(
			ctx,
			deps,
			conf,
			v1.NewDataSyncServiceClient,
			logger,
		)
	}
	resource.RegisterService(
		datamanager.API,
		resource.DefaultServiceModel,
		resource.Registration[datamanager.Service, *Config]{
			Constructor: constructor,
			WeakDependencies: []resource.Matcher{
				resource.TypeMatcher{Type: resource.APITypeComponentName},
				resource.SubtypeMatcher{Subtype: slam.SubtypeName},
				resource.SubtypeMatcher{Subtype: vision.SubtypeName},
			},
		},
	)
}

// builtIn initializes and orchestrates data capture and data sync based on the config.
type builtIn struct {
	resource.Named
	logger logging.Logger

	mu                 sync.Mutex
	capture            *capture.Capture
	sync               *datasync.Sync
	diskSummaryTracker *diskSummaryTracker
	// renameOrphanProgFilesOnce ensures the orphaned .prog file cleanup runs at most
	// once per instance, on the first Reconfigure, before any collectors exist.
	renameOrphanProgFilesOnce sync.Once

	captureControlPoller *goutils.StoppableWorkers

	// captureClock is non-nil while the config names a clock source; clockSource is that
	// name. The clock outlives reconfigures so its time carries on across them.
	clockSource  string
	captureClock *data.SimCaptureClock
	clockPoller  *goutils.StoppableWorkers
}

// New returns a new builtin data manager service for the given robot.
func New(
	ctx context.Context,
	deps resource.Dependencies,
	conf resource.Config,
	cloudClientConstructor func(grpc.ClientConnInterface) v1.DataSyncServiceClient,
	logger logging.Logger,
) (datamanager.Service, error) {
	logger.CInfo(ctx, "New START")
	defer logger.CInfo(ctx, "New END")
	capture := capture.New(
		clk,
		logger.Sublogger("capture"),
	)
	// sync needs to be able to flush collectors so that in memory data can be flushed to disk before a given sync interval
	// or manual sync call
	sync := datasync.New(
		cloudClientConstructor,
		capture.FlushCollectors,
		clk,
		logger.Sublogger("sync"),
	)

	diskSummaryTracker := newDiskSummaryTracker(logger.Sublogger("disk_summary_tracker"))

	svc := &builtIn{
		Named:              conf.ResourceName().AsNamed(),
		logger:             logger,
		capture:            capture,
		sync:               sync,
		diskSummaryTracker: diskSummaryTracker,
	}

	if err := svc.BuiltInReconfigure(ctx, deps, conf); err != nil {
		return nil, err
	}
	return svc, nil
}

// Close releases all resources managed by data_manager.
func (b *builtIn) Close(ctx context.Context) error {
	b.logger.CInfo(ctx, "Close START")
	defer b.logger.CInfo(ctx, "Close END")

	b.stopCaptureControlPoller()
	b.stopClockPoller()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.diskSummaryTracker.close()
	b.capture.Close(ctx)
	b.sync.Close()
	return nil
}

// TODO: Determine desired behavior if sync is disabled. Do we want to allow
// manual syncs, then?
//       If so, how could a user cancel it?

// Sync performs a non-scheduled sync of the data in the capture directory.
// If automated sync is also enabled, calling Sync will upload the files,
// regardless of whether or not is the scheduled time.
func (b *builtIn) Sync(ctx context.Context, extra map[string]interface{}) error {
	b.logger.CInfo(ctx, "Sync START")
	defer b.logger.CInfo(ctx, "Sync END")
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sync.Sync(ctx, extra)
}

// Reconfigure updates the data manager service when the config has changed.
// At time of writing Reconfigure only returns an error in one of the following unrecoverable error cases:
//  1. There is some static (aka compile time) error which we currently are only able to detected at runtime:
//     a. Config isn't a NativeConfig,
//     b. resource graph didn't boot the internal cloud service before booting datamanager (which would be a resource graph bug)
//     c. the resource.Config.AssociatedAttributes were not of type *datamanager.AssociatedConfig
//     (which would be a bug in resource graph or in the collector framework code in resource graph)
//
// 2. The user is running data manager in an untrusted env (see the comment above ErrCaptureDirectoryConfigurationDisabled
// for more details) and has specified a non default capture directory.
//
// The only time long lived resources (aka goroutines) are booted is in the calls to capture.Reconfigure and sync.Reconfigure
// It is important that we only call those methods after we have checked for all errors, otherwise we could leak resources
// when errors occur.
// If an error occurs after the first Reconfigure call, data capture & data sync will continue to function using the old config
// until a successful Reconfigure call is made or Close is called.
func (b *builtIn) BuiltInReconfigure(ctx context.Context, deps resource.Dependencies, conf resource.Config) error {
	b.logger.CInfo(ctx, "Reconfigure START")
	defer b.logger.CInfo(ctx, "Reconfigure END")
	c, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		// If this error occurs it is due to the builtin.Config not being a native config which is a
		// static error that could only be introduced at compile time.
		return err
	}

	if !utils.IsTrustedEnvironment(ctx) && c.CaptureDir != "" && c.CaptureDir != shared.ViamCaptureDotDir {
		// see comment above this error definition for when this happens
		return ErrCaptureDirectoryConfigurationDisabled
	}

	cloudConnSvc, err := resource.FromProvider[cloud.ConnectionService](deps, cloud.InternalServiceName)
	if err != nil {
		// If this error occurs it's a resource graph error
		return err
	}

	captureConfig := c.captureConfig(b.logger)
	collectorConfigsByResource, err := lookupCollectorConfigsByResource(deps, conf, captureConfig.CaptureDir, b.logger)
	if err != nil {
		// If this error occurs it's a resource graph error
		return err
	}

	if err := os.MkdirAll(captureConfig.CaptureDir, 0o700); err != nil {
		b.logger.CWarnf(ctx, "failed to create capture directory: %s", captureConfig.CaptureDir)
	}
	syncSensor, syncSensorEnabled := syncSensorFromDeps(c.SelectiveSyncerName, deps, b.logger)
	syncConfig := c.syncConfig(syncSensor, syncSensorEnabled, b.logger)

	controlSensor, controlSensorKey := captureControlSensorFromDeps(c.CaptureControlSensor, deps, b.logger)
	clockSource := clockSourceFromDeps(c.ClockSource, deps, b.logger)

	var frameSystem framesystem.Service
	if svc, err := resource.FromProvider[framesystem.Service](deps, framesystem.InternalServiceName); err != nil {
		b.logger.CWarnw(ctx, "frame system unavailable; GetWorldPose collectors will fail", "error", err)
	} else {
		frameSystem = svc
	}

	// Rename orphaned .prog files left behind by a previous viam-server process
	// (crash, power loss, kill) to .capture so sync uploads them. Runs async so
	// a large capture directory does not stall Reconfigure; the mtime guard
	// makes this safe — any .prog file written after process start belongs to a
	// live collector and is skipped.
	go b.renameOrphanProgFilesOnce.Do(func() { renameOrphanedProgFilesToCapture(captureConfig.CaptureDir, b.logger) })

	b.stopCaptureControlPoller()
	b.stopClockPoller()
	b.mu.Lock()
	defer b.mu.Unlock()

	switch {
	case clockSource == nil:
		b.captureClock, b.clockSource = nil, ""
	case b.captureClock == nil || b.clockSource != c.ClockSource:
		b.captureClock, b.clockSource = data.NewSimCaptureClock(time.Now()), c.ClockSource
	}
	if b.captureClock != nil {
		captureConfig.CaptureClock = b.captureClock
	}

	// These Reconfigure calls are the only methods in builtin.Reconfigure which create / destroy resources.
	// It is important that no errors happen for a given Reconfigure call after we begin calling Reconfigure on capture & sync
	// or we could leak goroutines, wasting resources and causing bugs due to duplicate work.
	shouldSync := func(ctx context.Context) bool {
		return syncConfig.SchedulerEnabled() && datasync.ReadyToSyncDirectories(ctx, syncConfig, b.logger)
	}

	b.diskSummaryTracker.reconfigure(syncConfig.SyncPaths(), syncConfig.SyncIntervalMins, shouldSync)
	b.capture.Reconfigure(ctx, frameSystem, collectorConfigsByResource, deps, captureConfig)
	b.sync.Reconfigure(ctx, syncConfig, cloudConnSvc)

	if controlSensor != nil && !captureConfig.CaptureDisabled {
		b.startCaptureControlPoller(controlSensor, controlSensorKey)
	}

	if b.captureClock != nil && !captureConfig.CaptureDisabled {
		captureClock := b.captureClock
		b.clockPoller = goutils.NewBackgroundStoppableWorkers(func(ctx context.Context) {
			followSimClock(ctx, clockSource, captureClock, b.logger)
		})
	}

	return nil
}

func (b *builtIn) stopClockPoller() {
	b.mu.Lock()
	oldPoller := b.clockPoller
	b.clockPoller = nil
	b.mu.Unlock()
	if oldPoller != nil {
		oldPoller.Stop()
	}
}

// clockSourceFromDeps resolves the clock source by name. Returns nil when none is configured
// or it cannot be found, in which case capture runs on the wall clock.
func clockSourceFromDeps(name string, deps resource.Dependencies, logger logging.Logger) resource.Resource {
	if name == "" {
		return nil
	}
	for depName, res := range deps {
		if depName.ShortName() == name {
			return res
		}
	}
	logger.Errorw("unable to find clock_source; capture will run on the wall clock until fixed or removed from config",
		"clock_source", name)
	return nil
}

// followSimClock keeps captureClock on source's simulated time. While a collector is waiting
// for its next reading, source is run to exactly that time and held there until the reading
// is taken, so a reading is of the instant it is timestamped with. While source does not
// answer, the clock stands still and so does capture.
func followSimClock(ctx context.Context, source resource.Resource, captureClock *data.SimCaptureClock, logger logging.Logger) {
	failing, following := false, false
	// held is whether source is stopped where captureClock reads.
	held := false
	for {
		if captureClock.WaitIdle(ctx) != nil {
			return
		}
		due, waiting := captureClock.NextDue()
		onDue := false
		var simSeconds float64
		var err error
		switch {
		case !waiting:
			held = false
			simSeconds, _, err = askSimTime(ctx, source, getSimTimeCommand, map[string]interface{}{})
		case !held:
			// A wait for a time already passed stops the simulator where it is.
			simSeconds, held, err = askSimTime(ctx, source, waitForSimTimeCommand, 0.0)
		default:
			target := captureClock.SimSeconds(due)
			simSeconds, held, err = askSimTime(ctx, source, waitForSimTimeCommand, target)
			onDue = held && simSeconds-target <= markTolerance
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if !failing {
				logger.Warnw("clock source did not report its time; capture is paused until it does", "error", err)
			}
			failing, held = true, false
		} else {
			failing = false
			if onDue {
				captureClock.AdvanceTo(due)
			} else {
				captureClock.SetSimTime(simSeconds)
			}
			if !following {
				following = true
				logger.Infow("capture clock following simulator", "sim_time_s", simSeconds, "clock", captureClock.Now())
			}
		}
		if err != nil || !waiting {
			select {
			case <-ctx.Done():
				return
			case <-time.After(clockIdlePollInterval):
			}
		}
	}
}

// askSimTime sends source one clock command and returns its simulated time, and whether it
// got as far as the command asked.
func askSimTime(ctx context.Context, source resource.Resource, command string, arg interface{}) (float64, bool, error) {
	resp, err := source.DoCommand(ctx, map[string]interface{}{command: arg})
	if err != nil {
		return 0, false, err
	}
	simSeconds, ok := resp[simTimeSecondsKey].(float64)
	if !ok {
		return 0, false, fmt.Errorf("%s response has no number under %q", command, simTimeSecondsKey)
	}
	reached, _ := resp[simTimeReachedKey].(bool)
	return simSeconds, reached, nil
}

// renameOrphanedProgFilesToCapture walks captureDir and renames orphaned .prog files
// to .capture, so that sync picks them up for upload. Corrupt or truncated orphans
// are renamed as-is: sync's existing handling uploads the readable prefix of
// truncated files and quarantines unparseable ones under failed/.
func renameOrphanedProgFilesToCapture(captureDir string, logger logging.Logger) {
	start := time.Now()
	var renamed, skippedGuard int

	//nolint:errcheck // the callback never returns an error; failures are logged and skipped
	filepath.WalkDir(captureDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A missing captureDir (MkdirAll above may have failed) lands here too.
			logger.Warnw("error walking capture directory while renaming orphaned .prog files; skipping",
				"path", path, "error", err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			// Files under failed/ are quarantined and deliberately not synced; renaming
			// there would be pointless. datasetUpload/ files upload via a separate path.
			if d.Name() == datasync.FailedDir || d.Name() == datasync.DatasetDir {
				return filepath.SkipDir
			}
			return nil
		}

		// Only plain .prog capture files; .progseq sequence files have different upload
		// semantics and are intentionally not handled here.
		if filepath.Ext(path) != data.InProgressCaptureFileExt {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			logger.Warnw("failed to stat .prog file; skipping", "path", path, "error", err)
			return nil
		}

		if !info.ModTime().Before(processStartTime) {
			// This file may be held open by a live collector.
			logger.Warnw("skipping .prog file modified after process start; it may be in use by a live collector",
				"path", path, "modTime", info.ModTime(), "processStartTime", processStartTime)
			skippedGuard++
			return nil
		}

		newPath := path[:len(path)-len(data.InProgressCaptureFileExt)] + data.CompletedCaptureFileExt
		if err := os.Rename(path, newPath); err != nil {
			logger.Warnw("failed to rename orphaned .prog file; skipping", "path", path, "error", err)
			return nil
		}

		renamed++
		return nil
	})

	// Log whenever something was renamed or the mtime guard fired.
	if renamed > 0 || skippedGuard > 0 {
		logger.Infow("finished renaming orphaned .prog files to .capture",
			"renamed", renamed, "skippedByModTimeGuard", skippedGuard, "elapsed", time.Since(start).String())
	}
}

func (b *builtIn) startCaptureControlPoller(
	controlSensor sensor.Sensor,
	controlSensorKey string,
) {
	if b.captureControlPoller != nil {
		b.logger.Warn("capture poller already running")
		return
	}

	b.captureControlPoller = goutils.NewBackgroundStoppableWorkers(
		func(ctx context.Context) {
			b.runCaptureControlPoller(ctx, controlSensor, controlSensorKey)
		},
	)
}

// stopCaptureControlPoller should be called before other calls to acquire b.mu to avoid deadlock
// as the poller goroutine holds b.mu while calling capture.SetCaptureConfigs.
func (b *builtIn) stopCaptureControlPoller() {
	b.mu.Lock()
	oldPoller := b.captureControlPoller
	b.captureControlPoller = nil
	b.mu.Unlock()
	if oldPoller != nil {
		oldPoller.Stop()
	}
}

// runCaptureControlPoller polls the capture control sensor at 10 Hz, applying capture configs
// and active sequences each tick. On invalid readings it reverts to the machine config.
func (b *builtIn) runCaptureControlPoller(
	ctx context.Context,
	s sensor.Sensor,
	key string,
) {
	ticker := time.NewTicker(capturePollFrequency)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		var newConfigs map[string]datamanager.CaptureConfigReading
		var newSequences []datamanager.SequenceReading

		readings, err := s.Readings(ctx, nil)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.logger.CWarnw(ctx, "error getting readings from capture control sensor; reverting to machine config and closing any open sequences",
				"error", err.Error())
		} else {
			var parseErr error
			newConfigs, parseErr = parseOverridesFromReadings(readings, key)
			if parseErr != nil {
				b.logger.CWarnw(ctx, "failed to parse capture config from sensor reading, reverting to machine config", "error", parseErr)
			} else if newConfigs == nil {
				b.logger.CDebugw(ctx, "capture control sensor returned no configs", "key", key, "readings", readings)
			} else {
				b.logger.CDebugw(ctx, "capture control sensor parsed configs", "count", len(newConfigs))
			}

			var seqErr error
			newSequences, seqErr = parseSequencesFromReadings(readings, b.logger)
			if seqErr != nil {
				b.logger.CWarnw(ctx, "failed to parse sequences from sensor reading; closing any open sequences",
					"error", seqErr)
			}
		}

		b.mu.Lock()
		if ctx.Err() != nil {
			b.mu.Unlock()
			return
		}
		b.capture.SetCaptureConfigs(newConfigs)
		b.capture.SetActiveSequences(newSequences)
		b.mu.Unlock()
	}
}

// captureControlSensorFromDeps resolves the control sensor from dependencies.
// Returns nil if no sensor is configured or the sensor cannot be found.
func captureControlSensorFromDeps(cfg *CaptureControlSensorConfig, deps resource.Dependencies,
	logger logging.Logger,
) (sensor.Sensor, string) {
	if cfg == nil || cfg.Name == "" {
		return nil, ""
	}
	s, err := sensor.FromProvider(deps, cfg.Name)
	if err != nil {
		logger.Errorw(
			"unable to initialize capture control sensor; controls will not apply until fixed or removed from config",
			"error", err.Error(),
		)
		return nil, ""
	}
	if cfg.Key == "" {
		logger.Error("missing key for capture_control_sensor readings")
		return nil, ""
	}
	return s, cfg.Key
}

// parseOverridesFromReadings extracts capture config overrides from sensor readings into a map.
func parseOverridesFromReadings(readings map[string]interface{}, key string) (map[string]datamanager.CaptureConfigReading, error) {
	raw, ok := readings[key]
	if !ok {
		return nil, nil
	}
	jsonBytes, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal reading: %w", err)
	}
	var controlList []datamanager.CaptureConfigReading
	if err := json.Unmarshal(jsonBytes, &controlList); err != nil {
		return nil, fmt.Errorf("failed to unmarshal reading: %w", err)
	}
	if len(controlList) == 0 {
		return nil, nil
	}
	result := make(map[string]datamanager.CaptureConfigReading, len(controlList))
	for _, reading := range controlList {
		result[capture.DataCaptureConfigKey(reading.ResourceName, reading.MethodName)] = reading
	}
	return result, nil
}

// parseSequencesFromReadings extracts active sequences from readings under SequencesKey.
// Entries with no resources are dropped.
func parseSequencesFromReadings(
	readings map[string]interface{}, logger logging.Logger,
) ([]datamanager.SequenceReading, error) {
	raw, ok := readings[datamanager.SequencesKey]
	if !ok {
		return nil, nil
	}
	jsonBytes, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal sequences reading: %w", err)
	}
	var sequences []datamanager.SequenceReading
	if err := json.Unmarshal(jsonBytes, &sequences); err != nil {
		return nil, fmt.Errorf("failed to unmarshal sequences reading: %w", err)
	}
	if len(sequences) == 0 {
		return nil, nil
	}
	result := make([]datamanager.SequenceReading, 0, len(sequences))
	for i, s := range sequences {
		if len(s.Resources) == 0 {
			logger.Warnw("sequence reading has no resources; dropping", "index", i)
			continue
		}
		result = append(result, s)
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

func syncSensorFromDeps(name string, deps resource.Dependencies, logger logging.Logger) (sensor.Sensor, bool) {
	if name == "" {
		return nil, false
	}
	syncSensor, err := sensor.FromProvider(deps, name)
	if err != nil {
		// see sync.Config for how this affects whether or not scheduled sync will run
		logger.Errorw(
			"unable to initialize selective syncer; will not schedule sync at all until fixed or removed from config", "error", err.Error(),
		)
		return nil, true
	}
	return syncSensor, true
}

// Lookup the collector configs associated with the data manager service.
func lookupCollectorConfigsByResource(
	deps resource.Dependencies,
	resConfig resource.Config,
	captureDir string,
	logger logging.Logger,
) (capture.CollectorConfigsByResource, error) {
	collectorConfigsByResource := capture.CollectorConfigsByResource{}
	resolver := capture.NewCollectorResolver(deps)
	for _, rawAssocCfg := range resConfig.AssociatedAttributes {
		assocCfg, err := utils.AssertType[*datamanager.AssociatedConfig](rawAssocCfg)
		if err != nil {
			// This would only happen if there is a bug in resource graph
			return nil, err
		}

		for _, collectorConfig := range assocCfg.CaptureMethods {
			// we need to set the CaptureDirectory to that in the data manager config
			collectorConfig.CaptureDirectory = captureDir
			resolved, res, err := resolver.Resolve(collectorConfig)
			if err != nil {
				logger.Warnw("datamanager failed to resolve capture resource from config", "error", err)
				continue
			}
			collectorConfigsByResource[res] = append(collectorConfigsByResource[res], resolved)
		}
	}
	return collectorConfigsByResource, nil
}

// TODO (DATA-4528): Don't ignore the extra field in the UploadBinaryDataToDatasets request.
func (b *builtIn) UploadBinaryDataToDatasets(ctx context.Context,
	binaryData []byte,
	datasetIDs, tags []string,
	mimeType v1.MimeType,
	_ map[string]interface{},
) error {
	b.logger.CDebug(ctx, "UploadBinaryDataToDatasets START")
	defer b.logger.CDebug(ctx, "UploadBinaryDataToDatasets END")
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sync.UploadBinaryDataToDatasets(ctx, binaryData, datasetIDs, tags, mimeType)
}

// TODO (DATA-4528): Don't ignore the extra field in the UploadImageToDatasets request.
func (b *builtIn) UploadImageToDatasets(ctx context.Context,
	image image.Image,
	datasetIDs []string,
	tags []string,
	mimeType v1.MimeType,
	_ map[string]interface{},
) error {
	b.logger.CDebug(ctx, "UploadImageToDataset START")
	defer b.logger.CDebug(ctx, "UploadImageToDataset END")
	imgBytes, err := datamanager.ConvertImageToBytes(image, mimeType)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sync.UploadBinaryDataToDatasets(ctx, imgBytes, datasetIDs, tags, mimeType)
}

// UploadDataFromPath uploads a file or directory from the robot to the cloud.
func (b *builtIn) UploadDataFromPath(ctx context.Context, path string, uploadMetadata *v1.UploadMetadata, extra map[string]interface{}) (
	robot.UploadDataFromPathResult, error,
) {
	b.logger.CDebug(ctx, "UploadDataFromPath START")
	defer b.logger.CDebug(ctx, "UploadDataFromPath END")
	b.mu.Lock()
	syncer := b.sync
	b.mu.Unlock()
	return syncer.UploadDataFromPath(ctx, path, uploadMetadata, extra)
}

type dataManagerStats struct {
	SyncPaths syncPathsSummary
	DiskUsage diskUsageSummary
	Sync      datasync.FTDCSyncStats
	Upload    datasync.FTDCUploadStats
}

// Stats satisfies the ftdc.Statser interface and will return the disk usage and sync statistics.
func (b *builtIn) Stats() any {
	result := dataManagerStats{}

	diskSummary := b.diskSummaryTracker.getSummary()

	// Disk usage stats for the volume containing the main capture directory.
	result.DiskUsage = diskSummary.DiskUsage

	// Sync path stats.
	result.SyncPaths = diskSummary.SyncPaths

	// Upload and deleted file stats.
	if b.sync != nil {
		syncStats := b.sync.GetStats()
		result.Sync = syncStats.Sync
		result.Upload = syncStats.Upload
	}

	return result
}
