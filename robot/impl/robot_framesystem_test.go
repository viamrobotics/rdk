package robotimpl

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/base"
	"go.viam.com/rdk/components/camera"
	fakecamera "go.viam.com/rdk/components/camera/fake"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/components/generic/obstacle"
	"go.viam.com/rdk/components/gripper"
	fakegripper "go.viam.com/rdk/components/gripper/fake"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/framesystem"
	_ "go.viam.com/rdk/services/datamanager/builtin"
	"go.viam.com/rdk/spatialmath"
	rtestutils "go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

func TestFrameSystemConfigWithRemote(t *testing.T) {
	t.Parallel()
	logger := logging.NewInMemoryLogger(t)
	// make the remote robots
	remoteConfig, err := config.Read(context.Background(), rutils.ResolveFile("robot/impl/data/fake.json"), logger.Sublogger("remote"), nil)
	test.That(t, err, test.ShouldBeNil)
	ctx := context.Background()
	remoteRobot := setupLocalRobot(t, ctx, remoteConfig, logger)
	test.That(t, err, test.ShouldBeNil)

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = remoteRobot.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	o1 := &spatialmath.R4AA{math.Pi / 2., 0, 0, 1}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	o2 := &spatialmath.R4AA{math.Pi / 2., 1, 0, 0}
	o2Cfg, err := spatialmath.NewOrientationConfig(o2)
	test.That(t, err, test.ShouldBeNil)

	// make the local robot
	localConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "foo",
				API:   base.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
			{
				Name:  "myParentIsRemote",
				API:   gripper.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: "barpieceArm",
				},
			},
		},
		Remotes: []config.Remote{
			{
				Name:    "bar",
				Address: addr,
				Prefix:  "bar",
				Frame: &referenceframe.LinkConfig{
					Parent:      "foo",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
			{
				Name:    "squee",
				Address: addr,
				Prefix:  "squee",
				Frame: &referenceframe.LinkConfig{
					Parent:      referenceframe.World,
					Translation: r3.Vector{500, 600, 700},
					Orientation: o2Cfg,
				},
			},
			{
				Name:    "dontAddMe", // no frame info, should be skipped
				Address: addr,
			},
		},
	}

	testPose := spatialmath.NewPose(
		r3.Vector{X: 1., Y: 2., Z: 3.},
		&spatialmath.R4AA{Theta: math.Pi / 2, RX: 0., RY: 1., RZ: 0.},
	)

	transforms := []*referenceframe.LinkInFrame{
		referenceframe.NewLinkInFrame("barpieceArm", testPose, "frame1", nil),
		referenceframe.NewLinkInFrame("barpieceGripper", testPose, "frame2", nil),
		referenceframe.NewLinkInFrame("frame2", testPose, "frame2a", nil),
		referenceframe.NewLinkInFrame("frame2", testPose, "frame2c", nil),
		referenceframe.NewLinkInFrame(referenceframe.World, testPose, "frame3", nil),
	}
	r2 := setupLocalRobot(t, ctx, localConfig, logger.Sublogger("local"))

	test.That(t, err, test.ShouldBeNil)
	fsCfg, err := r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)
	fs, err := referenceframe.NewFrameSystem("", fsCfg.Parts, transforms)

	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.FrameNames(), test.ShouldHaveLength, 34)
	// run the frame system service
	allParts, err := r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)
	t.Logf("frame system:\n%v", allParts)

	test.That(t, remoteRobot.Close(context.Background()), test.ShouldBeNil)

	rr, ok := r2.(*localRobot)
	test.That(t, ok, test.ShouldBeTrue)

	rr.triggerConfig <- "TestFrameSystemConfigWithRemote"

	finalSet := []resource.Name{
		base.Named("foo"),
		gripper.Named("myParentIsRemote"),
	}
	testutils.WaitForAssertionWithSleep(t, time.Millisecond*100, 300, func(tb testing.TB) {
		verifyReachableResourceNames(tb, r2, finalSet)
	})

	fsCfg, err = r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)

	// expected error as remote parent frame is missing
	_, err = referenceframe.NewFrameSystem("test", fsCfg.Parts, nil)
	test.That(t, err.Error(), test.ShouldContainSubstring,
		"Cannot construct frame system. Some parts are not linked to the world frame")

	// reconfigure to no longer have remote parent frame
	localConfig = &config.Config{
		Components: []resource.Config{
			{
				Name:  "foo",
				API:   base.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
			{
				Name:  "myParentIsRemote",
				API:   gripper.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
		},
		Remotes: []config.Remote{
			{
				Name:    "bar",
				Prefix:  "bar",
				Address: addr,
				Frame: &referenceframe.LinkConfig{
					Parent:      "foo",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
			{
				Name:    "squee",
				Prefix:  "squee",
				Address: addr,
				Frame: &referenceframe.LinkConfig{
					Parent:      referenceframe.World,
					Translation: r3.Vector{500, 600, 700},
					Orientation: o2Cfg,
				},
			},
			{
				Name:    "dontAddMe", // no frame info, should be skipped
				Address: addr,
			},
		},
	}
	r2.Reconfigure(context.Background(), localConfig)

	fsCfg, err = r2.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)
	fs, err = referenceframe.NewFrameSystem("test", fsCfg.Parts, nil)
	test.That(t, err, test.ShouldBeNil)
	t.Logf("frame system:\n%v", fsCfg)
	test.That(t, fs.FrameNames(), test.ShouldHaveLength, 4)
}

func TestServiceWithUnavailableRemote(t *testing.T) {
	t.Parallel()
	logger := logging.NewInMemoryLogger(t)
	o1 := &spatialmath.R4AA{math.Pi / 2., 0, 0, 1}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	// make the local robot
	localConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "foo",
				API:   base.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
		},
		Remotes: []config.Remote{
			{
				Name:    "bar",
				Address: "addr",
				Frame: &referenceframe.LinkConfig{
					Parent:      "foo",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
		},
	}

	r := setupLocalRobot(t, context.Background(), localConfig, logger, WithDisableCompleteConfigWorker())

	// make sure calling into remotes don't error
	fsCfg, err := r.FrameSystemConfig(context.Background())
	test.That(t, err, test.ShouldBeNil)

	fs, err := referenceframe.NewFrameSystem("test", fsCfg.Parts, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.FrameNames(), test.ShouldHaveLength, 2)
}

// TestRemoteFrameSystemCurrentInputs verifies that CurrentInputs and GetPose
// work correctly for remote components with DoF > 0 (e.g., arms). This is a
// regression test for a bug where the frame system service keyed its component
// map using ShortName() ("remote:prefixName") but frame names used only the
// prefix-concatenated name ("prefixName"), causing lookup failures.
func TestRemoteFrameSystemCurrentInputs(t *testing.T) {
	t.Parallel()
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	// Set up a remote robot with a fake arm (which has DoF > 0).
	remoteConfig, err := config.Read(ctx, rutils.ResolveFile("robot/impl/data/fake.json"), logger.Sublogger("remote"), nil)
	test.That(t, err, test.ShouldBeNil)
	remoteRobot := setupLocalRobot(t, ctx, remoteConfig, logger.Sublogger("remote"))

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = remoteRobot.StartWeb(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	o1 := &spatialmath.R4AA{Theta: math.Pi / 2., RX: 0, RY: 0, RZ: 1}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	// Set up a local robot that connects to the remote with a prefix.
	localConfig := &config.Config{
		Components: []resource.Config{
			{
				Name:  "localBase",
				API:   base.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
		},
		Remotes: []config.Remote{
			{
				Name:    "rem",
				Address: addr,
				Prefix:  "rem",
				Frame: &referenceframe.LinkConfig{
					Parent:      "localBase",
					Translation: r3.Vector{100, 200, 300},
					Orientation: o1Cfg,
				},
			},
		},
	}
	r := setupLocalRobot(t, ctx, localConfig, logger.Sublogger("local"))

	// Verify the remote arm is accessible.
	_, err = r.ResourceByName(arm.Named("rempieceArm"))
	test.That(t, err, test.ShouldBeNil)

	// CurrentInputs must succeed — before the fix this returned
	// DependencyNotFoundError because the component map was keyed by
	// "rem:rempieceArm" (ShortName) while the frame name was "rempieceArm".
	inputs, err := r.CurrentInputs(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, inputs, test.ShouldNotBeNil)

	// The remote arm "rempieceArm" has DoF > 0, so it should appear in inputs.
	_, ok := inputs["rempieceArm"]
	test.That(t, ok, test.ShouldBeTrue)

	// GetPose on the remote arm frame must also succeed (it calls CurrentInputs
	// internally).
	pose, err := r.GetPose(ctx, "rempieceArm", referenceframe.World, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose, test.ShouldNotBeNil)

	// TransformPose between a local and remote frame must succeed.
	armPose := referenceframe.NewPoseInFrame("rempieceArm", spatialmath.NewZeroPose())
	tf, err := r.TransformPose(ctx, armPose, referenceframe.World, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, tf, test.ShouldNotBeNil)
}

func TestModularFramesystemDependency(t *testing.T) {
	// Primarily a regression test for RSDK-9430/12124. Ensures that a modular resource can
	// depend on the framesystem service and use the service through that dependency,
	// whether through the constructor or the Reconfigure method.
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	testFSDependentModel := resource.NewModel("rdk", "test", "fsdep")
	testPath := rtestutils.BuildTempModule(t, "module/testmodule")

	cfg := &config.Config{
		Components: []resource.Config{
			{
				Name:  "fsDep",
				Model: testFSDependentModel,
				API:   generic.API,
			},
			{
				Name:  "foo",
				API:   base.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
			{
				Name:  "myParentIsFoo",
				API:   gripper.API,
				Model: resource.DefaultModelFamily.WithModel("fake"),
				Frame: &referenceframe.LinkConfig{
					Parent: "foo",
				},
			},
		},
		Modules: []config.Module{
			{
				Name:    "mod",
				ExePath: testPath,
			},
		},
	}
	r := setupLocalRobot(t, ctx, cfg, logger)

	fsDep, err := r.ResourceByName(generic.Named("fsDep"))
	test.That(t, err, test.ShouldBeNil)

	resp, err := fsDep.DoCommand(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp["fsCfg"], test.ShouldNotBeNil)
	test.That(t, resp["fsCfg"], test.ShouldContainSubstring, "foo")
	test.That(t, resp["fsCfg"], test.ShouldContainSubstring, "myParentIsFoo")

	// Do a meaningless reconfigure (random attributes) to force a ReconfigureResource call
	// to `fsDep` that will try to grab the framesystem from the passed in deps.
	cfg.Components[0].Attributes = rutils.AttributeMap{"not": "used"}
	r.Reconfigure(ctx, cfg)

	// Assert that `fsDep` is still reachable and usable.
	fsDep, err = r.ResourceByName(generic.Named("fsDep"))
	test.That(t, err, test.ShouldBeNil)

	resp, err = fsDep.DoCommand(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp["fsCfg"], test.ShouldNotBeNil)
	test.That(t, resp["fsCfg"], test.ShouldContainSubstring, "foo")
	test.That(t, resp["fsCfg"], test.ShouldContainSubstring, "myParentIsFoo")
}

func TestObserveArmKinematicReconfiguration(t *testing.T) {
	// RSDK-13983: Arm clients were caching kinematics from remote arm's indefinitely. This led to
	// problems where a reconfiguration of an arm could change kinematics. In the real world, this
	// was observed when swapping to simple geometry kinematics to high-resolution URDF meshes. This
	// test instead opts for changing a fake arm from a lite6 to a ur5e and reads out the geometries
	// from a couple of code paths to assert the frame system's understanding of the arm kinematics
	// have been updated.
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	// This module is just a wrapper around the existing RDK fake arm. We need modules here because
	// the affected code is in the client.
	fakeArmModulePath := rtestutils.BuildTempModule(t, "examples/customresources/demos/fakearmmodule")
	cfg := &config.Config{
		Modules: []config.Module{
			{
				Name:    "fakearmmodule",
				ExePath: fakeArmModulePath,
			},
		},
		Components: []resource.Config{
			{
				Name:       "myArm",
				API:        arm.API,
				Model:      resource.NewModel("acme", "demo", "fakearm"),
				Attributes: rutils.AttributeMap{"arm-model": "lite6"},
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
		},
	}
	rbtI := setupLocalRobot(t, ctx, cfg, logger)
	rbt := rbtI.(*localRobot)

	// A helper that pulls out all of the geometry labels from `myArm`.
	armGeometryLabels := func() []string {
		armResource, err := rbt.ResourceByName(arm.Named("myArm"))
		test.That(t, err, test.ShouldBeNil)

		armComponent, ok := armResource.(arm.Arm)
		test.That(t, ok, test.ShouldBeTrue)

		geometries, err := armComponent.Geometries(ctx, nil)
		test.That(t, err, test.ShouldBeNil)

		labels := make([]string, 0)
		for _, geometry := range geometries {
			labels = append(labels, geometry.Label())
		}
		return labels
	}

	// A helper that pulls out all of the geometries in the robot frame system. Given the robot only
	// contains an arm, these should exactly match the geometry labels from the arm.
	frameSystemGeometryLabels := func() []string {
		fsCfg, err := rbt.frameSvc.FrameSystemConfig(ctx)
		test.That(t, err, test.ShouldBeNil)

		frameSystem, err := referenceframe.NewFrameSystem("test", fsCfg.Parts, nil)
		test.That(t, err, test.ShouldBeNil)

		labels := make([]string, 0)
		for _, frameName := range frameSystem.FrameNames() {
			frame := frameSystem.Frame(frameName)
			if frame == nil {
				continue
			}

			zeroInputs := make([]referenceframe.Input, len(frame.DoF()))
			gif, err := frame.Geometries(zeroInputs)
			test.That(t, err, test.ShouldBeNil)

			for _, geometry := range gif.Geometries() {
				labels = append(labels, geometry.Label())
			}
		}
		return labels
	}

	preArmLabels := armGeometryLabels()
	preFSLabels := frameSystemGeometryLabels()
	test.That(t, preFSLabels, test.ShouldResemble, preArmLabels)

	cfg.Components[0].Attributes = rutils.AttributeMap{"arm-model": "ur5e"}
	rbt.Reconfigure(ctx, cfg)

	postArmLabels := armGeometryLabels()
	test.That(t, postArmLabels, test.ShouldNotResemble, preArmLabels)

	postFSLabels := frameSystemGeometryLabels()
	test.That(t, postFSLabels, test.ShouldResemble, postArmLabels)
}

func TestResourcesImplementingGeometriesInFrameSystem(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// RSDK-14034: The fake camera implements a `Geometries` method. We want to assert that
	// component's geometry shows up when constructing a frame system from the robot's frame system
	// service. Such that it would be used as an obstacle for motion planning.
	cfg := config.Config{
		Components: []resource.Config{
			{
				Name:  "camera",
				API:   camera.API,
				Model: fakecamera.Model,
				Frame: &referenceframe.LinkConfig{
					ID:     "special-frame-name",
					Parent: "world",
				},
				ConvertedAttributes: &fakecamera.Config{},
			},
			{
				Name:  "gripper",
				API:   gripper.API,
				Model: fakegripper.Model,
				Frame: &referenceframe.LinkConfig{
					Parent: "world",
					Geometry: &spatialmath.GeometryConfig{
						Type: spatialmath.BoxType,
						X:    10,
						Y:    20,
						Z:    30,
					},
				},
				ConvertedAttributes: &fakegripper.Config{},
			},
		},
	}

	robot := setupLocalRobot(t, ctx, &cfg, logger.Sublogger("robot"))
	fss, err := framesystem.FromProvider(robot)
	test.That(t, err, test.ShouldBeNil)

	fs, err := framesystem.NewFromService(ctx, fss, nil)
	test.That(t, err, test.ShouldBeNil)

	frame := fs.Frame("special-frame-name_origin")
	test.That(t, frame, test.ShouldNotBeNil)

	// Cameras exercise the non-InputEnabled code paths.
	camGeomsInFrame, err := frame.Geometries([]referenceframe.Input{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, camGeomsInFrame.Geometries(), test.ShouldHaveLength, 1)

	camGeomFromFS := camGeomsInFrame.Geometries()[0]
	test.That(t, camGeomFromFS.Label(), test.ShouldEqual, "special-frame-name_origin")

	cam, err := camera.FromProvider(robot, "camera")
	test.That(t, err, test.ShouldBeNil)
	geoms, err := cam.Geometries(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, geoms, test.ShouldHaveLength, 1)

	camGeomFromCam := geoms[0]
	test.That(t, camGeomFromCam.Label(), test.ShouldEqual, "box")
	// Assert geometry identify by using `ToPoints` with the same resolution. The camera is parented
	// with no translation to the world frame. Hence we can expect the X/Y/Z points of the frame
	// system geometry to match the camera's.
	test.That(t, camGeomFromCam.ToPoints(1), test.ShouldResemble, camGeomFromFS.ToPoints(1))

	// Grippers exercise the InputEnabled code paths. Here we specifically care about the unusual
	// case where we want to make sure that a geometry declared in the frame configuration comes
	// through. When the gripper is not configured to return a useful kinematics model.
	frame = fs.Frame("gripper_origin")
	test.That(t, frame, test.ShouldNotBeNil)

	gripperGeomsInFrame, err := frame.Geometries([]referenceframe.Input{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, gripperGeomsInFrame.Geometries(), test.ShouldHaveLength, 1)

	gripperGeomFromFS := gripperGeomsInFrame.Geometries()[0]
	test.That(t, gripperGeomFromFS.Label(), test.ShouldEqual, "gripper_origin")
}

func TestObstacleModelInFrameSystem(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewInMemoryLogger(t)

	// An obstacle described by a list of geometries reaches the frame system as a zero-DoF model:
	// every geometry becomes "<component>:<label>", positioned by the component's frame, and other
	// resources can be parented to those internal frames.
	cfg := config.Config{Components: []resource.Config{
		{
			Name:  "obstacle",
			API:   generic.API,
			Model: obstacle.Model,
			Frame: &referenceframe.LinkConfig{Parent: referenceframe.World, Translation: r3.Vector{X: 1000, Y: 0, Z: 0}},
			ConvertedAttributes: &obstacle.Config{Geometries: []spatialmath.GeometryConfig{
				{Type: spatialmath.BoxType, X: 10, Y: 20, Z: 30, TranslationOffset: r3.Vector{X: 100, Y: 0, Z: 550}, Label: "box"},
				{Type: spatialmath.SphereType, R: 10, TranslationOffset: r3.Vector{X: 0, Y: 200, Z: 0}, Label: "post"},
			}},
		},
		{
			Name:                "camera",
			API:                 camera.API,
			Model:               fakecamera.Model,
			Frame:               &referenceframe.LinkConfig{Parent: "obstacle:box", Translation: r3.Vector{X: 0, Y: 0, Z: 1}},
			ConvertedAttributes: &fakecamera.Config{},
		},
		{
			// A frame config geometry on a resource that provides a model is ignored rather than
			// replacing the model's geometries.
			Name:  "cage",
			API:   generic.API,
			Model: obstacle.Model,
			Frame: &referenceframe.LinkConfig{
				Parent:   referenceframe.World,
				Geometry: &spatialmath.GeometryConfig{Type: spatialmath.BoxType, X: 1, Y: 1, Z: 1},
			},
			ConvertedAttributes: &obstacle.Config{Geometries: []spatialmath.GeometryConfig{
				{Type: spatialmath.BoxType, X: 10, Y: 10, Z: 10, TranslationOffset: r3.Vector{X: 0, Y: 0, Z: 5}, Label: "wall"},
			}},
		},
	}}

	robot := setupLocalRobot(t, ctx, &cfg, logger.Sublogger("robot"))
	fss, err := framesystem.FromProvider(robot)
	test.That(t, err, test.ShouldBeNil)
	fs, err := framesystem.NewFromService(ctx, fss, nil)
	test.That(t, err, test.ShouldBeNil)

	// The frames created from the part carry no geometry of their own.
	origin := fs.Frame("obstacle_origin")
	test.That(t, origin, test.ShouldNotBeNil)
	originGeometries, err := origin.Geometries([]referenceframe.Input{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, originGeometries.Geometries(), test.ShouldBeEmpty)

	inputs, err := fss.CurrentInputs(ctx)
	test.That(t, err, test.ShouldBeNil)
	allGeometries, err := referenceframe.FrameSystemGeometries(fs, inputs)
	test.That(t, err, test.ShouldBeNil)
	centers := map[string]r3.Vector{}
	for _, g := range allGeometries["obstacle"].Geometries() {
		centers[g.Label()] = g.Pose().Point()
	}
	test.That(t, centers, test.ShouldResemble, map[string]r3.Vector{
		"obstacle:box":  {X: 1100, Y: 0, Z: 550},
		"obstacle:post": {X: 1000, Y: 200, Z: 0},
	})

	cageOrigin := fs.Frame("cage_origin")
	test.That(t, cageOrigin, test.ShouldNotBeNil)
	cageOriginGeometries, err := cageOrigin.Geometries([]referenceframe.Input{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, cageOriginGeometries.Geometries(), test.ShouldBeEmpty)
	test.That(t, allGeometries["cage"].Geometries(), test.ShouldHaveLength, 1)
	test.That(t, allGeometries["cage"].Geometries()[0].Label(), test.ShouldEqual, "cage:wall")

	// A resource parented to one of the obstacle's internal frames resolves through it. The
	// internal frames sit at the component's origin; the geometry offsets are on the geometries.
	camPose, err := fss.GetPose(ctx, "camera", referenceframe.World, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	expectedCamPose := spatialmath.NewPoseFromPoint(r3.Vector{X: 1000, Y: 0, Z: 1})
	test.That(t, spatialmath.PoseAlmostEqual(camPose.Pose(), expectedCamPose), test.ShouldBeTrue)

	// The part, model included, serializes for remote clients.
	fsCfg, err := robot.FrameSystemConfig(ctx)
	test.That(t, err, test.ShouldBeNil)
	for _, part := range fsCfg.Parts {
		if part.FrameConfig.Name() != "obstacle" {
			continue
		}
		test.That(t, part.ModelFrame, test.ShouldNotBeNil)
		pbPart, err := part.ToProtobuf()
		test.That(t, err, test.ShouldBeNil)
		//nolint:staticcheck // SA1019: Kinematics stays until clients read KinematicModel.
		test.That(t, pbPart.Kinematics.AsMap()["links"], test.ShouldHaveLength, 2)
	}
}
