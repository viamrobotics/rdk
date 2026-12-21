/*
Package resource contains types that help identify and classify resources (components/services) of a robot.
The three most important types in this package are: API (which represents an API for a resource), Model (which represents a specific
implementation of an API), and Name (which represents a specific instantiation of a resource.)

Both API and Model have a "triplet" format that begins with a namespace. API has "namespace:type:subtype" with "type" in this
case being either "service" or "component." Model has "namespace:modelfamily:modelname" with "modelfamily" being somewhat arbitrary
and useful mostly for organization/grouping. Note that each "tier" contains the tier to the left of it. Such that ModelFamily contains
Namespace, and Model itself contains ModelFamily.

An example resource (say, a motor) may use the motor API and thus have the API "rdk:component:motor" and have a model such as
"rdk:builtin:gpio". Each instance of that motor will have an arbitrary name (defined in the robot's configuration)
represented by a Name type, which also includes the API and (optionally) the remote it belongs to. Thus, the Name contains
everything (API, remote info, and unique name) to locate and cast a resource to the correct interface when requested by a client.
Model on the other hand is typically only needed during resource instantiation.
*/
package resource

import (
	"context"
	"iter"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/jhump/protoreflect/desc"
	"github.com/pkg/errors"
	commonpb "go.viam.com/api/common/v1"

	"go.viam.com/rdk/cloud"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// Placeholder definitions for a few known constants.
const (
	DefaultServiceName = "builtin"
	DefaultMaxInstance = 1
)

var (
	reservedChars     = [...]string{":", "+"} // colons are delimiters for remote names, plus signs are used for WebRTC track names.
	resRegexValidator = regexp.MustCompile(`^([\w-]+:[\w-]+:(?:[\w-]+))\/([\w-]+:(?:[\w-]+:)*)?(.+)?$`)
)

// A Resource is the fundamental building block of a robot; it is either a component or a service
// that is accessible through robot. In general, some other specific type that is the component
// or service implements this interface. All resources must know their own name and be able
// to reconfigure themselves (or signal that they must be rebuilt).
// Resources that fail to reconfigure or rebuild may be closed and must return
// errors when in a closed state for all non Close methods.
//
// Name example:
//
//	// Get the Name of an arm component.
//	myArmName := myArm.Name()
//
// DoCommand example:
//
//	// This example shows using DoCommand with an arm component.
//	myArm, err := arm.FromProvider(machine, "my_arm")
//
//	command := map[string]interface{}{"cmd": "test", "data1": 500}
//	result, err := myArm.DoCommand(context.Background(), command)
//
// Close example:
//
//	// This example shows using Close with an arm component.
//	myArm, err := arm.FromProvider(machine, "my_arm")
//
//	err = myArm.Close(context.Background())
type Resource interface {
	// Get the Name of the resource.
	Name() Name

	// DoCommand sends/receives arbitrary data
	DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)

	// Status returns the current status of the resource as a map of key-value pairs.
	Status(ctx context.Context) (map[string]interface{}, error)

	// Close must safely shut down the resource and prevent further use.
	// Close must be idempotent.
	// Later reconfiguration may allow a resource to be "open" again.
	Close(ctx context.Context) error
}

// BuiltInResource represents a non-modular resource built into viam-server.
type BuiltInResource interface {
	// BuiltInReconfigure is used to allow existing resources temporarily continue using the now-deprecated Resource.Reconfigure.
	BuiltInReconfigure(ctx context.Context, deps Dependencies, conf Config) error
}

// Dependencies are a set of resources that a resource requires for reconfiguration.
type Dependencies map[Name]Resource

// Deprecated: FromDependencies returns a named component from a collection of dependencies.
// Use FromProvider instead.
//
//nolint:revive // ignore exported comment check
func FromDependencies[T Resource](resources Dependencies, name Name) (T, error) {
	var zero T
	res, err := resources.Lookup(name)
	if err != nil {
		return zero, DependencyNotFoundError(name)
	}
	res = SubresourceForAPI(res, name.API)
	typedRes, ok := res.(T)
	if !ok {
		return zero, DependencyTypeError[T](name, res)
	}
	return typedRes, nil
}

// FromProvider returns a named resource from given Provider (collection of dependencies or a robot).
func FromProvider[T Resource](provider Provider, name Name) (T, error) {
	var zero T
	res, err := provider.GetResource(name)
	if err != nil {
		return zero, err
	}
	res = SubresourceForAPI(res, name.API)
	typedRes, ok := res.(T)
	if !ok {
		return zero, DependencyTypeError[T](name, res)
	}
	return typedRes, nil
}

// NamedFromProvider resolves a bare (API-less) resource name to its single resource via any Provider.
// For a composite it returns the one handle serving every API; extract a specific API from it with AsType.
func NamedFromProvider(provider Provider, name string) (Resource, error) {
	return provider.GetResource(SimpleName(name))
}

// GetResource implements Provider for Dependencies by looking up a resource by name.
func (d Dependencies) GetResource(name Name) (Resource, error) {
	return d.Lookup(name)
}

// Lookup searches for a given dependency by name. An API-less name (see SimpleName) resolves to the one
// resource with that simple name, which for a composite is a single handle serving every API it was
// depended on under.
func (d Dependencies) Lookup(name Name) (Resource, error) {
	if name.API == (API{}) {
		return d.lookupSimpleName(name)
	}
	res, ok := d[name]
	if !ok {
		if !name.ContainsRemoteNames() {
			var res Resource
			// we assume the map is small and not costly to search
			for depName, depRes := range d {
				if !(depName.API == name.API && depName.Name == name.Name) {
					continue
				}
				if res != nil {
					return nil, utils.NewRemoteResourceClashError(name.Name)
				}
				res = depRes
			}
			if res != nil {
				return res, nil
			}
		}
		return nil, DependencyNotFoundError(name)
	}
	return res, nil
}

func (d Dependencies) lookupSimpleName(name Name) (Resource, error) {
	byRemote := map[string]map[API]Resource{}
	for depName, depRes := range d {
		if depName.Name != name.Name {
			continue
		}
		if byRemote[depName.Remote] == nil {
			byRemote[depName.Remote] = map[API]Resource{}
		}
		byRemote[depName.Remote][depName.API] = depRes
	}
	remote := name.Remote
	if _, ok := byRemote[remote]; !ok && remote == "" {
		if len(byRemote) > 1 {
			return nil, utils.NewRemoteResourceClashError(name.Name)
		}
		for onlyRemote := range byRemote {
			remote = onlyRemote
		}
	}
	byAPI := byRemote[remote]
	switch len(byAPI) {
	case 0:
		return nil, errors.Errorf("Resource missing from dependencies. Resource: %s", name.ShortName())
	case 1:
		for _, res := range byAPI {
			return res, nil
		}
	}
	apis := slices.Collect(maps.Keys(byAPI))
	SortAPIs(apis)
	return NewMultiAPIResource(Name{API: apis[0], Remote: remote, Name: name.Name}, byAPI), nil
}

// An RPCAPI provides RPC information about a particular API.
type RPCAPI struct {
	API          API
	ProtoSvcName string
	Desc         *desc.ServiceDescriptor
}

// errReservedCharacterUsed is used when a reserved character is wrongly used in a name.
func errReservedCharacterUsed(val, reservedChar string) error {
	return errors.Errorf("reserved character %s used in name:%q", reservedChar, val)
}

// ContainsReservedCharacter returns error if string contains a reserved character.
func ContainsReservedCharacter(val string) error {
	for _, char := range reservedChars {
		if strings.Contains(val, char) {
			return errReservedCharacterUsed(val, char)
		}
	}
	return nil
}

// A Sensor represents a general purpose sensor that can give arbitrary readings
// of all readings that it is sensing.
// For more information, see the [sensor component docs].
//
// Readings example:
//
//	// Get the readings provided by the sensor.
//	readings, err := mySensor.Readings(context.Background(), nil)
//
// For more information, see the [Readings method docs].
//
// [sensor component docs]: https://docs.viam.com/reference/apis/components/sensor/
// [Readings method docs]: https://docs.viam.com/reference/apis/components/sensor/#getreadings
type Sensor interface {
	// Readings return data specific to the type of sensor and can be of any type.
	Readings(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error)
}

// Actuator is any resource that can move.
//
// IsMoving example:
//
//	// This example shows using IsMoving with an arm component.
//	myArm, err := arm.FromProvider(machine, "my_arm")
//
//	// Stop all motion of the arm. It is assumed that the arm stops immediately.
//	myArm.Stop(context.Background(), nil)
//
//	// Log if the arm is currently moving.
//	is_moving, err := myArm.IsMoving(context.Background())
//	logger.Info(is_moving)
//
// Stop example:
//
//	// This example shows using Stop with an arm component.
//	myArm, err := arm.FromProvider(machine, "my_arm")
//
//	// Stop all motion of the arm. It is assumed that the arm stops immediately.
//	err = myArm.Stop(context.Background(), nil)
type Actuator interface {
	// IsMoving returns whether the resource is moving or not.
	IsMoving(context.Context) (bool, error)

	// Stop stops all movement for the resource.
	Stop(context.Context, map[string]interface{}) error
}

// Shaped is any resource that can have geometries.
//
// Geometries example:
//
//	// This example shows using Geometries with an arm component.
//	myArm, err := arm.FromProvider(machine, "my_arm")
//
//	geometries, err := myArm.Geometries(context.Background(), nil)
//
//	if len(geometries) > 0 {
//	   // Get the center of the first geometry
//	   elem := geometries[0]
//	   fmt.Println("Pose of the first geometry's center point:", elem.Pose())
//	}
type Shaped interface {
	// Geometries returns the list of geometries associated with the resource, in any order. The poses of the geometries reflect their
	// current location relative to the frame of the resource.
	Geometries(context.Context, map[string]interface{}) ([]spatialmath.Geometry, error)
}

// Modeled3D is any resource that can serve 3D models (meshes) of itself, keyed by the name of the
// link or part each mesh belongs to. It is the mesh counterpart of [Shaped].
//
// Get3DModels example:
//
//	// This example shows using Get3DModels with a gripper component.
//	myGripper, err := gripper.FromProvider(machine, "my_gripper")
//
//	if modeled, ok := myGripper.(resource.Modeled3D); ok {
//	   models, err := modeled.Get3DModels(context.Background(), nil)
//	}
type Modeled3D interface {
	// Get3DModels returns the 3D models of the resource keyed by link or part name.
	Get3DModels(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error)
}

// ErrDoUnimplemented is returned if the DoCommand methods is not implemented.
var ErrDoUnimplemented = errors.New("DoCommand unimplemented")

// Deprecated: TriviallyReconfigurable is to be embedded by any resource that does not care about
// changes to its config or dependencies.
//
//nolint:revive // ignore exported comment check.
type TriviallyReconfigurable struct{}

// TriviallyCloseable is to be embedded by any resource that does not care about
// handling Closes. When is used, it is assumed that the resource does not need
// to return errors when future non-Close methods are called.
type TriviallyCloseable struct{}

// Close always returns no error.
func (t TriviallyCloseable) Close(ctx context.Context) error {
	return nil
}

// TriviallyValidateConfig is to be embedded by any resource config that does not care about
// its validation or implicit dependencies; use this carefully.
type TriviallyValidateConfig struct{}

// Validate always succeeds and produces no dependencies.
func (t TriviallyValidateConfig) Validate(path string) ([]string, []string, error) {
	return nil, nil, nil
}

var noNativeConfigType = reflect.TypeOf(NoNativeConfig{})

// NoNativeConfig is used by types that have no significant native config.
type NoNativeConfig struct {
	TriviallyValidateConfig
}

// Deprecated: AlwaysRebuild is to be embedded by any resource that must always rebuild
// and not reconfigure.
//
//nolint:revive // ignore exported comment check.
type AlwaysRebuild struct{}

// Named is to be embedded by any resource that just needs to return a name.
type Named interface {
	Name() Name
	DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)
	Status(ctx context.Context) (map[string]interface{}, error)
}

type selfNamed struct {
	name Name
}

// Name returns the name of the resource.
func (s selfNamed) Name() Name {
	return s.name
}

// DoCommand always returns unimplemented but can be implemented by the embedder.
func (s selfNamed) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	return nil, ErrDoUnimplemented
}

// Status always returns an empty status map but can be implemented by the embedder.
func (s selfNamed) Status(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}

// AsType gets a more specific interface T from a resource. A non-composite resource that satisfies T is
// returned as is. For a composite, it returns the sub for T's own registered API, never another API's sub
// that merely also satisfies T. If T is not a registered API the composite serves, it returns a TypeError.
func AsType[T Resource](from Resource) (T, error) {
	if res, ok := from.(T); ok {
		return res, nil
	}
	if mar, ok := from.(MultiAPIResource); ok {
		// Resolve only the sub for T's own registered API, never a different API's sub that happens to
		// satisfy T, so the result is never ambiguous.
		if api, ok := apiForResourceInterface(reflect.TypeFor[T]()); ok {
			if sub, found := mar.ResourceForAPI(api); found {
				if res, ok := sub.(T); ok {
					return res, nil
				}
			}
		}
	}
	var zero T
	return zero, TypeError[T](from)
}

// SubresourceForAPI unwraps a composite to the sub-resource serving api. If res is not a composite
// (or does not serve api) it is returned unchanged.
func SubresourceForAPI(res Resource, api API) Resource {
	if mar, ok := res.(MultiAPIResource); ok {
		if sub, ok := mar.ResourceForAPI(api); ok {
			return sub
		}
	}
	return res
}

// APIsOf returns the set of APIs a resource handle serves, in a stable canonical-first order.
func APIsOf(res Resource) []API {
	if mar, ok := res.(MultiAPIResource); ok {
		return mar.APIs()
	}
	return []API{res.Name().API}
}

// SubsByName yields one (name, sub) pair per API the resource serves, canonical-first. Each name is
// base.AsAPI(api) and each sub is that API's unwrapped resource. A composite yields a pair for every
// API it serves; an ordinary resource yields the single (base, res) pair.
func SubsByName(base Name, res Resource) iter.Seq2[Name, Resource] {
	return func(yield func(Name, Resource) bool) {
		for _, api := range APIsOf(res) {
			if !yield(base.AsAPI(api), SubresourceForAPI(res, api)) {
				return
			}
		}
	}
}

// DistinctSubs yields each distinct impl once, canonical-first, paired with the name it is served under
// (base.AsAPI(api)). Unlike SubsByName it dedups by identity, so a shared impl reached under several APIs
// yields once; an ordinary resource yields its single (base, res) pair.
func DistinctSubs(base Name, res Resource) iter.Seq2[Name, Resource] {
	return func(yield func(Name, Resource) bool) {
		seen := make(map[Resource]bool)
		for _, api := range APIsOf(res) {
			sub := SubresourceForAPI(res, api)
			if seen[sub] {
				continue
			}
			seen[sub] = true
			if !yield(base.AsAPI(api), sub) {
				return
			}
		}
	}
}

type closeOnlyResource struct {
	Named
	TriviallyReconfigurable
	closeFunc func(ctx context.Context) error
}

// NewCloseOnlyResource makes a new resource that needs to be closed and
// does not need the actual resource exposed but only its close function.
func NewCloseOnlyResource(name Name, closeFunc func(ctx context.Context) error) Resource {
	return &closeOnlyResource{Named: name.AsNamed(), closeFunc: closeFunc}
}

func (r *closeOnlyResource) Close(ctx context.Context) error {
	return r.closeFunc(ctx)
}

// Status is a combination of a resources node status and the cloudMetadata associated with that resource.
type Status struct {
	NodeStatus
	CloudMetadata cloud.Metadata
}
