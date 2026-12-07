package gantry_test

import (
	"context"
	"errors"
	"net"
	"testing"

	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/component/gantry/v1"
	"go.viam.com/test"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/components/gantry"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
	rdkutils "go.viam.com/rdk/utils"
)

func modelWithVisual(t *testing.T) referenceframe.Model {
	t.Helper()
	model, err := referenceframe.ParseModelJSONFile(rdkutils.ResolveFile("referenceframe/testfiles/example_gantry.json"), "foo")
	test.That(t, err, test.ShouldBeNil)
	sm, ok := model.(*referenceframe.SimpleModel)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, sm.SetVisualGeometries("base", []spatialmath.GeometryConfig{
		{Type: spatialmath.MeshType, MeshData: []byte("visual glb"), MeshContentType: "glb"},
	}), test.ShouldBeNil)
	return sm
}

func TestGet3DModels(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	own := map[string]*commonpb.Mesh{"own": {ContentType: "glb", Mesh: []byte("own glb")}}
	errBroken := errors.New("broken")

	var gotExtra map[string]interface{}
	modeled := inject.NewGantry("modeled")
	modeled.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
		gotExtra = extra
		return own, nil
	}
	broken := inject.NewGantry("broken")
	broken.Get3DModelsFunc = func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
		return nil, errBroken
	}
	unmodeled := inject.NewGantry("unmodeled")
	noKinematics := func(ctx context.Context) (referenceframe.Model, error) { return nil, errBroken }
	modeled.KinematicsFunc = noKinematics
	broken.KinematicsFunc = noKinematics
	unmodeled.KinematicsFunc = noKinematics
	visual := inject.NewGantry("visual")
	visual.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) { return modelWithVisual(t), nil }

	coll, err := resource.NewAPIResourceCollection(gantry.API, map[resource.Name]gantry.Gantry{
		modeled.Name(): modeled, broken.Name(): broken, unmodeled.Name(): unmodeled, visual.Name(): visual,
	})
	test.That(t, err, test.ShouldBeNil)

	t.Run("server", func(t *testing.T) {
		server := gantry.NewRPCServiceServer(coll, logger).(pb.GantryServiceServer)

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

		// with no models of its own, the visual meshes its kinematic model carries are served
		resp, err = server.Get3DModels(ctx, &commonpb.Get3DModelsRequest{Name: "visual"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(resp.GetModels()["base"].GetMesh()), test.ShouldEqual, "visual glb")
	})

	t.Run("client", func(t *testing.T) {
		//nolint: noctx
		listener, err := net.Listen("tcp", "localhost:0")
		test.That(t, err, test.ShouldBeNil)
		rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
		test.That(t, err, test.ShouldBeNil)
		resourceAPI, ok, err := resource.LookupAPIRegistration[gantry.Gantry](gantry.API)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, resourceAPI.RegisterRPCService(ctx, rpcServer, coll, logger), test.ShouldBeNil)
		go rpcServer.Serve(listener)
		defer rpcServer.Stop()

		conn, err := rdkgrpc.Dial(ctx, listener.Addr().String(), logger)
		test.That(t, err, test.ShouldBeNil)
		defer conn.Close()

		newClient := func(name string) resource.Modeled3D {
			client, err := gantry.NewClientFromConn(ctx, conn, "", gantry.Named(name), logger)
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

		models, err = newClient("visual").Get3DModels(ctx, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(models["base"].GetMesh()), test.ShouldEqual, "visual glb")
	})
}
