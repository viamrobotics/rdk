package gripper_test

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/geo/r3"
	pbcommon "go.viam.com/api/common/v1"
	pb "go.viam.com/api/component/gripper/v1"
	"go.viam.com/test"
	"go.viam.com/utils/protoutils"

	"go.viam.com/rdk/components/gripper"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
)

var (
	errCantOpen          = errors.New("can't open")
	errCantGrab          = errors.New("can't grab")
	errStopUnimplemented = errors.New("stop unimplemented")
	errGripperNotFound   = errors.New("not found")
	errGetStatusFailed   = errors.New("can't get status")
)

func newServer(logger logging.Logger) (pb.GripperServiceServer, *inject.Gripper, *inject.Gripper, error) {
	injectGripper := &inject.Gripper{}
	injectGripper2 := &inject.Gripper{}
	grippers := map[resource.Name]gripper.Gripper{
		gripper.Named(testGripperName):  injectGripper,
		gripper.Named(testGripperName2): injectGripper2,
	}
	gripperSvc, err := resource.NewAPIResourceCollection(gripper.API, grippers)
	if err != nil {
		return nil, nil, nil, err
	}
	return gripper.NewRPCServiceServer(gripperSvc, logger).(pb.GripperServiceServer), injectGripper, injectGripper2, nil
}

func TestServer(t *testing.T) {
	gripperServer, injectGripper, injectGripper2, err := newServer(logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)

	var gripperOpen string
	var extraOptions map[string]interface{}

	success1 := true
	injectGripper.OpenFunc = func(ctx context.Context, extra map[string]interface{}) error {
		extraOptions = extra
		gripperOpen = testGripperName
		return nil
	}
	injectGripper.GrabFunc = func(ctx context.Context, extra map[string]interface{}) (bool, error) {
		extraOptions = extra
		return success1, nil
	}
	injectGripper.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		extraOptions = extra
		return nil
	}
	injectGripper.GeometriesFunc = func(ctx context.Context) ([]spatialmath.Geometry, error) {
		box, err := spatialmath.NewBox(
			spatialmath.NewPose(r3.Vector{X: 0, Y: 0, Z: 0}, spatialmath.NewZeroPose().Orientation()),
			r3.Vector{},
			testGripperName,
		)
		return []spatialmath.Geometry{box}, err
	}

	injectGripper2.OpenFunc = func(ctx context.Context, extra map[string]interface{}) error {
		gripperOpen = testGripperName2
		return errCantOpen
	}
	injectGripper2.GrabFunc = func(ctx context.Context, extra map[string]interface{}) (bool, error) {
		return false, errCantGrab
	}
	injectGripper2.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		return errStopUnimplemented
	}
	injectGripper2.GeometriesFunc = func(ctx context.Context) ([]spatialmath.Geometry, error) {
		return nil, nil
	}

	t.Run("open", func(t *testing.T) {
		_, err := gripperServer.Open(context.Background(), &pb.OpenRequest{Name: missingGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())

		extra := map[string]interface{}{"foo": "Open"}
		ext, err := protoutils.StructToStructPb(extra)
		test.That(t, err, test.ShouldBeNil)
		_, err = gripperServer.Open(context.Background(), &pb.OpenRequest{Name: testGripperName, Extra: ext})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, gripperOpen, test.ShouldEqual, testGripperName)
		test.That(t, extraOptions, test.ShouldResemble, extra)

		_, err = gripperServer.Open(context.Background(), &pb.OpenRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errCantOpen.Error())
		test.That(t, gripperOpen, test.ShouldEqual, testGripperName2)
	})

	t.Run("grab", func(t *testing.T) {
		_, err := gripperServer.Grab(context.Background(), &pb.GrabRequest{Name: missingGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())

		extra := map[string]interface{}{"foo": "Grab"}
		ext, err := protoutils.StructToStructPb(extra)
		test.That(t, err, test.ShouldBeNil)
		resp, err := gripperServer.Grab(context.Background(), &pb.GrabRequest{Name: testGripperName, Extra: ext})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.Success, test.ShouldEqual, success1)
		test.That(t, extraOptions, test.ShouldResemble, extra)

		resp, err = gripperServer.Grab(context.Background(), &pb.GrabRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errCantGrab.Error())
		test.That(t, resp, test.ShouldBeNil)
	})

	t.Run("stop", func(t *testing.T) {
		_, err = gripperServer.Stop(context.Background(), &pb.StopRequest{Name: missingGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())

		extra := map[string]interface{}{"foo": "Stop"}
		ext, err := protoutils.StructToStructPb(extra)
		test.That(t, err, test.ShouldBeNil)
		_, err = gripperServer.Stop(context.Background(), &pb.StopRequest{Name: testGripperName, Extra: ext})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, extraOptions, test.ShouldResemble, extra)

		_, err = gripperServer.Stop(context.Background(), &pb.StopRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err, test.ShouldBeError, errStopUnimplemented)
	})

	t.Run("geometries", func(t *testing.T) {
		_, err = gripperServer.GetGeometries(context.Background(), &pbcommon.GetGeometriesRequest{Name: testGripperName})
		test.That(t, err, test.ShouldBeNil)

		// nil geometries should produce an empty response, not an error
		resp, err := gripperServer.GetGeometries(context.Background(), &pbcommon.GetGeometriesRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp, test.ShouldResemble, &pbcommon.GetGeometriesResponse{})

		// a gripper without Geometries still answers from its model and inputs
		prevGeometries := injectGripper2.GeometriesFunc
		t.Cleanup(func() {
			injectGripper2.GeometriesFunc = prevGeometries
			injectGripper2.KinematicsFunc = nil
			injectGripper2.CurrentInputsFunc = nil
		})
		injectGripper2.GeometriesFunc = func(ctx context.Context) ([]spatialmath.Geometry, error) {
			return nil, rdkgrpc.UnimplementedError
		}
		injectGripper2.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) {
			box, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{X: 1, Y: 2, Z: 3}), r3.Vector{X: 1, Y: 1, Z: 1}, "jaw")
			if err != nil {
				return nil, err
			}
			return gripper.MakeModel(testGripperName2, []spatialmath.Geometry{box})
		}
		injectGripper2.CurrentInputsFunc = func(ctx context.Context) ([]referenceframe.Input, error) {
			return []referenceframe.Input{}, nil
		}
		resp, err = gripperServer.GetGeometries(context.Background(), &pbcommon.GetGeometriesRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetGeometries(), test.ShouldHaveLength, 1)
		test.That(t, resp.GetGeometries()[0].GetCenter().GetX(), test.ShouldEqual, 1)
		test.That(t, resp.GetGeometries()[0].GetLabel(), test.ShouldEqual, testGripperName2+":jaw")

		// any other error from Geometries comes back as is
		errBroken := errors.New("broken")
		injectGripper2.GeometriesFunc = func(ctx context.Context) ([]spatialmath.Geometry, error) {
			return nil, errBroken
		}
		_, err = gripperServer.GetGeometries(context.Background(), &pbcommon.GetGeometriesRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldBeError, errBroken)
	})

	t.Run("Get3DModels", func(t *testing.T) {
		t.Cleanup(func() {
			injectGripper.Get3DModelsFunc = nil
			injectGripper2.Get3DModelsFunc = nil
		})
		var gotExtra map[string]interface{}
		injectGripper.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*pbcommon.Mesh, error) {
			gotExtra = extra
			return map[string]*pbcommon.Mesh{"finger": {ContentType: "glb", Mesh: []byte("finger glb")}}, nil
		}
		ext, err := protoutils.StructToStructPb(map[string]interface{}{"foo": "bar"})
		test.That(t, err, test.ShouldBeNil)
		resp, err := gripperServer.Get3DModels(context.Background(), &pbcommon.Get3DModelsRequest{Name: testGripperName, Extra: ext})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetModels(), test.ShouldHaveLength, 1)
		test.That(t, string(resp.GetModels()["finger"].GetMesh()), test.ShouldEqual, "finger glb")
		test.That(t, gotExtra, test.ShouldResemble, map[string]interface{}{"foo": "bar"})

		errModelsFailed := errors.New("can't get 3d models")
		injectGripper2.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*pbcommon.Mesh, error) {
			return nil, errModelsFailed
		}
		_, err = gripperServer.Get3DModels(context.Background(), &pbcommon.Get3DModelsRequest{Name: testGripperName2})
		test.That(t, err, test.ShouldBeError, errModelsFailed)

		_, err = gripperServer.Get3DModels(context.Background(), &pbcommon.Get3DModelsRequest{Name: missingGripperName})
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())

		// with no models of its own the gripper answers Unimplemented, unless its model carries visual meshes
		t.Cleanup(func() { injectGripper.KinematicsFunc = nil })
		jawModel := func(withVisual bool) (referenceframe.Model, error) {
			box, err := spatialmath.NewBox(spatialmath.NewZeroPose(), r3.Vector{X: 1, Y: 1, Z: 1}, "jaw")
			if err != nil {
				return nil, err
			}
			model, err := gripper.MakeModel(testGripperName, []spatialmath.Geometry{box})
			if err != nil || !withVisual {
				return model, err
			}
			sm, ok := model.(*referenceframe.SimpleModel)
			test.That(t, ok, test.ShouldBeTrue)
			return sm, sm.SetVisualGeometries("jaw", []spatialmath.GeometryConfig{
				{Type: spatialmath.MeshType, MeshData: []byte("visual glb"), MeshContentType: "glb"},
			})
		}
		injectGripper.Get3DModelsFunc = nil
		injectGripper.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) { return jawModel(false) }
		_, err = gripperServer.Get3DModels(context.Background(), &pbcommon.Get3DModelsRequest{Name: testGripperName})
		test.That(t, rdkgrpc.IsUnimplementedError(err), test.ShouldBeTrue)

		injectGripper.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) { return jawModel(true) }
		resp, err = gripperServer.Get3DModels(context.Background(), &pbcommon.Get3DModelsRequest{Name: testGripperName})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetModels(), test.ShouldHaveLength, 1)
		test.That(t, string(resp.GetModels()["jaw"].GetMesh()), test.ShouldEqual, "visual glb")
	})

	t.Run("GetCurrentInputs", func(t *testing.T) {
		expectedInputs := []referenceframe.Input{1.5, 2.5}
		injectGripper.CurrentInputsFunc = func(ctx context.Context) ([]referenceframe.Input, error) {
			return expectedInputs, nil
		}
		resp, err := gripperServer.GetCurrentInputs(context.Background(), &pb.GetCurrentInputsRequest{Name: testGripperName})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.Values, test.ShouldResemble, []float64{1.5, 2.5})

		_, err = gripperServer.GetCurrentInputs(context.Background(), &pb.GetCurrentInputsRequest{Name: missingGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())
	})

	t.Run("GoToInputs", func(t *testing.T) {
		var receivedInputs [][]referenceframe.Input
		injectGripper.GoToInputsFunc = func(ctx context.Context, inputSteps ...[]referenceframe.Input) error {
			receivedInputs = inputSteps
			return nil
		}
		_, err := gripperServer.GoToInputs(context.Background(), &pb.GoToInputsRequest{
			Name:   testGripperName,
			Values: []float64{3.5, 4.5},
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, receivedInputs, test.ShouldResemble, [][]referenceframe.Input{{3.5, 4.5}})

		_, err = gripperServer.GoToInputs(context.Background(), &pb.GoToInputsRequest{Name: missingGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())
	})

	t.Run("GetStatus", func(t *testing.T) {
		_, err := gripperServer.GetStatus(context.Background(), &pbcommon.GetStatusRequest{Name: missingGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGripperNotFound.Error())

		resp, err := gripperServer.GetStatus(context.Background(), &pbcommon.GetStatusRequest{Name: testGripperName})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.Result.AsMap(), test.ShouldBeEmpty)

		expectedStatus := map[string]interface{}{"key": "value", "count": float64(42)}
		injectGripper.StatusFunc = func(ctx context.Context) (map[string]interface{}, error) {
			return expectedStatus, nil
		}
		resp, err = gripperServer.GetStatus(context.Background(), &pbcommon.GetStatusRequest{Name: testGripperName})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.Result.AsMap(), test.ShouldResemble, expectedStatus)

		injectGripper.StatusFunc = func(ctx context.Context) (map[string]interface{}, error) {
			return nil, errGetStatusFailed
		}
		_, err = gripperServer.GetStatus(context.Background(), &pbcommon.GetStatusRequest{Name: testGripperName})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errGetStatusFailed.Error())
		injectGripper.StatusFunc = nil
	})
}
