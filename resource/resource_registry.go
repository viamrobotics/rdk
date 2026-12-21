package resource

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/grpcreflect"
	"github.com/pkg/errors"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/utils"
)

var initLogger logging.Logger

func init() {
	initLogger = logging.NewLogger("rdk.registry_startup")
}

type (
	// An APIModel is the tuple that identifies a model implementing an API.
	APIModel struct {
		API   API
		Model Model
	}

	// A Create creates a resource (component/service) from a collection of dependencies and a given config.
	Create[ResourceT Resource] func(
		ctx context.Context,
		deps Dependencies,
		conf Config,
		logger logging.Logger,
	) (ResourceT, error)

	// A DeprecatedCreateWithRobot creates a resource from a robot and a given config.
	DeprecatedCreateWithRobot[ResourceT Resource] func(
		ctx context.Context,
		// Must be converted later. we do not pass the robot due to a package cycle. It's kludgy
		// but it's deprecated :).
		r any,
		conf Config,
		logger logging.Logger,
	) (ResourceT, error)

	// A CreateRPCClient will create the client for the resource.
	CreateRPCClient[ResourceT Resource] func(
		ctx context.Context,
		conn rpc.ClientConn,
		remoteName string,
		name Name,
		logger logging.Logger,
	) (ResourceT, error)

	// An AttributeMapConverter converts an attribute map into a native config type for a resource.
	AttributeMapConverter[ConfigT any] func(attributes utils.AttributeMap) (ConfigT, error)
)

// A DependencyNotReadyError is used whenever we reference a dependency that has not been
// constructed and registered yet.
type DependencyNotReadyError struct {
	Name   string
	Reason error
}

func (e *DependencyNotReadyError) Error() string {
	return fmt.Sprintf("dependency %v is not ready yet; reason=%s", e.Name, e.Reason)
}

// PrettyPrint returns a formatted string representing a `DependencyNotReadyError` error. This can be useful as a
// `DependencyNotReadyError` often wraps a series of lower level `DependencyNotReadyError` errors.
func (e *DependencyNotReadyError) PrettyPrint() string {
	var leafError error
	indent := ""
	ret := strings.Builder{}
	// Iterate through each `Reason`, incrementing the indent at each level.
	for curError := e; curError != nil; indent = fmt.Sprintf("%v%v", indent, "  ") {
		// Give the top-level error different language.
		if curError == e {
			ret.WriteString(fmt.Sprintf("Dependency %v is not ready yet\n", curError.Name))
		} else {
			ret.WriteString(indent)
			ret.WriteString(fmt.Sprintf("- Because %v is not ready yet\n", curError.Name))
		}

		// If the `Reason` is also of type `DependencyNotReadyError`, we keep going with the
		// "because X is not ready" language. The leaf error will be framed separately.
		var errArt *DependencyNotReadyError
		if errors.As(curError.Reason, &errArt) {
			curError = errArt
		} else {
			leafError = curError.Reason
			curError = nil
		}
	}

	ret.WriteString(indent)
	ret.WriteString(fmt.Sprintf("- Because %v", leafError))

	return ret.String()
}

// IsDependencyNotReadyError returns if the given error is any kind of dependency not found error.
func IsDependencyNotReadyError(err error) bool {
	var errArt *DependencyNotReadyError
	return errors.As(err, &errArt)
}

// A Registration stores construction info for a resource (component/service). A single constructor is mandatory.
type Registration[ResourceT Resource, ConfigT any] struct {
	Constructor Create[ResourceT]

	// AttributeMapConverter is used to convert raw attributes to the resource's native config.
	AttributeMapConverter AttributeMapConverter[ConfigT]

	// TODO(RSDK-418): remove this legacy constructor once all resources that use it no longer need to receive the entire robot.
	DeprecatedRobotConstructor DeprecatedCreateWithRobot[ResourceT]

	// WeakDependencies is a list of Matchers that find resources on the robot that fit the criteria they are looking for
	// and register them as dependencies on the resource being registered.
	// NOTE: This is currently an experimental feature and subject to change.
	WeakDependencies []Matcher

	// configType can be used to dynamically inspect the resource config type.
	configType reflect.Type

	api       API
	isDefault bool
}

// ConfigReflectType returns the reflective resource config type.
func (r Registration[ResourceT, ConfigT]) ConfigReflectType() reflect.Type {
	return r.configType
}

// APIRegistration stores api-specific functions and clients.
type APIRegistration[ResourceT Resource] struct {
	RPCServiceServerConstructor func(apiGetter APIResourceGetter[ResourceT], logger logging.Logger) any
	RPCServiceHandler           rpc.RegisterServiceHandlerFromEndpointFunc
	RPCServiceDesc              *grpc.ServiceDesc
	ReflectRPCServiceDesc       *desc.ServiceDescriptor
	RPCClient                   CreateRPCClient[ResourceT]

	// MaxInstance sets a limit on the number of this api allowed on a robot.
	// If MaxInstance is not set then it will default to 0 and there will be no limit.
	MaxInstance int

	MakeEmptyCollection func() APIResourceCollection[Resource]

	typedVersion any // the registry guarantees the type safety here
}

// RegisterRPCService registers this api into the given RPC server.
func (rs APIRegistration[ResourceT]) RegisterRPCService(
	ctx context.Context,
	rpcServer rpc.Server,
	apiGetter APIResourceGetter[ResourceT],
	logger logging.Logger,
) error {
	if rs.RPCServiceServerConstructor == nil {
		return nil
	}
	return rpcServer.RegisterServiceServer(
		ctx,
		rs.RPCServiceDesc,
		rs.RPCServiceServerConstructor(apiGetter, logger),
		rs.RPCServiceHandler,
	)
}

// AssociatedConfig defines the contract for a config that is associated with another config.
type AssociatedConfig interface {
	// Equals is a function that describes if an AssociatedConfig is the same as another
	Equals(AssociatedConfig) bool

	// UpdateResourceNames allows an AssociatedConfig to have its names updated externally.
	UpdateResourceNames(func(n Name) Name)

	// Link associates an AssociatedConfig to a specific resource model (e.g. builtin data capture).
	Link(conf *Config)
}

// An AssociatedConfigRegistration describes how to convert all attributes
// for a type of resource associated with another resource (e.g. data capture on a resource).
type AssociatedConfigRegistration[AssocT AssociatedConfig] struct {
	// AttributeMapConverter is used to convert raw attributes to the resource's native associated config.
	AttributeMapConverter AttributeMapConverter[AssocT]

	api API
}

// all registries.
var (
	registryMu sync.RWMutex
	registry   = map[APIModel]Registration[Resource, ConfigValidator]{}
	// multiAPIByModel records, for models that serve more than one API, the full set of APIs
	// they serve. The stored slice is kept sorted by API string so that the first entry is a
	// deterministic canonical API. Guarded by registryMu.
	multiAPIByModel               = map[Model][]API{}
	apiRegistry                   = map[API]APIRegistration[Resource]{}
	associatedConfigRegistrations = []AssociatedConfigRegistration[AssociatedConfig]{}
	// apiByInterfaceType maps each API's Go interface type to its API, so type resolution picks a composite's
	// sub by the requested interface's own API, not the first sub that happens to satisfy it. Each API needs
	// a distinct interface type or the map is last-writer-wins. Guarded by registryMu.
	apiByInterfaceType = map[reflect.Type]API{}
	// kinematicAPIs is the set of APIs whose resources implement the frame system's InputEnabled
	// Guarded by registryMu.
	kinematicAPIs = map[API]bool{}
)

// DefaultServices returns all servies that will be constructed by default if not
// specified in a config.
func DefaultServices() []Name {
	registryMu.RLock()
	defer registryMu.RUnlock()

	var defaults []Name
	for _, reg := range registry {
		if !reg.isDefault {
			continue
		}
		defaults = append(defaults, NewName(reg.api, DefaultServiceName))
	}
	return defaults
}

// isDefaultServiceAPI reports whether this api has a model registered as a default service:
// one auto-constructed under the reserved "builtin" name when absent from the config.
func isDefaultServiceAPI(api API) bool {
	registryMu.RLock()
	defer registryMu.RUnlock()

	for _, reg := range registry {
		if reg.isDefault && reg.api == api {
			return true
		}
	}
	return false
}

// IsDefaultService reports whether the (name, api) pair identifies a registered default service:
// the reserved "builtin" name on a default-service API. "builtin" is reserved for these services
// at config validation, so no other resource may take it.
func IsDefaultService(name string, api API) bool {
	return name == DefaultServiceName && isDefaultServiceAPI(api)
}

// RegisterService registers a model for a service and its construction info. It's a helper for
// Register.
func RegisterService[ResourceT Resource, ConfigT ConfigValidator](api API, model Model, reg Registration[ResourceT, ConfigT]) {
	if !api.IsService() {
		panic(errors.Errorf("trying to register a non-service api: %q, model: %q", api, model))
	}
	Register(api, model, reg)
}

// RegisterDefaultService registers a default model for a service and its construction info. It's a helper for
// RegisterService.
func RegisterDefaultService[ResourceT Resource, ConfigT ConfigValidator](
	api API,
	model Model,
	reg Registration[ResourceT, ConfigT],
) {
	if !api.IsService() {
		panic(errors.Errorf("trying to register a non-service api: %q, model: %q", api, model))
	}
	reg.isDefault = true
	Register(api, model, reg)
}

// RegisterComponent registers a model for a component and its construction info. It's a helper for
// Register.
func RegisterComponent[ResourceT Resource, ConfigT ConfigValidator](
	api API,
	model Model,
	reg Registration[ResourceT, ConfigT],
) {
	if !api.IsComponent() {
		panic(errors.Errorf("trying to register a non-component api: %q, model: %q", api, model))
	}
	Register(api, model, reg)
}

// Register registers a model for a resource (component/service) with and its construction info.
func Register[ResourceT Resource, ConfigT ConfigValidator](
	api API,
	model Model,
	reg Registration[ResourceT, ConfigT],
) {
	registryMu.Lock()
	defer registryMu.Unlock()

	// Skip a registration under an api outside the model's fixed composite set so a conflicting module
	// can't corrupt the registry.
	if set, multi := multiAPIByModel[model]; multi && !slices.Contains(set, api) {
		initLogger.Errorw("skipping registration of a composite model under an api outside its set",
			"model", model, "api", api, "composite_apis", set)
		return
	}

	apiModel := APIModel{api, model}
	_, old := registry[apiModel]
	if old {
		initLogger.Errorw("An api, model pair is being double registered. Overwriting the old with the new.",
			"api", api, "model", model)
	}
	if reg.Constructor == nil && reg.DeprecatedRobotConstructor == nil {
		panic(errors.Errorf("cannot register a nil constructor for api: %q, model: %q", api, model))
	}
	if reg.Constructor != nil && reg.DeprecatedRobotConstructor != nil {
		panic(errors.Errorf("can only register one kind of constructor for api: %q, model: %q", api, model))
	}
	var zero ConfigT
	zeroT := reflect.TypeOf(zero)
	if reg.AttributeMapConverter == nil {
		if zeroT != nil && zeroT != noNativeConfigType {
			// provide one for free
			reg.AttributeMapConverter = TransformAttributeMap[ConfigT]
		}
	}
	reg.api = api
	reg.configType = zeroT
	registry[apiModel] = makeGenericResourceRegistration(reg)
}

// RegisterKinematicAPI marks api as kinematic, meaning its resources implement the frame system's
// InputEnabled interface.
func RegisterKinematicAPI(api API) {
	registryMu.Lock()
	defer registryMu.Unlock()
	kinematicAPIs[api] = true
}

func apiIsKinematic(api API) bool {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return kinematicAPIs[api]
}

// RegisterMultiAPI registers one model that serves one or more APIs. The single constructor is
// registered under every API (so LookupRegistration finds it for any of them), and the API set is
// recorded for models serving more than one. It panics on an empty API list, on an API listed more than
// once, and on a model serving more than one kinematic API, which the frame system cannot yet combine
// accurately (RSDK-14905).
//
// For a model serving more than one API the constructor is wrapped so its result is always a
// MultiAPIResource. An author may return one struct implementing every API, and the wrapper composes it
// under each so consumers resolve it uniformly. A result that is already a MultiAPIResource (authored via
// Compose) is left untouched.
func RegisterMultiAPI[ResourceT Resource, ConfigT ConfigValidator](apis []API, model Model, reg Registration[ResourceT, ConfigT]) {
	if len(apis) == 0 {
		panic(errors.Errorf("RegisterMultiAPI requires at least one api for model: %q", model))
	}
	kinematic := 0
	seen := make(map[API]bool, len(apis))
	for _, api := range apis {
		if seen[api] {
			panic(errors.Errorf("model %q lists api %q more than once in RegisterMultiAPI", model, api))
		}
		seen[api] = true
		if apiIsKinematic(api) {
			kinematic++
		}
	}
	if kinematic > 1 {
		panic(errors.Errorf(
			"model %q registers %d kinematic APIs; a composite may serve at most one (arm, gantry, or gripper)", model, kinematic,
		))
	}
	for _, api := range apis {
		Register(api, model, reg)
	}
	RegisterMultiAPISet(model, apis)
	if len(apis) < 2 {
		return
	}
	composeSingleStructComposite(model)
}

// composeSingleStructComposite rewrites the stored constructor for each API of a multi-API model so a
// single-struct result is composed into a MultiAPIResource aliased under every served API. It runs
// after Register/RegisterMultiAPISet, reading back the sorted API set recorded by the latter.
func composeSingleStructComposite(model Model) {
	sorted := APIsForModel(model)
	if len(sorted) < 2 {
		return
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	for _, api := range sorted {
		apiModel := APIModel{api, model}
		stored, ok := registry[apiModel]
		if !ok || stored.Constructor == nil {
			continue
		}
		inner := stored.Constructor
		stored.Constructor = func(ctx context.Context, deps Dependencies, conf Config, logger logging.Logger) (Resource, error) {
			res, err := inner(ctx, deps, conf, logger)
			if err != nil || res == nil {
				return res, err
			}
			if _, already := res.(MultiAPIResource); already {
				return res, nil
			}
			byAPI := make(map[API]Resource, len(sorted))
			for _, a := range sorted {
				byAPI[a] = res
			}
			return NewMultiAPIResource(conf.ResourceName(), byAPI), nil
		}
		registry[apiModel] = stored
	}
}

// RegisterMultiAPISet records the APIs a composite model serves without registering constructors,
// for modular composites whose per-API constructors are the module proxies. The set is sorted by API
// string so the first entry is a deterministic canonical API. No-op for models serving fewer than two APIs.
func RegisterMultiAPISet(model Model, apis []API) {
	if len(apis) < 2 {
		return
	}
	sorted := append([]API(nil), apis...)
	SortAPIs(sorted)
	registryMu.Lock()
	defer registryMu.Unlock()
	// Skip recording a composite set for a model already registered under an api outside it, rather than
	// leave a contradictory registration.
	for am := range registry {
		if am.Model == model && !slices.Contains(sorted, am.API) {
			initLogger.Errorw("skipping composite registration; model already registered under another api",
				"model", model, "api", am.API, "composite_apis", sorted)
			return
		}
	}
	multiAPIByModel[model] = sorted
}

// APIsForModel returns the set of APIs a composite model serves, sorted by API string, or
// nil for an ordinary single-API model.
func APIsForModel(model Model) []API {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return slices.Clone(multiAPIByModel[model])
}

// APIsForConfig returns the APIs a configured resource is served under, canonical-first: the full
// API set for a composite model, or the config's own API for an ordinary one. Unlike APIsOf it
// works from config alone, before any instance exists.
func APIsForConfig(conf Config) []API {
	if apis := APIsForModel(conf.Model); len(apis) > 1 {
		return apis
	}
	return []API{conf.API}
}

// ExpandModel expands a model into one APIModel per API it was registered under, so a module's main() can
// serve all of a composite's APIs without re-listing them. For a composite it returns one entry per
// served API (sorted by API string); for an ordinary model, the single {api, model} pair from the
// registry; nil for an unregistered model.
func ExpandModel(model Model) []APIModel {
	registryMu.RLock()
	defer registryMu.RUnlock()
	if apis := multiAPIByModel[model]; len(apis) > 0 {
		models := make([]APIModel, 0, len(apis))
		for _, api := range apis {
			models = append(models, APIModel{API: api, Model: model})
		}
		return models
	}
	var models []APIModel
	for am := range registry {
		if am.Model == model {
			models = append(models, APIModel{API: am.API, Model: model})
		}
	}
	return models
}

// makeGenericResourceRegistration allows a registration to be generic and ensures all input/output types
// are actually T's.
func makeGenericResourceRegistration[ResourceT Resource, ConfigT ConfigValidator](
	typed Registration[ResourceT, ConfigT],
) Registration[Resource, ConfigValidator] {
	reg := Registration[Resource, ConfigValidator]{
		// NOTE: any fields added to Registration must be copied/adapted here.
		WeakDependencies: typed.WeakDependencies,
		isDefault:        typed.isDefault,
		api:              typed.api,
		configType:       typed.configType,
	}
	if typed.Constructor != nil {
		reg.Constructor = func(
			ctx context.Context,
			deps Dependencies,
			conf Config,
			logger logging.Logger,
		) (Resource, error) {
			return typed.Constructor(ctx, deps, conf, logger)
		}
	}
	if typed.DeprecatedRobotConstructor != nil {
		reg.DeprecatedRobotConstructor = func(
			ctx context.Context,
			r any,
			conf Config,
			logger logging.Logger,
		) (Resource, error) {
			return typed.DeprecatedRobotConstructor(ctx, r, conf, logger)
		}
	}
	if typed.AttributeMapConverter != nil {
		reg.AttributeMapConverter = func(attributes utils.AttributeMap) (ConfigValidator, error) {
			return typed.AttributeMapConverter(attributes)
		}
	}

	return reg
}

// Deregister removes a previously registered resource.
func Deregister(api API, model Model) {
	registryMu.Lock()
	defer registryMu.Unlock()
	apiModel := APIModel{api, model}
	delete(registry, apiModel)
	// If this model is no longer registered under any API, drop its recorded composite API set.
	if _, recorded := multiAPIByModel[model]; recorded {
		anyLeft := false
		for am := range registry {
			if am.Model == model {
				anyLeft = true
				break
			}
		}
		if !anyLeft {
			delete(multiAPIByModel, model)
		}
	}
}

// LookupRegistration looks up a creator by the given api and model. nil is returned if
// there is no creator registered.
func LookupRegistration(api API, model Model) (Registration[Resource, ConfigValidator], bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	apiModel := APIModel{api, model}
	if registration, ok := registry[apiModel]; ok {
		return registration, true
	}
	return Registration[Resource, ConfigValidator]{}, false
}

// RegisterAPI register a ResourceAPI to its corresponding resource api.
func RegisterAPI[ResourceT Resource](api API, creator APIRegistration[ResourceT]) {
	registryMu.Lock()
	defer registryMu.Unlock()
	_, old := apiRegistry[api]
	if old {
		initLogger.Errorw("An api name is being double registered. Overwriting the old with the new.",
			"api", api)
	}
	if creator.RPCServiceServerConstructor != nil &&
		(creator.RPCServiceDesc == nil || creator.RPCServiceHandler == nil) {
		panic(errors.Errorf("cannot register a RPC enabled api with no RPC service description or handler: %s", api))
	}

	if creator.RPCServiceDesc != nil && creator.ReflectRPCServiceDesc == nil {
		reflectSvcDesc, err := grpcreflect.LoadServiceDescriptor(creator.RPCServiceDesc)
		if err != nil {
			panic(err)
		}
		creator.ReflectRPCServiceDesc = reflectSvcDesc
	}
	apiRegistry[api] = makeGenericAPIRegistration(api, creator)
	if t := reflect.TypeFor[ResourceT](); t != reflect.TypeFor[Resource]() {
		if existing, ok := apiByInterfaceType[t]; ok && existing != api {
			initLogger.Errorw("An interface type is being registered under a second api. AsType could resolve the wrong sub.",
				"interface", t, "existing", existing, "api", api)
		}
		apiByInterfaceType[t] = api
	}
}

// apiForResourceInterface returns the API registered for an exact resource interface type, if one is
// recorded. Type resolution uses it to pick a composite's sub by the requested interface's own API.
func apiForResourceInterface(t reflect.Type) (API, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	api, ok := apiByInterfaceType[t]
	return api, ok
}

// RegisterAPIWithAssociation register a ResourceAPI to its corresponding resource api
// along with a way to allow other resources to associate into its config.
func RegisterAPIWithAssociation[ResourceT Resource, AssocT AssociatedConfig](
	api API,
	creator APIRegistration[ResourceT],
	association AssociatedConfigRegistration[AssocT],
) {
	RegisterAPI(api, creator)
	association.api = api
	if association.AttributeMapConverter == nil {
		var zero AssocT
		if reflect.TypeOf(zero) != nil {
			// provide one for free
			association.AttributeMapConverter = TransformAttributeMap[AssocT]
		}
	}
	associatedConfigRegistrations = append(
		associatedConfigRegistrations,
		makeGenericAssociatedConfigRegistration(association),
	)
}

// LookupAssociatedConfigRegistration finds the resource association config registration for the given api.
func LookupAssociatedConfigRegistration(api API) (AssociatedConfigRegistration[AssociatedConfig], bool) {
	for _, conv := range associatedConfigRegistrations {
		if conv.api == api {
			return conv, true
		}
	}
	return AssociatedConfigRegistration[AssociatedConfig]{}, false
}

// makeGenericAssociatedConfigRegistration allows an association to be generic and ensures all input/output types
// are actually T's.
func makeGenericAssociatedConfigRegistration[AssocT AssociatedConfig](
	typed AssociatedConfigRegistration[AssocT],
) AssociatedConfigRegistration[AssociatedConfig] {
	reg := AssociatedConfigRegistration[AssociatedConfig]{
		// NOTE: any fields added to AssociatedConfigRegistration must be copied/adapted here.
		api: typed.api,
	}
	if typed.AttributeMapConverter != nil {
		reg.AttributeMapConverter = func(attributes utils.AttributeMap) (AssociatedConfig, error) {
			return typed.AttributeMapConverter(attributes)
		}
	}

	return reg
}

// specificSubtypeGetter is used wrap an [APIResourceGetter] with a more
// specific subtype of [Resource]. It performs the necessary type check + cast
// in [specificSubtypeGetter.Resource] and errors if the returned resource is
// not of the expected type.
type specificSubtypeGetter[ResourceT Resource] struct {
	untyped APIResourceGetter[Resource]
}

func (g specificSubtypeGetter[ResourceT]) Resource(name string) (ResourceT, error) {
	res, err := g.untyped.Resource(name)
	if err != nil {
		var zero ResourceT
		return zero, err
	}
	return AsType[ResourceT](res)
}

// genericSubypeCollection wraps a typed collection so that it can be used generically. It ensures
// types going in are typed to T.
type genericSubypeCollection[ResourceT Resource] struct {
	typed APIResourceCollection[ResourceT]
}

func (g genericSubypeCollection[ResourceT]) Resource(name string) (Resource, error) {
	return g.typed.Resource(name)
}

func (g genericSubypeCollection[ResourceT]) ReplaceAll(resources map[Name]Resource) error {
	copied := make(map[Name]ResourceT, len(resources))
	for k, v := range resources {
		typed, err := AsType[ResourceT](v)
		if err != nil {
			return err
		}
		copied[k] = typed
	}
	return g.typed.ReplaceAll(copied)
}

func (g genericSubypeCollection[ResourceT]) Add(resName Name, res Resource) error {
	typed, err := AsType[ResourceT](res)
	if err != nil {
		return err
	}
	return g.typed.Add(resName, typed)
}

func (g genericSubypeCollection[ResourceT]) Remove(name Name) error {
	return g.typed.Remove(name)
}

func (g genericSubypeCollection[ResourceT]) ReplaceOne(resName Name, res Resource) error {
	typed, err := AsType[ResourceT](res)
	if err != nil {
		return err
	}
	return g.typed.ReplaceOne(resName, typed)
}

// makeGenericResourceRegistrationAPI allows a registration to be generic and ensures all input/output types
// are actually T's.
func makeGenericAPIRegistration[ResourceT Resource](
	api API,
	typed APIRegistration[ResourceT],
) APIRegistration[Resource] {
	reg := APIRegistration[Resource]{
		// NOTE: any fields added to APIRegistration must be copied/adapted here.
		RPCServiceDesc:        typed.RPCServiceDesc,
		RPCServiceHandler:     typed.RPCServiceHandler,
		ReflectRPCServiceDesc: typed.ReflectRPCServiceDesc,
		MaxInstance:           typed.MaxInstance,
		typedVersion:          typed,
		MakeEmptyCollection: func() APIResourceCollection[Resource] {
			return genericSubypeCollection[ResourceT]{NewEmptyAPIResourceCollection[ResourceT](api)}
		},
	}

	if typed.RPCServiceServerConstructor != nil {
		reg.RPCServiceServerConstructor = func(
			coll APIResourceGetter[Resource],
			logger logging.Logger,
		) any {
			var typedResourceGetter APIResourceGetter[ResourceT]
			switch t := coll.(type) {
			case genericSubypeCollection[ResourceT]:
				typedResourceGetter = t.typed
			case APIResourceGetter[ResourceT]:
				typedResourceGetter = t
			case APIResourceGetter[Resource]:
				typedResourceGetter = specificSubtypeGetter[ResourceT]{t}
			default:
				return utils.NewUnexpectedTypeError[APIResourceGetter[ResourceT]](t)
			}

			return typed.RPCServiceServerConstructor(typedResourceGetter, logger)
		}
	}
	if typed.RPCClient != nil {
		reg.RPCClient = func(
			ctx context.Context,
			conn rpc.ClientConn,
			remoteName string,
			name Name,
			logger logging.Logger,
		) (Resource, error) {
			return typed.RPCClient(ctx, conn, remoteName, name, logger)
		}
	}

	return reg
}

// DeregisterAPI removes a previously registered api.
func DeregisterAPI(api API) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(apiRegistry, api)
	for t, a := range apiByInterfaceType {
		if a == api {
			delete(apiByInterfaceType, t)
		}
	}
}

// LookupGenericAPIRegistration looks up a ResourceAPI by the given api. false is returned if
// there is none.
func LookupGenericAPIRegistration(api API) (APIRegistration[Resource], bool) {
	if registration, ok := RegisteredAPIs()[api]; ok {
		return registration, true
	}
	return APIRegistration[Resource]{}, false
}

// LookupAPIRegistration looks up a ResourceAPI by the given api. false is returned if
// there is none or error if an error occurs.
func LookupAPIRegistration[ResourceT Resource](api API) (APIRegistration[ResourceT], bool, error) {
	var zero APIRegistration[ResourceT]
	if registration, ok := RegisteredAPIs()[api]; ok {
		typed, err := utils.AssertType[APIRegistration[ResourceT]](registration.typedVersion)
		if err != nil {
			return zero, false, err
		}
		return typed, true, nil
	}
	return zero, false, nil
}

// RegisteredAPIs returns a copy of the registered resource apis.
func RegisteredAPIs() map[API]APIRegistration[Resource] {
	registryMu.RLock()
	defer registryMu.RUnlock()
	toCopy := make(map[API]APIRegistration[Resource], len(apiRegistry))
	for k, v := range apiRegistry {
		toCopy[k] = v
	}
	return toCopy
}

// RegisteredResources returns a copy of the registered resources.
func RegisteredResources() map[APIModel]Registration[Resource, ConfigValidator] {
	registryMu.RLock()
	defer registryMu.RUnlock()
	toCopy := make(map[APIModel]Registration[Resource, ConfigValidator], len(registry))
	for k, v := range registry {
		toCopy[k] = v
	}
	return toCopy
}

// StatusFunc adapts the given typed status function to an untyped value.
func StatusFunc[ResourceT Resource, StatusU proto.Message](
	f func(ctx context.Context, res ResourceT) (StatusU, error),
) func(ctx context.Context, res ResourceT) (any, error) {
	return func(ctx context.Context, res ResourceT) (any, error) {
		return f(ctx, res)
	}
}
