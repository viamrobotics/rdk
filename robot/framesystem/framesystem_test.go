package framesystem_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"

	_ "go.viam.com/rdk/components/arm/fake"
	_ "go.viam.com/rdk/components/gripper/fake"
	"go.viam.com/rdk/config"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/robot/framesystem"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
	rdkutils "go.viam.com/rdk/utils"
)

func TestEmptyConfigFrameService(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.Background()
	r, err := robotimpl.New(ctx, &config.Config{}, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	// Closing the robot joins its web module-server goroutines. Leaving them running
	// races the test logger against test completion.
	defer r.Close(ctx)
	fsCfg, err := r.FrameSystemConfig(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fsCfg.Parts, test.ShouldHaveLength, 0)
	fs, err := referenceframe.NewFrameSystem("test", fsCfg.Parts, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.FrameNames(), test.ShouldHaveLength, 0)
}

func TestNewFrameSystemFromConfig(t *testing.T) {
	o1 := &spatialmath.R4AA{Theta: math.Pi / 2, RZ: 1}
	o1Cfg, err := spatialmath.NewOrientationConfig(o1)
	test.That(t, err, test.ShouldBeNil)

	l1 := &referenceframe.LinkConfig{
		ID:          "frame1",
		Parent:      referenceframe.World,
		Translation: r3.Vector{X: 1, Y: 2, Z: 3},
		Orientation: o1Cfg,
		Geometry:    &spatialmath.GeometryConfig{Type: "box", X: 1, Y: 2, Z: 1},
	}
	lif1, err := l1.ParseConfig()
	test.That(t, err, test.ShouldBeNil)

	l2 := &referenceframe.LinkConfig{
		ID:          "frame2",
		Parent:      "frame1",
		Translation: r3.Vector{X: 1, Y: 2, Z: 3},
	}
	lif2, err := l2.ParseConfig()
	test.That(t, err, test.ShouldBeNil)

	parts := []*referenceframe.FrameSystemPart{
		{
			FrameConfig: lif1,
		},
		{
			FrameConfig: lif2,
		},
	}
	frameSys, err := referenceframe.NewFrameSystem("test", parts, []*referenceframe.LinkInFrame{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, frameSys, test.ShouldNotBeNil)
	frame1 := frameSys.Frame("frame1")
	frame1Origin := frameSys.Frame("frame1_origin")
	frame2 := frameSys.Frame("frame2")
	frame2Origin := frameSys.Frame("frame2_origin")

	resFrame, err := frameSys.Parent(frame2)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resFrame, test.ShouldResemble, frame2Origin)
	resFrame, err = frameSys.Parent(frame2Origin)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resFrame, test.ShouldResemble, frame1)
	resFrame, err = frameSys.Parent(frame1)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resFrame, test.ShouldResemble, frame1Origin)
	resFrame, err = frameSys.Parent(frame1Origin)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resFrame, test.ShouldResemble, frameSys.World())
}

func TestNewFrameSystemFromConfigWithTransforms(t *testing.T) {
	// use robot/impl/data/fake.json as config input
	ctx := context.Background()
	emptyIn := []referenceframe.Input{}
	zeroIn := []referenceframe.Input{0.0}
	blankPos := referenceframe.NewLinearInputs()
	blankPos.Put("pieceArm", zeroIn)
	logger := logging.NewTestLogger(t)
	cfg, err := config.Read(context.Background(), rdkutils.ResolveFile("robot/impl/data/fake.json"), logger, nil)
	test.That(t, err, test.ShouldBeNil)

	r, err := robotimpl.New(context.Background(), cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	defer r.Close(context.Background())
	fsCfg, err := r.FrameSystemConfig(ctx)
	test.That(t, err, test.ShouldBeNil)

	// use fake registrations to have a FrameSystem return
	testPose := spatialmath.NewPose(
		r3.Vector{X: 1., Y: 2., Z: 3.},
		&spatialmath.R4AA{Theta: math.Pi / 2, RX: 0., RY: 1., RZ: 0.},
	)

	additionalTransforms := []*referenceframe.LinkInFrame{
		referenceframe.NewLinkInFrame("pieceArm", testPose, "frame1", nil),
		referenceframe.NewLinkInFrame("pieceGripper", testPose, "frame2", nil),
		referenceframe.NewLinkInFrame("frame2", testPose, "frame2a", nil),
		referenceframe.NewLinkInFrame("frame2", testPose, "frame2c", nil),
		referenceframe.NewLinkInFrame(referenceframe.World, testPose, "frame3", nil),
	}

	fs, err := referenceframe.NewFrameSystem("test", fsCfg.Parts, additionalTransforms)
	test.That(t, err, test.ShouldBeNil)
	// 4 frames defined + 5 from transforms, 18 frames when including the offset,
	test.That(t, len(fs.FrameNames()), test.ShouldEqual, 18)

	// see if all frames are present and if their frames are correct
	test.That(t, fs.Frame("world"), test.ShouldNotBeNil)

	t.Log("pieceArm")
	test.That(t, fs.Frame("pieceArm"), test.ShouldNotBeNil)
	pose, err := fs.Frame("pieceArm").Transform(zeroIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{500, 0, 300}), test.ShouldBeTrue)

	t.Log("pieceArm_origin")
	test.That(t, fs.Frame("pieceArm_origin"), test.ShouldNotBeNil)
	pose, err = fs.Frame("pieceArm_origin").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{500, 500, 1000}), test.ShouldBeTrue)

	t.Log("pieceGripper")
	test.That(t, fs.Frame("pieceGripper"), test.ShouldNotBeNil)
	pose, err = fs.Frame("pieceGripper").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{}), test.ShouldBeTrue)

	t.Log("pieceGripper_origin")
	test.That(t, fs.Frame("pieceGripper_origin"), test.ShouldNotBeNil)
	pose, err = fs.Frame("pieceGripper_origin").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{}), test.ShouldBeTrue)

	t.Log("movement_sensor2")
	test.That(t, fs.Frame("movement_sensor2"), test.ShouldNotBeNil)
	pose, err = fs.Frame("movement_sensor2").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{}), test.ShouldBeTrue)

	t.Log("movement_sensor2_origin")
	test.That(t, fs.Frame("movement_sensor2_origin"), test.ShouldNotBeNil)
	pose, err = fs.Frame("movement_sensor2_origin").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{}), test.ShouldBeTrue)

	t.Log("cameraOver")
	test.That(t, fs.Frame("cameraOver"), test.ShouldNotBeNil)
	pose, err = fs.Frame("cameraOver").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{}), test.ShouldBeTrue)

	t.Log("cameraOver_origin")
	test.That(t, fs.Frame("cameraOver_origin"), test.ShouldNotBeNil)
	pose, err = fs.Frame("cameraOver_origin").Transform(emptyIn)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Point().ApproxEqual(r3.Vector{2000, 500, 1300}), test.ShouldBeTrue)

	t.Log("movement_sensor1")
	test.That(t, fs.Frame("movement_sensor1"), test.ShouldBeNil) // movement_sensor1 is not registered

	// There is a point at (1500, 500, 1300) in the world referenceframe. See if it transforms correctly in each referenceframe.
	worldPose := referenceframe.NewPoseInFrame(referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{1500, 500, 1300}))
	armPt := r3.Vector{500, 0, 0}
	tf, err := fs.Transform(blankPos, worldPose, "pieceArm")
	test.That(t, err, test.ShouldBeNil)
	transformPose, _ := tf.(*referenceframe.PoseInFrame)
	test.That(t, transformPose.Pose().Point().ApproxEqual(armPt), test.ShouldBeTrue)

	sensorPt := r3.Vector{500, 0, 0}
	tf, err = fs.Transform(blankPos, worldPose, "movement_sensor2")
	test.That(t, err, test.ShouldBeNil)
	transformPose, _ = tf.(*referenceframe.PoseInFrame)
	test.That(t, transformPose.Pose().Point().ApproxEqual(sensorPt), test.ShouldBeTrue)

	gripperPt := r3.Vector{500, 0, 0}
	tf, err = fs.Transform(blankPos, worldPose, "pieceGripper")
	test.That(t, err, test.ShouldBeNil)
	transformPose, _ = tf.(*referenceframe.PoseInFrame)
	test.That(t, transformPose.Pose().Point().ApproxEqual(gripperPt), test.ShouldBeTrue)

	cameraPt := r3.Vector{500, 0, 0}
	tf, err = fs.Transform(blankPos, worldPose, "cameraOver")
	test.That(t, err, test.ShouldBeNil)
	transformPose, _ = tf.(*referenceframe.PoseInFrame)
	test.That(t, spatialmath.R3VectorAlmostEqual(transformPose.Pose().Point(), cameraPt, 1e-8), test.ShouldBeTrue)

	// go from camera point to gripper point
	cameraPose := referenceframe.NewPoseInFrame("cameraOver", spatialmath.NewPoseFromPoint(cameraPt))
	tf, err = fs.Transform(blankPos, cameraPose, "pieceGripper")
	test.That(t, err, test.ShouldBeNil)
	transformPose, _ = tf.(*referenceframe.PoseInFrame)
	test.That(t, spatialmath.R3VectorAlmostEqual(transformPose.Pose().Point(), gripperPt, 1e-8), test.ShouldBeTrue)
}

func TestNewFrameSystemFromBadConfig(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	cfg, err := config.Read(ctx, rdkutils.ResolveFile("robot/impl/data/fake.json"), logger, nil)
	test.That(t, err, test.ShouldBeNil)
	r, err := robotimpl.New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	defer r.Close(ctx)

	testPose := spatialmath.NewPose(r3.Vector{X: 1., Y: 2., Z: 3.}, &spatialmath.R4AA{Theta: math.Pi / 2, RX: 0., RY: 1., RZ: 0.})

	t.Run("frame missing parent", func(t *testing.T) {
		transforms := []*referenceframe.LinkInFrame{
			referenceframe.NewLinkInFrame("pieceArm", testPose, "frame1", nil),
			referenceframe.NewLinkInFrame("noParent", testPose, "frame2", nil),
		}
		fsCfg, err := r.FrameSystemConfig(ctx)
		test.That(t, err, test.ShouldBeNil)
		fs, err := referenceframe.NewFrameSystem("", fsCfg.Parts, transforms)
		test.That(t, err.Error(), test.ShouldEqual,
			"Cannot construct frame system. Some parts are not linked to the world frame. Parts: [frame2]")
		test.That(t, fs, test.ShouldBeNil)
	})

	t.Run("empty string frame name", func(t *testing.T) {
		transforms := []*referenceframe.LinkInFrame{
			referenceframe.NewLinkInFrame("pieceArm", testPose, "", nil),
		}
		fsCfg, err := r.FrameSystemConfig(ctx)
		test.That(t, err, test.ShouldBeNil)
		fs, err := referenceframe.NewFrameSystem("", fsCfg.Parts, transforms)
		test.That(t, err, test.ShouldBeError, referenceframe.ErrEmptyStringFrameName)
		test.That(t, fs, test.ShouldBeNil)
	})
}

func TestNewFromServiceMustBeConnectedNonLocalService(t *testing.T) {
	ctx := context.Background()
	parts := []*referenceframe.FrameSystemPart{
		{FrameConfig: referenceframe.NewLinkInFrame(referenceframe.World, spatialmath.NewZeroPose(), "frame1", nil)},
	}
	svc := inject.NewFrameSystemService("remote-fs")
	svc.FrameSystemConfigFunc = func(ctx context.Context) (*framesystem.Config, error) {
		return &framesystem.Config{Parts: parts}, nil
	}

	fs, err := framesystem.NewFromServiceMustBeConnected(ctx, svc, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.Name(), test.ShouldEqual, "remote-fs")
	test.That(t, fs.Frame("frame1"), test.ShouldNotBeNil)

	svc.FrameSystemConfigFunc = func(ctx context.Context) (*framesystem.Config, error) {
		return nil, errors.New("no config")
	}
	_, err = framesystem.NewFromServiceMustBeConnected(ctx, svc, nil)
	test.That(t, err, test.ShouldBeError, errors.New("no config"))
}

func gantryModel(t *testing.T, withVisual bool) referenceframe.Model {
	t.Helper()
	model, err := referenceframe.ParseModelJSONFile(rdkutils.ResolveFile("referenceframe/testfiles/example_gantry.json"), "foo")
	test.That(t, err, test.ShouldBeNil)
	if withVisual {
		sm, ok := model.(*referenceframe.SimpleModel)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, sm.SetVisualGeometries("base", []spatialmath.GeometryConfig{
			{Type: spatialmath.MeshType, MeshData: []byte("visual glb"), MeshContentType: "glb"},
		}), test.ShouldBeNil)
	}
	return model
}

func TestGet3DModelsWithFallback(t *testing.T) {
	ctx := context.Background()
	own := map[string]*commonpb.Mesh{"own": {ContentType: "glb", Mesh: []byte("own glb")}}
	errBroken := errors.New("broken")

	newGripper := func(models map[string]*commonpb.Mesh, modelsErr error, withVisual bool) *inject.Gripper {
		g := inject.NewGripper("g")
		g.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
			return models, modelsErr
		}
		g.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) {
			return gantryModel(t, withVisual), nil
		}
		return g
	}

	t.Run("own models win over visual meshes", func(t *testing.T) {
		models, err := framesystem.Get3DModelsWithFallback(ctx, newGripper(own, nil, true), nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, models, test.ShouldResemble, own)
	})

	t.Run("extra is passed through", func(t *testing.T) {
		g := newGripper(own, nil, false)
		var gotExtra map[string]interface{}
		g.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
			gotExtra = extra
			return own, nil
		}
		_, err := framesystem.Get3DModelsWithFallback(ctx, g, map[string]interface{}{"foo": "bar"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, gotExtra, test.ShouldResemble, map[string]interface{}{"foo": "bar"})
	})

	t.Run("unimplemented falls back to visual meshes", func(t *testing.T) {
		models, err := framesystem.Get3DModelsWithFallback(ctx, newGripper(nil, rdkgrpc.UnimplementedError, true), nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, models, test.ShouldHaveLength, 1)
		test.That(t, string(models["base"].GetMesh()), test.ShouldEqual, "visual glb")
	})

	t.Run("no models of its own falls back to visual meshes", func(t *testing.T) {
		models, err := framesystem.Get3DModelsWithFallback(ctx, newGripper(nil, nil, true), nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(models["base"].GetMesh()), test.ShouldEqual, "visual glb")
	})

	t.Run("other errors are returned as is", func(t *testing.T) {
		_, err := framesystem.Get3DModelsWithFallback(ctx, newGripper(nil, errBroken, true), nil)
		test.That(t, err, test.ShouldBeError, errBroken)
	})

	t.Run("unimplemented with no visual meshes is returned", func(t *testing.T) {
		_, err := framesystem.Get3DModelsWithFallback(ctx, newGripper(nil, rdkgrpc.UnimplementedError, false), nil)
		test.That(t, rdkgrpc.IsUnimplementedError(err), test.ShouldBeTrue)
	})

	t.Run("kinematics failure does not mask the answer", func(t *testing.T) {
		g := newGripper(nil, nil, false)
		g.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) { return nil, errBroken }
		models, err := framesystem.Get3DModelsWithFallback(ctx, g, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, models, test.ShouldBeEmpty)
	})

	t.Run("a resource with neither models nor kinematics gets an empty result", func(t *testing.T) {
		models, err := framesystem.Get3DModelsWithFallback(ctx, inject.NewSensor("s"), nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, models, test.ShouldBeEmpty)
	})
}
