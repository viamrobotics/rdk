package generic_test

import (
	"context"
	"errors"
	"net"
	"testing"

	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/component/generic/v1"
	"go.viam.com/test"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/components/generic"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
)

func TestGet3DModels(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	own := map[string]*commonpb.Mesh{"own": {ContentType: "glb", Mesh: []byte("own glb")}}
	errBroken := errors.New("broken")

	var gotExtra map[string]interface{}
	modeled := inject.NewGenericComponent("modeled")
	modeled.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
		gotExtra = extra
		return own, nil
	}
	broken := inject.NewGenericComponent("broken")
	broken.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
		return nil, errBroken
	}
	unmodeled := inject.NewGenericComponent("unmodeled")

	coll, err := resource.NewAPIResourceCollection(generic.API, map[resource.Name]resource.Resource{
		modeled.Name(): modeled, broken.Name(): broken, unmodeled.Name(): unmodeled,
	})
	test.That(t, err, test.ShouldBeNil)

	t.Run("server", func(t *testing.T) {
		server := generic.NewRPCServiceServer(coll, logger).(pb.GenericServiceServer)

		ext, err := protoutils.StructToStructPb(map[string]interface{}{"foo": "bar"})
		test.That(t, err, test.ShouldBeNil)
		resp, err := server.Get3DModels(ctx, &commonpb.Get3DModelsRequest{Name: "modeled", Extra: ext})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(resp.GetModels()["own"].GetMesh()), test.ShouldEqual, "own glb")
		test.That(t, gotExtra, test.ShouldResemble, map[string]interface{}{"foo": "bar"})

		_, err = server.Get3DModels(ctx, &commonpb.Get3DModelsRequest{Name: "broken"})
		test.That(t, err, test.ShouldBeError, errBroken)

		_, err = server.Get3DModels(ctx, &commonpb.Get3DModelsRequest{Name: "unmodeled"})
		test.That(t, rdkgrpc.IsUnimplementedError(err), test.ShouldBeTrue)

		_, err = server.Get3DModels(ctx, &commonpb.Get3DModelsRequest{Name: "missing"})
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("client", func(t *testing.T) {
		//nolint: noctx
		listener, err := net.Listen("tcp", "localhost:0")
		test.That(t, err, test.ShouldBeNil)
		rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
		test.That(t, err, test.ShouldBeNil)
		resourceAPI, ok, err := resource.LookupAPIRegistration[resource.Resource](generic.API)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, resourceAPI.RegisterRPCService(ctx, rpcServer, coll, logger), test.ShouldBeNil)
		go rpcServer.Serve(listener)
		defer rpcServer.Stop()

		conn, err := rdkgrpc.Dial(ctx, listener.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		defer conn.Close()

		newClient := func(name string) resource.Modeled3D {
			client, err := generic.NewClientFromConn(ctx, conn, "", generic.Named(name), logger)
			test.That(t, err, test.ShouldBeNil)
			t.Cleanup(func() { test.That(t, client.Close(ctx), test.ShouldBeNil) })
			modeled, ok := client.(resource.Modeled3D)
			test.That(t, ok, test.ShouldBeTrue)
			return modeled
		}

		gotExtra = nil
		models, err := newClient("modeled").Get3DModels(ctx, map[string]interface{}{"foo": "bar"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, models, test.ShouldHaveLength, 1)
		test.That(t, models["own"].GetContentType(), test.ShouldEqual, "glb")
		test.That(t, string(models["own"].GetMesh()), test.ShouldEqual, "own glb")
		test.That(t, gotExtra, test.ShouldResemble, map[string]interface{}{"foo": "bar"})

		_, err = newClient("broken").Get3DModels(ctx, nil)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, errBroken.Error())

		// an Unimplemented answer, as from an older module, reaches the caller as such
		_, err = newClient("unmodeled").Get3DModels(ctx, nil)
		test.That(t, rdkgrpc.IsUnimplementedError(err), test.ShouldBeTrue)
	})
}
