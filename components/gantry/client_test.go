package gantry_test

import (
	"context"
	"errors"
	"net"
	"testing"

	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/components/gantry"
	viamgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/inject"
)

func TestClient(t *testing.T) {
	logger := logging.NewTestLogger(t)
	//nolint: noctx
	listener1, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)
	rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
	test.That(t, err, test.ShouldBeNil)

	var gantryPos []float64
	var gantrySpeed []float64

	pos1 := []float64{1.0, 2.0, 3.0}
	len1 := []float64{2.0, 3.0, 4.0}
	var extra1 map[string]interface{}
	injectGantry := &inject.Gantry{}
	injectGantry.PositionFunc = func(ctx context.Context, extra map[string]interface{}) ([]float64, error) {
		extra1 = extra
		return pos1, nil
	}
	injectGantry.MoveToPositionFunc = func(ctx context.Context, pos, speed []float64, extra map[string]interface{}) error {
		gantryPos = pos
		gantrySpeed = speed
		extra1 = extra
		return nil
	}
	injectGantry.LengthsFunc = func(ctx context.Context, extra map[string]interface{}) ([]float64, error) {
		extra1 = extra
		return len1, nil
	}
	injectGantry.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		extra1 = extra
		return errStopFailed
	}
	injectGantry.HomeFunc = func(ctx context.Context, extra map[string]interface{}) (bool, error) {
		extra1 = extra
		return true, nil
	}
	injectGantry.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) {
		return nil, errKinematicsUnimplemented
	}

	pos2 := []float64{4.0, 5.0, 6.0}
	speed2 := []float64{100.0, 80.0, 120.0}
	len2 := []float64{5.0, 6.0, 7.0}
	var extra2 map[string]interface{}
	injectGantry2 := &inject.Gantry{}
	injectGantry2.PositionFunc = func(ctx context.Context, extra map[string]interface{}) ([]float64, error) {
		extra2 = extra
		return pos2, nil
	}
	injectGantry2.MoveToPositionFunc = func(ctx context.Context, pos, speed []float64, extra map[string]interface{}) error {
		gantryPos = pos
		gantrySpeed = speed
		extra2 = extra
		return nil
	}
	injectGantry2.LengthsFunc = func(ctx context.Context, extra map[string]interface{}) ([]float64, error) {
		extra2 = extra
		return len2, nil
	}
	injectGantry2.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		extra2 = extra
		return nil
	}
	injectGantry2.HomeFunc = func(ctx context.Context, extra map[string]interface{}) (bool, error) {
		extra2 = extra
		return false, errHomingFailed
	}
	injectGantry2.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) {
		return nil, errKinematicsUnimplemented
	}

	gantrySvc, err := resource.NewAPIResourceCollection(
		gantry.API,
		(map[resource.Name]gantry.Gantry{gantry.Named(testGantryName): injectGantry, gantry.Named(testGantryName2): injectGantry2}),
	)
	test.That(t, err, test.ShouldBeNil)
	resourceAPI, ok, err := resource.LookupAPIRegistration[gantry.Gantry](gantry.API)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, resourceAPI.RegisterRPCService(context.Background(), rpcServer, gantrySvc, logger), test.ShouldBeNil)

	injectGantry.DoFunc = testutils.EchoFunc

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
	t.Run("gantry client 1", func(t *testing.T) {
		conn, err := viamgrpc.Dial(context.Background(), listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		gantry1Client, err := gantry.NewClientFromConn(context.Background(), conn, "", gantry.Named(testGantryName), logger)
		test.That(t, err, test.ShouldBeNil)

		// DoCommand
		resp, err := gantry1Client.DoCommand(context.Background(), testutils.TestCommand)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp["command"], test.ShouldEqual, testutils.TestCommand["command"])
		test.That(t, resp["data"], test.ShouldEqual, testutils.TestCommand["data"])

		pos, err := gantry1Client.Position(context.Background(), map[string]interface{}{"foo": 123, "bar": "234"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, pos, test.ShouldResemble, pos1)
		test.That(t, extra1, test.ShouldResemble, map[string]interface{}{"foo": 123., "bar": "234"})

		err = gantry1Client.MoveToPosition(context.Background(), pos2, speed2, map[string]interface{}{"foo": 234, "bar": "345"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, gantryPos, test.ShouldResemble, pos2)
		test.That(t, gantrySpeed, test.ShouldResemble, speed2)
		test.That(t, extra1, test.ShouldResemble, map[string]interface{}{"foo": 234., "bar": "345"})

		lens, err := gantry1Client.Lengths(context.Background(), map[string]interface{}{"foo": 345, "bar": "456"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, lens, test.ShouldResemble, len1)
		test.That(t, extra1, test.ShouldResemble, map[string]interface{}{"foo": 345., "bar": "456"})

		homed, err := gantry1Client.Home(context.Background(), map[string]interface{}{"foo": 345, "bar": "456"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, homed, test.ShouldBeTrue)
		test.That(t, extra1, test.ShouldResemble, map[string]interface{}{"foo": 345., "bar": "456"})

		err = gantry1Client.Stop(context.Background(), map[string]interface{}{"foo": 456, "bar": "567"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errStopFailed.Error())
		test.That(t, extra1, test.ShouldResemble, map[string]interface{}{"foo": 456., "bar": "567"})

		// Status - default empty status
		statusResult, err := gantry1Client.Status(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, statusResult, test.ShouldBeEmpty)

		// Status - custom status
		expectedStatus := map[string]interface{}{"key": "value", "count": float64(42)}
		injectGantry.StatusFunc = func(ctx context.Context) (map[string]interface{}, error) {
			return expectedStatus, nil
		}
		statusResult, err = gantry1Client.Status(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, statusResult, test.ShouldResemble, expectedStatus)
		injectGantry.StatusFunc = nil

		test.That(t, gantry1Client.Close(context.Background()), test.ShouldBeNil)
		test.That(t, conn.Close(), test.ShouldBeNil)
	})

	t.Run("gantry client Get3DModels", func(t *testing.T) {
		conn, err := viamgrpc.Dial(context.Background(), listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		client, err := gantry.NewClientFromConn(context.Background(), conn, "", gantry.Named(testGantryName), logger)
		test.That(t, err, test.ShouldBeNil)
		modeled, ok := client.(resource.Modeled3D)
		test.That(t, ok, test.ShouldBeTrue)
		t.Cleanup(func() { injectGantry.Get3DModelsFunc = nil })

		var gotExtra map[string]interface{}
		injectGantry.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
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
		injectGantry.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
			return nil, errModelsFailed
		}
		_, err = modeled.Get3DModels(context.Background(), nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errModelsFailed.Error())

		// an Unimplemented answer, as from a module built against an older RDK, reaches the caller as such
		injectGantry.Get3DModelsFunc = nil
		_, err = modeled.Get3DModels(context.Background(), nil)
		test.That(t, viamgrpc.IsUnimplementedError(err), test.ShouldBeTrue)

		test.That(t, client.Close(context.Background()), test.ShouldBeNil)
		test.That(t, conn.Close(), test.ShouldBeNil)
	})

	t.Run("gantry client 2", func(t *testing.T) {
		conn, err := viamgrpc.Dial(context.Background(), listener1.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		client2, err := resourceAPI.RPCClient(context.Background(), conn, "", gantry.Named(testGantryName2), logger)
		test.That(t, err, test.ShouldBeNil)

		pos, err := client2.Position(context.Background(), map[string]interface{}{"foo": "123", "bar": 234})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, pos, test.ShouldResemble, pos2)
		test.That(t, extra2, test.ShouldResemble, map[string]interface{}{"foo": "123", "bar": 234.})

		homed, err := client2.Home(context.Background(), map[string]interface{}{"foo": 345, "bar": "456"})
		test.That(t, err.Error(), test.ShouldContainSubstring, errHomingFailed.Error())
		test.That(t, homed, test.ShouldBeFalse)
		test.That(t, extra2, test.ShouldResemble, map[string]interface{}{"foo": 345., "bar": "456"})

		err = client2.Stop(context.Background(), map[string]interface{}{"foo": "234", "bar": 345})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, extra2, test.ShouldResemble, map[string]interface{}{"foo": "234", "bar": 345.})

		test.That(t, conn.Close(), test.ShouldBeNil)
	})
}
