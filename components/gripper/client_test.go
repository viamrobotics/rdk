package gripper_test

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/components/gripper"
	viamgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/inject"
)

const (
	testGripperName    = "gripper1"
	testGripperName2   = "gripper2"
	failGripperName    = "gripper3"
	missingGripperName = "gripper4"
)

func TestClient(t *testing.T) {
	logger := logging.NewTestLogger(t)
	//nolint: noctx
	listener1, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)
	rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
	test.That(t, err, test.ShouldBeNil)

	var gripperOpen string
	var extraOptions map[string]interface{}
	expectedGeometries := []spatialmath.Geometry{
		spatialmath.NewPoint(r3.Vector{X: 1, Y: 2, Z: 3}, "pt1"),
		spatialmath.NewPoint(r3.Vector{X: 4, Y: 5, Z: 6}, "pt2"),
	}

	grabbed1 := true
	injectGripper := &inject.Gripper{}
	injectGripper.OpenFunc = func(ctx context.Context, extra map[string]interface{}) error {
		extraOptions = extra
		gripperOpen = testGripperName
		return nil
	}
	injectGripper.GrabFunc = func(ctx context.Context, extra map[string]interface{}) (bool, error) {
		extraOptions = extra
		return grabbed1, nil
	}
	injectGripper.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		extraOptions = extra
		return nil
	}
	injectGripper.GeometriesFunc = func(ctx context.Context) ([]spatialmath.Geometry, error) {
		return expectedGeometries, nil
	}
	injectGripper.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) {
		return nil, errors.New("kinematics unimplmented")
	}

	injectGripper2 := &inject.Gripper{}
	injectGripper2.OpenFunc = func(ctx context.Context, extra map[string]interface{}) error {
		gripperOpen = failGripperName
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

	gripperSvc, err := resource.NewAPIResourceCollection(
		gripper.API,
		map[resource.Name]gripper.Gripper{gripper.Named(testGripperName): injectGripper, gripper.Named(failGripperName): injectGripper2},
	)
	test.That(t, err, test.ShouldBeNil)
	resourceAPI, ok, err := resource.LookupAPIRegistration[gripper.Gripper](gripper.API)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, resourceAPI.RegisterRPCService(context.Background(), rpcServer, gripperSvc, logger), test.ShouldBeNil)

	injectGripper.DoFunc = testutils.EchoFunc

	go rpcServer.Serve(listener1)
	defer rpcServer.Stop()

	// failing
	t.Run("Failing client", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := viamgrpc.Dial(cancelCtx, listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err, test.ShouldBeError, context.Canceled)
	})

	// working
	t.Run("gripper client 1", func(t *testing.T) {
		conn, err := viamgrpc.Dial(context.Background(), listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		gripper1Client, err := gripper.NewClientFromConn(context.Background(), conn, "", gripper.Named(testGripperName), logger)
		test.That(t, err, test.ShouldBeNil)

		resp, err := gripper1Client.DoCommand(context.Background(), testutils.TestCommand)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp["command"], test.ShouldEqual, testutils.TestCommand["command"])
		test.That(t, resp["data"], test.ShouldEqual, testutils.TestCommand["data"])

		extra := map[string]interface{}{"foo": "Open"}
		err = gripper1Client.Open(context.Background(), extra)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, extraOptions, test.ShouldResemble, extra)
		test.That(t, gripperOpen, test.ShouldEqual, testGripperName)

		extra = map[string]interface{}{"foo": "Grab"}
		grabbed, err := gripper1Client.Grab(context.Background(), extra)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, extraOptions, test.ShouldResemble, extra)
		test.That(t, grabbed, test.ShouldEqual, grabbed1)

		extra = map[string]interface{}{"foo": "Stop"}
		test.That(t, gripper1Client.Stop(context.Background(), extra), test.ShouldBeNil)
		test.That(t, extraOptions, test.ShouldResemble, extra)

		extra = map[string]interface{}{"foo": "Geometries"}
		geometries, err := gripper1Client.Geometries(context.Background(), extra)
		test.That(t, err, test.ShouldBeNil)
		for i, geometry := range geometries {
			test.That(t, spatialmath.GeometriesAlmostEqual(expectedGeometries[i], geometry), test.ShouldBeTrue)
		}

		m, err := gripper1Client.Kinematics(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, m, test.ShouldNotBeNil)
		gsInFrame, err := m.Geometries(make([]referenceframe.Input, len(m.DoF())))
		test.That(t, err, test.ShouldBeNil)
		for i, geometry := range gsInFrame.Geometries() {
			test.That(t, spatialmath.GeometriesAlmostEqual(expectedGeometries[i], geometry), test.ShouldBeTrue)
		}

		expectedInputs := []referenceframe.Input{0.5, 1.5}
		injectGripper.CurrentInputsFunc = func(ctx context.Context) ([]referenceframe.Input, error) {
			return expectedInputs, nil
		}
		inputs, err := gripper1Client.CurrentInputs(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, inputs, test.ShouldResemble, expectedInputs)

		var receivedInputs [][]referenceframe.Input
		injectGripper.GoToInputsFunc = func(ctx context.Context, inputSteps ...[]referenceframe.Input) error {
			receivedInputs = append(receivedInputs, inputSteps...)
			return nil
		}
		err = gripper1Client.GoToInputs(context.Background(),
			[]referenceframe.Input{2.0, 3.0},
			[]referenceframe.Input{4.0, 5.0},
		)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, receivedInputs, test.ShouldResemble, [][]referenceframe.Input{
			{2.0, 3.0},
			{4.0, 5.0},
		})

		// Status - default empty status
		statusResult, err := gripper1Client.Status(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, statusResult, test.ShouldBeEmpty)

		// Status - custom status
		expectedStatus := map[string]interface{}{"key": "value", "count": float64(42)}
		injectGripper.StatusFunc = func(ctx context.Context) (map[string]interface{}, error) {
			return expectedStatus, nil
		}
		statusResult, err = gripper1Client.Status(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, statusResult, test.ShouldResemble, expectedStatus)
		injectGripper.StatusFunc = nil

		test.That(t, gripper1Client.Close(context.Background()), test.ShouldBeNil)

		test.That(t, conn.Close(), test.ShouldBeNil)
	})

	t.Run("gripper client Get3DModels", func(t *testing.T) {
		conn, err := viamgrpc.Dial(context.Background(), listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		client, err := gripper.NewClientFromConn(context.Background(), conn, "", gripper.Named(testGripperName), logger)
		test.That(t, err, test.ShouldBeNil)
		modeled, ok := client.(resource.Modeled3D)
		test.That(t, ok, test.ShouldBeTrue)
		t.Cleanup(func() { injectGripper.Get3DModelsFunc = nil })

		var gotExtra map[string]interface{}
		injectGripper.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
			gotExtra = extra
			return map[string]*commonpb.Mesh{"part": {ContentType: "glb", Mesh: []byte("part glb")}}, nil
		}
		models, err := modeled.Get3DModels(context.Background(), map[string]interface{}{"foo": "bar"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, models, test.ShouldHaveLength, 1)
		test.That(t, models["part"].GetContentType(), test.ShouldEqual, "glb")
		test.That(t, string(models["part"].GetMesh()), test.ShouldEqual, "part glb")
		test.That(t, gotExtra, test.ShouldResemble, map[string]interface{}{"foo": "bar"})

		errModelsFailed := errors.New("can't get 3d models")
		injectGripper.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
			return nil, errModelsFailed
		}
		_, err = modeled.Get3DModels(context.Background(), nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errModelsFailed.Error())

		// an Unimplemented answer, as from a module built against an older RDK, reaches the caller as such
		injectGripper.Get3DModelsFunc = nil
		_, err = modeled.Get3DModels(context.Background(), nil)
		test.That(t, viamgrpc.IsUnimplementedError(err), test.ShouldBeTrue)

		test.That(t, client.Close(context.Background()), test.ShouldBeNil)
		test.That(t, conn.Close(), test.ShouldBeNil)
	})

	t.Run("gripper client 2", func(t *testing.T) {
		conn, err := viamgrpc.Dial(context.Background(), listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		client2, err := resourceAPI.RPCClient(context.Background(), conn, "", gripper.Named(failGripperName), logger)
		test.That(t, err, test.ShouldBeNil)

		extra := map[string]interface{}{}
		err = client2.Open(context.Background(), extra)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errCantOpen.Error())
		test.That(t, gripperOpen, test.ShouldEqual, failGripperName)

		grabbed, err := client2.Grab(context.Background(), extra)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errCantGrab.Error())
		test.That(t, grabbed, test.ShouldEqual, false)

		err = client2.Stop(context.Background(), extra)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errStopUnimplemented.Error())

		geometries, err := client2.Geometries(context.Background(), extra)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, geometries, test.ShouldBeEmpty)

		test.That(t, client2.Close(context.Background()), test.ShouldBeNil)
		test.That(t, conn.Close(), test.ShouldBeNil)
	})
}
