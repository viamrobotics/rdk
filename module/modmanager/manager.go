// Package modmanager provides the module manager for a robot.
package modmanager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/multierr"
	pb "go.viam.com/api/module/v1"
	"go.viam.com/utils"
	"go.viam.com/utils/pexec"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/ftdc"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	modlib "go.viam.com/rdk/module"
	modmanageroptions "go.viam.com/rdk/module/modmanager/options"
	modulestatus "go.viam.com/rdk/module/status"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/robot/packages"
	rutils "go.viam.com/rdk/utils"
)

var (
	validateConfigTimeout       = 5 * time.Second
	errMessageExitStatus143     = "exit status 143"
	logLevelArgumentTemplate    = "--log-level=%s"
	errModularResourcesDisabled = errors.New("modular resources disabled in untrusted environment")
	// name of the folder under the viamHomeDir that holds all the folders for the module data
	// ex: /home/walle/.viam/module-data/<cloud-robot-id>/<module-name>
	parentModuleDataFolderName = "module-data"
)

// NewManager returns a Manager.
func NewManager(
	ctx context.Context, parentAddrs config.ParentSockAddrs, logger logging.Logger, options modmanageroptions.Options,
) (*Manager, error) {
	if options.HandleOrphanedResources == nil {
		return nil, errors.New("Cannot construct modmanager without a handleOrphanedResources function")
	}
	restartCtx, restartCtxCancel := context.WithCancel(ctx)
	ret := &Manager{
		logger:                  logger.Sublogger("modmanager"),
		modules:                 moduleMap{},
		parentAddrs:             parentAddrs,
		rMap:                    resourceModuleMap{},
		untrustedEnv:            options.UntrustedEnv,
		viamHomeDir:             options.ViamHomeDir,
		moduleDataParentDir:     getModuleDataParentDirectory(options),
		handleOrphanedResources: options.HandleOrphanedResources,
		restartCtx:              restartCtx,
		restartCtxCancel:        restartCtxCancel,
		packagesDir:             options.PackagesDir,
		ftdc:                    options.FTDC,
		meterProvider:           options.MeterProvider,
		modPeerConnTracker:      options.ModPeerConnTracker,
		moduleStatusMap:         make(map[string]modulestatus.Status),
		readyCounts:             make(map[string]uint),
	}
	return ret, nil
}

type addedResource struct {
	conf resource.Config
	deps []string
}

// moduleMap is a typesafe wrapper for a sync.Map holding string keys and *module values.
type moduleMap struct {
	items sync.Map
}

func (mmap *moduleMap) Store(name string, mod *module) { mmap.items.Store(name, mod) }
func (mmap *moduleMap) Delete(name string)             { mmap.items.Delete(name) }

func (mmap *moduleMap) Load(name string) (*module, bool) {
	value, ok := mmap.items.Load(name)
	if value == nil {
		return nil, ok
	}
	return value.(*module), ok
}

func (mmap *moduleMap) Range(f func(name string, mod *module) bool) {
	mmap.items.Range(func(key, value any) bool {
		return f(key.(string), value.(*module))
	})
}

// resourceModuleMap is a typesafe wrapper for a sync.Map holding resource.Name keys and
// *module values.
type resourceModuleMap struct {
	items sync.Map
}

func (rmap *resourceModuleMap) Store(name resource.Name, mod *module) { rmap.items.Store(name, mod) }
func (rmap *resourceModuleMap) Delete(name resource.Name)             { rmap.items.Delete(name) }

func (rmap *resourceModuleMap) Load(name resource.Name) (*module, bool) {
	value, ok := rmap.items.Load(name)
	if value == nil {
		return nil, ok
	}
	return value.(*module), ok
}

func (rmap *resourceModuleMap) Range(f func(name resource.Name, mod *module) bool) {
	rmap.items.Range(func(key, value any) bool {
		return f(key.(resource.Name), value.(*module))
	})
}

// Manager is the root structure for the module system.
type Manager struct {
	// mu (mostly) coordinates API methods that modify the `modules` map. Specifically,
	// `AddResource` can be called concurrently during a reconfigure. But `RemoveResource` or
	// resources being restarted after a module crash are given exclusive access.
	//
	// mu additionally is used for exclusive access when `Add`ing modules (as opposed to resources),
	// `Reconfigure`ing modules, `Remove`ing modules and `Close`ing the `Manager`.
	mu sync.RWMutex

	logger       logging.Logger
	modules      moduleMap
	parentAddrs  config.ParentSockAddrs
	rMap         resourceModuleMap
	untrustedEnv bool
	// viamHomeDir is the absolute path to the viam home directory. Ex: /home/walle/.viam
	// `viamHomeDir` may only be the empty string in testing
	viamHomeDir string
	// packagesDir is the PackagesPath from a config.Config. It's used for resolving paths for local tarball modules.
	packagesDir string
	// moduleDataParentDir is the absolute path to the current robots module data directory.
	// Ex: /home/walle/.viam/module-data/<cloud-robot-id>
	// it is empty if the modmanageroptions.Options.viamHomeDir was empty
	moduleDataParentDir     string
	handleOrphanedResources func(ctx context.Context, rNames []resource.Name)
	restartCtx              context.Context
	restartCtxCancel        context.CancelFunc
	ftdc                    *ftdc.FTDC
	meterProvider           metric.MeterProvider

	// modPeerConnTracker must be updated as modules create/destroy any underlying WebRTC
	// PeerConnections.
	modPeerConnTracker *rdkgrpc.ModPeerConnTracker

	moduleStatusMu  sync.RWMutex
	moduleStatusMap map[string]modulestatus.Status
	// readyCounts outlives module statuses, which are removed when a module restarts on reconfigure.
	readyCounts map[string]uint
}

// Close terminates module connections and processes.
func (mgr *Manager) Close(ctx context.Context) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if mgr.restartCtxCancel != nil {
		mgr.restartCtxCancel()
	}
	var err error
	mgr.modules.Range(func(_ string, mod *module) bool {
		err = multierr.Combine(err, mgr.closeModule(mod, "shutdown"))
		return true
	})
	return err
}

// Kill will kill all processes in the module's process group.
// This is best effort as we do not have a lock during this
// function. Taking the lock will mean that we may be blocked,
// and we do not want to be blocked.
func (mgr *Manager) Kill() {
	if mgr.restartCtxCancel != nil {
		mgr.restartCtxCancel()
	}
	// sync.Map's Range does not block other methods on the map;
	// even f itself may call any method on the map.
	mgr.modules.Range(func(_ string, mod *module) bool {
		mod.killProcessGroup()
		return true
	})
}

// Handles returns all the models for each module registered.
func (mgr *Manager) Handles() map[string]modlib.HandlerMap {
	res := map[string]modlib.HandlerMap{}

	mgr.modules.Range(func(n string, m *module) bool {
		res[n] = m.handles
		return true
	})

	return res
}

// An allowed list of specific namespaces that are allowed to run in an untrusted environment.
// We want to allow running all of our official modules even in an untrusted environment.
var allowedModulesNamespaces = map[string]bool{
	"viam": true,
}

// Checks if the modules added in an untrusted environment are Viam modules
// and returns `true` and a list of their configs if any exist in the passed-in slice.
func checkIfAllowed(confs ...config.Module) (
	allowed bool /*false*/, newConfs []config.Module,
) {
	for _, conf := range confs {
		parts := strings.Split(conf.ModuleID, ":")
		if len(parts) == 0 {
			continue
		}
		namespace := parts[0]
		if ok := allowedModulesNamespaces[namespace]; ok {
			allowed = true
			newConfs = append(newConfs, conf)
		}
	}
	return allowed, newConfs
}

// Add adds and starts a new resource modules for each given module configuration.
//
// Each module configuration should have a unique name - if duplicate names are detected,
// then only the first duplicate instance will be processed and the rest will be ignored.
func (mgr *Manager) Add(ctx context.Context, confs ...config.Module) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	if mgr.untrustedEnv {
		allowed, newConfs := checkIfAllowed(confs...)
		if !allowed {
			return errModularResourcesDisabled
		}
		// overwrite with just the modules we've allowed
		confs = newConfs
		mgr.logger.CWarnw(
			ctx, "Running in an untrusted environment; will only add some modules", "modules",
			confs,
		)
	}

	var (
		wg   sync.WaitGroup
		errs = make([]error, len(confs))
		seen = make(map[string]struct{}, len(confs))
	)
	for i, conf := range confs {
		if _, dupe := seen[conf.Name]; dupe {
			continue
		}
		seen[conf.Name] = struct{}{}

		// Validate module configs before attempting to add.
		if err := conf.Validate(""); err != nil {
			fullErr := fmt.Errorf("module config validation error; skipping; module: %s, error: %w", conf.Name, err)
			mgr.logger.CErrorw(ctx, "Module config validation error; skipping", "module", conf.Name, "error", err)
			mgr.SetModuleStatusUnhealthy(conf.Name, fullErr)

			errs[i] = err
			continue
		}

		// setup valid, new modules in parallel
		wg.Add(1)
		go func(i int, conf config.Module) {
			defer wg.Done()
			moduleLogger := mgr.logger.Sublogger(conf.Name)

			moduleLogger.CInfow(ctx, "Now adding module", "module", conf.Name)
			err := mgr.add(ctx, conf, moduleLogger)
			if err != nil {
				moduleLogger.CErrorw(ctx, "Error adding module", "module", conf.Name, "error", err)
				fullErr := fmt.Errorf("error adding module %s: %w", conf.Name, err)
				mgr.SetModuleStatusUnhealthy(conf.Name, fullErr)
				errs[i] = err
				return
			}
		}(i, conf)
	}
	wg.Wait()

	combinedErr := multierr.Combine(errs...)
	if combinedErr == nil {
		var addedModNames []string
		for modName := range seen {
			addedModNames = append(addedModNames, modName)
		}
		mgr.logger.CInfow(ctx, "Modules successfully added", "modules", addedModNames)
	}
	return combinedErr
}

func (mgr *Manager) add(ctx context.Context, conf config.Module, moduleLogger logging.Logger) error {
	_, exists := mgr.modules.Load(conf.Name)
	if exists {
		// Keeping this as a manager logger since it is dealing with manager behavior
		mgr.logger.CWarnw(ctx, "Not adding module that already exists", "module", conf.Name)
		return nil
	}

	exists, existingName := mgr.execPathAlreadyExists(&conf)
	if exists {
		return errors.Errorf("An existing module %s already exists with the same executable path as module %s", existingName, conf.Name)
	}

	// wait to track the module status until we know it doesn't already exist
	mgr.SetModuleStatusPending(conf.Name)

	mod := &module{
		cfg:           conf,
		resources:     map[resource.Name]*addedResource{},
		logger:        moduleLogger,
		ftdc:          mgr.ftdc,
		meterProvider: mgr.meterProvider,
	}
	if err := mgr.setModuleDirs(mod); err != nil {
		return err
	}

	if err := mgr.startModule(ctx, mod); err != nil {
		return err
	}
	return nil
}

// setModuleDirs sets where the module keeps its data and, for a module that runs as another user, its own
// copy of the package. Both depend on the module's config, so they are set again when it changes.
func (mgr *Manager) setModuleDirs(mod *module) error {
	var moduleDataDir string
	// only set the module data directory if the parent dir is present (which it might not be during tests)
	if mgr.moduleDataParentDir != "" {
		var err error
		// TODO: why isn't conf.Name being sanitized like PackageConfig.SanitizedName?
		moduleDataDir, err = rutils.SafeJoinDir(mgr.moduleDataParentDir, mod.cfg.Name)
		if err != nil {
			return err
		}
	}

	runAs, err := mgr.runAsLayout(mod.cfg)
	if err != nil {
		return err
	}
	if runAs != nil {
		moduleDataDir = runAs.dataDir()
	}
	mod.dataDir = moduleDataDir
	mod.runAs = runAs
	return nil
}

// return appropriate parentaddr for module (select tcp or unix).
func (mgr *Manager) parentAddr(mod *module) string {
	if mod.tcpMode() {
		return mgr.parentAddrs.TCPAddr
	}
	return mgr.parentAddrs.UnixAddr
}

func (mgr *Manager) startModuleProcess(mod *module, oue pexec.UnexpectedExitHandler) error {
	if mod.runAs != nil {
		runAs, err := mgr.prepareRunAs(mod.cfg)
		if err != nil {
			return err
		}
		mod.runAs = runAs
	}
	mgr.setModuleStatusStarting(mod.cfg.Name)
	err := mod.startProcess(
		mgr.restartCtx,
		mgr.parentAddr(mod),
		oue,
		mgr.viamHomeDir,
		mgr.packagesDir,
	)
	if err != nil && mod.runAs != nil {
		return errors.WithMessagef(err, "module runs as user %s; check that this user can access what the module needs",
			mod.runAs.user.describe())
	}
	return err
}

func (mgr *Manager) startModule(ctx context.Context, mod *module) error {
	var success bool
	defer func() {
		if !success {
			mod.cleanupAfterStartupFailure()
		}
	}()

	// create the module's data directory. A module that runs as another user gets its own in prepareRunAs.
	if mod.dataDir != "" && mod.runAs == nil {
		mod.logger.CDebugf(ctx, "Creating data directory %q for module %q", mod.dataDir, mod.cfg.Name)
		if err := os.MkdirAll(mod.dataDir, 0o750); err != nil {
			return errors.WithMessage(err, "error while creating data directory for module "+mod.cfg.Name)
		}
	}

	cleanup := rutils.SlowLogger(
		ctx, "Waiting for module to complete startup and registration", "module", mod.cfg.Name, mod.logger,
	)
	defer cleanup()

	var moduleRestartCtx context.Context
	moduleRestartCtx, mod.restartCancel = context.WithCancel(mgr.restartCtx)
	if err := mgr.startModuleProcess(mod, mgr.newOnUnexpectedExitHandler(moduleRestartCtx, mod)); err != nil {
		return errors.WithMessage(err, "error while starting module "+mod.cfg.Name)
	}

	// Does a gRPC dial. Sets up a SharedConn with a PeerConnection that is not yet connected.
	if err := mod.dial(); err != nil {
		return errors.WithMessage(err, "error while dialing module "+mod.cfg.Name)
	}

	// Sends a ReadyRequest and waits on a ReadyResponse. The PeerConnection will async connect
	// after this, so long as the module supports it.
	if err := mod.checkReady(ctx, mgr.parentAddr(mod)); err != nil {
		return errors.WithMessage(err, "error while waiting for module to be ready "+mod.cfg.Name)
	}

	if pc := mod.sharedConn.PeerConn(); mgr.modPeerConnTracker != nil && pc != nil {
		mgr.modPeerConnTracker.Add(mod.cfg.Name, pc)
	}

	mod.registerResourceModels(mgr)
	mgr.modules.Store(mod.cfg.Name, mod)
	mod.logger.Activity("module", "start", "module", mod.cfg.Name)
	mgr.setModuleStatusReady(mod)

	success = true
	return nil
}

// Reconfigure reconfigures an existing resource module and returns the names of resources previously
// handled by the module.
func (mgr *Manager) Reconfigure(ctx context.Context, conf config.Module) ([]resource.Name, error) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	mod, exists := mgr.modules.Load(conf.Name)
	if !exists {
		return nil, errors.Errorf("cannot reconfigure module %s as it does not exist", conf.Name)
	}

	exists, existingName := mgr.execPathAlreadyExists(&conf)
	if exists {
		return nil, errors.Errorf("An existing module %s already exists with the same executable path as module %s", existingName, conf.Name)
	}

	handledResources := mod.resources
	var handledResourceNames []resource.Name
	var handledResourceNameStrings []string
	for name := range handledResources {
		handledResourceNames = append(handledResourceNames, name)
		handledResourceNameStrings = append(handledResourceNameStrings, name.String())
	}

	mod.logger.CInfow(ctx, "Module configuration changed. Stopping the existing module process to reconfigure", "module", conf.Name)

	if err := mgr.closeModule(mod, "reconfigure"); err != nil {
		// If removal fails, assume all handled resources are orphaned.
		return handledResourceNames, err
	}

	mod.cfg = conf
	mod.resources = map[resource.Name]*addedResource{}
	if err := mgr.setModuleDirs(mod); err != nil {
		mgr.SetModuleStatusUnhealthy(mod.cfg.Name, err)
		return handledResourceNames, err
	}

	mod.logger.CInfow(ctx, "Existing module process stopped. Starting new module process", "module", conf.Name)

	if err := mgr.startModule(ctx, mod); err != nil {
		mgr.SetModuleStatusUnhealthy(mod.cfg.Name, err)
		// If re-addition fails, assume all handled resources are orphaned.
		return handledResourceNames, err
	}

	mod.logger.CInfow(ctx, "New module process is running and responding to gRPC requests", "module",
		mod.cfg.Name, "module address", mod.addr)

	mod.logger.CInfow(ctx, "Resources handled by reconfigured module will be re-added to new module process",
		"module", mod.cfg.Name, "resources", handledResourceNameStrings)
	return handledResourceNames, nil
}

// Remove removes and stops an existing resource module and returns the names of
// now orphaned resources.
func (mgr *Manager) Remove(modName string) ([]resource.Name, error) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	mod, exists := mgr.modules.Load(modName)
	if !exists {
		return nil, errors.Errorf("cannot remove module %s as it does not exist", modName)
	}

	mgr.logger.Infow("Now removing module", "module", modName)

	handledResources := mod.resources

	mod.pendingRemoval = true
	mod.restartCancel()

	// If module handles no resources, remove it now.
	if len(handledResources) == 0 {
		return nil, mgr.closeModule(mod, "config_removal")
	}

	// Otherwise return the list of resources that need to be closed before the
	// module can be cleanly removed.
	var orphanedResourceNames []resource.Name
	var orphanedResourceNameStrings []string
	for name := range handledResources {
		orphanedResourceNames = append(orphanedResourceNames, name)
		orphanedResourceNameStrings = append(orphanedResourceNameStrings, name.String())
	}
	mgr.logger.Infow("Resources handled by removed module will be removed",
		"module", mod.cfg.Name, "resources", orphanedResourceNameStrings)
	return orphanedResourceNames, nil
}

// closeModule attempts to cleanly shut down the module process. It does not wait on module recovery processes,
// as they are running outside code and may have unexpected behavior. reason says why the module is
// stopping ("shutdown", "config_removal", "reconfigure") and is reported on the stop activity event.
func (mgr *Manager) closeModule(mod *module, reason string) error {
	reconfigure := reason == "reconfigure"
	mgr.setModuleStatusClosing(mod.cfg.Name)
	// resource manager should've removed these cleanly if this isn't a reconfigure
	if !reconfigure && len(mod.resources) != 0 {
		mod.logger.Warnw("Forcing removal of module with active resources", "module", mod.cfg.Name)
	}

	cleanup := rutils.SlowLogger(
		context.Background(), "Waiting for module to complete shutdown", "module", mod.cfg.Name, mod.logger,
	)
	defer cleanup()

	// Remove all resources associated with the module. Only allow 20s across all removals.
	// Stopping the module process can take up to 10s, and we want closure of a module to
	// take <= 30s.
	resourceRemovalCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for res := range mod.resources {
		_, err := mod.client.RemoveResource(resourceRemovalCtx, &pb.RemoveResourceRequest{Name: res.String()})
		if err != nil {
			mod.logger.Errorw("Error removing resource", "module", mod.cfg.Name, "resource", res.Name, "error", err)
		} else {
			mod.logger.Infow("Successfully removed resource from module", "module", mod.cfg.Name, "resource", res.Name)
		}
	}

	if err := mod.stopProcess(); err != nil {
		fullErr := fmt.Errorf("error while stopping module %s: %w", mod.cfg.Name, err)
		mgr.SetModuleStatusUnhealthy(mod.cfg.Name, fullErr)
		return errors.WithMessage(err, "error while stopping module "+mod.cfg.Name)
	}

	if mgr.modPeerConnTracker != nil {
		mgr.modPeerConnTracker.Remove(mod.cfg.Name)
	}
	if err := mod.sharedConn.Close(); err != nil {
		mod.logger.Warnw("Error closing connection to module", "error", err)
	}

	mod.deregisterResourceModels()

	for r, m := range mgr.rMap.Range {
		if m == mod {
			mgr.rMap.Delete(r)
		}
	}
	mgr.modules.Delete(mod.cfg.Name)
	mgr.removeModuleStatus(mod.cfg.Name)

	mod.logger.Infow("Module successfully closed", "module", mod.cfg.Name)
	mod.logger.Activity("module", "stop", "module", mod.cfg.Name, "reason", reason)
	return nil
}

// AddResource tells a component module to configure a new component.
func (mgr *Manager) AddResource(ctx context.Context, conf resource.Config, deps []string) (resource.Resource, error) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()
	return mgr.addResource(ctx, conf, deps)
}

func (mgr *Manager) addResource(ctx context.Context, conf resource.Config, deps []string) (resource.Resource, error) {
	mod, ok := mgr.getModule(conf)
	if !ok {
		return nil, errors.Errorf("no active module registered to serve resource api %s and model %s", conf.API, conf.Model)
	}

	mod.logger.CInfow(ctx, "Adding resource to module", "resource", conf.Name, "module", mod.cfg.Name)

	confProto, err := config.ComponentConfigToProto(&conf)
	if err != nil {
		return nil, err
	}

	_, err = mod.client.AddResource(ctx, &pb.AddResourceRequest{Config: confProto, Dependencies: deps})
	if err != nil {
		return nil, err
	}
	mod.resourcesMu.Lock()
	defer mod.resourcesMu.Unlock()
	ar := &addedResource{conf: conf, deps: deps}
	mod.resources[conf.ResourceName()] = ar

	// Build a sub-client for every API the resource serves (just conf.API for an ordinary resource, the
	// full set for a composite) and route each name to this module. On a build failure, abort undoes any
	// partial construction so a retry starts clean.
	apis := resource.APIsForConfig(conf)
	base := conf.ResourceName()
	byAPI := make(map[resource.API]resource.Resource, len(apis))
	abort := func(cause error) (resource.Resource, error) {
		// Close with a non-cancellable context, since the abort is often triggered by ctx expiring
		// (e.g. the reconfigure timeout), and teardown must still run.
		closeCtx := context.WithoutCancel(ctx)
		for _, sub := range byAPI {
			cause = multierr.Combine(cause, sub.Close(closeCtx))
		}
		for _, api := range apis {
			mgr.rMap.Delete(base.AsAPI(api))
		}
		delete(mod.resources, base)
		if _, err := mod.client.RemoveResource(closeCtx, &pb.RemoveResourceRequest{Name: base.String()}); err != nil &&
			!errors.Is(err, rdkgrpc.ErrNotConnected) {
			cause = multierr.Combine(cause, err)
		}
		return nil, cause
	}
	for _, api := range apis {
		subName := base.AsAPI(api)
		mgr.rMap.Store(subName, mod)
		apiInfo, ok := resource.LookupGenericAPIRegistration(api)
		if !ok || apiInfo.RPCClient == nil {
			mod.logger.CWarnw(ctx, "No built-in grpc client for modular resource", "resource", subName)
			byAPI[api] = rdkgrpc.NewForeignResource(subName, &mod.sharedConn)
			continue
		}
		client, err := apiInfo.RPCClient(ctx, &mod.sharedConn, "", subName, mgr.logger)
		if err != nil {
			return abort(err)
		}
		byAPI[api] = client
	}

	// An ordinary resource is served under one API, so return its bare client.
	if len(apis) == 1 {
		return byAPI[conf.API], nil
	}
	if err := framesystem.CheckSingleKinematic(base, byAPI); err != nil {
		return abort(err)
	}
	return resource.NewMultiAPIResource(base, byAPI), nil
}

// Configs returns a slice of config.Module representing the currently managed
// modules.
func (mgr *Manager) Configs() []config.Module {
	var configs []config.Module
	mgr.modules.Range(func(_ string, mod *module) bool {
		configs = append(configs, mod.cfg)
		return true
	})
	return configs
}

// AllModels returns a slice of resource.ModuleModel representing the available models
// from the currently managed modules.
func (mgr *Manager) AllModels() []resource.ModuleModel {
	moduleTypes := map[string]config.ModuleType{}
	models := []resource.ModuleModel{}
	for _, moduleConfig := range mgr.Configs() {
		moduleName := moduleConfig.Name
		moduleTypes[moduleName] = moduleConfig.Type
	}
	for moduleName, handleMap := range mgr.Handles() {
		for api, handle := range handleMap {
			for _, model := range handle {
				modelModel := resource.ModuleModel{
					ModuleName: moduleName, Model: model, API: api.API,
					FromLocalModule: moduleTypes[moduleName] == config.ModuleTypeLocal,
				}
				models = append(models, modelModel)
			}
		}
	}
	return models
}

// Provides returns true if a component/service config WOULD be handled by a module.
func (mgr *Manager) Provides(conf resource.Config) bool {
	_, ok := mgr.getModule(conf)
	return ok
}

// IsModularResource returns true if an existing resource IS handled by a module.
func (mgr *Manager) IsModularResource(name resource.Name) bool {
	_, ok := mgr.rMap.Load(name)
	return ok
}

// ErrResourceNotFoundInResourceModuleMap is used to indicate the resource is not found in the modules map, possibly because it was
// already removed.
var ErrResourceNotFoundInResourceModuleMap = errors.New("resource not found in modules map")

// RemoveResource requests the removal of a resource from a module.
func (mgr *Manager) RemoveResource(ctx context.Context, name resource.Name) error {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	mod, ok := mgr.rMap.Load(name)
	if !ok {
		mgr.logger.CWarnw(ctx, "resource not found in modules map", "name", name)
		return ErrResourceNotFoundInResourceModuleMap
	}

	mod.logger.CInfow(ctx, "Removing resource for module", "resource", name.String(), "module", mod.cfg.Name)

	mgr.rMap.Delete(name)
	// A resource is routed under each API it serves, so drop every route. The sub-clients themselves are
	// closed by the wrapper's Close (run by the resource manager just before this call), which closes
	// every distinct sub. The module process drops the instance from all its collections via the one
	// RemoveResource call below.
	if ar, ok := mod.resources[name]; ok {
		for _, api := range resource.APIsForConfig(ar.conf) {
			mgr.rMap.Delete(name.AsAPI(api))
		}
	}
	delete(mod.resources, name)
	_, err := mod.client.RemoveResource(ctx, &pb.RemoveResourceRequest{Name: name.String()})
	if err != nil && !errors.Is(err, rdkgrpc.ErrNotConnected) {
		return err
	}

	// if the module is marked for removal, actually remove it when the final resource is closed
	if mod.pendingRemoval && len(mod.resources) == 0 {
		return multierr.Combine(err, mgr.closeModule(mod, "config_removal"))
	}
	return nil
}

// ValidateConfig determines whether the given config is valid and returns its implicit
// required and optional dependencies.
func (mgr *Manager) ValidateConfig(ctx context.Context, conf resource.Config) ([]string, []string, error) {
	mod, ok := mgr.getModule(conf)
	if !ok {
		return nil, nil,
			errors.Errorf("no module registered to serve resource api %s and model %s",
				conf.API, conf.Model)
	}

	confProto, err := config.ComponentConfigToProto(&conf)
	if err != nil {
		return nil, nil, err
	}

	// Override context with new timeout.
	var cancel func()
	ctx, cancel = context.WithTimeout(ctx, validateConfigTimeout)
	defer cancel()

	resp, err := mod.client.ValidateConfig(ctx, &pb.ValidateConfigRequest{Config: confProto})
	// Swallow "Unimplemented" gRPC errors from modules that lack ValidateConfig
	// receiving logic.
	if err != nil && status.Code(err) == codes.Unimplemented {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	// RSDK-12124: Ignore any dependency that looks like the user is trying to depend on the
	// framesystem. That can be done through framesystem.FromDependencies in all golang
	// modular resources, but users may think it's a required return-value from Validate.
	var requiredImplicitDeps, optionalImplicitDeps []string
	for _, dep := range resp.Dependencies {
		switch dep {
		case "framesystem", "$framesystem", framesystem.PublicServiceName.String():
			continue
		default:
			requiredImplicitDeps = append(requiredImplicitDeps, dep)
		}
	}
	for _, optionalDep := range resp.OptionalDependencies {
		switch optionalDep {
		case "framesystem", "$framesystem", framesystem.PublicServiceName.String():
			continue
		default:
			optionalImplicitDeps = append(optionalImplicitDeps, optionalDep)
		}
	}

	return requiredImplicitDeps, optionalImplicitDeps, nil
}

// unmodifiedConfigsToValidate finds all unmodified resources that are provided by new/modified modules.
func (mgr *Manager) unmodifiedConfigsToValidate(conf *config.Diff) ([]resource.Config, []resource.Config) {
	// create a set of add/modified modules
	changedMods := make(map[string]bool, len(conf.Added.Modules)+len(conf.Modified.Modules))
	for _, mod := range conf.Added.Modules {
		changedMods[mod.Name] = true
	}
	for _, mod := range conf.Modified.Modules {
		changedMods[mod.Name] = true
	}

	compConfs := make([]resource.Config, 0)
	serviceConfs := make([]resource.Config, 0)

	for _, c := range conf.UnmodifiedResources {
		mod, ok := mgr.getModule(c)
		if !ok {
			// continue if this resource is not being provided by a module.
			continue
		}
		if _, ok := changedMods[mod.cfg.Name]; !ok {
			// continue if it is not provided by a new/modified module.
			continue
		}
		if c.API.IsComponent() {
			compConfs = append(compConfs, c)
		}
		if c.API.IsService() {
			serviceConfs = append(serviceConfs, c)
		}
	}
	return compConfs, serviceConfs
}

// ResolveImplicitDependencies mutates the passed in diff to add modular implicit dependencies to added
// and modified resources.
// Unmodified resources provided by added/modified modules will also be re-evaluated to
// make sure implicit dependencies are up-to-date.
func (mgr *Manager) ResolveImplicitDependencies(ctx context.Context, conf *config.Diff) {
	// If a module was added or modified, go through components and services in
	// diff.Added and diff.Modified, call Validate on all those that are modularized,
	// and store implicit dependencies.
	validateModularResources := func(confs []resource.Config) {
		for i, c := range confs {
			if mgr.Provides(c) {
				implicitRequiredDeps, implicitOptionalDeps, err := mgr.ValidateConfig(ctx, c)
				if err != nil {
					mgr.logger.CErrorw(ctx, "Modular config validation error found in resource: "+c.Name, "error", err)
					continue
				}

				// Modify resource config to add its implicit required and optional dependencies.
				confs[i].ImplicitDependsOn = implicitRequiredDeps
				confs[i].ImplicitOptionalDependsOn = implicitOptionalDeps
			}
		}
	}
	validateModularResources(conf.Added.Components)
	validateModularResources(conf.Added.Services)

	validateModularResources(conf.Modified.Components)
	validateModularResources(conf.Modified.Services)

	componentConfs, serviceConfs := mgr.unmodifiedConfigsToValidate(conf)

	validateModularResources(componentConfs)
	conf.Modified.Components = append(conf.Modified.Components, componentConfs...)
	validateModularResources(serviceConfs)
	conf.Modified.Services = append(conf.Modified.Services, serviceConfs...)
}

func (mgr *Manager) getModule(conf resource.Config) (foundMod *module, exists bool) {
	mgr.modules.Range(func(_ string, mod *module) bool {
		var api resource.RPCAPI
		var ok bool
		for a := range mod.handles {
			if a.API == conf.API {
				api = a
				ok = true
				break
			}
		}
		if !ok {
			return true
		}
		for _, model := range mod.handles[api] {
			if conf.Model == model && !mod.pendingRemoval {
				foundMod = mod
				exists = true
				return false
			}
		}
		return true
	})

	return foundMod, exists
}

func (mgr *Manager) execPathAlreadyExists(conf *config.Module) (bool, string) {
	var exists bool
	var existingName string
	mgr.modules.Range(func(_ string, m *module) bool {
		if m.cfg.Name != conf.Name && m.cfg.ExePath == conf.ExePath {
			exists = true
			existingName = m.cfg.Name
			return false
		}
		return true
	})
	return exists, existingName
}

// CleanModuleDataDirectory removes unexpected folders and files from the robot's module data directory.
// Directories are kept for modules in confs or still running; modules removed from config (even temporarily) are pruned.
func (mgr *Manager) CleanModuleDataDirectory(confs []config.Module) error {
	if err := mgr.cleanRunAsUserDirs(confs); err != nil {
		return err
	}
	if mgr.moduleDataParentDir == "" {
		return errors.New("cannot clean a root level module data directory")
	}
	// Early exit if the moduleDataParentDir has not been created because there is nothing to clean
	if _, err := os.Stat(mgr.moduleDataParentDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// Absolute path to all dirs that should exist
	expectedDirs := make(map[string]bool)
	for _, conf := range confs {
		// Skip names that fail SafeJoinDir; add() rejects them, so they never have a data dir.
		if dir, err := rutils.SafeJoinDir(mgr.moduleDataParentDir, conf.Name); err == nil {
			expectedDirs[dir] = true
		}
	}
	// Also keep dirs of running modules whose removal didn't finish, so we don't delete files out from under a live process.
	mgr.modules.Range(func(_ string, m *module) bool {
		expectedDirs[m.dataDir] = true
		return true
	})
	// If there are no expected directories, we can shortcut and early-exit
	if len(expectedDirs) == 0 {
		mgr.logger.Infow("Removing module data parent directory", "parent dir", mgr.moduleDataParentDir)
		if err := os.RemoveAll(mgr.moduleDataParentDir); err != nil {
			return errors.Wrapf(err, "failed to clean parent module data directory %q", mgr.moduleDataParentDir)
		}
		return nil
	}
	// Scan dataFolder for all existing directories
	existingDirs, err := filepath.Glob(filepath.Join(mgr.moduleDataParentDir, "*"))
	if err != nil {
		return err
	}
	// Delete directories in dataFolder that are not in expectedDirs
	for _, dir := range existingDirs {
		if _, expected := expectedDirs[dir]; !expected {
			// This is already checked in module.add(), however there is no harm in double-checking before recursively deleting directories
			if !strings.HasPrefix(filepath.Clean(dir), filepath.Clean(mgr.moduleDataParentDir)) {
				return errors.Errorf("attempted to delete a module data dir %q which is not in the viam module data directory %q",
					dir, mgr.moduleDataParentDir)
			}
			mgr.logger.Infow("Removing module data directory", "dir", dir)
			if err := os.RemoveAll(dir); err != nil {
				return errors.Wrapf(err, "failed to clean module data directory %q", dir)
			}
		}
	}
	return nil
}

// oueRestartInterval is the interval of time at which an OnUnexpectedExit
// function can attempt to restart the module process. Multiple restart
// attempts will use basic backoff.
var oueRestartInterval = 5 * time.Second

// newOnUnexpectedExitHandler returns the appropriate OnUnexpectedExit function
// for the passed-in module to include in the pexec.ProcessConfig.
func (mgr *Manager) newOnUnexpectedExitHandler(ctx context.Context, mod *module) pexec.UnexpectedExitHandler {
	return func(oueCtx context.Context, exitCode int) (continueAttemptingRestart bool) {
		// Log error immediately, as this is unexpected behavior.
		mod.logger.CErrorw(oueCtx,
			"Module has unexpectedly exited.", "module", mod.cfg.Name, "exit_code", exitCode,
		)
		mod.logger.Activity("module", "stop", "module", mod.cfg.Name, "reason", "crash", "exit_code", exitCode)

		// There are two relevant calls that may race with a crashing module:
		// 1. mgr.Remove, which wants to stop the module and remove it entirely
		// 2. mgr.Reconfigure, which wants to stop the module and replace it with
		//    a new instance using a different configuration.
		// Both lock the manager mutex and then cancel the restart context for the
		// module. To avoid racing we lock the mutex and then check if the context
		// is cancelled, exiting early if so. If we win the race we may restart the
		// module and it will immediately shut down when we release the lock and
		// Remove/Reconfigure runs, which is acceptable.
		locked := false
		lock := func() {
			if !locked {
				mgr.mu.Lock()
				locked = true
			}
		}
		unlock := func() {
			if locked {
				mgr.mu.Unlock()
				locked = false
			}
		}
		defer unlock()

		// Enter a loop trying to restart the module every 5 seconds. If the
		// restart succeeds we return, this goroutine ends, and the management
		// goroutine started by the new module managedProcess handles any future
		// crashes. If the startup fails we kill the new process, its management
		// goroutine returns without doing anything, and we continue to loop until
		// we succeed or our context is cancelled.
		cleanupPerformed := false
		for {
			lock()
			// It's possible the module has been removed or replaced while we were
			// waiting on the lock. Check for a context cancellation to avoid double
			// starting and/or leaking a module process.
			if err := ctx.Err(); err != nil {
				mod.logger.CInfow(oueCtx, "Restart context canceled, abandoning restart attempt", "err", err)
				return continueAttemptingRestart
			}
			if err := oueCtx.Err(); err != nil {
				mod.logger.CInfow(oueCtx, "pexec context canceled, abandoning restart attempt", "err", err)
				return continueAttemptingRestart
			}

			if !cleanupPerformed {
				// only record the failure inside the lock, and after mgr.Remove or mgr.Reconfigure have potentially touched it
				fullErr := fmt.Errorf("module has unexpectedly exited; module: %s, exit_code: %d", mod.cfg.Name, exitCode)
				mgr.SetModuleStatusUnhealthy(mod.cfg.Name, fullErr)

				mod.cleanupAfterCrash(mgr)
				cleanupPerformed = true

				// A module that crashes right after restarting (e.g. while its resources are
				// re-added) would otherwise restart in a tight loop.
				if since := time.Since(mod.lastRestart); since < oueRestartInterval {
					unlock()
					utils.SelectContextOrWait(ctx, oueRestartInterval-since)
					continue
				}
			}

			err := mgr.attemptRestart(ctx, mod)
			if err == nil {
				break
			}
			mgr.SetModuleStatusUnhealthy(mod.cfg.Name, err)
			unlock()
			utils.SelectContextOrWait(ctx, oueRestartInterval)
		}

		// If a handleOrphanedResources function is provided, we defer all re-adding to it.
		// using an external handler gives us the ability to re-add dependencies in the correct order.
		orphanedResourceNames := make([]resource.Name, 0, len(mod.resources))
		orphanedResourceNamesStr := make([]string, 0, len(mod.resources))
		for resourceName, ar := range mod.resources {
			orphanedResourceNames = append(orphanedResourceNames, resourceName)
			orphanedResourceNamesStr = append(orphanedResourceNamesStr, resourceName.String())
			// let resource manager re-add instead of manually doing it here. Drop every API
			// route of a composite, not just the configured name, so no stale route to the crashed module
			// lingers if the resource is not successfully re-added.
			for _, api := range resource.APIsForModel(ar.conf.Model) {
				mgr.rMap.Delete(resourceName.AsAPI(api))
			}
			mgr.rMap.Delete(resourceName)
			delete(mod.resources, resourceName)
		}
		mod.logger.CInfow(oueCtx, "Module resources to be re-added after module restart",
			"module", mod.cfg.Name,
			"resources", orphanedResourceNamesStr)
		unlock()
		mgr.handleOrphanedResources(mgr.restartCtx, orphanedResourceNames)
		return continueAttemptingRestart
	}
}

// attemptRestart will attempt to restart the module process. It returns nil
// on success and an error in case of failure. In the failure case it ensures
// that the failed process is killed and will not be restarted by pexec or an
// OUE handler.
func (mgr *Manager) attemptRestart(ctx context.Context, mod *module) error {
	var success bool
	// The process spawned by this attempt, if it failed. Stopped by the first-registered defer so
	// it runs after close(blockRestart); stopping earlier can deadlock on its blocked OUE.
	var failedProcess pexec.ManagedProcess
	defer func() {
		if !success {
			if failedProcess != nil {
				// Not mod.stopProcess: that would cancel the OUE retry loop.
				if err := stopManagedProcess(failedProcess); err != nil {
					msg := "Error while stopping process of crashed module"
					mgr.logger.CErrorw(ctx, msg, "module", mod.cfg.Name, "error", err)
				}
			}
			mod.cleanupAfterCrash(mgr)
		}
	}()

	mgr.logger.CInfow(ctx, "Attempting to restart crashed module", "module", mod.cfg.Name)

	// No need to check mgr.untrustedEnv, as we're restarting the same
	// executable we were given for initial module addition.

	cleanup := rutils.SlowLogger(
		ctx, "Waiting for module to complete restart and re-registration", "module", mod.cfg.Name, mod.logger,
	)
	defer cleanup()

	// There is a potential race here where the process starts but then crashes,
	// causing its OUE handler to spawn another restart attempt even though we've
	// determined the startup to be a failure and want the new process to stay
	// dead. To prevent this we wrap the new OUE handler in another function and
	// block its execution until we have determined startup success or failure,
	// at which point it exits early w/o attempting a restart on failure or
	// continues with the normal OUE execution on success.
	blockRestart := make(chan struct{})
	defer close(blockRestart)
	oue := func(oueCtx context.Context, exitCode int) bool {
		<-blockRestart
		if !success {
			return false
		}
		return mgr.newOnUnexpectedExitHandler(ctx, mod)(oueCtx, exitCode)
	}

	// Backup module's current managedProcesses and restore them if the restart attempt fails.
	currentOUEPrevManagedProcess := mod.prevProcess
	currentOUEManagedProcess := mod.process
	defer func() {
		if success {
			// mod.process (assigned by mod.startProcess) is a new MP. prevProcess is the MP that launched the current OUE.
			// this line is redundant if the first restart attempt succeeds, but not if there are restart attempt failures in between
			// (the failed MPs are discarded).
			mod.prevProcess = currentOUEManagedProcess
		} else {
			// if fail: restore module processes state.
			if mod.process != currentOUEManagedProcess {
				failedProcess = mod.process
			}
			mod.prevProcess = currentOUEPrevManagedProcess
			mod.process = currentOUEManagedProcess
		}
	}()

	if err := mgr.startModuleProcess(mod, oue); err != nil {
		mgr.logger.CErrorw(ctx, "Error while restarting crashed module",
			"module", mod.cfg.Name, "error", err)
		return err
	}

	if err := mod.dial(); err != nil {
		mgr.logger.CErrorw(ctx, "Error while dialing restarted module",
			"module", mod.cfg.Name, "error", err)
		return err
	}

	if err := mod.checkReady(ctx, mgr.parentAddr(mod)); err != nil {
		mgr.logger.CErrorw(ctx, "Error while waiting for restarted module to be ready",
			"module", mod.cfg.Name, "error", err)
		return err
	}

	if pc := mod.sharedConn.PeerConn(); mgr.modPeerConnTracker != nil && pc != nil {
		mgr.modPeerConnTracker.Add(mod.cfg.Name, pc)
	}
	mod.registerResourceModels(mgr)
	// so activity observers can tell recovery from a module that stayed down
	mod.logger.Activity("module", "start", "module", mod.cfg.Name, "reason", "restart")
	mod.lastRestart = time.Now()
	mgr.setModuleStatusReady(mod)
	success = true
	return nil
}

// FirstRun is runs a module-specific setup script.
func (mgr *Manager) FirstRun(ctx context.Context, conf config.Module) error {
	pkgsDir := packages.LocalPackagesDir(mgr.packagesDir)

	// This value is normally set on a field on the [module] struct but it seems like we can safely get it on demand.
	var dataDir string
	if mgr.moduleDataParentDir != "" {
		var err error
		// TODO: why isn't conf.Name being sanitized like PackageConfig.SanitizedName?
		dataDir, err = rutils.SafeJoinDir(mgr.moduleDataParentDir, conf.Name)
		if err != nil {
			return err
		}
	}
	env := getFullEnvironment(conf, pkgsDir, dataDir, mgr.viamHomeDir)

	runAs, err := mgr.prepareRunAs(conf)
	if err != nil {
		return err
	}
	if runAs != nil {
		return mgr.firstRunAs(ctx, conf, runAs, env)
	}

	return conf.FirstRun(ctx, pkgsDir, dataDir, env, mgr.logger)
}

func getFullEnvironment(
	cfg config.Module,
	packagesDir string,
	dataDir string,
	viamHomeDir string,
) map[string]string {
	environment := map[string]string{
		rutils.HomeEnvVar:  viamHomeDir,
		"VIAM_MODULE_DATA": dataDir,
		"VIAM_MODULE_NAME": cfg.Name,
	}

	if cfg.Type == config.ModuleTypeRegistry {
		environment["VIAM_MODULE_ID"] = cfg.ModuleID
	}

	// For local modules, we set VIAM_MODULE_ROOT to the parent directory of the unpacked module.
	// VIAM_MODULE_ROOT is filled out by app.viam.com in cloud robots.
	if cfg.Type == config.ModuleTypeLocal {
		moduleRoot, err := cfg.ExeDir(packages.LocalPackagesDir(packagesDir))
		// err should never not be nil since we are working with local modules
		if err == nil {
			environment["VIAM_MODULE_ROOT"] = moduleRoot
		}
	}

	// Overwrite the base environment variables with the module's environment variables (if specified)
	for key, value := range cfg.Environment {
		environment[key] = value
	}
	return environment
}

// DepsToNames converts a dependency list to a simple string slice.
func DepsToNames(deps resource.Dependencies) []string {
	var depStrings []string
	for dep := range deps {
		depStrings = append(depStrings, dep.String())
	}
	return depStrings
}

// getModuleDataParentDirectory generates the Manager's moduleDataParentDirectory.
// This directory should contain exactly one directory for each module present on the modmanager
// For cloud robots, it will generate a directory in the form:
// options.ViamHomeDir/module-data/<cloud-robot-id>
// For local robots, it should be in the form
// options.ViamHomeDir/module-data/local.
// For local robots in a testing environment (where no cloud ID is set), it should be in the form:
// [temp-dir]/module-data/local-testing-[random-string-to-avoid-collisions].
//
// If no ViamHomeDir is provided, this will return an empty moduleDataParentDirectory (and no module data directories will be created).
func getModuleDataParentDirectory(options modmanageroptions.Options) string {
	// if the home directory is empty, this is probably being run from an unrelated test
	// and creating a file could lead to race conditions
	if options.ViamHomeDir == "" {
		return ""
	}
	robotID := options.RobotCloudID
	if robotID == "" {
		if testing.Testing() {
			return filepath.Join(os.TempDir(), parentModuleDataFolderName, "local-testing-"+utils.RandomAlphaString(5))
		}

		robotID = "local"
	}
	return filepath.Join(options.ViamHomeDir, parentModuleDataFolderName, robotID)
}

// These are the module status setters. Pending and Unhealthy are public
// because sometimes the information required to set these states is only
// available in other packages. All other setters are private

// SetModuleStatusPending sets a module's status to Pending
func (mgr *Manager) SetModuleStatusPending(name string) {
	mgr.setModuleState(name, modulestatus.ModuleStatePending, nil, "")
}

func (mgr *Manager) setModuleStatusStarting(name string) {
	mgr.setModuleState(name, modulestatus.ModuleStateStarting, nil, "")
}

func (mgr *Manager) setModuleStatusReady(mod *module) {
	mgr.setModuleState(mod.cfg.Name, modulestatus.ModuleStateReady, nil, mod.cfg.PackageVersion)
}

func (mgr *Manager) setModuleStatusClosing(name string) {
	mgr.setModuleState(name, modulestatus.ModuleStateClosing, nil, "")
}

// SetModuleStatusUnhealthy sets a module's status to Unhealthy
func (mgr *Manager) SetModuleStatusUnhealthy(name string, err error) {
	mgr.setModuleState(name, modulestatus.ModuleStateUnhealthy, err, "")
}

// setModuleState is an internal setter that should only be called by the status setters above.
// err is only read for ModuleStateUnhealthy and version is only read for ModuleStateReady.
func (mgr *Manager) setModuleState(moduleName string, state modulestatus.State, err error, version string) {
	mgr.moduleStatusMu.Lock()
	status, ok := mgr.moduleStatusMap[moduleName]
	if !ok {
		status = modulestatus.Status{Name: moduleName}
	}
	status.State = state
	status.LastUpdated = time.Now()
	if state != modulestatus.ModuleStateReady {
		status.Version = ""
	}
	if state == modulestatus.ModuleStateUnhealthy {
		status.Error = err
		status.ConsecutiveFailures++
	} else if state == modulestatus.ModuleStateReady {
		// Only clear the error on entering the ready state.
		// This way, the last error will persist through intermediate states in a failure cycle
		status.ConsecutiveFailures = 0
		status.Error = nil
		status.Version = version
		mgr.readyCounts[moduleName]++
	}
	status.ReadyCount = mgr.readyCounts[moduleName]

	mgr.moduleStatusMap[moduleName] = status

	mgr.moduleStatusMu.Unlock()
}

func (mgr *Manager) removeModuleStatus(moduleName string) {
	mgr.moduleStatusMu.Lock()
	delete(mgr.moduleStatusMap, moduleName)
	mgr.moduleStatusMu.Unlock()
}

// PruneModuleStatuses stops tracking modules that are no longer in the desired
// config and no longer backed by a live module
func (mgr *Manager) PruneModuleStatuses(confs []config.Module) {
	// make a map before iterating so lookups are cheaper
	keep := make(map[string]struct{}, len(confs))
	for _, conf := range confs {
		keep[conf.Name] = struct{}{}
	}
	mgr.moduleStatusMu.Lock()
	defer mgr.moduleStatusMu.Unlock()
	for name := range mgr.moduleStatusMap {
		// keep modules in the desired config
		if _, inConfig := keep[name]; inConfig {
			continue
		}
		// also keep modules that are still backed by a live module
		if _, live := mgr.modules.Load(name); live {
			continue
		}
		delete(mgr.moduleStatusMap, name)
	}
}

// UnhealthyModules returns the names of all unhealthy modules.
func (mgr *Manager) UnhealthyModules() []string {
	mgr.moduleStatusMu.RLock()
	defer mgr.moduleStatusMu.RUnlock()
	var failedModuleNames []string
	for moduleName, module := range mgr.moduleStatusMap {
		if module.State == modulestatus.ModuleStateUnhealthy {
			failedModuleNames = append(failedModuleNames, moduleName)
		}
	}
	return failedModuleNames
}

// Status retrieves the statuses of all modules tracked by the module manager
func (mgr *Manager) Status() []modulestatus.Status {
	mgr.moduleStatusMu.RLock()
	defer mgr.moduleStatusMu.RUnlock()

	var statuses []modulestatus.Status
	for _, modstatus := range mgr.moduleStatusMap {
		statuses = append(statuses, modstatus)
	}
	return statuses
}
