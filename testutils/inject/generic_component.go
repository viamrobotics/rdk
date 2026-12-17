// Package inject provides dependency injected structures for mocking interfaces.
package inject

import (
	"context"

	commonpb "go.viam.com/api/common/v1"

	"go.viam.com/rdk/components/generic"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
)

// GenericComponent is an injectable generic component.
type GenericComponent struct {
	resource.Resource
	name            resource.Name
	DoFunc          func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)
	StatusFunc      func(ctx context.Context) (map[string]interface{}, error)
	CloseFunc       func(ctx context.Context) error
	GeometriesFunc  func(ctx context.Context, extra map[string]interface{}) ([]spatialmath.Geometry, error)
	Get3DModelsFunc func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error)
}

// NewGenericComponent returns a new injected generic component.
func NewGenericComponent(name string) *GenericComponent {
	return &GenericComponent{name: generic.Named(name)}
}

// Name returns the name of the resource.
func (g *GenericComponent) Name() resource.Name {
	return g.name
}

// DoCommand calls the injected DoCommand or the real version.
func (g *GenericComponent) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	if g.DoFunc == nil {
		return g.Resource.DoCommand(ctx, cmd)
	}
	return g.DoFunc(ctx, cmd)
}

// Close calls the injected Close or the real version.
func (g *GenericComponent) Close(ctx context.Context) error {
	if g.CloseFunc == nil {
		if g.Resource == nil {
			return nil
		}
		return g.Resource.Close(ctx)
	}
	return g.CloseFunc(ctx)
}

// Status calls the injected Status or the real version.
func (g *GenericComponent) Status(ctx context.Context) (map[string]interface{}, error) {
	if g.StatusFunc != nil {
		return g.StatusFunc(ctx)
	}
	if g.Resource != nil {
		return g.Resource.Status(ctx)
	}
	return map[string]interface{}{}, nil
}

// Geometries calls the injected GeometriesFunc or the embedded resource's Geometries if it implements [resource.Shaped].
func (g *GenericComponent) Geometries(ctx context.Context, extra map[string]interface{}) ([]spatialmath.Geometry, error) {
	if g.GeometriesFunc != nil {
		return g.GeometriesFunc(ctx, extra)
	}
	if shaped, ok := g.Resource.(resource.Shaped); ok {
		return shaped.Geometries(ctx, extra)
	}
	return nil, nil
}

// Get3DModels calls the injected Get3DModels or the real version, which answers Unimplemented when
// the embedded resource has no models of its own.
func (g *GenericComponent) Get3DModels(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
	if g.Get3DModelsFunc != nil {
		return g.Get3DModelsFunc(ctx, extra)
	}
	if modeled, ok := g.Resource.(resource.Modeled3D); ok {
		return modeled.Get3DModels(ctx, extra)
	}
	return nil, rdkgrpc.UnimplementedError
}
