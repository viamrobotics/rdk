package robotimpl

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/button"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/components/servo"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/examples/customresources/apis/gizmoapi"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	genericservice "go.viam.com/rdk/services/generic"
	"go.viam.com/rdk/spatialmath"
	rtestutils "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/robottestutils"
)

// comboSensor serves both sensor.Sensor and generic.Resource from one identity.
type comboSensor struct {
	resource.Named
	closeCount *atomic.Int32
}

func (c *comboSensor) Readings(context.Context, map[string]interface{}) (map[string]interface{}, error) {
	return map[string]interface{}{"reading": 7}, nil
}

// DoCommand echoes cmd["ping"] back under "echo". It gives the composite's non-sensor (generic)
// implementation a method with an observable result, so a call can be proven to route to the correct
// per-API implementation of the one composite (rather than to Readings).
func (c *comboSensor) DoCommand(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	return map[string]interface{}{"echo": cmd["ping"]}, nil
}

func (c *comboSensor) Close(context.Context) error {
	if c.closeCount != nil {
		c.closeCount.Add(1)
	}
	return nil
}

func registerComboModel(t *testing.T, name string, closeCount *atomic.Int32) resource.Model {
	t.Helper()
	model := resource.NewModel("acme", "test", name)
	resource.RegisterMultiAPI(
		[]resource.API{sensor.API, generic.API}, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				return &comboSensor{Named: conf.ResourceName().AsNamed(), closeCount: closeCount}, nil
			},
		},
	)
	t.Cleanup(func() {
		resource.Deregister(sensor.API, model)
		resource.Deregister(generic.API, model)
	})
	return model
}

func TestCompositeResourceEndToEnd(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	var closeCount atomic.Int32
	model := registerComboModel(t, "composite-sensor", &closeCount)

	cfg := &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: sensor.API, Model: model},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// 1) An api-less name resolves to the one composite handle serving every API; AsType extracts a sub.
	res, err := r.ResourceByName(resource.SimpleName("combo"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resource.APIsOf(res), test.ShouldContain, sensor.API)
	test.That(t, resource.APIsOf(res), test.ShouldContain, generic.API)
	s, err := resource.AsType[sensor.Sensor](res)
	test.That(t, err, test.ShouldBeNil)
	readings, err := s.Readings(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, readings["reading"], test.ShouldEqual, 7)

	// 2) A per-API lookup returns that API's unwrapped sub, not the wrapper.
	bySensor, err := r.ResourceByName(sensor.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	s2, ok := bySensor.(sensor.Sensor)
	test.That(t, ok, test.ShouldBeTrue)
	readings, err = s2.Readings(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, readings["reading"], test.ShouldEqual, 7)

	byGeneric, err := r.ResourceByName(resource.NewName(generic.API, "combo"))
	test.That(t, err, test.ShouldBeNil)
	echoed, err := byGeneric.DoCommand(ctx, map[string]interface{}{"ping": "pong"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, echoed["echo"], test.ShouldEqual, "pong")

	// 3) Advertised as N same-named ResourceNames, one per API.
	var advertised []resource.API
	for _, n := range r.ResourceNames() {
		if n.Name == "combo" {
			advertised = append(advertised, n.API)
		}
	}
	test.That(t, advertised, test.ShouldContain, sensor.API)
	test.That(t, advertised, test.ShouldContain, generic.API)

	// 4) Teardown closes the single underlying instance exactly once, even though it is reachable
	// under several APIs. Reconfigure to an empty config to remove it, then assert the count.
	r.Reconfigure(ctx, &config.Config{})
	test.That(t, closeCount.Load(), test.ShouldEqual, 1)
}

// TestCompositeModelReconfigureReindexes reconfigures a resource from a single-API model to a composite
// model serving an extra API (same name and config API). A model change rebuilds the resource
// in place on the same graph node, which does not pass through the graph's cache-write paths, so the
// manager must refresh the composite index afterward. Without that, the newly-served API would
// not resolve even though the resource now serves it.
func TestCompositeModelReconfigureReindexes(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	// singleModel serves only sensor; multiModel serves sensor + generic from the same impl.
	singleModel := resource.NewModel("acme", "test", "recfg-single")
	resource.Register(sensor.API, singleModel, resource.Registration[resource.Resource, resource.NoNativeConfig]{
		Constructor: func(
			_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
		) (resource.Resource, error) {
			return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
		},
	})
	defer resource.Deregister(sensor.API, singleModel)
	multiModel := registerComboModel(t, "recfg-multi", nil)

	// Start as a plain sensor, so the generic API does not resolve.
	r := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: singleModel}},
	}, logger)
	_, err := r.ResourceByName(generic.Named("combo"))
	test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)

	// Reconfigure to the composite model (in-place rebuild on the same node). The generic API must now
	// resolve, and the configured sensor API must still resolve.
	r.Reconfigure(ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: multiModel}},
	})
	_, err = r.ResourceByName(generic.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(sensor.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
}

// TestCompositeDependencyResolvesAllAPIs asserts that a second resource depending on a composite can
// resolve it under each of the composite's API names (the composite dependency is keyed
// under each API in the dependent's Dependencies).
func TestCompositeDependencyResolvesAllAPIs(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	comboModel := registerComboModel(t, "composite-sensor-dep", nil)

	// A consumer that fails construction unless it can resolve the composite under both APIs.
	consumerModel := resource.NewModel("acme", "test", "composite-consumer")
	resource.RegisterComponent(generic.API, consumerModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				if _, err := resource.FromProvider[sensor.Sensor](deps, sensor.Named("combo")); err != nil {
					return nil, fmt.Errorf("consumer could not resolve composite via sensor API: %w", err)
				}
				if _, err := resource.FromProvider[resource.Resource](deps, generic.Named("combo")); err != nil {
					return nil, fmt.Errorf("consumer could not resolve composite via generic API: %w", err)
				}
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(generic.API, consumerModel)

	cfg := &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: sensor.API, Model: comboModel},
			{Name: "consumer", API: generic.API, Model: consumerModel, ImplicitDependsOn: []string{"combo"}},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// If the consumer built, it resolved the composite under both APIs.
	_, err := r.ResourceByName(generic.Named("consumer"))
	test.That(t, err, test.ShouldBeNil)
}

func TestConstructorResolvesCompositeDependencyByBareName(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.Background()
	comboModel := registerComboModel(t, "composite-bare-name-dep", nil)

	consumerModel := resource.NewModel("acme", "test", "composite-bare-name-consumer")
	resource.RegisterComponent(generic.API, consumerModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				combo, err := resource.NamedFromProvider(deps, "combo")
				if err != nil {
					return nil, err
				}
				if apis := resource.APIsOf(combo); len(apis) != 2 {
					return nil, fmt.Errorf("expected the composite handle to serve two APIs, got %v", apis)
				}
				if _, err := resource.AsType[sensor.Sensor](combo); err != nil {
					return nil, err
				}
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(generic.API, consumerModel)

	r := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: sensor.API, Model: comboModel},
			{Name: "consumer", API: generic.API, Model: consumerModel, ImplicitDependsOn: []string{"combo"}},
		},
	}, logger)

	_, err := r.ResourceByName(generic.Named("consumer"))
	test.That(t, err, test.ShouldBeNil)
}

// registerComboConsumer registers a generic model that builds only if it resolves the composite "combo"
// under both of its APIs.
func registerComboConsumer(t *testing.T, name string) resource.Model {
	t.Helper()
	model := resource.NewModel("acme", "test", name)
	resource.RegisterComponent(generic.API, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				if _, err := sensor.FromProvider(deps, "combo"); err != nil {
					return nil, err
				}
				if _, err := generic.FromProvider(deps, "combo"); err != nil {
					return nil, err
				}
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	t.Cleanup(func() { resource.Deregister(generic.API, model) })
	return model
}

func TestCompositeDependencyByNonConfiguredAPI(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.Background()
	comboModel := registerComboModel(t, "composite-other-api-dep", nil)
	consumerModel := registerComboConsumer(t, "composite-other-api-consumer")

	combo := resource.Config{Name: "combo", API: sensor.API, Model: comboModel}
	consumer := resource.Config{
		Name: "consumer", API: generic.API, Model: consumerModel,
		ImplicitDependsOn: []string{generic.Named("combo").String()},
	}
	assertBuilt := func(t *testing.T, r robot.LocalRobot, comboName string) {
		t.Helper()
		for _, name := range []resource.Name{generic.Named("consumer"), sensor.Named(comboName), generic.Named(comboName)} {
			_, err := r.ResourceByName(name)
			test.That(t, err, test.ShouldBeNil)
		}
	}

	t.Run("configured together", func(t *testing.T) {
		r := setupLocalRobot(t, ctx, &config.Config{Components: []resource.Config{consumer, combo}}, logger)
		assertBuilt(t, r, "combo")
	})

	t.Run("composite added after its dependent", func(t *testing.T) {
		r := setupLocalRobot(t, ctx, &config.Config{Components: []resource.Config{consumer}}, logger)
		_, err := r.ResourceByName(generic.Named("consumer"))
		test.That(t, err, test.ShouldNotBeNil)

		r.Reconfigure(ctx, &config.Config{Components: []resource.Config{consumer, combo}})
		assertBuilt(t, r, "combo")
	})

	t.Run("composite names itself", func(t *testing.T) {
		observed, logs := logging.NewObservedTestLogger(t)
		self := combo
		self.ImplicitDependsOn = []string{generic.Named("combo").String()}
		r := setupLocalRobot(t, ctx, &config.Config{Components: []resource.Config{self}}, observed)
		_, err := r.ResourceByName(sensor.Named("combo"))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, logs.FilterMessageSnippet("node cannot depend on itself").Len(), test.ShouldBeGreaterThan, 0)
	})

	// main keys a remote composite under its sorted-first API, which is generic here
	for _, dep := range []resource.Name{sensor.Named("rem:combo"), generic.Named("rem:combo")} {
		t.Run("remote composite named by "+dep.API.SubtypeName, func(t *testing.T) {
			remote := setupLocalRobot(t, ctx, &config.Config{Components: []resource.Config{combo}}, logger.Sublogger("remote"))
			opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
			test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

			remoteConsumer := consumer
			remoteConsumer.ImplicitDependsOn = []string{dep.String()}
			main := setupLocalRobot(t, ctx, &config.Config{
				Remotes:    []config.Remote{{Name: "rem", Address: addr}},
				Components: []resource.Config{remoteConsumer},
			}, logger.Sublogger("main"))

			assertBuilt(t, main, "rem:combo")
		})
	}
}

// TestCompositeDependsOnComposite asserts a composite resource can itself depend on another composite,
// resolving it under each of its APIs, and is in turn advertised under all of its own.
func TestCompositeDependsOnComposite(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	innerModel := registerComboModel(t, "inner-combo", nil)

	// An outer composite (sensor + generic) whose constructor fails unless it resolves the inner composite
	// under both of its APIs.
	outerModel := resource.NewModel("acme", "test", "outer-combo")
	resource.RegisterMultiAPI(
		[]resource.API{sensor.API, generic.API}, outerModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				if _, err := resource.FromProvider[sensor.Sensor](deps, sensor.Named("inner")); err != nil {
					return nil, fmt.Errorf("outer could not resolve inner composite via sensor API: %w", err)
				}
				if _, err := resource.FromProvider[resource.Resource](deps, generic.Named("inner")); err != nil {
					return nil, fmt.Errorf("outer could not resolve inner composite via generic API: %w", err)
				}
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		},
	)
	defer resource.Deregister(sensor.API, outerModel)
	defer resource.Deregister(generic.API, outerModel)

	cfg := &config.Config{
		Components: []resource.Config{
			{Name: "inner", API: sensor.API, Model: innerModel},
			{Name: "outer", API: sensor.API, Model: outerModel, ImplicitDependsOn: []string{"inner"}},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// outer built (so it resolved inner under both APIs) and is itself reachable under both of its APIs.
	_, err := r.ResourceByName(sensor.Named("outer"))
	test.That(t, err, test.ShouldBeNil)
	_, err = r.ResourceByName(generic.Named("outer"))
	test.That(t, err, test.ShouldBeNil)
}

// TestCompositeRemovalTearsDownDependent asserts removing a composite that a live resource depends on
// tears that dependent down (its required dep is gone) and drops the composite under every API.
func TestCompositeRemovalTearsDownDependent(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	comboModel := registerComboModel(t, "removal-combo", nil)

	consumerModel := resource.NewModel("acme", "test", "removal-consumer")
	resource.RegisterComponent(generic.API, consumerModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				if _, err := resource.FromProvider[sensor.Sensor](deps, sensor.Named("combo")); err != nil {
					return nil, fmt.Errorf("consumer could not resolve composite: %w", err)
				}
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(generic.API, consumerModel)

	consumerCfg := resource.Config{
		Name: "consumer", API: generic.API, Model: consumerModel, ImplicitDependsOn: []string{"combo"},
	}
	cfg := &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: sensor.API, Model: comboModel},
			consumerCfg,
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)
	_, err := r.ResourceByName(generic.Named("consumer"))
	test.That(t, err, test.ShouldBeNil)

	// Remove the composite, keeping the dependent configured.
	r.Reconfigure(ctx, &config.Config{Components: []resource.Config{consumerCfg}})

	// The composite is gone under every API, and the dependent is no longer available.
	_, err = r.ResourceByName(sensor.Named("combo"))
	test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)
	_, err = r.ResourceByName(generic.Named("combo"))
	test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)
	_, err = r.ResourceByName(generic.Named("consumer"))
	test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)
}

// TestCompositeRemoteResourceCollisions asserts that genuine collisions involving remote resources are
// detected. A local resource and a remote resource sharing a simple name collide, even across different
// APIs, as do two different (unprefixed) remotes exposing the same simple name.
func TestCompositeRemoteResourceCollisions(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)
	ctx := context.Background()

	// Plain single-API models.
	sensorModel := resource.NewModel("acme", "test", "collide-remote-sensor")
	resource.RegisterComponent(sensor.API, sensorModel,
		resource.Registration[sensor.Sensor, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (sensor.Sensor, error) {
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(sensor.API, sensorModel)

	genericModel := resource.NewModel("acme", "test", "collide-remote-generic")
	resource.RegisterComponent(generic.API, genericModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(generic.API, genericModel)

	// Remote 1: a generic "gizmo" (will collide cross-API with the main robot's local sensor "gizmo")
	// and a sensor "widget" (will collide same-API with remote 2's sensor "widget").
	remote1Cfg := &config.Config{
		Components: []resource.Config{
			{Name: "gizmo", API: generic.API, Model: genericModel},
			{Name: "widget", API: sensor.API, Model: sensorModel},
		},
	}
	remote1 := setupLocalRobot(t, ctx, remote1Cfg, logger.Sublogger("remote1"))
	opts1, _, addr1 := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote1.StartWeb(ctx, opts1), test.ShouldBeNil)

	remote2Cfg := &config.Config{
		Components: []resource.Config{
			{Name: "widget", API: sensor.API, Model: sensorModel},
		},
	}
	remote2 := setupLocalRobot(t, ctx, remote2Cfg, logger.Sublogger("remote2"))
	opts2, _, addr2 := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote2.StartWeb(ctx, opts2), test.ShouldBeNil)

	// The main robot has a local sensor "gizmo" (collides cross-API with remote1's generic gizmo), and
	// two unprefixed remotes both exposing sensor "widget" (collide with each other).
	mainCfg := &config.Config{
		Components: []resource.Config{
			{Name: "gizmo", API: sensor.API, Model: sensorModel},
		},
		Remotes: []config.Remote{
			{Name: "r1", Address: addr1},
			{Name: "r2", Address: addr2},
		},
	}
	main := setupLocalRobot(t, ctx, mainCfg, logger.Sublogger("main"))

	// Both genuine collisions are reported. The cross-API local-vs-remote "gizmo" (missed by a per-API
	// check) and the same-API remote-vs-remote "widget" both collide.
	testutils.WaitForAssertion(t, func(tb testing.TB) {
		test.That(tb, logs.FilterMessageSnippet("Resource name collision with a remote resource").Len(),
			test.ShouldBeGreaterThanOrEqualTo, 2)
	})

	// The local resource still wins a fully qualified lookup of its own name+API...
	localGizmo, err := main.ResourceByName(sensor.Named("gizmo"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, localGizmo, test.ShouldNotBeNil)
	// ...and the shadowed remote resource is not resolvable, even qualified by its remote and API.
	_, err = main.ResourceByName(resource.NewName(generic.API, "r1:gizmo"))
	test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)
	// But an api-less lookup of the colliding simple name has no single owner (a local and a remote of a
	// different API claim it), so it is an error, preserving name uniqueness.
	_, err = main.ResourceByName(resource.SimpleName("gizmo"))
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "multiple resources share the simple name")
}

// comboFacadeDevice is the shared impl behind the in-process composites below; per-API facades embed one
// *comboFacadeDevice, so the Stop/Close counters are shared while capabilities vary per facade.
type comboFacadeDevice struct {
	resource.Named
	stopCount  *atomic.Int32
	closeCount *atomic.Int32
}

func (d *comboFacadeDevice) Close(context.Context) error {
	if d.closeCount != nil {
		d.closeCount.Add(1)
	}
	return nil
}

func (d *comboFacadeDevice) Stop(context.Context, map[string]interface{}) error {
	if d.stopCount != nil {
		d.stopCount.Add(1)
	}
	return nil
}

func (d *comboFacadeDevice) IsMoving(context.Context) (bool, error) { return false, nil }

// buttonFacade serves button.Button and is deliberately neither kinematic nor Shaped.
type buttonFacade struct{ *comboFacadeDevice }

func (f buttonFacade) Push(context.Context, map[string]interface{}) error { return nil }

// gripperFacade serves gripper.Gripper (resource.Shaped + resource.Actuator + framesystem.InputEnabled).
type gripperFacade struct{ *comboFacadeDevice }

func (f gripperFacade) Open(context.Context, map[string]interface{}) error         { return nil }
func (f gripperFacade) Grab(context.Context, map[string]interface{}) (bool, error) { return false, nil }

func (f gripperFacade) IsHoldingSomething(
	context.Context, map[string]interface{},
) (gripper.HoldingStatus, error) {
	return gripper.HoldingStatus{}, nil
}

func (f gripperFacade) SetPercentOpen(context.Context, float64, map[string]interface{}) error {
	return nil
}

func (f gripperFacade) PercentOpen(context.Context, map[string]interface{}) (float64, error) {
	return 0, nil
}

func (f gripperFacade) Properties(context.Context, map[string]interface{}) (gripper.Properties, error) {
	return gripper.Properties{}, nil
}

func (f gripperFacade) Geometries(
	context.Context, map[string]interface{},
) ([]spatialmath.Geometry, error) {
	return nil, nil
}

func (f gripperFacade) Kinematics(context.Context) (referenceframe.Model, error) {
	return referenceframe.New2DMobileModelFrame(
		"gripper-kin",
		[]referenceframe.Limit{{Min: -1, Max: 1}, {Min: -1, Max: 1}},
		spatialmath.NewPoint(r3.Vector{}, "gripper-kin-geom"),
	)
}

func (f gripperFacade) CurrentInputs(context.Context) ([]referenceframe.Input, error) {
	return []referenceframe.Input{0, 0}, nil
}
func (f gripperFacade) GoToInputs(context.Context, ...[]referenceframe.Input) error { return nil }

// servoFacade serves servo.Servo. It is also framesystem.InputEnabled, so a gripper+servo composite is
// multi-kinematic (two InputEnabled subs).
type servoFacade struct{ *comboFacadeDevice }

func (f servoFacade) Move(context.Context, uint32, map[string]interface{}) error { return nil }

func (f servoFacade) Position(context.Context, map[string]interface{}) (uint32, error) { return 0, nil }

func (f servoFacade) Kinematics(context.Context) (referenceframe.Model, error) {
	return referenceframe.NewSimpleModel("servo-kin"), nil
}

func (f servoFacade) CurrentInputs(context.Context) ([]referenceframe.Input, error) { return nil, nil }
func (f servoFacade) GoToInputs(context.Context, ...[]referenceframe.Input) error   { return nil }

// sensorFacade serves sensor.Sensor and additionally implements resource.Shaped, so a composite's
// geometry can be found on it when it is not the configured sub.
type sensorFacade struct{ *comboFacadeDevice }

func (f sensorFacade) Readings(
	context.Context, map[string]interface{},
) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}

func (f sensorFacade) Geometries(
	context.Context, map[string]interface{},
) ([]spatialmath.Geometry, error) {
	return []spatialmath.Geometry{spatialmath.NewPoint(r3.Vector{}, "combo-geom")}, nil
}

func registerComboFacadeModel(
	t *testing.T, name string, apis []resource.API, stopCount, closeCount *atomic.Int32,
) resource.Model {
	t.Helper()
	model := resource.NewModel("acme", "test", name)
	resource.RegisterMultiAPI(
		apis, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				d := &comboFacadeDevice{Named: conf.ResourceName().AsNamed(), stopCount: stopCount, closeCount: closeCount}
				subs := make([]resource.Sub, 0, len(apis))
				for _, api := range apis {
					switch api {
					case button.API:
						subs = append(subs, button.AsSub(buttonFacade{d}))
					case gripper.API:
						subs = append(subs, gripper.AsSub(gripperFacade{d}))
					case servo.API:
						subs = append(subs, servo.AsSub(servoFacade{d}))
					case sensor.API:
						subs = append(subs, sensor.AsSub(sensorFacade{d}))
					default:
						t.Fatalf("registerComboFacadeModel: no facade for api %s", api)
					}
				}
				return resource.Compose(subs...)
			},
		},
	)
	t.Cleanup(func() {
		for _, api := range apis {
			resource.Deregister(api, model)
		}
	})
	return model
}

// TestCompositeInProcessTypedLookup checks that fetching an in-process composite by a specific API
// returns the concrete typed sub, while an api-less lookup still returns the full composite.
func TestCompositeInProcessTypedLookup(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboFacadeModel(t, "inproc-typed", []resource.API{gripper.API, servo.API}, nil, nil)

	cfg := &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: gripper.API, Model: model},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// In-process fetch by each specific API returns a working typed client.
	g, err := gripper.FromProvider(r, "combo")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, g.Open(ctx, nil), test.ShouldBeNil)

	s, err := servo.FromProvider(r, "combo")
	test.That(t, err, test.ShouldBeNil)
	_, err = s.Position(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	// A specific-API ResourceByName returns the concrete sub (passes a plain type assertion), while the
	// api-less handle stays the composite serving every API.
	byGripper, err := r.ResourceByName(gripper.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	_, isGripper := byGripper.(gripper.Gripper)
	test.That(t, isGripper, test.ShouldBeTrue)

	one, err := r.ResourceByName(resource.SimpleName("combo"))
	test.That(t, err, test.ShouldBeNil)
	apisOf := resource.APIsOf(one)
	test.That(t, apisOf, test.ShouldContain, gripper.API)
	test.That(t, apisOf, test.ShouldContain, servo.API)
}

// TestCompositeStopAllInProcess checks that StopAll reaches every actuator API a composite serves, not
// just its canonical one.
func TestCompositeStopAllInProcess(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	var stopCount atomic.Int32
	model := registerComboFacadeModel(t, "inproc-stopall", []resource.API{gripper.API, servo.API}, &stopCount, nil)

	cfg := &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: gripper.API, Model: model},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	test.That(t, r.StopAll(ctx, nil), test.ShouldBeNil)
	// Every actuator API is stopped (safety). The gripper and servo facades are distinct objects, so
	// each is stopped; a repeat Stop on a shared core is safe because Stop must be idempotent.
	test.That(t, stopCount.Load(), test.ShouldEqual, 2)
}

// TestCompositeStopAllRemote is the remote variant of TestCompositeStopAllInProcess. StopAll on main must
// still reach every actuator API the composite serves when it lives behind a remote, whether or not the
// remote carries a prefix.
func TestCompositeStopAllRemote(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		prefix string
	}{
		{name: "direct", prefix: ""},
		{name: "prefixed", prefix: "p_"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stopCount atomic.Int32
			model := registerComboFacadeModel(t, "remote-stopall-"+tc.name, []resource.API{gripper.API, servo.API}, &stopCount, nil)

			remote := setupLocalRobot(t, ctx, &config.Config{
				Components: []resource.Config{{Name: "combo", API: gripper.API, Model: model}},
			}, logger.Sublogger("remote"))
			opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
			test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

			main := setupLocalRobot(t, ctx, &config.Config{
				Remotes: []config.Remote{{Name: "rem", Address: addr, Prefix: tc.prefix}},
			}, logger.Sublogger("main"))

			test.That(t, main.StopAll(ctx, nil), test.ShouldBeNil)
			// StopAll reaches both actuator APIs the remote composite serves, not just the canonical one.
			test.That(t, stopCount.Load(), test.ShouldEqual, 2)
		})
	}
}

// TestCompositeInFrameSystemNonCanonicalKinematic checks that a composite gets a model frame from its
// kinematic sub regardless of what API it is configured under, including a non-kinematic API the frame
// system would not recognize as kinematic by subtype. The button+gripper composite's only kinematic sub is
// gripper, so it contributes a model frame whether configured under button or gripper. Kinematics is found
// by interface across its served APIs, not by the configured subtype.
func TestCompositeInFrameSystemNonCanonicalKinematic(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboFacadeModel(t, "inproc-fs-noncanon", []resource.API{button.API, gripper.API}, nil, nil)

	for _, configAPI := range []resource.API{button.API, gripper.API} {
		t.Run(configAPI.String(), func(t *testing.T) {
			r := setupLocalRobot(t, ctx, &config.Config{
				Components: []resource.Config{
					{Name: "combo", API: configAPI, Model: model, Frame: &referenceframe.LinkConfig{Parent: referenceframe.World}},
				},
			}, logger)

			fsCfg, err := r.FrameSystemConfig(ctx)
			test.That(t, err, test.ShouldBeNil)
			var found bool
			for _, part := range fsCfg.Parts {
				if part.FrameConfig != nil && part.FrameConfig.Name() == "combo" {
					found = true
					test.That(t, part.ModelFrame, test.ShouldNotBeNil)
				}
			}
			test.That(t, found, test.ShouldBeTrue)
		})
	}
}

// TestCompositeFrameGeometryFromNonConfigSub checks that a non-kinematic composite's frame picks up a
// geometry from a resource.Shaped sub, whichever API it is configured under. The button+sensor
// composite has its geometry on the sensor sub; with no geometry in the frame config, the frame system
// finds it whether configured under sensor (the Shaped sub) or under button (a non-Shaped sub).
func TestCompositeFrameGeometryFromNonConfigSub(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboFacadeModel(t, "inproc-fs-geom", []resource.API{button.API, sensor.API}, nil, nil)

	for _, configAPI := range []resource.API{button.API, sensor.API} {
		t.Run(configAPI.String(), func(t *testing.T) {
			r := setupLocalRobot(t, ctx, &config.Config{
				Components: []resource.Config{
					{Name: "combo", API: configAPI, Model: model, Frame: &referenceframe.LinkConfig{Parent: referenceframe.World}},
				},
			}, logger)

			fsCfg, err := r.FrameSystemConfig(ctx)
			test.That(t, err, test.ShouldBeNil)
			var found bool
			for _, part := range fsCfg.Parts {
				if part.FrameConfig != nil && part.FrameConfig.Name() == "combo" {
					found = true
					test.That(t, part.FrameConfig.Geometry(), test.ShouldNotBeNil)
				}
			}
			test.That(t, found, test.ShouldBeTrue)
		})
	}
}

// TestCompositeFrameKinematicPrecedesGeometry checks that when a composite is both kinematic and Shaped,
// the frame system uses the kinematic model and never falls to the geometry (Shaped) path. The
// gripper+sensor composite's gripper sub is kinematic and its sensor sub is Shaped; configured under
// sensor, it still gets a model frame from the gripper sub rather than a static frame carrying the
// sensor's geometry.
func TestCompositeFrameKinematicPrecedesGeometry(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboFacadeModel(t, "inproc-fs-kin-precedence", []resource.API{gripper.API, sensor.API}, nil, nil)

	r := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{
			{Name: "combo", API: sensor.API, Model: model, Frame: &referenceframe.LinkConfig{Parent: referenceframe.World}},
		},
	}, logger)

	fsCfg, err := r.FrameSystemConfig(ctx)
	test.That(t, err, test.ShouldBeNil)
	var found bool
	for _, part := range fsCfg.Parts {
		if part.FrameConfig != nil && part.FrameConfig.Name() == "combo" {
			found = true
			test.That(t, part.ModelFrame, test.ShouldNotBeNil)
		}
	}
	test.That(t, found, test.ShouldBeTrue)
}

// TestServiceConfiguredCompositeKinematicResolvesInFrameSystem configures a composite under a service API
// (generic) that also serves a kinematic component (gripper), with a frame. Its kinematics must still
// resolve in the frame system regardless of the API it is configured under.
func TestServiceConfiguredCompositeKinematicResolvesInFrameSystem(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	model := resource.NewModel("acme", "test", "fs-service-combo")
	resource.RegisterMultiAPI([]resource.API{gripper.API, genericservice.API}, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger) (resource.Resource, error) {
				d := &comboFacadeDevice{Named: conf.ResourceName().AsNamed()}
				return resource.Compose(
					genericservice.AsSub(d),
					gripper.AsSub(gripperFacade{d}),
				)
			},
		})
	t.Cleanup(func() {
		resource.Deregister(gripper.API, model)
		resource.Deregister(genericservice.API, model)
	})

	// Configure the composite under its service API (in the Services list), with a frame.
	r := setupLocalRobot(t, ctx, &config.Config{
		Services: []resource.Config{
			{Name: "combo", API: genericservice.API, Model: model, Frame: &referenceframe.LinkConfig{Parent: referenceframe.World}},
		},
	}, logger)

	inputs, err := r.CurrentInputs(ctx)
	test.That(t, err, test.ShouldBeNil)
	_, ok := inputs["combo"]
	test.That(t, ok, test.ShouldBeTrue)
}

// TestModularCompositeResource exercises the combomodule, a composite serving camera.Camera and
// movementsensor.MovementSensor from one module identity where the two APIs have colliding method
// names. Both declare a Properties method with different return types. camera sorts before
// movement_sensor, so camera is canonical.
func TestModularCompositeResource(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule")

	model := resource.NewModel("acme", "demo", "combodevice")
	cfg := &config.Config{
		Modules: []config.Module{
			{Name: "combo-mod", ExePath: modPath},
		},
		Components: []resource.Config{
			{Name: "combo", API: camera.API, Model: model},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	// 1) An api-less name resolves to the one composite handle serving every API; AsType extracts each
	// served API's sub-client.
	res, err := r.ResourceByName(resource.SimpleName("combo"))
	test.That(t, err, test.ShouldBeNil)
	cam, err := resource.AsType[camera.Camera](res)
	test.That(t, err, test.ShouldBeNil)
	ms, err := resource.AsType[movementsensor.MovementSensor](res)
	test.That(t, err, test.ShouldBeNil)
	_, err = resource.AsType[gizmoapi.Gizmo](res)
	test.That(t, err, test.ShouldBeNil)

	// camera and movement_sensor both declare a Properties method with different return types. Calling each
	// must route to its own facade over the module: camera.Properties from the camera sub, a
	// *movementsensor.Properties from the movement-sensor sub.
	camProps, err := cam.Properties(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, camProps.SupportsPCD, test.ShouldBeTrue)
	msProps, err := ms.Properties(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, msProps.AngularVelocitySupported, test.ShouldBeTrue)

	// The modular composite handle is a resource.MultiAPIResource, so APIsOf reports its full set —
	// the two colliding builtin APIs plus the custom gizmo API.
	apisOf := resource.APIsOf(res)
	test.That(t, apisOf, test.ShouldContain, camera.API)
	test.That(t, apisOf, test.ShouldContain, movementsensor.API)
	test.That(t, apisOf, test.ShouldContain, gizmoapi.API)

	// 2) A per-API lookup returns that API's sub, reachable under each API the module serves.
	byMS, err := r.ResourceByName(movementsensor.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, byMS, test.ShouldNotBeNil)

	byGiz, err := r.ResourceByName(gizmoapi.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, byGiz, test.ShouldNotBeNil)

	// 3) Advertised as N same-named ResourceNames, one per API.
	var apis []resource.API
	for _, n := range r.ResourceNames() {
		if n.Name == "combo" {
			apis = append(apis, n.API)
		}
	}
	test.That(t, apis, test.ShouldContain, camera.API)
	test.That(t, apis, test.ShouldContain, movementsensor.API)
	test.That(t, apis, test.ShouldContain, gizmoapi.API)

	// 4) Remove the composite (keep the module up). This tears down its module sub-clients. The composite
	// wrapper's Close closes every distinct sub-client, so none leak goroutines. Assert the resource is
	// gone under every API.
	r.Reconfigure(ctx, &config.Config{
		Modules: []config.Module{{Name: "combo-mod", ExePath: modPath}},
	})
	for _, n := range []resource.Name{
		resource.SimpleName("combo"), camera.Named("combo"), movementsensor.Named("combo"), gizmoapi.Named("combo"),
	} {
		_, err := r.ResourceByName(n)
		test.That(t, err, test.ShouldNotBeNil)
	}
}

// TestCompositeRemoteResourceBecomesComposite covers the runtime transition where a remote single-API
// resource is reconfigured up into a composite serving an extra API. Main learns of it through
// its routine remote refresh and must upgrade the single-API node to the one composite node so both
// APIs resolve. Both starting APIs are covered.
func TestCompositeRemoteResourceBecomesComposite(t *testing.T) {
	for _, startAPI := range []resource.API{sensor.API, generic.API} {
		t.Run(startAPI.SubtypeName, func(t *testing.T) {
			logger := logging.NewInMemoryLogger(t)
			ctx := context.Background()

			// singleModel serves only startAPI; the composite model serves sensor + generic.
			singleModel := resource.NewModel("acme", "test", "remote-recfg-single-"+startAPI.SubtypeName)
			resource.Register(startAPI, singleModel, resource.Registration[resource.Resource, resource.NoNativeConfig]{
				Constructor: func(
					_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
				) (resource.Resource, error) {
					return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
				},
			})
			defer resource.Deregister(startAPI, singleModel)
			multiModel := registerComboModel(t, "remote-recfg-multi-"+startAPI.SubtypeName, nil)

			otherAPI := generic.API
			if startAPI == generic.API {
				otherAPI = sensor.API
			}

			// The remote starts with combo as a plain single-API resource.
			remote := setupLocalRobot(t, ctx, &config.Config{
				Components: []resource.Config{{Name: "combo", API: startAPI, Model: singleModel}},
			}, logger.Sublogger("remote"))
			opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
			test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

			main := setupLocalRobot(t, ctx, &config.Config{
				Remotes: []config.Remote{{Name: "rem", Address: addr}},
			}, logger.Sublogger("main"))

			// Initially single-API on main, so the other API does not resolve.
			_, err := main.ResourceByName(resource.NewName(otherAPI, "rem:combo"))
			test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)

			// Reconfigure the remote so combo gains the other API (in-place model change).
			remote.Reconfigure(ctx, &config.Config{
				Components: []resource.Config{{Name: "combo", API: startAPI, Model: multiModel}},
			})

			// Main must pick up the new API via its routine remote refresh,
			// upgrading the single-API node to the one composite node. Force the remote client's resource
			// refresh (it would otherwise happen on its own 10s interval) so the ticker sees the change.
			testutils.WaitForAssertion(t, func(tb testing.TB) {
				if rem, ok := main.RemoteByName("rem"); ok {
					if rc, ok := rem.(interface{ Refresh(context.Context) error }); ok {
						test.That(tb, rc.Refresh(ctx), test.ShouldBeNil)
					}
				}
				// Mirror production's refresh. Update the remote names, then sweep what the upgrade
				// marked for removal (the old single-API node once the canonical flips).
				main.(*localRobot).manager.updateRemotesResourceNames(ctx)
				test.That(tb, main.(*localRobot).manager.removeMarkedAndClose(ctx, nil), test.ShouldBeNil)
				_, rerr := main.ResourceByName(resource.NewName(otherAPI, "rem:combo"))
				test.That(tb, rerr, test.ShouldBeNil)
				// ResourceNames advertises the upgraded composite under both APIs once settled.
				var advertised []resource.API
				for _, n := range main.ResourceNames() {
					if n.Name == "combo" && n.Remote == "rem" {
						advertised = append(advertised, n.API)
					}
				}
				test.That(tb, advertised, test.ShouldContain, sensor.API)
				test.That(tb, advertised, test.ShouldContain, generic.API)
			})

			// The api-less composite handle now resolves to the one composite serving both APIs.
			composite, err := main.ResourceByName(resource.SimpleName("rem:combo"))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, resource.APIsOf(composite), test.ShouldContain, sensor.API)
			test.That(t, resource.APIsOf(composite), test.ShouldContain, generic.API)
		})
	}
}

// TestCompositeRemoteResourceBecomesSingleAPI is the reverse of TestCompositeRemoteResourceBecomesComposite:
// a remote composite is reconfigured down to a plain single-API resource. Main learns of it through its
// routine remote refresh, and the dropped API must stop resolving while the kept
// one still does. Both directions of the starting API are covered.
func TestCompositeRemoteResourceBecomesSingleAPI(t *testing.T) {
	for _, keepAPI := range []resource.API{sensor.API, generic.API} {
		t.Run(keepAPI.SubtypeName, func(t *testing.T) {
			logger := logging.NewInMemoryLogger(t)
			ctx := context.Background()

			// singleModel serves only keepAPI; the composite model serves sensor + generic.
			singleModel := resource.NewModel("acme", "test", "remote-downgrade-single-"+keepAPI.SubtypeName)
			resource.Register(keepAPI, singleModel, resource.Registration[resource.Resource, resource.NoNativeConfig]{
				Constructor: func(
					_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
				) (resource.Resource, error) {
					return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
				},
			})
			defer resource.Deregister(keepAPI, singleModel)
			multiModel := registerComboModel(t, "remote-downgrade-multi-"+keepAPI.SubtypeName, nil)

			droppedAPI := generic.API
			if keepAPI == generic.API {
				droppedAPI = sensor.API
			}

			// The remote starts with combo as the composite serving both APIs.
			remote := setupLocalRobot(t, ctx, &config.Config{
				Components: []resource.Config{{Name: "combo", API: keepAPI, Model: multiModel}},
			}, logger.Sublogger("remote"))
			opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
			test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

			main := setupLocalRobot(t, ctx, &config.Config{
				Remotes: []config.Remote{{Name: "rem", Address: addr}},
			}, logger.Sublogger("main"))

			// Initially both APIs resolve on main.
			_, err := main.ResourceByName(resource.NewName(droppedAPI, "rem:combo"))
			test.That(t, err, test.ShouldBeNil)
			_, err = main.ResourceByName(resource.NewName(keepAPI, "rem:combo"))
			test.That(t, err, test.ShouldBeNil)

			// Reconfigure the remote so combo becomes a plain single-API resource (in-place model change).
			remote.Reconfigure(ctx, &config.Config{
				Components: []resource.Config{{Name: "combo", API: keepAPI, Model: singleModel}},
			})

			// Main must pick up the downgrade via its routine remote refresh, and the dropped
			// API stops resolving.
			testutils.WaitForAssertion(t, func(tb testing.TB) {
				if rem, ok := main.RemoteByName("rem"); ok {
					if rc, ok := rem.(interface{ Refresh(context.Context) error }); ok {
						test.That(tb, rc.Refresh(ctx), test.ShouldBeNil)
					}
				}
				// Mirror production's refresh. Update the remote names, then sweep what the downgrade
				// marked for removal (the API node the composite no longer serves).
				main.(*localRobot).manager.updateRemotesResourceNames(ctx)
				test.That(tb, main.(*localRobot).manager.removeMarkedAndClose(ctx, nil), test.ShouldBeNil)
				_, rerr := main.ResourceByName(resource.NewName(droppedAPI, "rem:combo"))
				test.That(tb, resource.IsNodeNotFoundError(rerr), test.ShouldBeTrue)
				// ResourceNames advertises only the kept API once the downgrade settles.
				var advertised []resource.API
				for _, n := range main.ResourceNames() {
					if n.Name == "combo" && n.Remote == "rem" {
						advertised = append(advertised, n.API)
					}
				}
				test.That(tb, advertised, test.ShouldContain, keepAPI)
				test.That(tb, advertised, test.ShouldNotContain, droppedAPI)
			})

			// The kept API still resolves; the dropped one does not.
			_, err = main.ResourceByName(resource.NewName(keepAPI, "rem:combo"))
			test.That(t, err, test.ShouldBeNil)
			_, err = main.ResourceByName(resource.NewName(droppedAPI, "rem:combo"))
			test.That(t, resource.IsNodeNotFoundError(err), test.ShouldBeTrue)
		})
	}
}

// TestCompositeRemoteResource asserts a composite hosted behind a remote resolves to one composite on
// the main robot. It is reachable under each API (method calls route to the right per-API
// implementation), assembled into one api-less handle over the per-API remote sub-clients, and never
// mistaken for a name collision, across a direct remote, a prefixed remote, and a multi-hop remote
// chain. The graph flattens a chain to the immediate hop, so a nested composite lands on main just like
// a direct one.
func TestCompositeRemoteResource(t *testing.T) {
	newRemote := func(t *testing.T, ctx context.Context, logger logging.Logger, name string, model resource.Model) string {
		remote := setupLocalRobot(t, ctx, &config.Config{
			Components: []resource.Config{{Name: "combo", API: sensor.API, Model: model}},
		}, logger.Sublogger(name))
		opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)
		return addr
	}

	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T, ctx context.Context, logger logging.Logger, model resource.Model) robot.LocalRobot
		perAPIName string   // remote-qualified name for the per-API lookups on main
		apiless    []string // every api-less form that must resolve to the one composite
	}{
		{
			name: "direct",
			setup: func(t *testing.T, ctx context.Context, logger logging.Logger, model resource.Model) robot.LocalRobot {
				addr := newRemote(t, ctx, logger, "remote", model)
				return setupLocalRobot(t, ctx, &config.Config{
					Remotes: []config.Remote{{Name: "rem", Address: addr}},
				}, logger.Sublogger("main"))
			},
			perAPIName: "rem:combo",
			apiless:    []string{"rem:combo"},
		},
		{
			// A remote resource is cached under its prefixed simple name, so combo behind a remote with
			// Prefix "p_" is "p_combo" on main; the api-less assembly must look it up under that name.
			name: "prefixed",
			setup: func(t *testing.T, ctx context.Context, logger logging.Logger, model resource.Model) robot.LocalRobot {
				addr := newRemote(t, ctx, logger, "remote", model)
				return setupLocalRobot(t, ctx, &config.Config{
					Remotes: []config.Remote{{Name: "rem", Address: addr, Prefix: "p_"}},
				}, logger.Sublogger("main"))
			},
			perAPIName: "rem:p_combo",
			apiless:    []string{"rem:p_combo", "p_combo"},
		},
		{
			// A chain main -> mid -> leaf. The graph flattens to the immediate hop (midrem), so the
			// composite collapses to one just like a direct remote, and every chain name form resolves.
			name: "nested",
			setup: func(t *testing.T, ctx context.Context, logger logging.Logger, model resource.Model) robot.LocalRobot {
				leafAddr := newRemote(t, ctx, logger, "leaf", model)
				mid := setupLocalRobot(t, ctx, &config.Config{
					Remotes: []config.Remote{{Name: "leafrem", Address: leafAddr}},
				}, logger.Sublogger("mid"))
				midOpts, _, midAddr := robottestutils.CreateBaseOptionsAndListener(t)
				test.That(t, mid.StartWeb(ctx, midOpts), test.ShouldBeNil)
				return setupLocalRobot(t, ctx, &config.Config{
					Remotes: []config.Remote{{Name: "midrem", Address: midAddr}},
				}, logger.Sublogger("main"))
			},
			perAPIName: "midrem:combo",
			apiless:    []string{"combo", "midrem:combo", "midrem:leafrem:combo"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := logging.NewObservedTestLogger(t)
			ctx := context.Background()
			model := registerComboModel(t, "composite-sensor-remote-"+tc.name, nil)
			main := tc.setup(t, ctx, logger, model)

			// Reachable under both APIs; each API's method call routes to the correct implementation.
			bySensor, err := main.ResourceByName(sensor.Named(tc.perAPIName))
			test.That(t, err, test.ShouldBeNil)
			s, err := resource.AsType[sensor.Sensor](bySensor)
			test.That(t, err, test.ShouldBeNil)
			readings, err := s.Readings(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, readings["reading"], test.ShouldEqual, 7)

			byGeneric, err := main.ResourceByName(resource.NewName(generic.API, tc.perAPIName))
			test.That(t, err, test.ShouldBeNil)
			echoed, err := byGeneric.DoCommand(ctx, map[string]interface{}{"ping": "pong"})
			test.That(t, err, test.ShouldBeNil)
			test.That(t, echoed["echo"], test.ShouldEqual, "pong")

			// Every api-less form assembles the per-API sub-clients into one handle serving every API.
			for _, name := range tc.apiless {
				composite, err := main.ResourceByName(resource.SimpleName(name))
				test.That(t, err, test.ShouldBeNil)
				test.That(t, resource.APIsOf(composite), test.ShouldContain, sensor.API)
				test.That(t, resource.APIsOf(composite), test.ShouldContain, generic.API)
				cs, err := resource.AsType[sensor.Sensor](composite)
				test.That(t, err, test.ShouldBeNil)
				cReadings, err := cs.Readings(ctx, nil)
				test.That(t, err, test.ShouldBeNil)
				test.That(t, cReadings["reading"], test.ShouldEqual, 7)
			}

			// ResourceNames advertises the composite under both APIs at its remote-qualified name.
			var advertised []resource.API
			for _, n := range main.ResourceNames() {
				if n.ShortName() == tc.perAPIName {
					advertised = append(advertised, n.API)
				}
			}
			test.That(t, advertised, test.ShouldContain, sensor.API)
			test.That(t, advertised, test.ShouldContain, generic.API)

			// The composite's own per-API names must not be flagged as a name collision.
			test.That(t, logs.FilterMessageSnippet("Resource name collision").Len(), test.ShouldEqual, 0)
		})
	}
}

// TestCompositeRemoteMachineStatusPerAPI asserts a remote composite reports one status per
// API, matching a local composite. Status() expands a composite the same way ResourceNames does, and
// each status carries the one node's state.
func TestCompositeRemoteMachineStatusPerAPI(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboModel(t, "composite-sensor-remote-status", nil)

	remote := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: model}},
	}, logger.Sublogger("remote"))
	opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

	main := setupLocalRobot(t, ctx, &config.Config{
		Remotes: []config.Remote{{Name: "rem", Address: addr}},
	}, logger.Sublogger("main"))

	// The remote composite is reachable under both APIs on main.
	_, err := main.ResourceByName(sensor.Named("rem:combo"))
	test.That(t, err, test.ShouldBeNil)
	_, err = main.ResourceByName(resource.NewName(generic.API, "rem:combo"))
	test.That(t, err, test.ShouldBeNil)

	ms, err := main.MachineStatus(ctx)
	test.That(t, err, test.ShouldBeNil)

	// One status per API the composite serves, all under the one shared name.
	var comboAPIs []resource.API
	for _, rs := range ms.Resources {
		if rs.Name.Name == "combo" {
			comboAPIs = append(comboAPIs, rs.Name.API)
		}
	}
	test.That(t, comboAPIs, test.ShouldHaveLength, 2)
	test.That(t, comboAPIs, test.ShouldContain, sensor.API)
	test.That(t, comboAPIs, test.ShouldContain, generic.API)
}

// TestCompositeRemoteResourceAsDependency asserts a local resource can depend on a composite served by a
// remote and resolve it under each of its APIs through the remote.
func TestCompositeRemoteResourceAsDependency(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboModel(t, "remote-dep-combo", nil)

	remote := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: model}},
	}, logger.Sublogger("remote"))
	opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

	consumerModel := resource.NewModel("acme", "test", "remote-combo-consumer")
	resource.RegisterComponent(generic.API, consumerModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				if _, err := resource.FromProvider[sensor.Sensor](deps, sensor.Named("combo")); err != nil {
					return nil, fmt.Errorf("consumer could not resolve remote composite via sensor API: %w", err)
				}
				if _, err := resource.FromProvider[resource.Resource](deps, generic.Named("combo")); err != nil {
					return nil, fmt.Errorf("consumer could not resolve remote composite via generic API: %w", err)
				}
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(generic.API, consumerModel)

	main := setupLocalRobot(t, ctx, &config.Config{
		Remotes: []config.Remote{{Name: "rem", Address: addr}},
		Components: []resource.Config{
			{Name: "consumer", API: generic.API, Model: consumerModel, ImplicitDependsOn: []string{"combo"}},
		},
	}, logger.Sublogger("main"))

	// If the consumer built, it resolved the remote composite under both APIs.
	_, err := main.ResourceByName(generic.Named("consumer"))
	test.That(t, err, test.ShouldBeNil)
}

// TestWeakDependencyOnRemoteComposite asserts a weak dependency matches a composite served
// by a remote under its served API; weak-dep resolution iterates remote resources too.
func TestWeakDependencyOnRemoteComposite(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboModel(t, "remote-weak-combo", nil)

	remote := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: model}},
	}, logger.Sublogger("remote"))
	opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

	weakAPI := resource.NewAPI("acme", "component", "remoteweakconsumer")
	weakModel := resource.NewModel("acme", "test", "remote-weak-consumer")
	weakName := resource.NewName(weakAPI, "weak1")
	resource.Register(weakAPI, weakModel,
		resource.Registration[*someTypeWithWeakAndStrongDeps, *someTypeWithWeakAndStrongDepsConfig]{
			Constructor: func(
				_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (*someTypeWithWeakAndStrongDeps, error) {
				return &someTypeWithWeakAndStrongDeps{Named: conf.ResourceName().AsNamed(), resources: deps}, nil
			},
			WeakDependencies: []resource.Matcher{resource.SubtypeMatcher{Subtype: sensor.SubtypeName}},
		})
	defer resource.Deregister(weakAPI, weakModel)

	main := setupLocalRobot(t, ctx, &config.Config{
		Remotes:    []config.Remote{{Name: "rem", Address: addr}},
		Components: []resource.Config{{Name: weakName.Name, API: weakAPI, Model: weakModel}},
	}, logger.Sublogger("main"))

	weakRes, err := main.ResourceByName(weakName)
	test.That(t, err, test.ShouldBeNil)
	weak, err := resource.AsType[*someTypeWithWeakAndStrongDeps](weakRes)
	test.That(t, err, test.ShouldBeNil)
	// The remote composite is weakly matched under its served sensor API.
	_, ok := weak.resources[sensor.Named("combo")]
	test.That(t, ok, test.ShouldBeTrue)
}

// TestOptionalDependencyOnRemoteComposite asserts an optional dependency on a composite served by a
// remote resolves it under each API through the remote.
func TestOptionalDependencyOnRemoteComposite(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	model := registerComboModel(t, "remote-optional-combo", nil)

	remote := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: model}},
	}, logger.Sublogger("remote"))
	opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

	consumerAPI := resource.NewAPI("acme", "component", "remoteoptconsumer")
	consumerModel := resource.NewModel("acme", "test", "remote-opt-consumer")
	consumerName := resource.NewName(consumerAPI, "consumer1")
	resource.Register(consumerAPI, consumerModel,
		resource.Registration[*optionalCompositeConsumer, *optionalCompositeConfig]{Constructor: newOptionalCompositeConsumer})
	defer resource.Deregister(consumerAPI, consumerModel)

	mainCfg := &config.Config{
		Remotes: []config.Remote{{Name: "rem", Address: addr}},
		Components: []resource.Config{
			{
				Name: consumerName.Name, API: consumerAPI, Model: consumerModel,
				ConvertedAttributes: &optionalCompositeConfig{Optional: "combo"},
			},
		},
	}
	test.That(t, mainCfg.Ensure(false, logger), test.ShouldBeNil)
	main := setupLocalRobot(t, ctx, mainCfg, logger.Sublogger("main"))

	consRes, err := main.ResourceByName(consumerName)
	test.That(t, err, test.ShouldBeNil)
	cons, err := resource.AsType[*optionalCompositeConsumer](consRes)
	test.That(t, err, test.ShouldBeNil)
	_, underSensor := cons.deps[sensor.Named("combo")]
	test.That(t, underSensor, test.ShouldBeTrue)
	_, underGeneric := cons.deps[generic.Named("combo")]
	test.That(t, underGeneric, test.ShouldBeTrue)
}

// TestServiceConfiguredCompositeKinematicResolvesInFrameSystemOnRemote is the remote variant of
// TestServiceConfiguredCompositeKinematicResolvesInFrameSystem. A composite served by a frame-connected
// remote must still resolve its kinematics in main's frame system, as the prefixed name.
func TestServiceConfiguredCompositeKinematicResolvesInFrameSystemOnRemote(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	model := resource.NewModel("acme", "test", "fs-service-combo-remote")
	resource.RegisterMultiAPI([]resource.API{gripper.API, genericservice.API}, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger) (resource.Resource, error) {
				d := &comboFacadeDevice{Named: conf.ResourceName().AsNamed()}
				return resource.Compose(genericservice.AsSub(d), gripper.AsSub(gripperFacade{d}))
			},
		})
	t.Cleanup(func() {
		resource.Deregister(gripper.API, model)
		resource.Deregister(genericservice.API, model)
	})

	remote := setupLocalRobot(t, ctx, &config.Config{
		Services: []resource.Config{
			{Name: "combo", API: genericservice.API, Model: model, Frame: &referenceframe.LinkConfig{Parent: referenceframe.World}},
		},
	}, logger.Sublogger("remote"))
	opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote.StartWeb(ctx, opts), test.ShouldBeNil)

	// The remote must connect into main's frame system (a Frame on the remote) for its parts to merge.
	main := setupLocalRobot(t, ctx, &config.Config{
		Remotes: []config.Remote{{
			Name: "rem", Address: addr, Prefix: "rem",
			Frame: &referenceframe.LinkConfig{Parent: referenceframe.World},
		}},
	}, logger.Sublogger("main"))

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		if rem, ok := main.RemoteByName("rem"); ok {
			if rc, ok := rem.(interface{ Refresh(context.Context) error }); ok {
				test.That(tb, rc.Refresh(ctx), test.ShouldBeNil)
			}
		}
		inputs, err := main.CurrentInputs(ctx)
		test.That(tb, err, test.ShouldBeNil)
		_, ok := inputs["remcombo"]
		test.That(tb, ok, test.ShouldBeTrue)
	})
}
