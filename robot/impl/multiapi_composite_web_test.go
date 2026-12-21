package robotimpl

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	geo "github.com/kellydunn/golang-geo"
	"go.viam.com/test"
	goutils "go.viam.com/utils"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/config"
	gizmoapi "go.viam.com/rdk/examples/customresources/apis/gizmoapi"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/pointcloud"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	"go.viam.com/rdk/services/mlmodel"
	"go.viam.com/rdk/services/vision"
	"go.viam.com/rdk/spatialmath"
	rtestutils "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
)

// connectToSeparateServer dials a robot client to a viam-server running in a separate process,
// retrying until the server is dialable.
func connectToSeparateServer(t *testing.T, ctx context.Context, port int, logger logging.Logger) robot.Robot {
	t.Helper()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		rc, err := client.New(dialCtx, fmt.Sprintf("localhost:%d", port), logger,
			client.WithDialOptions(rpc.WithForceDirectGRPC()),
			client.WithDisableSessions(),
		)
		dialCancel()
		if err == nil {
			return rc
		}
		select {
		case <-connectCtx.Done():
			t.Fatalf("could not connect to separate-process server: %v", err)
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// TestCompositeDoCommandSkipsAPIWithoutRPC asserts DoCommand on a composite's one handle reaches a sub
// both in process and over a client when the sorted-first API (mlmodel) has no DoCommand RPC.
func TestCompositeDoCommandSkipsAPIWithoutRPC(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.Background()
	model := resource.NewModel("acme", "test", "mlmodel-vision")
	resource.RegisterMultiAPI(
		[]resource.API{mlmodel.API, vision.API}, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				visionSvc := inject.NewVisionService(conf.Name)
				visionSvc.DoCommandFunc = func(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
					return map[string]interface{}{"answered_by": "vision"}, nil
				}
				return resource.NewMultiAPIResource(conf.ResourceName(), map[resource.API]resource.Resource{
					mlmodel.API: inject.NewMLModelService(conf.Name),
					vision.API:  visionSvc,
				}), nil
			},
		},
	)
	defer resource.Deregister(mlmodel.API, model)
	defer resource.Deregister(vision.API, model)

	r := setupLocalRobot(t, ctx, &config.Config{
		Services: []resource.Config{{Name: "combo", API: vision.API, Model: model}},
	}, logger)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, r.StartWeb(ctx, options), test.ShouldBeNil)
	rc, err := client.New(ctx, addr, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, rc.Close(ctx), test.ShouldBeNil) }()

	for name, provider := range map[string]resource.Provider{"in process": r, "over client": rc} {
		t.Run(name, func(t *testing.T) {
			combo, err := resource.NamedFromProvider(provider, "combo")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, resource.APIsOf(combo), test.ShouldResemble, []resource.API{mlmodel.API, vision.API})
			resp, err := combo.DoCommand(ctx, map[string]interface{}{"ping": 1})
			test.That(t, err, test.ShouldBeNil)
			test.That(t, resp, test.ShouldResemble, map[string]interface{}{"answered_by": "vision"})
		})
	}
}

// TestCompositeResourceOverClient asserts the robot client assembles a composite served over the wire and
// routes each served API to the right per-API sub-client, including two builtin APIs that collide on a
// method name (camera.Properties and movementsensor.Properties, with different return types), which must
// each route to their own implementation.
func TestCompositeResourceOverClient(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	var closeCount atomic.Int32
	// camera sorts before movement_sensor, so camera is the canonical API.
	model := registerCollideModel(t, "collide-cam-imu", &closeCount)

	cfg := &config.Config{
		Components: []resource.Config{{Name: "combo", API: camera.API, Model: model}},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, r.StartWeb(ctx, options), test.ShouldBeNil)

	rc, err := client.New(ctx, addr, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, rc.Close(ctx), test.ShouldBeNil) }()

	// 1) An api-less name resolves to the one composite handle serving every API; AsType extracts a sub.
	one, err := resource.NamedFromProvider(rc, "combo")
	test.That(t, err, test.ShouldBeNil)
	apisOf := resource.APIsOf(one)
	test.That(t, apisOf, test.ShouldContain, camera.API)
	test.That(t, apisOf, test.ShouldContain, movementsensor.API)
	_, err = resource.AsType[camera.Camera](one)
	test.That(t, err, test.ShouldBeNil)

	// 2) A per-API lookup returns that API's sub-client; the two colliding Properties methods each route to
	// their own implementation over the wire.
	cam, err := camera.FromProvider(rc, "combo")
	test.That(t, err, test.ShouldBeNil)
	camProps, err := cam.Properties(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, camProps.FrameRate, test.ShouldEqual, 30)
	test.That(t, camProps.SupportsPCD, test.ShouldBeTrue)
	ms, err := movementsensor.FromProvider(rc, "combo")
	test.That(t, err, test.ShouldBeNil)
	msProps, err := ms.Properties(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, msProps.AngularVelocitySupported, test.ShouldBeTrue)
	test.That(t, msProps.PositionSupported, test.ShouldBeTrue)

	// 3) Advertised as N same-named ResourceNames, one per API.
	var advertised []resource.API
	for _, n := range r.ResourceNames() {
		if n.Name == "combo" {
			advertised = append(advertised, n.API)
		}
	}
	test.That(t, advertised, test.ShouldContain, camera.API)
	test.That(t, advertised, test.ShouldContain, movementsensor.API)

	// 4) Teardown closes each distinct facade; the shared impl is reached under both and so closed twice,
	// which is safe because Close must be idempotent.
	r.Reconfigure(ctx, &config.Config{})
	test.That(t, closeCount.Load(), test.ShouldEqual, 2)
}

// TestModularCompositeCustomAPI exercises a composite's custom gizmo API over a client whose separate
// server process does not import gizmoapi, so gizmo is unregistered and the call falls to web.go's
// foreignServiceHandler, which unwraps the composite to its gizmo foreign sub before proxying to the module.
// Two subtests configure the composite under gizmo and under camera, so one covers a composite that
// serves gizmo without being configured as a gizmo.
func TestModularCompositeCustomAPI(t *testing.T) {
	for _, tc := range []struct {
		name        string
		declaredAPI resource.API
	}{
		{"declared under custom gizmo API", gizmoapi.API},
		{"declared under builtin camera API", camera.API},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logObserver := logging.NewObservedTestLogger(t)
			ctx := context.Background()

			// Precompile the complexcombomodule so the separate-process server only needs to exec it.
			modPath := rtestutils.BuildTempModule(t, "examples/customresources/demos/complexcombomodule")
			model := resource.NewModel("acme", "demo", "combodevice")

			var port int
			var success bool
			for portTryNum := 0; portTryNum < 10; portTryNum++ {
				p, err := goutils.TryReserveRandomPort()
				test.That(t, err, test.ShouldBeNil)
				port = p

				cfg := &config.Config{
					Modules: []config.Module{{Name: "combo-mod", ExePath: modPath}},
					Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{
						BindAddress: fmt.Sprintf("localhost:%d", port),
					}},
					Components: []resource.Config{
						{Name: "combo", API: tc.declaredAPI, Model: model},
					},
				}
				cfgFilename, err := robottestutils.MakeTempConfig(t, cfg, logger)
				test.That(t, err, test.ShouldBeNil)

				server := robottestutils.ServerAsSeparateProcess(t, cfgFilename, logger)
				err = server.Start(context.Background())
				test.That(t, err, test.ShouldBeNil)

				if success = robottestutils.WaitForServing(logObserver, port); success {
					defer func() { test.That(t, server.Stop(), test.ShouldBeNil) }()
					break
				}
				logger.Infow("port in use, restarting on a new port", "port", port)
				server.Stop()
			}
			test.That(t, success, test.ShouldBeTrue)

			rc := connectToSeparateServer(t, ctx, port, logger)
			defer func() { test.That(t, rc.Close(ctx), test.ShouldBeNil) }()

			// No typed gizmo server exists on the parent, so this routes through foreignServiceHandler's
			// composite-unwrap path; the DoOne results below prove the call reached the composite's gizmo impl.
			res, err := rc.ResourceByName(gizmoapi.Named("combo"))
			test.That(t, err, test.ShouldBeNil)
			giz, err := resource.AsType[gizmoapi.Gizmo](res)
			test.That(t, err, test.ShouldBeNil)

			ok, err := giz.DoOne(ctx, "combo")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, ok, test.ShouldBeTrue)

			ok, err = giz.DoOne(ctx, "nope")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, ok, test.ShouldBeFalse)

			// The two builtin APIs with colliding method names still route to their own implementations over the
			// same composite.
			cam, err := camera.FromProvider(rc, "combo")
			test.That(t, err, test.ShouldBeNil)
			camProps, err := cam.Properties(ctx)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, camProps.FrameRate, test.ShouldEqual, 30)
			test.That(t, camProps.SupportsPCD, test.ShouldBeTrue)

			ms, err := movementsensor.FromProvider(rc, "combo")
			test.That(t, err, test.ShouldBeNil)
			msProps, err := ms.Properties(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, msProps.AngularVelocitySupported, test.ShouldBeTrue)
			test.That(t, msProps.PositionSupported, test.ShouldBeTrue)
		})
	}
}

// collideDevice is a builtin composite serving camera.Camera and movementsensor.MovementSensor, whose
// Properties methods share a name but return different types. Per-API facades below embed one
// *collideDevice so closing exactly once is observable.
type collideDevice struct {
	resource.Named
	closeCount *atomic.Int32
}

func (d *collideDevice) Close(context.Context) error {
	if d.closeCount != nil {
		d.closeCount.Add(1)
	}
	return nil
}

func (d *collideDevice) Images(
	context.Context, []string, map[string]interface{},
) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	return nil, resource.ResponseMetadata{}, nil
}

func (d *collideDevice) NextPointCloud(context.Context, map[string]interface{}) (pointcloud.PointCloud, error) {
	return nil, nil
}

func (d *collideDevice) Geometries(context.Context, map[string]interface{}) ([]spatialmath.Geometry, error) {
	return nil, nil
}

func (d *collideDevice) Position(context.Context, map[string]interface{}) (*geo.Point, float64, error) {
	return geo.NewPoint(0, 0), 0, nil
}

func (d *collideDevice) LinearVelocity(context.Context, map[string]interface{}) (r3.Vector, error) {
	return r3.Vector{}, nil
}

func (d *collideDevice) AngularVelocity(context.Context, map[string]interface{}) (spatialmath.AngularVelocity, error) {
	return spatialmath.AngularVelocity{}, nil
}

func (d *collideDevice) LinearAcceleration(context.Context, map[string]interface{}) (r3.Vector, error) {
	return r3.Vector{}, nil
}

func (d *collideDevice) CompassHeading(context.Context, map[string]interface{}) (float64, error) {
	return 0, nil
}

func (d *collideDevice) Orientation(context.Context, map[string]interface{}) (spatialmath.Orientation, error) {
	return spatialmath.NewZeroOrientation(), nil
}

func (d *collideDevice) Accuracy(context.Context, map[string]interface{}) (*movementsensor.Accuracy, error) {
	return &movementsensor.Accuracy{}, nil
}

func (d *collideDevice) Readings(context.Context, map[string]interface{}) (map[string]interface{}, error) {
	return map[string]interface{}{"reading": 7}, nil
}

type camFacadeBuiltin struct{ *collideDevice }

func (f camFacadeBuiltin) Properties(context.Context) (camera.Properties, error) {
	return camera.Properties{SupportsPCD: true, FrameRate: 30}, nil
}

type imuFacadeBuiltin struct{ *collideDevice }

func (f imuFacadeBuiltin) Properties(context.Context, map[string]interface{}) (*movementsensor.Properties, error) {
	return &movementsensor.Properties{PositionSupported: true, AngularVelocitySupported: true}, nil
}

func registerCollideModel(t *testing.T, name string, closeCount *atomic.Int32) resource.Model {
	t.Helper()
	model := resource.NewModel("acme", "test", name)
	resource.RegisterMultiAPI(
		[]resource.API{camera.API, movementsensor.API}, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				d := &collideDevice{Named: conf.ResourceName().AsNamed(), closeCount: closeCount}
				return resource.Compose(
					camera.AsSub(camFacadeBuiltin{d}),
					movementsensor.AsSub(imuFacadeBuiltin{d}),
				)
			},
		},
	)
	t.Cleanup(func() {
		resource.Deregister(camera.API, model)
		resource.Deregister(movementsensor.API, model)
	})
	return model
}

// TestCompositeOverClientResourceSetChange asserts that when a composite shrinks to a single-API resource
// on the server, a client Refresh reassembles it so the dropped API is gone and it still resolves under
// its remaining one.
func TestCompositeOverClientResourceSetChange(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()
	compositeModel := registerComboModel(t, "client-change-combo", nil)

	// A single-API sensor model to reconfigure "combo" to, dropping its generic API.
	singleModel := resource.NewModel("acme", "test", "client-change-single")
	resource.RegisterComponent(sensor.API, singleModel,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger,
			) (resource.Resource, error) {
				return &comboSensor{Named: conf.ResourceName().AsNamed()}, nil
			},
		})
	defer resource.Deregister(sensor.API, singleModel)

	r := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: compositeModel}},
	}, logger)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, r.StartWeb(ctx, options), test.ShouldBeNil)

	rc, err := client.New(ctx, addr, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, rc.Close(ctx), test.ShouldBeNil) }()

	// Initially a composite: resolvable under both APIs.
	_, err = rc.ResourceByName(sensor.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	_, err = rc.ResourceByName(generic.Named("combo"))
	test.That(t, err, test.ShouldBeNil)

	// Shrink "combo" to a single-API sensor on the server, then refresh the client.
	r.Reconfigure(ctx, &config.Config{
		Components: []resource.Config{{Name: "combo", API: sensor.API, Model: singleModel}},
	})
	test.That(t, rc.Refresh(ctx), test.ShouldBeNil)

	// Now only the sensor API resolves; the dropped generic API is gone.
	_, err = rc.ResourceByName(sensor.Named("combo"))
	test.That(t, err, test.ShouldBeNil)
	_, err = rc.ResourceByName(generic.Named("combo"))
	test.That(t, resource.IsNotFoundError(err), test.ShouldBeTrue)

	var apis []resource.API
	for _, n := range rc.ResourceNames() {
		if n.Name == "combo" {
			apis = append(apis, n.API)
		}
	}
	test.That(t, apis, test.ShouldContain, sensor.API)
	test.That(t, apis, test.ShouldNotContain, generic.API)

	// The api-less handle still works as a sensor.
	res, err := resource.NamedFromProvider(rc, "combo")
	test.That(t, err, test.ShouldBeNil)
	s, err := resource.AsType[sensor.Sensor](res)
	test.That(t, err, test.ShouldBeNil)
	readings, err := s.Readings(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, readings["reading"], test.ShouldEqual, 7)
}
