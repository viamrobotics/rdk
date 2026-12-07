package framesystem_test

import (
	"context"
	"errors"
	"testing"

	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"

	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
	rdkutils "go.viam.com/rdk/utils"
)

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
