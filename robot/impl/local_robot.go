// Package robotimpl defines implementations of robot.Robot and robot.LocalRobot.
//
// It also provides a remote robot implementation that is aware that the robot.Robot
// it is working with is not on the same physical system.
package robotimpl

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	otelresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	otlpv1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/multierr"
	datasyncpb "go.viam.com/api/app/datasync/v1"
	packagespb "go.viam.com/api/app/packages/v1"
	goutils "go.viam.com/utils"
	"go.viam.com/utils/perf"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/cloud"
	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/gantry"
	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/ftdc"
	"go.viam.com/rdk/ftdc/sys"
	icloud "go.viam.com/rdk/internal/cloud"
	"go.viam.com/rdk/internal/otlpfile"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/operation"
	"go.viam.com/rdk/pointcloud"
	rprotoutils "go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/robot/jobmanager"
	"go.viam.com/rdk/robot/packages"
	"go.viam.com/rdk/robot/web"
	weboptions "go.viam.com/rdk/robot/web/options"
	"go.viam.com/rdk/services/datamanager"
	"go.viam.com/rdk/session"
	"go.viam.com/rdk/utils"
)

const localConfigPartID = "local-config"

// configTickerInterval is the wait between automatic reconfiguration attempts,
// measured from the end of the previous attempt.
const configTickerInterval = 5 * time.Second

// remotePathRefreshInterval is how often remote connection paths are refreshed and relays warned about.
const remotePathRefreshInterval = 15 * time.Minute

var _ = robot.LocalRobot(&localRobot{})

func init() {
	// Unfortunately Otel SDK doesn't have a way to reconfigure the resource
	// information so we need to set it here before any of the gRPC servers
	// access the global tracer provider.
	//nolint: errcheck
	trace.SetProvider(
		context.Background(),
		sdktrace.WithResource(
			otelresource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.ServiceName("rdk"),
				semconv.ServiceNamespace("viam.com"),
			),
		),
	)
}

// localRobot satisfies robot.LocalRobot and defers most
// logic to its manager.
type localRobot struct {
	// TODO: replace all usage of [utils.ViamDotDir] with this configurable value.
	homeDir string

	manager       *resourceManager
	mostRecentCfg atomic.Value // config.Config

	// followPartClient caches the robot client for the current follow_part target.
	followPartClientMu      sync.Mutex
	followPartClient        *client.RobotClient
	followPartClientAddress string

	operations              *operation.Manager
	sessionManager          session.Manager
	packageManager          packages.ManagerSyncer
	jobManager              *jobmanager.JobManager
	localPackages           packages.ManagerSyncer
	cloudConnSvc            icloud.ConnectionService
	logger                  logging.Logger
	activeBackgroundWorkers sync.WaitGroup
	// diskMonitor watches the volume holding downloaded packages. It is created once at startup
	// (the packages dir is fixed for the robot's lifetime) and stopped by Close.
	diskMonitor *diskSpaceMonitor

	// reconfigurationLock manages access to the resource graph and nodes. If either may change, this lock should be taken.
	reconfigurationLock sync.Mutex
	// reconfigureWorkers tracks goroutines spawned by reconfiguration functions. we only
	// wait on this group in tests to prevent goleak-related failures. however, we do not
	// wait on this group outside of testing, since the related goroutines may be running
	// outside code and have unexpected behavior.
	reconfigureWorkers         sync.WaitGroup
	cancelBackgroundWorkers    func()
	closeContext               context.Context
	triggerConfig              chan string
	configTicker               *time.Ticker
	revealSensitiveConfigDiffs bool
	shutdownCallback           func()

	// lastWeakAndOptionalDependentsRound stores the value of the resource graph's
	// logical clock when updateWeakAndOptionalDependents was called.
	lastWeakAndOptionalDependentsRound atomic.Int64

	// configRevision stores the revision of the latest config ingested during
	// reconfigurations along with a timestamp.
	configRevision   config.Revision
	configRevisionMu sync.RWMutex

	// internal services that are in the graph but we also hold onto
	webSvc   web.Service
	frameSvc framesystem.Service

	// map keyed by Module.Name. This is necessary to get the package manager to use a new folder
	// when a local tarball is updated.
	localModuleVersions map[string]semver.Version
	startFtdcOnce       sync.Once
	ftdc                *ftdc.FTDC

	// whether the robot is actively reconfiguring
	reconfiguring atomic.Bool

	// whether the maintenance sensor is holding back a config change that would change resources
	reconfigureBlocked atomic.Bool
	// resources of the last incoming config that got past the maintenance sensor, copied before default
	// services are added, so reconfigureBlocked compares like with like
	allowedResources atomic.Pointer[config.Config]

	// whether the robot is still initializing. this value controls what state will be
	// returned by the MachineStatus endpoint (initializing if true, running if false.)
	// configured based on the `Initial` value of applied `config.Config`s.
	initializing atomic.Bool

	traceClients atomic.Pointer[[]otlptrace.Client]
}

// ExportResourcesAsDot exports the resource graph as a DOT representation for
// visualization.
// DOT reference: https://graphviz.org/doc/info/lang.html
func (r *localRobot) ExportResourcesAsDot(index int) (resource.GetSnapshotInfo, error) {
	return r.manager.ExportDot(index)
}

// RemoteByName returns a remote robot by name. If it does not exist
// nil is returned.
func (r *localRobot) RemoteByName(name string) (robot.Robot, bool) {
	return r.manager.RemoteByName(name)
}

// WriteTraceMessages writes trace spans to any configured exporters.
func (r *localRobot) WriteTraceMessages(ctx context.Context, spans []*otlpv1.ResourceSpans) error {
	traceClients := r.traceClients.Load()
	if traceClients == nil {
		return nil
	}
	var err error
	for _, c := range *traceClients {
		err = stderrors.Join(err, c.UploadTraces(ctx, spans))
	}
	return err
}

// dataFromPathUploader is the capability interface localRobot type-asserts the configured
// data manager service for when UploadDataFromPath is called.
type dataFromPathUploader interface {
	UploadDataFromPath(ctx context.Context, path string, uploadMetadata *datasyncpb.UploadMetadata, extra map[string]interface{}) (
		robot.UploadDataFromPathResult, error)
}

// UploadDataFromPath uploads a file or directory to the cloud via the configured data manager service.
func (r *localRobot) UploadDataFromPath(ctx context.Context, path string, md *datasyncpb.UploadMetadata, extra map[string]interface{}) (
	robot.UploadDataFromPathResult, error,
) {
	names := datamanager.NamesFromRobot(r)
	if len(names) == 0 {
		return robot.UploadDataFromPathResult{}, errors.New("no data manager service configured")
	}
	svc, err := datamanager.FromProvider(r, names[0])
	if err != nil {
		return robot.UploadDataFromPathResult{}, err
	}
	uploader, ok := svc.(dataFromPathUploader)
	if !ok {
		return robot.UploadDataFromPathResult{}, errors.New("data manager does not support UploadDataFromPath")
	}
	return uploader.UploadDataFromPath(ctx, path, md, extra)
}

// FindBySimpleNameAndAPI finds a resource by its simple name and API. This is queried through the
// resourceGetterForAPI for all incoming gRPC requests related to a resource. It returns a nil resource
// and an error when no resource, or multiple matching remote resources, are found. It unwraps a composite
// to the sub-resource serving that API, so a caller that type-asserts sees the real typed instance rather
// than the composite wrapper.
func (r *localRobot) FindBySimpleNameAndAPI(name string, api resource.API) (resource.Resource, error) {
	n, err := r.manager.resources.NodeBySimpleNameAndAPI(name, api)
	if err != nil {
		return nil, err
	}
	res, err := n.Resource()
	if err != nil {
		return nil, resource.NewNotAvailableError(resource.NewName(api, name), err)
	}
	return resource.SubresourceForAPI(res, api), nil
}

// ResourceByName returns a resource by name. It routes an api-specific name to FindBySimpleNameAndAPI
// and a simple, API-less name to resourceBySimpleName. It is only called internally, for some
// dependency calculation and session code.
func (r *localRobot) ResourceByName(name resource.Name) (resource.Resource, error) {
	if name.API == (resource.API{}) {
		return r.resourceBySimpleName(name.Name)
	}
	return r.FindBySimpleNameAndAPI(name.Name, name.API)
}

// resourceBySimpleName resolves a simple (API-less) name to its single resource. A composite serves
// several APIs but is one identity, so it resolves to one match, the multi-API handle. A genuine same-name
// collision across distinct resources returns several matches and is an error.
func (r *localRobot) resourceBySimpleName(name string) (resource.Resource, error) {
	matches := r.manager.resources.FindAllBySimpleName(name)
	switch len(matches) {
	case 0:
		return nil, resource.NewNotFoundError(resource.SimpleName(name))
	case 1:
		// Resolve the raw graph node (not the localRobot FindBySimpleNameAndAPI, which unwraps a
		// composite to one API's sub) so the full multi-API handle is returned.
		match := matches[0]
		n, err := r.manager.resources.NodeBySimpleNameAndAPI(name, match.API)
		if err != nil {
			return nil, err
		}
		res, err := n.Resource()
		if err != nil {
			return nil, resource.NewNotAvailableError(match, err)
		}
		return res, nil
	default:
		return nil, errors.Errorf(
			"multiple resources share the simple name %q across distinct APIs (%s); look it up by its fully qualified name instead",
			name, resource.NamesToStrings(matches),
		)
	}
}

// RemoteNames returns the names of all known remote robots.
func (r *localRobot) RemoteNames() []string {
	return r.manager.RemoteNames()
}

// ResourceNames returns the names of all known resources.
func (r *localRobot) ResourceNames() []resource.Name {
	return r.manager.ResourceNames()
}

// ResourceRPCAPIs returns all known resource RPC APIs in use.
func (r *localRobot) ResourceRPCAPIs() []resource.RPCAPI {
	return r.manager.ResourceRPCAPIs()
}

// OperationManager returns the operation manager for the robot.
func (r *localRobot) OperationManager() *operation.Manager {
	return r.operations
}

// SessionManager returns the session manager for the robot.
func (r *localRobot) SessionManager() session.Manager {
	return r.sessionManager
}

// PackageManager returns the package manager for the robot.
func (r *localRobot) PackageManager() packages.Manager {
	return r.packageManager
}

// Close attempts to cleanly close down all constituent parts of the robot. It does not wait on reconfigureWorkers,
// as they may be running outside code and have unexpected behavior.
func (r *localRobot) Close(ctx context.Context) error {
	// we will stop and close web ourselves since modules need it to be
	// removed properly and in the right order, so grab it before its removed
	// from the graph/closed automatically.
	if r.webSvc != nil {
		// we may not have the web service if we closed prematurely
		r.webSvc.Stop()
	}
	if r.cancelBackgroundWorkers != nil {
		r.cancelBackgroundWorkers()
		r.cancelBackgroundWorkers = nil
		if r.configTicker != nil {
			r.configTicker.Stop()
		}
	}
	r.activeBackgroundWorkers.Wait()
	r.diskMonitor.stop() // nil-safe
	r.sessionManager.Close()
	r.evictFollowPartClient(ctx)

	var err error
	if r.cloudConnSvc != nil {
		err = multierr.Combine(err, r.cloudConnSvc.Close(ctx))
	}
	if r.manager != nil {
		r.reconfigurationLock.Lock()
		err = multierr.Combine(err, r.manager.Close(ctx))
		r.reconfigurationLock.Unlock()
	}
	if r.packageManager != nil {
		err = multierr.Combine(err, r.packageManager.Close(ctx))
	}
	if r.jobManager != nil {
		err = multierr.Combine(err, r.jobManager.Close())
	}
	if r.webSvc != nil {
		err = multierr.Combine(err, r.webSvc.Close(ctx))
	}
	if r.ftdc != nil {
		r.ftdc.StopAndJoin(ctx)
	}

	err = multierr.Combine(err, trace.Shutdown(ctx))

	return err
}

// Kill will attempt to kill any processes on the system started by the robot as quickly as possible.
// This operation is not clean and will not wait for completion.
func (r *localRobot) Kill() {
	r.manager.Kill()
}

// StopAll cancels all current and outstanding operations for the robot and stops all actuators and movement.
func (r *localRobot) StopAll(ctx context.Context, extra map[resource.Name]map[string]interface{}) error {
	// Cancel other outstanding operations (e.g. in-flight moves), but not the StopAll
	// operation itself. Canceling the current op would cancel ctx before actuator.Stop
	// and cause modular resource Stop RPCs to fail with context canceled.
	currentOp := operation.Get(ctx)
	for _, op := range r.OperationManager().All() {
		if currentOp != nil && op == currentOp {
			continue
		}
		op.Cancel()
	}

	// Ensure actuator stops still run if the request context is canceled (client
	// disconnect, or any residual cancellation). Matches motion's stop-on-error pattern.
	stopCtx := context.WithoutCancel(ctx)

	// Stop all stoppable resources. A composite surfaces as N names (one per API); unwrap each to its sub
	// and dedup on the sub, so a shared impl stops once but separate per-API controllers each stop.
	resourceErrs := make(map[string]error)
	stopped := make(map[resource.Resource]bool)
	for _, name := range r.ResourceNames() {
		node, err := r.manager.resources.NodeBySimpleNameAndAPI(name.Name, name.API)
		if err != nil {
			resourceErrs[name.Name] = err
			continue
		}
		raw, err := node.Resource()
		if err != nil {
			resourceErrs[name.Name] = err
			continue
		}
		sub := resource.SubresourceForAPI(raw, name.API)
		actuator, ok := sub.(resource.Actuator)
		if !ok {
			continue
		}
		if stopped[sub] {
			continue
		}
		stopped[sub] = true
		if err := actuator.Stop(stopCtx, extra[name]); err != nil {
			resourceErrs[name.Name] = err
		}
	}

	var errs error
	for k, v := range resourceErrs {
		errs = multierr.Combine(errs, errors.Errorf("failed to stop component named %s with error %v", k, v))
	}
	return errs
}

// Config returns a config representing the current state of the robot.
func (r *localRobot) Config() *config.Config {
	cfg := r.mostRecentCfg.Load().(config.Config)

	// Use resource manager to generate Modules, Remotes, Components, Processes
	// and Services.
	//
	// NOTE(benji): it would be great if the resource manager could somehow
	// generate Cloud, Packages, Network and Auth fields.
	generatedCfg := r.manager.createConfig()
	cfg.Modules = generatedCfg.Modules
	cfg.Remotes = generatedCfg.Remotes
	cfg.Components = generatedCfg.Components
	cfg.Processes = generatedCfg.Processes
	cfg.Services = generatedCfg.Services

	return &cfg
}

// Logger returns the logger the robot is using.
func (r *localRobot) Logger() logging.Logger {
	return r.logger
}

// StartWeb starts the web server, will return an error if server is already up.
func (r *localRobot) StartWeb(ctx context.Context, o weboptions.Options) (err error) {
	ret := r.webSvc.Start(ctx, o)
	r.startFtdcOnce.Do(func() {
		if r.ftdc != nil {
			r.ftdc.Start()
		}
	})
	return ret
}

// StopWeb stops the web server, will be a noop if server is not up.
func (r *localRobot) StopWeb() {
	r.webSvc.Stop()
}

// WebAddress return the web service's address.
func (r *localRobot) WebAddress() (string, error) {
	return r.webSvc.Address(), nil
}

// ModuleAddress return the module service's address.
func (r *localRobot) ModuleAddresses() (config.ParentSockAddrs, error) {
	return r.webSvc.ModuleAddresses(), nil
}

func (r *localRobot) sendTriggerConfig(caller string) {
	if r.closeContext.Err() != nil {
		return
	}

	// Attempt to trigger completeConfig goroutine execution when called,
	// but does not block if triggerConfig is full.
	select {
	case <-r.closeContext.Done():
		return
	case r.triggerConfig <- caller:
	default:
		r.Logger().CDebugw(
			r.closeContext,
			"attempted to trigger reconfiguration, but there is already one queued.",
			"caller", caller,
		)
	}
}

func (r *localRobot) updateRemotesAndRetryResourceConfigure() bool {
	r.reconfigurationLock.Lock()
	defer r.reconfigurationLock.Unlock()

	anyChanges := r.manager.updateRemotesResourceNames(r.closeContext)
	if r.manager.anyResourcesNotConfigured() {
		anyChanges = true
		r.manager.completeConfig(r.closeContext, r, false)
	}
	if anyChanges {
		r.updateWeakAndOptionalDependents(r.closeContext)
	}
	return anyChanges
}

// completeConfigWorker tries to complete the config and update weak/optional dependencies
// if any resources are not configured. It will also update the resource graph if remotes
// have changed. It executes every 5 seconds or when manually triggered. Manual triggers
// are sent when changes in remotes are detected and in testing.
func (r *localRobot) completeConfigWorker() {
	for {
		if r.closeContext.Err() != nil {
			return
		}

		var trigger string
		select {
		case <-r.closeContext.Done():
			return
		case <-r.configTicker.C:
			trigger = "ticker"
		case trigger = <-r.triggerConfig:
			r.logger.CDebugw(r.closeContext, "configuration attempt triggered by caller", "trigger", trigger)
		}
		anyChanges := r.updateRemotesAndRetryResourceConfigure()
		if anyChanges {
			r.logger.CDebugw(r.closeContext, "configuration attempt completed with changes", "trigger", trigger)
		}
		// Reset so the next tick arrives a full interval after this attempt ended,
		// discarding any tick that fired while it was running.
		// this relies on go 1.23.0 that makes Tickers unbuffered by default
		r.configTicker.Reset(configTickerInterval)
	}
}

func newWithResources(
	ctx context.Context,
	cfg *config.Config,
	resources map[resource.Name]resource.Resource,
	conn rpc.ClientConn,
	logger logging.Logger,
	opts ...Option,
) (robot.LocalRobot, error) {
	var rOpts options
	var err error
	for _, opt := range opts {
		opt.apply(&rOpts)
	}

	partID := localConfigPartID
	if cfg.Cloud != nil {
		partID = cfg.Cloud.ID
	}

	var ftdcWorker *ftdc.FTDC
	if rOpts.enableFTDC {
		// CloudID is also known as the robot part id.
		//
		// RSDK-9369: We create a new FTDC worker, but do not yet start it. This is because the
		// `webSvc` gets registered with FTDC before we construct the underlying
		// `webSvc.rpcServer`. Which happens when calling `localRobot.StartWeb`. We've postponed
		// starting FTDC to when that method is called (the first time).
		//
		// As per the FTDC.Statser interface documentation, the return value of `webSvc.Stats` must
		// always have the same schema. Otherwise we risk the ftdc "schema" getting out of sync with
		// the data being written. Having `webSvc.Stats` conform to the API requirements is
		// challenging when we want to include stats from the `rpcServer`.
		//
		// RSDK-9369 can be reverted, having the FTDC worker getting started here, when we either:
		// - Relax the requirement that successive calls to `Stats` have the same schema or
		// - Guarantee that the `rpcServer` is initialized (enough) when the web service is
		//   constructed to get a valid copy of its stats object (for the schema's sake). Even if
		//   the web service has not been "started".
		ftdcDir := ftdc.DefaultDirectory(utils.ViamDotDir, partID)
		ftdcLogger := logger.Sublogger("ftdc")
		ftdcWorker = ftdc.NewWithUploader(ftdcDir, conn, partID, ftdcLogger)
		if statser, err := sys.NewSelfSysUsageStatser(); err == nil {
			ftdcWorker.Add("proc.viam-server", statser)
		}
		if statser, err := sys.NewNetUsageStatser(); err == nil {
			ftdcWorker.Add("net", statser)
		}
	}

	homeDir := utils.ViamDotDir
	if rOpts.viamHomeDir != "" {
		homeDir = rOpts.viamHomeDir
	}
	// Derive the packages dir from this robot's home dir (rather than the global
	// config.DefaultPackagesDir) so that WithViamHomeDir fully isolates package storage in tests.
	packagesDir := filepath.Join(homeDir, config.PackagesDirName)

	closeCtx, cancel := context.WithCancel(ctx)
	r := &localRobot{
		homeDir: homeDir,
		manager: newResourceManager(
			resourceManagerOptions{
				debug:              cfg.Debug,
				fromCommand:        cfg.FromCommand,
				allowInsecureCreds: cfg.AllowInsecureCreds,
				untrustedEnv:       cfg.UntrustedEnv,
				tlsConfig:          cfg.Network.TLSConfig,
				ftdc:               ftdcWorker,
			},
			logger,
		),
		operations:              operation.NewManager(logger),
		logger:                  logger,
		closeContext:            closeCtx,
		cancelBackgroundWorkers: cancel,
		// triggerConfig buffers 1 message so that we can queue up to 1 reconfiguration attempt
		// (as long as there is 1 queued, further messages can be safely discarded).
		triggerConfig:              make(chan string, 1),
		configTicker:               nil,
		revealSensitiveConfigDiffs: rOpts.revealSensitiveConfigDiffs,
		cloudConnSvc:               icloud.NewCloudConnectionService(cfg.Cloud, conn, logger),
		shutdownCallback:           rOpts.shutdownCallback,
		localModuleVersions:        make(map[string]semver.Version),
		ftdc:                       ftdcWorker,
	}

	r.mostRecentCfg.Store(config.Config{})

	var heartbeatWindow time.Duration
	if cfg.Network.Sessions.HeartbeatWindow == 0 {
		heartbeatWindow = config.DefaultSessionHeartbeatWindow
	} else {
		heartbeatWindow = cfg.Network.Sessions.HeartbeatWindow
	}
	r.sessionManager = robot.NewSessionManager(r, heartbeatWindow)

	var successful bool
	defer func() {
		if !successful {
			if err := r.Close(context.Background()); err != nil {
				logger.CErrorw(ctx, "failed to close robot down after startup failure", "error", err)
			}
		}
	}()

	packageLogger := logger.Sublogger("package_manager")

	if cfg.Cloud != nil && cfg.Cloud.AppAddress != "" {
		r.packageManager = packages.NewDeferredPackageManager(
			ctx,
			func(ctx context.Context) (packagespb.PackageServiceClient, error) {
				_, cloudConn, err := r.cloudConnSvc.AcquireConnection(ctx)
				return packagespb.NewPackageServiceClient(cloudConn), err
			},
			cfg.Cloud,
			packagesDir,
			packageLogger,
		)
	} else {
		r.logger.CDebug(ctx, "Using no-op PackageManager when Cloud config is not available")
		r.packageManager = packages.NewNoopManager()
	}
	r.localPackages, err = packages.NewLocalManager(packagesDir, packageLogger)
	if err != nil {
		return nil, err
	}

	// Periodically warn if the volume holding downloaded packages is low on free space.
	r.diskMonitor = newDiskSpaceMonitor(packagesDir, r.logger)

	// we assume these never appear in our configs and as such will not be removed from the
	// resource graph
	r.webSvc = web.New(r, logger, rOpts.webOptions...)
	if r.ftdc != nil {
		r.ftdc.Add("web", r.webSvc.RequestCounter())
		r.ftdc.Add("large_messages", rprotoutils.LargeMessageStatser{})
		r.ftdc.Add("remote_connections", remoteConnStatser{r.manager})
	}
	rprotoutils.SetLargeMessageLogger(logger.Sublogger("large_messages"))
	r.frameSvc, err = framesystem.New(ctx, resource.Dependencies{}, logger.Sublogger("framesystem"))
	if err != nil {
		return nil, err
	}

	// now that we're changing the resource graph, take the reconfigurationLock so
	// that other goroutines can't interleave
	r.reconfigurationLock.Lock()
	defer r.reconfigurationLock.Unlock()
	if err := r.manager.resources.AddNode(
		web.InternalServiceName,
		resource.NewConfiguredGraphNode(resource.Config{}, r.webSvc, builtinModel),
	); err != nil {
		return nil, err
	}
	if err := r.manager.resources.AddNode(
		framesystem.InternalServiceName,
		resource.NewConfiguredGraphNode(resource.Config{}, r.frameSvc, builtinModel),
	); err != nil {
		return nil, err
	}
	if err := r.manager.resources.AddNode(
		r.packageManager.Name(),
		resource.NewConfiguredGraphNode(resource.Config{}, r.packageManager, builtinModel),
	); err != nil {
		return nil, err
	}
	if err := r.manager.resources.AddNode(
		r.cloudConnSvc.Name(),
		resource.NewConfiguredGraphNode(resource.Config{}, r.cloudConnSvc, builtinModel),
	); err != nil {
		return nil, err
	}

	if err := r.webSvc.StartModule(ctx); err != nil {
		return nil, err
	}

	var cloudID string
	if cfg.Cloud != nil {
		cloudID = cfg.Cloud.ID
	}

	// Once web service is started, start module manager
	if err := r.manager.startModuleManager(
		closeCtx,
		r.webSvc.ModuleAddresses(),
		r.handleOrphanedResources,
		cfg.UntrustedEnv,
		homeDir,
		cloudID,
		logger,
		packagesDir,
		r.webSvc.ModPeerConnTracker(),
	); err != nil {
		return nil, err
	}

	if !rOpts.disableCompleteConfigWorker {
		r.activeBackgroundWorkers.Add(1)
		r.configTicker = time.NewTicker(configTickerInterval)
		// This goroutine will try to complete the config and update weak and optional
		// dependencies if any resources are not configured. It will also update the resource
		// graph when remotes changes or if manually triggered.
		goutils.ManagedGo(func() {
			r.completeConfigWorker()
		}, r.activeBackgroundWorkers.Done)
	}

	r.activeBackgroundWorkers.Add(1)
	goutils.ManagedGo(r.remotePathRefreshWorker, r.activeBackgroundWorkers.Done)

	// getResource is passed in to the jobmanager to have access to the resource graph.
	getResource := func(res string) (resource.Resource, error) {
		for _, name := range r.manager.AllNonCollidingResourceNames() {
			if name.Name == res {
				// SimpleName so a composite resolves to its whole handle, not one API's sub, for the job manager to dispatch.
				return r.ResourceByName(resource.SimpleName(name.Name))
			}
		}
		return nil, errors.Errorf("could not find the resource for name %s", res)
	}

	jobManager, err := jobmanager.New(ctx, logger, getResource, r.webSvc.ModuleAddresses())
	if err != nil {
		r.logger.CErrorw(ctx, "Job manager failed to start", "error", err)
	}
	r.jobManager = jobManager

	r.reconfigure(ctx, cfg, false)

	for name, res := range resources {
		node := resource.NewConfiguredGraphNode(resource.Config{}, res, unknownModel)
		if err := r.manager.resources.AddNode(name, node); err != nil {
			return nil, err
		}
	}

	if len(resources) != 0 {
		r.updateWeakAndOptionalDependents(ctx)
	}

	successful = true
	return r, nil
}

// New returns a new robot with parts sourced from the given config.
func New(
	ctx context.Context,
	cfg *config.Config,
	conn rpc.ClientConn,
	logger logging.Logger,
	opts ...Option,
) (robot.LocalRobot, error) {
	return newWithResources(ctx, cfg, nil, conn, logger, opts...)
}

// handleOrphanedResources is called by the module manager to handle resources
// orphaned due to module crashes. Resources passed into this function will be
// marked for rebuilding and handled by the completeConfig worker.
func (r *localRobot) handleOrphanedResources(ctx context.Context,
	rNames []resource.Name,
) {
	r.reconfigurationLock.Lock()
	defer r.reconfigurationLock.Unlock()
	// resource names passed into markRebuildResources are already closed as the module
	// crashed and thus do not need to be closed.
	r.manager.markRebuildResources(rNames)
	r.updateWeakAndOptionalDependents(ctx)
	r.sendTriggerConfig("module crash/restart handler")
}

// getDependencies derives a collection of dependencies from a robot for a given
// component's name. We don't use the resource manager for this information since it has
// not been constructed at this point.
//
// Dependencies affect both the build order of resources and the access resources have to
// each other. There are four types of dependencies. Not all dependency types affect build
// order, but all dependency types affect the access resources have to each other. The
// following is a list of dependency types and a description of their behaviors:
//
// - Explicit required dependencies
//   - DEPRECATED in documentation and rarely used
//   - Specified with `depends_on` in resources' JSON configs
//   - Can be used with both modular and non-modular resources
//   - Impact build order (an explicit required dependency on a resource ensures that the
//     dependency will be constructed before the resource)
//   - Allow access to a `resource.Resource` or gRPC client referencing the dependency in
//     the resource's constructor and reconfigure methods
//   - Cause a reconfigure of the resource if the dependency fails to reconfigure (no
//     longer allowing access to that dependency in the passed-in dependencies)
//
// - Implicit required dependencies
//   - Specified with the first return value from config validation
//   - Can be used with both modular and non-modular resources
//   - Impact build order (an implicit required dependency on a resource ensures that the
//     dependency will be constructed before the resource)
//   - Allow access to a `resource.Resource` or gRPC client referencing the dependency in
//     the resource's constructor and reconfigure methods
//   - Cause a reconfigure of the resource if the dependency fails to reconfigure (no
//     longer allowing access to that dependency in the passed-in dependencies)
//
// - Implicit optional dependencies
//   - Specified with the second return value from config validation
//   - Can be used with both modular and non-modular resources
//   - Allow access to a `resource.Resource` or gRPC client referencing the dependency in
//     the resource's constructor and reconfigure methods IFF that dependency exists and
//     has been successfully constructed
//   - Cause a reconfigure of the resource if the dependency successfully constructs or
//     fails to reconfigure (no longer allowing access to that dependency in the passed-in
//     dependencies)
//
// - Weak dependencies
//   - Specified at the time of resource registration by a set of `resource.Matcher`s
//   - Can only be used with non-modular resources
//   - Allow access to a `resource.Resource` or gRPC client referencing the dependency in
//     the resource's constructor and reconfigure methods IFF that dependency exists and
//     has been successfully constructed
//   - Cause a reconfigure of the resource if the dependency successfully constructs or
//     fails to reconfigure (no longer allowing access to that dependency in the passed-in
//     dependencies)
func (r *localRobot) getDependencies(
	rName resource.Name,
	gNode *resource.GraphNode,
) (resource.Dependencies, error) {
	deps, _, err := r.getDependenciesWithWeakOptionalSnapshot(rName, gNode)
	return deps, err
}

// getDependenciesWithWeakOptionalSnapshot is the implementation helper of getDependencies
// but also returns a snapshot of the graph-clock UpdatedAt value of every weak and optional
// dependency that was resolved into deps. The snapshot is what updateWeakAndOptionalDependents
// compares against to decide whether a resource actually needs to be reconfigured.
//
// Returning the snapshot from the same call that resolves dependencies guarantees the
// snapshot reflects what was passed to the resource.
func (r *localRobot) getDependenciesWithWeakOptionalSnapshot(
	rName resource.Name,
	gNode *resource.GraphNode,
) (resource.Dependencies, map[resource.Name]int64, error) {
	if deps := gNode.UnresolvedDependencies(); len(deps) != 0 {
		return nil, nil, errors.Errorf("resource has unresolved dependencies not found in machine config or connected remotes: %v", deps)
	}
	allDeps := make(resource.Dependencies)
	weakAndOptionalDepsSnapshot := map[resource.Name]int64{}

	for _, dep := range r.manager.resources.GetAllParentsOf(rName) {
		// Specifically call ResourceByName and not directly to the manager since this
		// will only return fully configured and available resources (not marked for removal
		// and no last error).
		prefixedName, res, err := r.manager.ResourceByName(dep)
		if err != nil {
			return nil, nil, &resource.DependencyNotReadyError{Name: dep.Name, Reason: err}
		}
		// Key a composite dependency under each API it serves, with that API's unwrapped sub, so a dependent
		// resolves it by whichever API it expects. An ordinary resource is the single (name, res) pair.
		for aliased, sub := range resource.SubsByName(prefixedName, res) {
			allDeps[aliased] = sub
		}
	}
	nodeConf := gNode.Config()
	weakDeps, weakSnap := r.getWeakDependenciesAndSnapshot(rName, nodeConf.API, nodeConf.Model)
	for weakDepName, weakDepRes := range weakDeps {
		if _, ok := allDeps[weakDepName]; ok {
			continue
		}
		allDeps[weakDepName] = weakDepRes
	}
	for name, clock := range weakSnap {
		weakAndOptionalDepsSnapshot[name] = clock
	}
	optDeps, optSnap := r.getOptionalDependenciesAndSnapshot(nodeConf)
	for optionalDepName, optionalDepRes := range optDeps {
		if _, ok := allDeps[optionalDepName]; ok {
			continue
		}
		allDeps[optionalDepName] = optionalDepRes
	}
	for name, clock := range optSnap {
		weakAndOptionalDepsSnapshot[name] = clock
	}

	return allDeps, weakAndOptionalDepsSnapshot, nil
}

func (r *localRobot) getWeakDependencyMatchers(api resource.API, model resource.Model) []resource.Matcher {
	reg, ok := resource.LookupRegistration(api, model)
	if !ok {
		return nil
	}
	return reg.WeakDependencies
}

// getOptionalDependenciesAndSnapshot resolves each entry in conf.ImplicitOptionalDependsOn
// and records its GraphNode.UpdatedAt at the moment of resolution. Resolving and
// snapshotting in the same pass keeps them consistent.
func (r *localRobot) getOptionalDependenciesAndSnapshot(
	conf resource.Config,
) (resource.Dependencies, map[resource.Name]int64) {
	optDeps := make(resource.Dependencies)
	snapshot := make(map[resource.Name]int64)
	found := make([]resource.Name, 0)
	for _, optionalDepNameString := range conf.ImplicitOptionalDependsOn {
		// If the name string is a fully qualified resource name, skip trying to match
		// by simple name.
		//
		// Not checking whether the resource actually exists because that is done later in the function.
		resolvedOptionalDepName, err := resource.NewFromString(optionalDepNameString)
		if err != nil {
			resolved, findErr := r.manager.resources.FindBySimpleName(optionalDepNameString)
			if findErr != nil {
				var multiErr *resource.MultipleMatchingNamesError
				if stderrors.As(findErr, &multiErr) {
					r.logger.Errorw(
						"Cannot resolve optional dependency for resource due to multiple matching names",
						"resource", conf.ResourceName().String(),
						"conflicts", resource.NamesToStrings(multiErr.Matches),
					)
				} else {
					r.logger.Infow(
						"Optional dependency for resource does not exist; not passing to constructor or reconfigure yet",
						"dependency", optionalDepNameString,
						"resource", conf.ResourceName().String(),
					)
				}
				continue
			}
			if resolved.String() == conf.ResourceName().String() {
				r.logger.Errorw("Resource cannot optionally depend on itself", "resource", conf.ResourceName().String())
				continue
			}
			// FindBySimpleName strips the prefix on the return, so set Name to the optionalDepNameString passed in
			// Pop the remote name off since callers won't be expecting it when accessing it in the resource
			// dependency map in a resource constructor.
			resolvedOptionalDepName = resolved.PopRemote()
			resolvedOptionalDepName.Name = optionalDepNameString
		}

		// Resolve through NodeBySimpleNameAndAPI so the Resource and its UpdatedAt
		// come from one *GraphNode, keeping deps and snapshot in lockstep.
		node, err := r.manager.resources.NodeBySimpleNameAndAPI(resolvedOptionalDepName.Name, resolvedOptionalDepName.API)
		if err != nil {
			r.logger.Infow(
				"Optional dependency for resource is not available; not passing to constructor or reconfigure yet",
				"dependency", resolvedOptionalDepName.String(),
				"resource", conf.ResourceName().String(),
				"error", err,
			)
			continue
		}
		optionalDep, err := node.Resource()
		if err != nil {
			r.logger.Infow(
				"Optional dependency for resource is not available; not passing to constructor or reconfigure yet",
				"dependency", resolvedOptionalDepName.String(),
				"resource", conf.ResourceName().String(),
				"error", err,
			)
			continue
		}

		// A composite serves several APIs, so key it under each with that API's sub. For an
		// ordinary resource this is the single (name, res) pair.
		for aliased, sub := range resource.SubsByName(resolvedOptionalDepName, optionalDep) {
			optDeps[aliased] = sub
			found = append(found, aliased)
			snapshot[aliased] = node.UpdatedAt()
		}
	}
	if len(conf.ImplicitOptionalDependsOn) > 0 {
		r.logger.Infow(
			"Found optional dependencies for resource",
			"resource", conf.ResourceName().String(),
			"dependencies", resource.NamesToStrings(found),
		)
	}

	return optDeps, snapshot
}

// weakOptionalDepClocksEqual reports whether two weak/optional dependency snapshots have
// identical key sets and identical clock values. A nil argument (no snapshot yet recorded)
// is never equal to any other.
func weakOptionalDepClocksEqual(a, b map[resource.Name]int64) bool {
	if a == nil || b == nil {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

// getWeakDependenciesAndSnapshot matches all currently-available resources against the
// caller's weak dependency matchers, returning the resolved dep map alongside a snapshot
// of each matched dep's GraphNode.UpdatedAt at the moment of resolution. Resolving and
// snapshotting in the same pass keeps them consistent.
func (r *localRobot) getWeakDependenciesAndSnapshot(
	resName resource.Name,
	api resource.API,
	model resource.Model,
) (resource.Dependencies, map[resource.Name]int64) {
	weakDepMatchers := r.getWeakDependencyMatchers(api, model)

	allNames := r.manager.AllNonCollidingResourceNames()
	deps := make(resource.Dependencies, len(allNames))
	snapshot := make(map[resource.Name]int64)
	for _, n := range allNames {
		if !(n.API.IsComponent() || n.API.IsService()) || n == resName {
			continue
		}
		// Resolve through NodeBySimpleNameAndAPI so the Resource and its UpdatedAt
		// come from one *GraphNode, keeping deps and snapshot in lockstep.
		node, err := r.manager.resources.NodeBySimpleNameAndAPI(n.Name, n.API)
		if err != nil {
			if !resource.IsDependencyNotReadyError(err) && !resource.IsNotAvailableError(err) {
				r.Logger().Debugw("error finding resource while getting weak dependencies", "resource", n, "error", err)
			}
			continue
		}
		res, err := node.Resource()
		if err != nil {
			// Wrap as NotAvailableError to match the prior ResourceByName behavior
			err = resource.NewNotAvailableError(n, err)
			if !resource.IsDependencyNotReadyError(err) && !resource.IsNotAvailableError(err) {
				r.Logger().Debugw("error finding resource while getting weak dependencies", "resource", n, "error", err)
			}
			continue
		}
		// res is the whole resource; for a composite that is the wrapper, so unwrap to the sub serving n's API.
		// A non-composite is its own sub.
		sub := resource.SubresourceForAPI(res, n.API)
		for _, matcher := range weakDepMatchers {
			if matcher.IsMatch(sub) {
				// Pop the remote name off since callers won't be expecting it when accessing it in the
				// resource dependency map in a resource constructor.
				popped := n.PopRemote()
				deps[popped] = sub
				snapshot[popped] = node.UpdatedAt()
				break
			}
		}
	}
	return deps, snapshot
}

func (r *localRobot) newResource(
	ctx context.Context,
	gNode *resource.GraphNode,
	conf resource.Config,
) (res resource.Resource, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Wrap(errors.Errorf("%v", r), "panic creating resource")
		}
	}()
	resName := conf.ResourceName()
	resInfo, ok := resource.LookupRegistration(resName.API, conf.Model)
	if !ok {
		unhealthyModules := r.manager.moduleManager.UnhealthyModules()
		var modules string
		if len(unhealthyModules) > 0 {
			sort.Strings(unhealthyModules)
			modules = fmt.Sprintf("May be in failing module: %v; ", unhealthyModules)
		}
		return nil, errors.Errorf("unknown resource type: API %v with model %v not registered; "+
			"%sThere may be no module in config that provides this model", resName.API, conf.Model, modules)
	}

	deps, weakOptionalSnapshot, err := r.getDependenciesWithWeakOptionalSnapshot(resName, gNode)
	if err != nil {
		return nil, err
	}

	c, ok := resource.LookupGenericAPIRegistration(resName.API)
	if ok {
		// If MaxInstance equals zero then there is not a limit on the number of resources
		if c.MaxInstance != 0 {
			if err := r.checkMaxInstance(resName.API, c.MaxInstance); err != nil {
				return nil, err
			}
		}
	}
	switch {
	case resInfo.Constructor != nil:
		res, err = resInfo.Constructor(ctx, deps, conf, gNode.Logger())
	case resInfo.DeprecatedRobotConstructor != nil:
		res, err = resInfo.DeprecatedRobotConstructor(ctx, r, conf, gNode.Logger())
	default:
		return nil, errors.Errorf("invariant: no constructor for %q", conf.API)
	}
	if err != nil {
		return nil, err
	}

	// If context has errored, even if construction succeeded we should close the resource and return the context error.
	// Use closeContext because otherwise any Close operations that rely on the context will immediately fail.
	// The deadline associated with the context passed in to this function is utils.GetResourceConfigurationTimeout.
	if ctx.Err() != nil {
		r.logger.CDebugw(ctx, "resource successfully constructed but context is done, closing constructed resource")
		return nil, multierr.Combine(ctx.Err(), res.Close(r.closeContext))
	}
	// Record the snapshot before SwapResource so it reflects what the constructor
	// actually received, not whatever the graph looks like by the time we get here.
	gNode.SetLastWeakOptionalDepsClocks(weakOptionalSnapshot)
	return res, nil
}

// updateWeakAndOptionalDependents will return early if no resource has been updated since the last
// time we updated weak and optional dependents, otherwise it will reconfigure every resource that
// has weak or optional dependents, regardless of whether anything has changed.
func (r *localRobot) updateWeakAndOptionalDependents(ctx context.Context) {
	if r.lastWeakAndOptionalDependentsRound.Load() >= r.manager.resources.CurrLogicalClockValue() {
		return
	}
	// Track the current value of the resource graph's logical clock. This will later be
	// used to determine if updateWeakAndOptionalDependents should be called during
	// completeConfig.
	r.lastWeakAndOptionalDependentsRound.Store(r.manager.resources.CurrLogicalClockValue())

	// Build the dependency sets for the internal services from every advertised per-API name, so a composite
	// contributes under each API it serves: allResources (every component/service) for the web service,
	// internalResources (rdk-internal resources) to reconfigure, and frameSystemDeps (just components) for the frame system.
	allResources := map[resource.Name]resource.Resource{}
	internalResources := map[resource.Name]resource.Resource{}
	frameSystemDeps := map[resource.Name]resource.Resource{}
	for _, n := range r.manager.AllNonCollidingResourceNames() {
		if !(n.API.IsComponent() || n.API.IsService()) {
			continue
		}
		res, err := r.FindBySimpleNameAndAPI(n.Name, n.API)
		if err != nil {
			if !resource.IsDependencyNotReadyError(err) && !resource.IsNotAvailableError(err) {
				r.Logger().CDebugw(ctx, "error finding resource during weak/optional dependent update", "resource", n, "error", err)
			}
			continue
		}
		allResources[n] = res
		switch {
		case n.API.Type.Namespace == resource.APINamespaceRDKInternal:
			internalResources[n] = res
		case n.API.IsComponent():
			frameSystemDeps[n] = res
		}
	}

	timeout := utils.GetResourceConfigurationTimeout(r.logger)
	// NOTE(erd): this is intentionally hard coded since these services are treated specially with
	// how they request dependencies or consume the robot's config. We should make an effort to
	// formalize these as servcices that while internal, obey the reconfigure lifecycle.
	// For example, the framesystem should depend on all input enabled components while the web
	// service depends on all resources.
	// For now, we pass all resources and empty configs.
	processInternalResources := func(resName resource.Name, res resource.Resource, resChan chan struct{}) {
		ctxWithTimeout, timeoutCancel := context.WithTimeout(ctx, timeout)
		defer timeoutCancel()

		cleanup := utils.SlowLogger(
			ctx,
			"Waiting for internal resource to complete reconfiguration during weak/optional dependencies update",
			"resource", resName.String(),
			r.logger,
		)
		defer cleanup()

		r.reconfigureWorkers.Add(1)
		goutils.PanicCapturingGo(func() {
			defer func() {
				resChan <- struct{}{}
				r.reconfigureWorkers.Done()
			}()
			// NOTE(cheukt): when adding internal services that reconfigure, also add them to
			// the check in `localRobot.resourceHasWeakDependencies`.
			switch resName {
			case web.InternalServiceName:
				if internalRes, ok := res.(resource.BuiltInResource); ok {
					if err := internalRes.BuiltInReconfigure(ctxWithTimeout, allResources, resource.Config{}); err != nil {
						r.Logger().CErrorw(
							ctx,
							"failed to reconfigure internal service during weak/optional dependencies update",
							"service", resName,
							"error", err,
						)
					}
				}
			case framesystem.InternalServiceName:
				if internalRes, ok := res.(resource.BuiltInResource); ok {
					fsCfg, err := r.FrameSystemConfig(ctxWithTimeout)
					if err != nil {
						r.Logger().CErrorw(
							ctx,
							"failed to reconfigure internal service during weak/optional dependencies update",
							"service", resName,
							"error", err,
						)
						break
					}
					err = internalRes.BuiltInReconfigure(ctxWithTimeout, frameSystemDeps, resource.Config{ConvertedAttributes: fsCfg})
					if err != nil {
						r.Logger().CErrorw(
							ctx,
							"failed to reconfigure internal service during weak/optional dependencies update",
							"service", resName,
							"error", err,
						)
					}
				}
			case packages.InternalServiceName, packages.DeferredServiceName, icloud.InternalServiceName:
			default:
				r.logger.CWarnw(
					ctx,
					"do not know how to reconfigure internal service during weak/optional dependencies update",
					"service", resName,
				)
			}
		})

		select {
		case <-resChan:
		case <-ctxWithTimeout.Done():
			if errors.Is(ctxWithTimeout.Err(), context.DeadlineExceeded) {
				r.logger.CWarn(ctx, utils.NewWeakOrOptionalDependenciesUpdateTimeoutError(resName.String(), r.logger))
			}
		case <-ctx.Done():
			return
		}
	}

	for resName, res := range internalResources {
		select {
		case <-ctx.Done():
			return
		default:
		}
		resChan := make(chan struct{}, 1)
		resName := resName
		res := res
		processInternalResources(resName, res, resChan)
	}

	updateResourceWeakAndOptionalDependents := func(ctx context.Context, conf resource.Config) {
		resName := conf.ResourceName()
		resNode, ok := r.manager.resources.Node(resName)
		if !ok {
			return
		}
		res, err := resNode.Resource()
		if err != nil {
			return
		}

		// Return early if resource has neither weak nor optional dependencies (root of tree)
		if len(r.getWeakDependencyMatchers(conf.API, conf.Model)) == 0 &&
			len(conf.ImplicitOptionalDependsOn) == 0 {
			return
		}

		// Resolve deps and snapshot atomically so the snapshot reflects exactly what
		// would be passed to Reconfigure right now.
		deps, currentSnap, err := r.getDependenciesWithWeakOptionalSnapshot(resName, resNode)
		if err != nil {
			r.Logger().CErrorw(
				ctx,
				"failed to get dependencies during weak/optional dependencies update; skipping",
				"resource", resName,
				"error", err,
			)
			return
		}

		// Only reconfigure if the resolved weak/optional dependency set has actually
		// changed or updated since the last time this resource was built or reconfigured.
		if weakOptionalDepClocksEqual(resNode.LastWeakOptionalDepsClocks(), currentSnap) {
			return
		}

		r.Logger().CInfow(ctx, "handling weak/optional update for resource", "resource", resName)

		isModular := r.manager.moduleManager.Provides(conf)
		if internalResource, ok := res.(resource.BuiltInResource); !isModular && ok {
			err = internalResource.BuiltInReconfigure(ctx, deps, conf)
		} else {
			// copied from resource_manager's processResource
			if err := r.manager.closeAndUnsetResource(ctx, resNode); err != nil {
				r.manager.logger.CError(ctx, err)
			}
			var newRes resource.Resource
			newRes, err = r.newResource(ctx, resNode, conf)
			if err != nil {
				r.manager.logger.CDebugw(ctx,
					"failed to build resource of new model",
					"name", resName,
					"old_model", resNode.ResourceModel(),
					"new_model", conf.Model,
				)
			} else if newRes != nil {
				// will NPE if newRes is nil
				resNode.SwapResource(newRes, conf.Model, r.manager.opts.ftdc, false)
			}
		}
		if err != nil {
			if resource.IsMustRebuildError(err) {
				r.Logger().CErrorw(
					ctx,
					"non-modular resource uses weak/optional dependencies but is missing a Reconfigure method",
					"resource", resName,
				)
			} else {
				// A failed Reconfigure can leave the resource in an indeterminate state,
				// so mark the node unhealthy. Callers will see a clear error from
				// ResourceByName instead of dispatching into a broken instance.
				resNode.LogAndSetLastError(
					fmt.Errorf("failed to reconfigure resource during weak/optional dependencies update: %w", err),
					"resource", resName,
				)
			}
			// Do not advance the stored snapshot on failure so the next pass retries.
			return
		}
		resNode.SetLastWeakOptionalDepsClocks(currentSnap)
	}

	cfg := r.Config()
	for _, conf := range append(cfg.Components, cfg.Services...) {
		select {
		case <-ctx.Done():
			return
		default:
		}
		conf := conf
		ctxWithTimeout, timeoutCancel := context.WithTimeout(ctx, timeout)
		defer timeoutCancel()

		cleanup := utils.SlowLogger(
			ctx,
			"Waiting for resource to complete reconfiguration during weak/optional dependencies update",
			"resource",
			conf.ResourceName().String(),
			r.logger,
		)
		resChan := make(chan struct{}, 1)
		r.reconfigureWorkers.Add(1)
		goutils.PanicCapturingGo(func() {
			defer func() {
				cleanup()
				resChan <- struct{}{}
				r.reconfigureWorkers.Done()
			}()
			updateResourceWeakAndOptionalDependents(ctxWithTimeout, conf)
		})
		select {
		case <-resChan:
		case <-ctxWithTimeout.Done():
			if errors.Is(ctxWithTimeout.Err(), context.DeadlineExceeded) {
				r.logger.CWarn(ctx, utils.NewWeakOrOptionalDependenciesUpdateTimeoutError(conf.ResourceName().String(), r.logger))
			}
		case <-ctx.Done():
			return
		}
	}
}

// Config returns the info of each individual part that makes up the frame system
// The output of this function is to be sent over GRPC to the client, so the client
// can build its frame system. requests the remote components from the remote's frame system service.
func (r *localRobot) FrameSystemConfig(ctx context.Context) (*framesystem.Config, error) {
	localParts, err := r.getLocalFrameSystemParts(ctx)
	if err != nil {
		return nil, err
	}
	remoteParts, err := r.getRemoteFrameSystemParts(ctx)
	if err != nil {
		return nil, err
	}

	return &framesystem.Config{Parts: append(localParts, remoteParts...)}, nil
}

// isKinematicSubtype reports whether an API subtype is one with multiple degrees of freedom that the
// frame system represents with a kinematics model (arm, gantry, gripper).
func isKinematicSubtype(subtype string) bool {
	return subtype == arm.SubtypeName || subtype == gantry.SubtypeName || subtype == gripper.SubtypeName
}

// modelMayBeKinematic reports whether any API the config is served under is a kinematic subtype.
func modelMayBeKinematic(resConfig resource.Config) bool {
	for _, api := range resource.APIsForConfig(resConfig) {
		if isKinematicSubtype(api.SubtypeName) {
			return true
		}
	}
	return false
}

// getLocalFrameSystemParts collects and returns the robot's physical parts that may carry frame info, from
// components and services in config.Config, excluding remote robots.
func (r *localRobot) getLocalFrameSystemParts(ctx context.Context) ([]*referenceframe.FrameSystemPart, error) {
	cfg := r.Config()

	parts := make([]*referenceframe.FrameSystemPart, 0)
	// For each part we will see if there's a corollary frame configuration. For those that have
	// one, we'll craft a `FrameSystemPart` containing that information. Furthermore, the
	// FrameSystemPart may include geometry or model/kinematic information. Kinematics are always
	// fetched from `InputEnabled` resources; other resources may offer a model through
	// `ModelFramer`. Geometries can be specified in the robot config. If none exists, we will
	// perform a `Geometries` query on the resource; a single geometry is attached to the frame
	// directly and several are wrapped in a zero-DoF model. Services are walked alongside components, so a
	// composite configured under a service API still contributes a frame when one of its subs is
	// kinematic; the body finds that sub across every API the resource serves, so the configured kind does
	// not matter.
	for _, resConfig := range append(append([]resource.Config{}, cfg.Components...), cfg.Services...) {
		if resConfig.Frame == nil { // no Frame means dont include in frame system.
			continue
		}

		logger := r.logger.Sublogger("framesystem").WithFields("ResName", resConfig.Name)
		// Dan: Consider not doing frame validation at all in the robot impl code. Should probably
		// live entirely in the `FrameSystemService.Reconfigure` method. The consequence of the code
		// as it stands is that the frame system service does not know the difference of a frame
		// that doesn't exist versus a frame that's misconfigured. Hence, when a motion request (or
		// other thing that consumes a FrameSystem) comes in identifying a part/frame that the frame
		// system service was not informed of, we cannot give back an error message better than
		// "<foo> doesn't exist". A user must sift through robot configuration logs to know why a
		// frame might be missing.
		frameName := resConfig.Frame.ID
		if frameName == "" {
			frameName = resConfig.Name
		}
		if frameName == referenceframe.World {
			logger.Warnw("Refusing to create frame named `world` for resource.",
				"FrameID", resConfig.Frame.ID)
			continue
		}

		if resConfig.Frame.Parent == "" {
			logger.Warn("Frame config for resource is missing a parent.")
			continue
		}

		// The api-less lookup returns the resource itself, which for a composite is the wrapper, so the frame
		// helpers below see it under every API it serves. resErr covers a missing or unavailable resource.
		rawRes, resErr := r.resourceBySimpleName(resConfig.Name)
		resType := resConfig.ResourceName().API.SubtypeName
		linkInFrame, err := (&referenceframe.LinkConfig{
			ID:          frameName,
			Translation: resConfig.Frame.Translation,
			Orientation: resConfig.Frame.Orientation,
			Geometry:    resConfig.Frame.Geometry,
			Parent:      resConfig.Frame.Parent,
		}).ParseConfig()
		if err != nil {
			logger.Warnw("Failed to create LinkInFrame.", "err", err)
			continue
		}

		// An unavailable resource can't be asked anything, so handle it up front. If any API its model
		// could serve is kinematic, omit it rather than give a jointed device a rigid frame; otherwise add
		// it with whatever the frame config itself describes (a geometry, or nothing).
		if resErr != nil {
			if modelMayBeKinematic(resConfig) {
				logger.Warnw("InputEnabled component is not available. Omitting from FrameSystem.", "err", resErr)
				continue
			}
			parts = append(parts, &referenceframe.FrameSystemPart{FrameConfig: linkInFrame, ModelFrame: nil})
			continue
		}

		// Add the richest frame contribution available, in priority: a kinematic model, else a model-framer
		// model, else a geometry, else the bare frame config.
		kinematic, modelFramer, shaped := framesystem.FrameContribution(rawRes)
		if kinematic != nil {
			model, err := kinematic.Kinematics(ctx)
			if err != nil {
				// Dan: I've introduced a change in behavior here. Before, unavailable/not found
				// errors, as this code does, would not add an item to the FrameSystem. But errors
				// from the `Kinematics` call, or a resource that does not implement the
				// `InputEnabled` interface would be added to the frame system without a model.
				//
				// I've chosen to not include the latter to the frame system. It's unclear if that
				// distinction was meaningful.
				logger.Warnw("Error getting kinematics for resource.", "err", err)
				continue
			}

			if resConfig.Frame.Geometry != nil {
				// Dan: It seems common to use vmodutils Obstacles which are grippers, but rather
				// than configuring the gripper to return geometries, the frame itself is configured
				// with a geometry. Which was unexpected to me. If one simply wanted frame
				// geometries, any kind of component would do.
				logger.Debug("An input enabled component with kinematics ambiguously included a frame geometry.")
			}

			parts = append(parts, &referenceframe.FrameSystemPart{FrameConfig: linkInFrame, ModelFrame: model})
			continue
		}

		// A resource configured under a kinematic API (arm/gantry/gripper) is expected to be InputEnabled;
		// if it isn't, omit it rather than give a jointed device a rigid frame.
		if isKinematicSubtype(resType) {
			logger.Warnw("Resource type expected to have kinematics, but resource was not InputEnabled.",
				"APISubtype", resType, "ResObjectType", fmt.Sprintf("%T", rawRes))
			continue
		}

		// Any other resource may still describe itself with a kinematic model, e.g. a static
		// obstacle assembled from several frames. That is preferred over a flat `Geometries`
		// query because it keeps the resource's internal frame hierarchy.
		if modelFramer != nil {
			model, err := modelFramer.Kinematics(ctx)
			if err != nil {
				logger.Warnw("Error getting kinematics for resource. Falling back to its geometries.", "err", err)
			} else {
				if linkInFrame.Geometry() != nil {
					// The model is the resource's own description of its shape. A frame config
					// geometry would duplicate it at best and, for a zero-DoF model, replace it.
					logger.Warn("Ignoring the frame config geometry of a resource that provides a kinematic model.")
					linkInFrame.SetGeometry(nil)
				}
				parts = append(parts, &referenceframe.FrameSystemPart{FrameConfig: linkInFrame, ModelFrame: model})
				continue
			}
		}

		// If the frame config already gave a geometry, prefer that to asking the resource.
		if linkInFrame.Geometry() != nil {
			parts = append(parts, &referenceframe.FrameSystemPart{FrameConfig: linkInFrame, ModelFrame: nil})
			continue
		}

		// The config gave no geometry, so ask the resource for one.
		if shaped != nil {
			resGeometries, err := shaped.Geometries(ctx, nil)
			// Dan: I'm concerned that `Geometries` will return unimplemented errors? Leaving as
			// Debug due to FUD.
			if err != nil {
				logger.Debugw("`Geometries` method returned error.", "err", err)
			} else {
				switch len(resGeometries) {
				case 0:
				case 1:
					geom := resGeometries[0]
					// Dan: I feel it's appropriate to re-label the geometry here by concatenating
					// the resource name with the geometry label. But the FrameSystem construction
					// is going to copy and re-label the resulting geometry anyways.
					linkInFrame.SetGeometry(geom)
				default:
					// A LinkInFrame holds a single geometry, so several geometries ride along as a
					// zero-DoF model instead, the same way gripper geometries do. The model is named
					// after the frame so its geometries are labeled "<frame>:<label>".
					model, err := referenceframe.NewModelFromGeometries(frameName, resGeometries)
					if err != nil {
						logger.Warnw("Failed to build a model from multiple geometries. Keeping the first one.",
							"Size", len(resGeometries), "err", err)
						linkInFrame.SetGeometry(resGeometries[0])
						break
					}
					parts = append(parts, &referenceframe.FrameSystemPart{FrameConfig: linkInFrame, ModelFrame: model})
					continue
				}
			}
		} else {
			// All resources should have a `Geometries` method. Naturally, they're allowed to leave
			// it unimplemented. This log implies programmer error within the viam-server. For
			// example, sensors do not seem to be `Shaped`.
			logger.Debugw("Resource missing `Geometries` method.",
				"ResType", resType, "ResObjectType", fmt.Sprintf("%T", rawRes))
		}

		parts = append(parts, &referenceframe.FrameSystemPart{FrameConfig: linkInFrame, ModelFrame: nil})
	}

	return parts, nil
}

func (r *localRobot) getRemoteFrameSystemParts(ctx context.Context) ([]*referenceframe.FrameSystemPart, error) {
	cfg := r.Config()

	remoteNames := r.RemoteNames()
	remoteNameSet := make(map[string]struct{}, len(remoteNames))
	for _, val := range remoteNames {
		remoteNameSet[val] = struct{}{}
	}

	remoteParts := make([]*referenceframe.FrameSystemPart, 0)
	for _, remoteCfg := range cfg.Remotes {
		// remote could be in config without being available (remotes could be down or otherwise unavailable)
		if _, ok := remoteNameSet[remoteCfg.Name]; !ok {
			r.logger.CDebugf(ctx, "remote %q is not available, skipping", remoteCfg.Name)
			continue
		}
		// build the frame system part that connects remote world to base world
		if remoteCfg.Frame == nil { // skip over remote if it has no frame info
			r.logger.CDebugf(ctx, "remote %q has no frame config info, skipping", remoteCfg.Name)
			continue
		}

		remoteRobot, ok := r.RemoteByName(remoteCfg.Name)
		if !ok {
			return nil, errors.Errorf("cannot find remote robot %q", remoteCfg.Name)
		}

		remote, err := utils.AssertType[robot.RemoteRobot](remoteRobot)
		if err != nil {
			// should never happen
			return nil, err
		}
		if !remote.Connected() {
			r.logger.CDebugf(ctx, "remote %q is not connected, skipping", remoteCfg.Name)
			continue
		}

		lif, err := remoteCfg.Frame.ParseConfig()
		if err != nil {
			return nil, err
		}
		parentName := remoteCfg.Name + "_" + referenceframe.World
		lif.SetName(parentName)
		remoteParts = append(remoteParts, &referenceframe.FrameSystemPart{FrameConfig: lif})

		// get the parts from the remote itself
		remoteFsCfg, err := remote.FrameSystemConfig(ctx)
		if err != nil {
			return nil, errors.Wrapf(err, "error from remote %q", remoteCfg.Name)
		}
		framesystem.PrefixRemoteParts(remoteFsCfg.Parts, remoteCfg.Prefix, parentName)
		remoteParts = append(remoteParts, remoteFsCfg.Parts...)
	}
	return remoteParts, nil
}

// GetPose returns the pose of the specified component in the given destination frame.
func (r *localRobot) GetPose(
	ctx context.Context,
	componentName, destinationFrame string,
	supplementalTransforms []*referenceframe.LinkInFrame,
	extra map[string]interface{},
) (*referenceframe.PoseInFrame, error) {
	return r.frameSvc.GetPose(ctx, componentName, destinationFrame, supplementalTransforms, extra)
}

// TransformPose will transform the pose of the requested poseInFrame to the desired frame in the robot's frame system.
func (r *localRobot) TransformPose(
	ctx context.Context,
	pose *referenceframe.PoseInFrame,
	dst string,
	supplementalTransforms []*referenceframe.LinkInFrame,
) (*referenceframe.PoseInFrame, error) {
	return r.frameSvc.TransformPose(ctx, pose, dst, supplementalTransforms)
}

// TransformPointCloud will transform the pointcloud to the desired frame in the robot's frame system.
// Do not move the robot between the generation of the initial pointcloud and the receipt
// of the transformed pointcloud because that will make the transformations inaccurate.
func (r *localRobot) TransformPointCloud(
	ctx context.Context,
	srcpc pointcloud.PointCloud,
	srcName, dstName string,
) (pointcloud.PointCloud, error) {
	return r.frameSvc.TransformPointCloud(ctx, srcpc, srcName, dstName)
}

// CurrentInputs returns a map of the current inputs for each component of a machine's frame system
// and a map of statuses indicating which of the machine's components may be actuated through input values.
func (r *localRobot) CurrentInputs(ctx context.Context) (referenceframe.FrameSystemInputs, error) {
	return r.frameSvc.CurrentInputs(ctx)
}

// RobotFromConfigPath is a helper to read and process a config given its path and then create a robot based on it.
func RobotFromConfigPath(
	ctx context.Context,
	cfgPath string,
	conn rpc.ClientConn,
	logger logging.Logger,
	opts ...Option,
) (robot.LocalRobot, error) {
	cfg, err := config.Read(ctx, cfgPath, logger, nil)
	if err != nil {
		logger.CError(ctx, "cannot read config")
		return nil, err
	}
	return RobotFromConfig(ctx, cfg, conn, logger, opts...)
}

// RobotFromConfig is a helper to process a config and then create a robot based on it.
func RobotFromConfig(
	ctx context.Context,
	cfg *config.Config,
	conn rpc.ClientConn,
	logger logging.Logger,
	opts ...Option,
) (robot.LocalRobot, error) {
	processedCfg, err := config.ProcessConfig(cfg)
	if err != nil {
		return nil, err
	}
	return New(ctx, processedCfg, conn, logger, opts...)
}

// RobotFromResources creates a new robot consisting of the given resources. Using RobotFromConfig is preferred
// to support more streamlined reconfiguration functionality.
func RobotFromResources(
	ctx context.Context,
	resources map[resource.Name]resource.Resource,
	logger logging.Logger,
	opts ...Option,
) (robot.LocalRobot, error) {
	return newWithResources(ctx, &config.Config{}, resources, nil, logger, opts...)
}

func (r *localRobot) GetModelsFromModules(ctx context.Context) ([]resource.ModuleModel, error) {
	return r.manager.moduleManager.AllModels(), nil
}

func dialRobotClient(
	ctx context.Context,
	config config.Remote,
	logger logging.Logger,
	dialOpts ...rpc.DialOption,
) (*client.RobotClient, error) {
	rOpts := []client.RobotClientOption{client.WithDialOptions(dialOpts...), client.WithRemoteName(config.Name)}

	if config.ConnectionCheckInterval != 0 {
		rOpts = append(rOpts, client.WithCheckConnectedEvery(config.ConnectionCheckInterval))
	}
	if config.ReconnectInterval != 0 {
		rOpts = append(rOpts, client.WithReconnectEvery(config.ReconnectInterval))
	}

	// only dial once per reconfiguration cycle, any failures will be retried on a ticker anyway
	rOpts = append(rOpts, client.WithInitialDialAttempts(1))

	robotClient, err := client.New(
		ctx,
		config.Address,
		logger.Sublogger("networking"),
		rOpts...,
	)
	if err != nil {
		return nil, err
	}
	return robotClient, nil
}

// remotePathRefreshWorker periodically refreshes remote connection paths and warns about relays.
func (r *localRobot) remotePathRefreshWorker() {
	ticker := time.NewTicker(remotePathRefreshInterval)
	defer ticker.Stop()
	for goutils.SelectContextOrWaitChan(r.closeContext, ticker.C) {
		r.manager.refreshRemotePaths()
	}
}

// Reconfigure will safely reconfigure a robot based on the given config. It will make
// a best effort to remove no longer in use parts, but if it fails to do so, they could
// possibly leak resources. The given config may be modified by Reconfigure.
func (r *localRobot) Reconfigure(ctx context.Context, newConfig *config.Config) {
	r.reconfigurationLock.Lock()
	defer r.reconfigurationLock.Unlock()
	r.reconfigure(ctx, newConfig, false)
}

// set Module.LocalVersion on Type=local modules. Call this before localPackages.Sync and in RestartModule.
func (r *localRobot) applyLocalModuleVersions(cfg *config.Config) {
	for i := range cfg.Modules {
		mod := &cfg.Modules[i]
		if mod.Type == config.ModuleTypeLocal {
			if ver, ok := r.localModuleVersions[mod.Name]; ok {
				mod.LocalVersion = ver.String()
			} else {
				mod.LocalVersion = semver.Version{}.String()
			}
		}
	}
}

// resourcesOf copies the resource sections of cfg. The slices are cloned because reconfigure edits
// newConfig's modules and services in place.
func resourcesOf(cfg *config.Config) *config.Config {
	return &config.Config{
		Remotes:    slices.Clone(cfg.Remotes),
		Components: slices.Clone(cfg.Components),
		Services:   slices.Clone(cfg.Services),
		Processes:  slices.Clone(cfg.Processes),
		Packages:   slices.Clone(cfg.Packages),
		Modules:    slices.Clone(cfg.Modules),
	}
}

// resourcesChangedSinceAllowed reports whether incoming changes resources compared to the last config
// that got past the maintenance sensor. r.Config() can't be used here: it includes default services.
func (r *localRobot) resourcesChangedSinceAllowed(incoming *config.Config) bool {
	allowed := r.allowedResources.Load()
	if allowed == nil {
		return true
	}
	diff, err := config.DiffConfigs(*allowed, *incoming, false)
	return err != nil || !diff.ResourcesEqual
}

func (r *localRobot) reconfigure(ctx context.Context, newConfig *config.Config, forceSync bool) {
	defer func() {
		// Always update the `initializing` value at the end of this function. Resources may
		// be equal or `reconfigure` may otherwise return early, but we still want to move
		// from a state of initializing to running as dictated by the config value. Also
		// always update the stored most recent config.
		r.initializing.Store(newConfig.Initial)
		r.mostRecentCfg.Store(*newConfig)
	}()

	incomingResources := resourcesOf(newConfig)

	// No need to check whether reconfiguring is allowed if this is initialization.
	var reconfigureAllowedErr error
	if !r.initializing.Load() {
		var reconfigureAllowed bool
		reconfigureAllowed, reconfigureAllowedErr = r.reconfigureAllowedForConfig(ctx, newConfig)
		if !reconfigureAllowed {
			// Diff the configs to guess if we are skipping a "meaningful" reconfigure (network
			// or resources changed), otherwise silently return. Local module versions are applied
			// first so unchanged local modules don't count as a change.
			r.applyLocalModuleVersions(newConfig)
			diff, err := config.DiffConfigs(*r.Config(), *newConfig, false)
			if err != nil {
				r.logger.CErrorw(ctx, "error diffing the configs", "error", err)
				return
			}
			r.reconfigureBlocked.Store(r.resourcesChangedSinceAllowed(incomingResources))
			if diff != nil && !diff.NetworkEqual {
				if reconfigureAllowedErr != nil {
					r.logger.CInfow(
						ctx,
						"Reconfigure NOT allowed due to error but Cloud/Auth/Network config changes will be applied",
						"error",
						reconfigureAllowedErr.Error(),
					)
				} else {
					r.logger.CInfow(
						ctx,
						"Reconfigure NOT allowed by maintenance sensor but Cloud/Auth/Network config changes will be applied",
						"sensor",
						newConfig.MaintenanceConfig.SensorName,
					)
				}
			} else if diff != nil && !diff.ResourcesEqual {
				r.logReconfigureNotAllowed(ctx, newConfig.MaintenanceConfig, reconfigureAllowedErr)
			}
			return
		}
		r.reconfigureBlocked.Store(false)
	}

	// If reconfigure is allowed, assume we are reconfiguring until this function
	// returns.
	r.reconfiguring.Store(true)
	defer func() {
		r.reconfiguring.Store(false)
	}()

	// Apply user_permissions changes to the running web service early: it revokes
	// exactly the streams and invocations of users whose permissions changed, is
	// independent of the resource graph, and is high-priority enough that it should
	// still take effect even if a later step (module/package sync, diffing) aborts this
	// reconfigure. It no-ops when permissions are unchanged.
	r.webSvc.UpdateUserPermissions(newConfig.Auth.UserPermissions)

	var allErrs error

	// For local tarball modules, we create synthetic versions for package management. The `localRobot` keeps track of these because
	// config reader would overwrite if we just stored it in config. Here, we copy the synthetic version from the `localRobot` into the
	// appropriate `config.Module` object inside the `cfg.Modules` slice. Thus, when a local tarball module is reloaded, the viam-server
	// can unpack it into a fresh directory rather than reusing the previous one.
	//
	// This is done before diffing so that local modules in newConfig will not cause a diff if nothing has changed.
	r.applyLocalModuleVersions(newConfig)
	applyModulePackageVersions(newConfig)
	initialDiff, err := config.DiffConfigs(*r.Config(), *newConfig, r.revealSensitiveConfigDiffs)
	if err != nil {
		r.logger.CErrorw(ctx, "error diffing configs", "error", err)
		return
	}

	// Reconfigure tracing first so it is possible to use tracing to debug later
	// steps in the reconfigure code path.
	if !initialDiff.TracingEqual {
		r.reconfigureTracing(ctx, newConfig)
	}

	// Mark all new modules as pending now, before packagemanager starts doing anything.
	for _, mod := range initialDiff.Added.Modules {
		r.manager.moduleManager.SetModuleStatusPending(mod.Name)
	}

	// Sync Packages before reconfiguring rest of robot and resolving references to any packages
	// in the config.
	// TODO(RSDK-1849): Make this non-blocking so other resources that do not require packages can run before package sync finishes.
	// TODO(RSDK-2710) this should really use Reconfigure for the package and should allow itself to check
	// if anything has changed.
	err = r.packageManager.Sync(ctx, newConfig.Packages, newConfig.Modules)
	if err != nil {
		// The returned error is rich, detailing each individual packages error. The underlying
		// `Sync` call is responsible for logging those errors in a readable way. We only need to
		// log that reconfiguration is exited. To minimize the distraction of reading a list of
		// verbose errors that was already logged.
		r.Logger().CErrorw(
			ctx,
			"reconfiguration aborted because cloud modules or packages download and/or unzip failed. falling back to last config where "+
				"all modules were fully downloaded and unzipped, and completed its first run script. "+
				"currently running modules will not be shutdown",
		)
		return
	}

	err = r.localPackages.Sync(ctx, newConfig.Packages, newConfig.Modules)
	if err != nil {
		// Same as the above `Sync` call error handling. The returned error is rich, detailing each
		// individual packages error. The underlying `Sync` call is responsible for logging those
		// errors in a readable way.
		r.Logger().CErrorw(
			ctx,
			"reconfiguration aborted because local modules or packages sync failed. "+
				"falling back to last config where all modules were fully downloaded and unzipped, "+
				"and completed its first run script. currently running modules will not be shutdown",
		)
		return
	}

	// Run the setup phase for new and modified modules in new config modules before proceeding with reconfiguration.
	mods := slices.Concat[[]config.Module](initialDiff.Added.Modules, initialDiff.Modified.Modules)
	for _, mod := range mods {
		// Determine which package manager owns this module's package and transition it to first-run state.
		pkgMgr, pkgName := r.packageManagerForModule(mod, newConfig.Packages)
		pkgMgr.SetPackageState(pkgName, packages.PackageStateFirstRun, "")

		if err := r.manager.moduleManager.FirstRun(ctx, mod); err != nil {
			pkgMgr.SetPackageState(pkgName, packages.PackageStateFailed, err.Error())
			r.logger.CErrorw(
				ctx,
				"reconfiguration aborted because of error executing first run. falling back to last config "+
					"where all modules were fully downloaded and unzipped, and completed its first run script. "+
					"currently running modules will not be shutdown",
				"module", mod.Name,
				"error", err,
			)
			return
		}
		pkgMgr.SetPackageState(pkgName, packages.PackageStateReady, "")
	}

	// Package sync and first-run scripts can take minutes, so read the sensor again
	// right before anything is torn down.
	if !r.initializing.Load() && !initialDiff.ResourcesEqual {
		var reconfigureAllowed bool
		reconfigureAllowed, reconfigureAllowedErr = r.reconfigureAllowedForConfig(ctx, newConfig)
		r.reconfigureBlocked.Store(!reconfigureAllowed && r.resourcesChangedSinceAllowed(incomingResources))
		if !reconfigureAllowed {
			r.logReconfigureNotAllowed(ctx, newConfig.MaintenanceConfig, reconfigureAllowedErr)
			return
		}
	}
	r.allowedResources.Store(incomingResources)

	r.configRevisionMu.Lock()
	r.configRevision = config.Revision{
		Revision:    newConfig.Revision,
		LastUpdated: time.Now(),
	}
	r.configRevisionMu.Unlock()

	if newConfig.Cloud != nil {
		r.Logger().CDebug(ctx, "updating cached config")
		if err := newConfig.StoreToCache(); err != nil {
			r.logger.CErrorw(ctx, "error storing the config", "error", err)
		}
	}

	// Add default services and process their dependencies. Dependencies may
	// already come from config validation so we check that here.
	seen := make(map[resource.API][]int)
	for idx, val := range newConfig.Services {
		seen[val.API] = append(seen[val.API], idx)
	}
	for _, name := range resource.DefaultServices() {
		existingConfIdxs, hasExistingConf := seen[name.API]
		svcCfgs := []resource.Config{}

		defaultSvcCfg := resource.Config{
			Name:  name.Name,
			Model: resource.DefaultServiceModel,
			API:   name.API,
		}

		overwritesBuiltin := false
		if hasExistingConf {
			for _, existingConfIdx := range existingConfIdxs {
				// Overwrite the builtin service if the configured service uses the same name.
				// Otherwise, allow both to coexist.
				if defaultSvcCfg.Name == newConfig.Services[existingConfIdx].Name {
					overwritesBuiltin = true
				}
				svcCfgs = append(svcCfgs, newConfig.Services[existingConfIdx])
			}
		}
		if !overwritesBuiltin {
			svcCfgs = append(svcCfgs, defaultSvcCfg)
		}

		for i, svcCfg := range svcCfgs {
			if svcCfg.ConvertedAttributes != nil || svcCfg.Attributes != nil {
				// previously processed
				continue
			}

			// we find dependencies through configs, so we must try to validate even a default config
			if reg, ok := resource.LookupRegistration(svcCfg.API, svcCfg.Model); ok && reg.AttributeMapConverter != nil {
				converted, err := reg.AttributeMapConverter(utils.AttributeMap{})
				if err != nil {
					allErrs = multierr.Combine(allErrs, errors.Wrapf(err, "error converting attributes for %s", svcCfg.API))
					continue
				}
				svcCfg.ConvertedAttributes = converted
				requiredDeps, optionalDeps, err := converted.Validate("")
				if err != nil {
					allErrs = multierr.Combine(allErrs, errors.Wrapf(err, "error getting default service dependencies for %s", svcCfg.API))
					continue
				}
				svcCfg.ImplicitDependsOn = requiredDeps
				svcCfg.ImplicitOptionalDependsOn = optionalDeps
			}
			// Update existing service configs, and the final config will be the default service, if not overridden
			if i < len(existingConfIdxs) {
				newConfig.Services[existingConfIdxs[i]] = svcCfg
			} else {
				newConfig.Services = append(newConfig.Services, svcCfg)
			}
		}
	}

	existingConfig := r.Config()

	// Now that we have the new config and all references are resolved, diff it
	// with the current generated config to see what has changed
	diff, err := config.DiffConfigs(*existingConfig, *newConfig, r.revealSensitiveConfigDiffs)
	if err != nil {
		r.logger.CErrorw(ctx, "error diffing the configs", "error", err)
		return
	}

	if existingConfig.Revision != newConfig.Revision {
		revision := diff.NewRevision()
		for _, res := range diff.UnmodifiedResources {
			r.manager.updateRevision(res.ResourceName(), revision)
		}
	}

	// this check is deferred because it has to happen at the end of reconfigure.
	// UpdatingJobs depends on the resource graph being populated, which
	// happens after the "diff.ResourcesEqual" check during startup. However, we also want
	// to allow modifications to jobs to trigger Updates even if the rest of the config is
	// the same -- to cover these two cases, we always want to UpdateJobs at the end of reconfigure.
	defer func() {
		if !diff.JobsEqual && r.jobManager != nil {
			r.jobManager.UpdateJobs(diff)
		}
	}()

	if diff.ResourcesEqual {
		return
	}

	// Derive the labels from the config being applied, not r.initializing: that flag is
	// stored at pass exit for MachineStatus, so at entry it describes the previous pass
	// and would label the two startup passes swapped.
	logVerb := "Reconfigur"
	logNoun := "reconfiguration"
	if newConfig.Initial {
		logVerb = "Construct"
		logNoun = "construction"
	}
	if !r.initializing.Load() && newConfig.MaintenanceConfig != nil {
		if reconfigureAllowedErr != nil {
			r.logger.CInfow(
				ctx,
				"Reconfigure allowed despite error while checking",
				"error",
				reconfigureAllowedErr.Error(),
			)
		} else if fp := newConfig.MaintenanceConfig.FollowPart; fp != nil {
			r.logger.CInfow(
				ctx,
				"Reconfigure allowed by followed part",
				"address",
				fp.Address,
			)
		} else {
			r.logger.CInfow(
				ctx,
				"Reconfigure allowed by maintenance sensor",
				"sensor",
				newConfig.MaintenanceConfig.SensorName,
			)
		}
	}
	reconfigureStarted := time.Now()
	r.logger.Activity("reconfigure", "start",
		"revision", diff.NewRevision(),
		"reconfigure_type", logNoun,
	)

	if r.revealSensitiveConfigDiffs {
		r.logger.CDebugf(ctx, "%ving with %+v", logVerb, diff)
	}

	// First we mark diff.Removed resources and their children for removal. Modular resources removed through
	// module closure will only have their children marked for update, since there is a chance that the resource
	// is served by a different module.
	resourcesToCloseBeforeComplete, _, resourcesToRebuild := r.manager.markRemoved(ctx, diff.Removed)

	// Second we attempt to Close resources.
	alreadyClosed := make(map[resource.Name]struct{}, len(resourcesToCloseBeforeComplete))
	for _, res := range resourcesToCloseBeforeComplete {
		allErrs = multierr.Combine(allErrs, r.manager.closeResource(ctx, res))
		// avoid a double close later
		alreadyClosed[res.Name()] = struct{}{}
	}

	// Third we mark resources from removed modules for rebuild. there is a chance that the removed module was actually renamed
	// and so the resources can be rebuilt.
	// Resource names passed into markRebuildResources are already closed as part of the second step above.
	r.manager.markRebuildResources(resourcesToRebuild)

	// Fourth we update the resource graph and stop any removed processes.
	allErrs = multierr.Combine(allErrs, r.manager.updateResources(ctx, diff))

	// Fifth we attempt to complete the config (see function for details) and
	// update weak and optional dependents.
	r.manager.completeConfig(ctx, r, forceSync)
	r.updateWeakAndOptionalDependents(ctx)

	// Finally we actually remove marked resources and Close any that are
	// still unclosed.
	if err := r.manager.removeMarkedAndClose(ctx, alreadyClosed); err != nil {
		allErrs = multierr.Combine(allErrs, err)
	}

	// If new config is not marked as initial, cleanup unused packages after all
	// old resources have been closed above. This ensures processes are shutdown
	// before any files are deleted they are using.
	//
	// If new config IS marked as initial, machine will be starting with no
	// modules but may immediately reconfigure to start modules that have
	// already been downloaded. Do not cleanup packages/module dirs in that case.
	if !newConfig.Initial {
		allErrs = multierr.Combine(allErrs, r.packageManager.Cleanup(ctx))
		allErrs = multierr.Combine(allErrs, r.localPackages.Cleanup(ctx))

		// Cleanup extra dirs from previous modules or rogue scripts.
		allErrs = multierr.Combine(allErrs, r.manager.moduleManager.CleanModuleDataDirectory(newConfig.Modules))
	}

	reconfigureDuration := time.Since(reconfigureStarted)
	if allErrs != nil {
		r.logger.CErrorw(ctx, fmt.Sprintf("The following errors were gathered during %v", logNoun), "errors", allErrs)
		r.logger.Activity("reconfigure", "fail",
			"revision", diff.NewRevision(),
			"reconfigure_type", logNoun,
			"duration", reconfigureDuration.String(),
			"duration_us", reconfigureDuration.Microseconds(),
			"errors", allErrs,
		)
	} else {
		r.logger.Activity("reconfigure", "complete",
			"revision", diff.NewRevision(),
			"reconfigure_type", logNoun,
			"duration", reconfigureDuration.String(),
			"duration_us", reconfigureDuration.Microseconds(),
		)
	}
}

func (r *localRobot) reconfigureTracing(ctx context.Context, newConfig *config.Config) {
	logger := r.logger.Sublogger("tracing")
	newTracingCfg := newConfig.Tracing
	if !newTracingCfg.IsEnabled() {
		prevExporters := trace.ClearExporters()
		for _, ex := range prevExporters {
			//nolint: errcheck
			ex.Shutdown(ctx)
		}
		r.traceClients.Store(nil)
		r.logger.Info("Disabled tracing")
		return
	}
	var exporters []sdktrace.SpanExporter
	var robotTraceClients []otlptrace.Client
	if newTracingCfg.Disk {
		func() {
			partID := "local-config"
			if newConfig.Cloud != nil {
				partID = newConfig.Cloud.ID
			}
			tracesDir := filepath.Join(r.homeDir, "trace", partID)
			if err := os.MkdirAll(tracesDir, 0o700); err != nil {
				logger.Errorw("failed to create directory to store traces", "err", err)
				return
			}
			logger.Infow("created trace storage dir", "dir", tracesDir)
			traceClient, err := otlpfile.NewClient(tracesDir, "traces")
			if err != nil {
				logger.Errorw("failed to create OLTP client", "err", err)
				return
			}
			exporter, err := otlptrace.New(
				context.Background(),
				traceClient,
			)
			if err != nil {
				logger.Errorw("failed to create trace exporter", "err", err)
				return
			}

			exporters = append(exporters, exporter)
			robotTraceClients = append(robotTraceClients, traceClient)
		}()
	}
	if endpoint := newTracingCfg.OTLPEndpoint; endpoint != "" {
		func() {
			opts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(newTracingCfg.OTLPEndpoint)}
			if strings.HasPrefix(endpoint, "localhost:") {
				opts = append(opts, otlptracegrpc.WithInsecure())
			}
			otlpClient := otlptracegrpc.NewClient(opts...)
			if err := otlpClient.Start(ctx); err != nil {
				logger.Errorw("Failed to start OTLP gRPC client while reconfiguring tracing", "err", err)
				return
			}

			exporter, err := otlptrace.New(ctx, otlpClient)
			if err != nil {
				logger.Errorw("Faild to create OTLP gRPC exporter while reconfiguring tracing", "err", err)
				return
			}
			robotTraceClients = append(robotTraceClients, otlpClient)
			exporters = append(exporters, exporter)
		}()
	}
	if newTracingCfg.Console {
		devExporter := perf.NewOtelDevelopmentExporter()
		exporters = append(exporters, devExporter)
		r.logger.Info("Tracing console logger enabled. " +
			"Note that traces printed to console will not include spans from modules. " +
			"Use disk or otlpEndpoint trace exporters if module tracing is required.")
		// Don't add the development exporter to the local robot. It is written to
		// assume that child spans are always delivered before their parents, which
		// won't be true for spans sent in from module processes.
	}

	// First remove all the exporters from the global tracer provider so spans
	// stop getting sent to them.
	for _, prevExporter := range trace.ClearExporters() {
		if err := prevExporter.Shutdown(ctx); err != nil {
			logger.Warnw("Error while shutting down old trace exporter", "err", err)
		}
	}

	// Now remove the same underlying clients from the local robot and attempt to
	// cleanly shut them down. Some clients such as the grpcotlp client may try
	// to flush any buffered spans during this. Swap in nil during this time so
	// that any incoming spans are just dropped rather than sent to exporters
	// that are shutting down, potentially producing an error. This may lead to
	// loss of tracing data during reconfiguration. We don't start and swap in
	// the new trace clients at this point because the new file exporter instance
	// may fight with the old one over the output file.
	prevTraceClients := r.traceClients.Swap(nil)
	if prevTraceClients != nil {
		for _, c := range *prevTraceClients {
			if err := c.Stop(ctx); err != nil {
				logger.Warnw("Error while stopping old otlp client during reconfiguration", "err", err)
			}
		}
	}

	// Start the new trace clients and install them on the local robot and the
	// global tracer provider. Tracing is fully functional at this point.
	if len(robotTraceClients) > 0 {
		successfulClients := lo.Filter(robotTraceClients, func(client otlptrace.Client, _ int) bool {
			if err := client.Start(ctx); err != nil {
				logger.Errorw("Error while starting new otlp client; reconfiguration will continue but tracing may not be functional", "err", err)
				return false
			}
			return true
		})
		r.traceClients.Store(&successfulClients)
	}
	trace.AddExporters(exporters...)
	prevConfig := r.Config().Tracing
	r.logger.Infow("Reconfigured tracing with exporters",
		"previousConsole", prevConfig.Console,
		"newConsole", newConfig.Tracing.Console,
		"previousDisk", prevConfig.Disk,
		"newDisk", newConfig.Tracing.Disk,
		"prevOtlpEndpoint", prevConfig.OTLPEndpoint,
		"newOtlpEndpoint", newConfig.Tracing.OTLPEndpoint,
	)
}

// checkMaxInstance checks to see if the local robot has reached the maximum number of a specific resource type that are local.
func (r *localRobot) checkMaxInstance(api resource.API, max int) error { //nolint: revive
	maxInstance := 0
	for _, n := range r.ResourceNames() {
		if n.API == api && !n.ContainsRemoteNames() {
			maxInstance++
			if maxInstance == max {
				return errors.Errorf("max instance number reached for resource type: %s", api)
			}
		}
	}
	return nil
}

var errNoCloudMetadata = errors.New("cloud metadata not available")

// CloudMetadata returns app-related information about the robot.
func (r *localRobot) CloudMetadata(ctx context.Context) (cloud.Metadata, error) {
	md := cloud.Metadata{}
	cfg := r.Config()
	if cfg == nil {
		return md, errNoCloudMetadata
	}
	cloud := cfg.Cloud
	if cloud == nil {
		return md, errNoCloudMetadata
	}
	md.PrimaryOrgID = cloud.PrimaryOrgID
	md.LocationID = cloud.LocationID
	md.MachineID = cloud.MachineID
	md.MachinePartID = cloud.ID
	return md, nil
}

// restartSingleModule constructs a single-module diff and calls updateResources with it.
func (r *localRobot) restartSingleModule(ctx context.Context, mod *config.Module, isRunning bool) error {
	if mod.Type == config.ModuleTypeLocal {
		// note: this version incrementing matters for local tarballs because we want the system to
		// unpack into a new directory rather than reusing the old one. Local tarball path matters
		// here because it is how artifacts are unpacked for remote reloading.
		// We technically only need to do this when mod.NeedsSyntheticPackage(), but we do it
		// for all local packages for test suite reasons.
		nextVer := r.localModuleVersions[mod.Name].IncPatch()
		r.localModuleVersions[mod.Name] = nextVer
		mod.LocalVersion = nextVer.String()
		r.logger.CInfof(ctx, "incremented local version of %s to %s", mod.Name, mod.LocalVersion)
		err := r.localPackages.SyncOne(ctx, *mod)
		if err != nil {
			return err
		}
	}

	cfg := r.Config()

	// resource configs were not modified, so add them all to the unmodified list. The list is used to
	// determine which resources need to re-resolve their dependencies.
	unmod := make([]resource.Config, len(cfg.Components), len(cfg.Components)+len(cfg.Services))
	copy(unmod, cfg.Components)
	unmod = append(unmod, cfg.Services...)
	diff := config.Diff{
		Left:                cfg,
		Right:               cfg,
		Added:               &config.Config{},
		Modified:            &config.ModifiedConfigDiff{},
		Removed:             &config.Config{},
		UnmodifiedResources: unmod,
	}

	r.reconfigurationLock.Lock()
	defer r.reconfigurationLock.Unlock()
	// note: if !isRunning (i.e. the module is in config but it crashed), putting it in diff.Modified
	// results in a no-op; we use .Added instead.
	if isRunning {
		diff.Modified.Modules = append(diff.Modified.Modules, *mod)
	} else {
		diff.Added.Modules = append(diff.Added.Modules, *mod)
	}
	r.logger.CInfow(ctx, "restarting single module", "module_name", mod.Name, "module_id", mod.ModuleID)
	return r.manager.updateResources(ctx, &diff)
}

func (r *localRobot) RestartModule(ctx context.Context, req robot.RestartModuleRequest) error {
	cfg := r.mostRecentCfg.Load().(config.Config)
	var mod *config.Module
	if cfg.Modules != nil {
		mod = utils.FindInSlice(cfg.Modules, req.MatchesModule)
	}

	if mod == nil {
		return status.Errorf(codes.NotFound,
			"module not found with id=%s, name=%s. make sure it is configured and running on your machine",
			req.ModuleID, req.ModuleName)
	}

	if allowed, allowedErr := r.reconfigureAllowedForConfig(ctx, r.Config()); !allowed {
		if allowedErr != nil {
			return status.Errorf(codes.FailedPrecondition, "maintenance window blocking module restart: %s", allowedErr.Error())
		}
		return status.Error(codes.FailedPrecondition, "maintenance window blocking module restart")
	}

	activeModules := r.manager.createConfig().Modules
	isRunning := activeModules != nil && utils.FindInSlice(activeModules, req.MatchesModule) != nil
	err := r.restartSingleModule(ctx, mod, isRunning)
	if err != nil {
		r.logger.Warnf("Error restarting module. ID: %v Name: %v Err: %v", req.ModuleID, req.ModuleName, err)
		return errors.Wrapf(err, "while restarting module id=%s, name=%s", req.ModuleID, req.ModuleName)
	}

	return nil
}

func (r *localRobot) Shutdown(ctx context.Context) error {
	if shutdownFunc := r.shutdownCallback; shutdownFunc != nil {
		shutdownFunc()
	} else {
		r.Logger().CErrorw(ctx, "shutdown function not defined")
	}
	return nil
}

// packageManagerForModule returns the package manager responsible for a module's package
// and the package name to use when updating state. Local tarball modules are managed by
// localPackages; registry modules are managed by packageManager. Local modules
// get a no-op manager.
func (r *localRobot) packageManagerForModule(
	mod config.Module, pkgs []config.PackageConfig,
) (packages.ManagerSyncer, packages.PackageName) {
	if mod.NeedsSyntheticPackage() {
		pkg, err := mod.SyntheticPackage()
		if err == nil {
			return r.localPackages, packages.PackageName(pkg.Name)
		}
	}
	if mod.Type != config.ModuleTypeRegistry {
		return packages.NewNoopManager(), ""
	}
	if pkg, ok := modulePackage(mod, pkgs); ok {
		return r.packageManager, packages.PackageName(pkg.Name)
	}
	r.logger.Warnw("no package found for registry module; its package state will not be reported",
		"module", mod.Name, "exe_path", mod.ExePath)
	return packages.NewNoopManager(), ""
}

// MachineStatus returns the current status of the robot.
func (r *localRobot) MachineStatus(ctx context.Context) (robot.MachineStatus, error) {
	var result robot.MachineStatus

	remoteStatuses := r.manager.getRemoteResourceStatuses(ctx)

	// we can safely ignore errors from `r.CloudMetadata`. If there is an error, that means
	// that this robot does not have CloudMetadata to attach to resources.
	md, _ := r.CloudMetadata(ctx) //nolint:errcheck
	for _, resourceStatus := range r.manager.resources.Status() {
		// if the resource is local, we can use the status as is and attach the cloud metadata of this robot.
		if !resourceStatus.Name.ContainsRemoteNames() && resourceStatus.Name.API != client.RemoteAPI {
			result.Resources = append(result.Resources, resource.Status{NodeStatus: resourceStatus, CloudMetadata: md})
			continue
		}

		// Otherwise, the resource is remote. If the corresponding status exists in remoteStatuses, use its
		// cloud metadata and reachability.
		if rStatus, ok := remoteStatuses[resourceStatus.Name]; ok {
			// Our link to the remote may be up while the remote's link to its own remote is down, e.g.
			// A -> B -> C with C down: A sees B's resources from C as reachable, but B reports them disconnected.
			if resourceStatus.Reachability == resource.ReachabilityReachable &&
				rStatus.Reachability == resource.ReachabilityRemoteDisconnected {
				resourceStatus.Reachability = resource.ReachabilityRemoteDisconnected
			}
			result.Resources = append(result.Resources, resource.Status{NodeStatus: resourceStatus, CloudMetadata: rStatus.CloudMetadata})
			continue
		}

		// if the remote resource is not in remoteStatuses, there is a mismatch between remote resource nodes
		// in the resource graph and what was expected from getRemoteResourceStatuses. We should leave
		// cloud metadata blank in that case.
		result.Resources = append(result.Resources, resource.Status{NodeStatus: resourceStatus, CloudMetadata: cloud.Metadata{}})
	}
	r.configRevisionMu.RLock()
	result.Config = r.configRevision
	r.configRevisionMu.RUnlock()

	result.State = robot.StateRunning
	if r.initializing.Load() {
		result.State = robot.StateInitializing
	}

	result.Modules = r.manager.moduleManager.Status()

	if r.jobManager != nil {
		if n := r.jobManager.NumJobHistories.Load(); n > 0 {
			if result.JobStatuses == nil {
				result.JobStatuses = make(map[string]robot.JobStatus)
			}
			for jobName, jobHistory := range r.jobManager.JobHistories.Range {
				result.JobStatuses[jobName] = robot.JobStatus{
					RecentSuccessfulRuns: jobHistory.Successes(),
					RecentFailedRuns:     jobHistory.Failures(),
				}
			}
		}
	}

	result.Packages = append(result.Packages, r.packageManager.PackageStatuses()...)
	result.Packages = append(result.Packages, r.localPackages.PackageStatuses()...)

	result.MaintenanceStatus = r.maintenanceStatus(ctx)

	return result, nil
}

// maintenanceStatus repots the current maintenance status.
func (r *localRobot) maintenanceStatus(ctx context.Context) *robot.MaintenanceStatus {
	cfg := r.mostRecentCfg.Load().(config.Config)
	mCfg := cfg.MaintenanceConfig
	// Force-save short-circuits everything: when the currently applied config was force-saved,
	// report allowed so followers of this part pick it up as well as the local reconfigure path.
	if cfg.ForcedRevision != "" && cfg.ForcedRevision == cfg.Revision {
		return &robot.MaintenanceStatus{
			Allowed: true,
			Reason:  "config was force-saved at revision " + cfg.Revision,
		}
	}
	// No maintenance config means allowed.
	if mCfg == nil {
		return &robot.MaintenanceStatus{Allowed: true}
	}

	// Don't cascade: when this machine itself follows another part, report allowed with a
	// prefix-tagged reason. That lets a follower detect the chain and surface a
	// configuration error. Follow chains can otherwise introduce cycles.
	if mCfg.FollowPart != nil {
		return &robot.MaintenanceStatus{
			Allowed: true,
			Reason:  robot.FollowingReasonPrefix + mCfg.FollowPart.Address,
		}
	}

	allowed, err := r.reconfigureAllowed(ctx, mCfg)
	status := &robot.MaintenanceStatus{Allowed: allowed}
	if err != nil {
		status.Reason = err.Error()
	}
	return status
}

// Version returns version information about the robot.
func (r *localRobot) Version(ctx context.Context) (robot.VersionResponse, error) {
	return robot.Version, nil
}

// reconfigureAllowedForConfig returns whether this specific Config may be applied.
// A non-empty ForcedRevision matching the Config's Revision bypasses the maintenance
// check; otherwise the decision falls through to reconfigureAllowed using the
// Config's MaintenanceConfig. ForcedRevision is a revision-scoped override, so it
// does not affect the follower-facing MaintenanceStatus or the viam-agent restart
// probe — those stay purely sensor-driven.
func (r *localRobot) reconfigureAllowedForConfig(ctx context.Context, cfg *config.Config) (bool, error) {
	if cfg != nil && cfg.ForcedRevision != "" && cfg.ForcedRevision == cfg.Revision {
		r.logger.CInfow(ctx, "bypassing maintenance window: config was force-saved", "revision", cfg.Revision)
		return true, nil
	}
	var mCfg *config.MaintenanceConfig
	if cfg != nil {
		mCfg = cfg.MaintenanceConfig
	}
	return r.reconfigureAllowed(ctx, mCfg)
}

// reconfigureAllowed returns whether the local robot can reconfigure and any encountered
// error.
func (r *localRobot) reconfigureAllowed(ctx context.Context, mCfg *config.MaintenanceConfig) (bool, error) {
	// Reconfigure is always allowed in the absence of a MaintenanceConfig.
	if mCfg == nil {
		return true, nil
	}

	// Ignore SensorName and MaintenanceAllowedKey if FollowPart is set.
	if mCfg.FollowPart != nil {
		if mCfg.SensorName != "" || mCfg.MaintenanceAllowedKey != "" {
			r.logger.CWarnw(ctx,
				"maintenance config sets both follow_part and sensor fields; follow_part wins and "+
					"sensor_name / maintenance_allowed_key are ignored. Remove one to clear this warning",
				"sensor_name", mCfg.SensorName,
				"maintenance_allowed_key", mCfg.MaintenanceAllowedKey,
				"follow_part_address", mCfg.FollowPart.Address)
		}
		return r.reconfigureAllowedFollowPart(ctx, mCfg.FollowPart)
	}

	// If the sensor name cannot be parsed or found on the machine, return true (reconfigure
	// allowed).
	name, err := resource.NewFromString(mCfg.SensorName)
	if err != nil {
		return true, fmt.Errorf("sensor_name %s in maintenance config is not in a supported format", mCfg.SensorName)
	}
	sensorComponent, err := robot.ResourceFromRobot[sensor.Sensor](r, name)
	if err != nil {
		return true, fmt.Errorf("could not find sensor named %s: %w", mCfg.SensorName, err)
	}

	// If there was any error checking sensor readings on a valid sensor, return false
	// (reconfigure NOT allowed).
	canReconfigure, err := r.checkMaintenanceSensorReadings(ctx, mCfg.MaintenanceAllowedKey, sensorComponent)
	if err != nil {
		return false, fmt.Errorf("failed to check maintenance sensor readings: %w", err)
	}
	return canReconfigure, nil
}

var maintenanceProbeTimeout = 10 * time.Second

// reconfigureAllowedFollowPart reads the MaintenanceStatus field from the listed part's
// MachineStatus response and returns whether this machine is allowed to reconfigure.
//   - Probe fails to dial/call: reconfigure blocked
//   - Response says Allowed=true: reconfigure allowed
//   - Response says Allowed=false: reconfigure blocked
//   - Response has no MaintenanceStatus (older viam-server): reconfigure allowed with an
//     error log saying upgrade viam-server
//
// A cached client is used where possible.
func (r *localRobot) reconfigureAllowedFollowPart(ctx context.Context, ref *config.FollowPartRef) (bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, maintenanceProbeTimeout)
	defer cancel()

	followClient, err := r.getOrDialFollowPartClient(callCtx, ref)
	if err != nil {
		return false, fmt.Errorf("failed to dial follow_part %q: %w", ref.Address, err)
	}

	mStatus, err := followClient.MachineStatus(callCtx)
	if err != nil {
		// Drop the cached client so the next probe can redial.
		r.evictFollowPartClient(ctx)
		return false, fmt.Errorf("MachineStatus probe to follow_part %q failed: %w", ref.Address, err)
	}
	if mStatus.MaintenanceStatus == nil {
		r.logger.CErrorw(ctx,
			"follow_part reported no MaintenanceStatus; the followed viam-server is likely "+
				"an older build that does not report maintenance status and should be upgraded. "+
				"Treating as allowed", "address", ref.Address)
		return true, nil
	}
	if strings.HasPrefix(mStatus.MaintenanceStatus.Reason, robot.FollowingReasonPrefix) {
		chainedAddr := strings.TrimPrefix(mStatus.MaintenanceStatus.Reason, robot.FollowingReasonPrefix)
		r.logger.CErrorw(ctx,
			"follow_part target is itself following another part; follow chains are not supported. "+
				"Reconfigure this machine's maintenance config to follow "+chainedAddr+" directly instead",
			"address", ref.Address, "chained_address", chainedAddr)
		// Fall through: still honor the target's reported Allowed.
	}
	if !mStatus.MaintenanceStatus.Allowed {
		return false, fmt.Errorf("reconfigure blocked by follow_part %q: %s", ref.Address, mStatus.MaintenanceStatus.Reason)
	}
	return true, nil
}

// getOrDialFollowPartClient returns the cached follow_part client or makes a new one.
func (r *localRobot) getOrDialFollowPartClient(ctx context.Context, ref *config.FollowPartRef) (*client.RobotClient, error) {
	r.followPartClientMu.Lock()
	defer r.followPartClientMu.Unlock()

	if r.followPartClient != nil && r.followPartClientAddress == ref.Address {
		return r.followPartClient, nil
	}
	if r.followPartClient != nil {
		if err := r.followPartClient.Close(ctx); err != nil {
			r.logger.CDebugw(ctx, "closing stale follow_part sideband client", "err", err)
		}
		r.followPartClient = nil
		r.followPartClientAddress = ""
	}

	followedPart := config.Remote{
		Name:    "maintenance-follow-part",
		Address: ref.Address,
		Auth:    ref.Auth,
	}
	dialOpts := remoteDialOptions(followedPart, r.manager.opts)
	newClient, err := dialRobotClient(ctx, followedPart, r.logger.Sublogger("maintenance_follow_part"), dialOpts...)
	if err != nil {
		return nil, err
	}
	r.followPartClient = newClient
	r.followPartClientAddress = ref.Address
	return newClient, nil
}

// evictFollowPartClient closes the cached follow_part client, if any. The next probe will
// dial afresh.
func (r *localRobot) evictFollowPartClient(ctx context.Context) {
	r.followPartClientMu.Lock()
	defer r.followPartClientMu.Unlock()
	if r.followPartClient == nil {
		return
	}
	if err := r.followPartClient.Close(ctx); err != nil {
		r.logger.CDebugw(ctx, "closing evicted follow_part sideband client", "err", err)
	}
	r.followPartClient = nil
	r.followPartClientAddress = ""
}

func (r *localRobot) logReconfigureNotAllowed(ctx context.Context, mCfg *config.MaintenanceConfig, err error) {
	if err != nil {
		r.logger.CInfow(ctx, "Reconfigure NOT allowed due to error", "error", err.Error())
	} else {
		r.logger.CInfow(ctx, "Reconfigure NOT allowed by maintenance sensor", "sensor", mCfg.SensorName)
	}
}

// checkMaintenanceSensorReadings ensures that errors from reading a sensor are handled properly.
func (r *localRobot) checkMaintenanceSensorReadings(ctx context.Context,
	maintenanceAllowedKey string, sensor resource.Sensor,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	readings, err := sensor.Readings(ctx, map[string]interface{}{})
	if err != nil {
		return false, fmt.Errorf("error reading maintenance sensor readings. %s", err.Error())
	}
	readingVal, ok := readings[maintenanceAllowedKey]
	if !ok {
		return false, fmt.Errorf("error getting maintenance_allowed_key %s from sensor reading", maintenanceAllowedKey)
	}
	canReconfigure, ok := readingVal.(bool)
	if !ok {
		return false, fmt.Errorf("maintenance_allowed_key %s is not a bool value", maintenanceAllowedKey)
	}

	return canReconfigure, nil
}

// RestartAllowed returns whether the robot can safely be restarted. The robot
// can be safely restarted if the robot is not in the middle of a reconfigure,
// and a reconfigure would be allowed.
func (r *localRobot) RestartAllowed() bool {
	if r.reconfiguring.Load() {
		return false
	}

	// The error return is insignificant here; any reconfigureAllowed errors will be logged
	// in the main reconfigure method. We do not want to log them every time viam-agent hits
	// the restart_allowed endpoint.
	//
	//nolint:errcheck
	reconfigureAllowed, _ := r.reconfigureAllowedForConfig(context.Background(), r.Config())
	return reconfigureAllowed
}

// ListTunnels returns information on available traffic tunnels.
func (r *localRobot) ListTunnels(_ context.Context) ([]config.TrafficTunnelEndpoint, error) {
	cfg := r.Config()
	if cfg != nil {
		return cfg.Network.NetworkConfigData.TrafficTunnelEndpoints, nil
	}
	return nil, nil
}

// GetResource implements resource.Provider for a localRobot by looking up a resource by name.
func (r *localRobot) GetResource(name resource.Name) (resource.Resource, error) {
	if name == framesystem.PublicServiceName {
		return r.ResourceByName(framesystem.InternalServiceName)
	}

	return r.ResourceByName(name)
}
