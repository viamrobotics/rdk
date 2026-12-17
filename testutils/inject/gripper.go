package inject

import (
	"context"

	commonpb "go.viam.com/api/common/v1"

	"go.viam.com/rdk/components/gripper"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
)

// Gripper is an injected gripper.
type Gripper struct {
	gripper.Gripper
	name                   resource.Name
	DoFunc                 func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)
	StatusFunc             func(ctx context.Context) (map[string]interface{}, error)
	OpenFunc               func(ctx context.Context, extra map[string]interface{}) error
	GrabFunc               func(ctx context.Context, extra map[string]interface{}) (bool, error)
	StopFunc               func(ctx context.Context, extra map[string]interface{}) error
	IsHoldingSomethingFunc func(ctx context.Context, extra map[string]interface{}) (gripper.HoldingStatus, error)
	SetPercentOpenFunc     func(ctx context.Context, percentOpen float64, extra map[string]interface{}) error
	PercentOpenFunc        func(ctx context.Context, extra map[string]interface{}) (float64, error)
	PropertiesFunc         func(ctx context.Context, extra map[string]interface{}) (gripper.Properties, error)
	IsMovingFunc           func(context.Context) (bool, error)
	CloseFunc              func(ctx context.Context) error
	GeometriesFunc         func(ctx context.Context) ([]spatialmath.Geometry, error)
	KinematicsFunc         func(ctx context.Context) (referenceframe.Model, error)
	CurrentInputsFunc      func(ctx context.Context) ([]referenceframe.Input, error)
	GoToInputsFunc         func(ctx context.Context, inputSteps ...[]referenceframe.Input) error
	Get3DModelsFunc        func(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error)
}

// NewGripper returns a new injected gripper.
func NewGripper(name string) *Gripper {
	return &Gripper{name: gripper.Named(name)}
}

// Name returns the name of the resource.
func (g *Gripper) Name() resource.Name {
	return g.name
}

// Open calls the injected Open or the real version.
func (g *Gripper) Open(ctx context.Context, extra map[string]interface{}) error {
	if g.OpenFunc == nil {
		return g.Gripper.Open(ctx, extra)
	}
	return g.OpenFunc(ctx, extra)
}

// Grab calls the injected Grab or the real version.
func (g *Gripper) Grab(ctx context.Context, extra map[string]interface{}) (bool, error) {
	if g.GrabFunc == nil {
		return g.Gripper.Grab(ctx, extra)
	}
	return g.GrabFunc(ctx, extra)
}

// IsHoldingSomething calls the injected IsHoldingSomething or the real version.
func (g *Gripper) IsHoldingSomething(ctx context.Context, extra map[string]interface{}) (gripper.HoldingStatus, error) {
	if g.IsHoldingSomethingFunc == nil {
		return g.Gripper.IsHoldingSomething(ctx, extra)
	}
	return g.IsHoldingSomethingFunc(ctx, extra)
}

// SetPercentOpen calls the injected SetPercentOpen or the real version.
func (g *Gripper) SetPercentOpen(ctx context.Context, percentOpen float64, extra map[string]interface{}) error {
	if g.SetPercentOpenFunc == nil {
		return g.Gripper.SetPercentOpen(ctx, percentOpen, extra)
	}
	return g.SetPercentOpenFunc(ctx, percentOpen, extra)
}

// PercentOpen calls the injected PercentOpen or the real version.
func (g *Gripper) PercentOpen(ctx context.Context, extra map[string]interface{}) (float64, error) {
	if g.PercentOpenFunc == nil {
		return g.Gripper.PercentOpen(ctx, extra)
	}
	return g.PercentOpenFunc(ctx, extra)
}

// Properties calls the injected Properties or the real version.
func (g *Gripper) Properties(ctx context.Context, extra map[string]interface{}) (gripper.Properties, error) {
	if g.PropertiesFunc == nil {
		return g.Gripper.Properties(ctx, extra)
	}
	return g.PropertiesFunc(ctx, extra)
}

// Stop calls the injected Stop or the real version.
func (g *Gripper) Stop(ctx context.Context, extra map[string]interface{}) error {
	if g.StopFunc == nil {
		return g.Gripper.Stop(ctx, extra)
	}
	return g.StopFunc(ctx, extra)
}

// IsMoving calls the injected IsMoving or the real version.
func (g *Gripper) IsMoving(ctx context.Context) (bool, error) {
	if g.IsMovingFunc == nil {
		return g.Gripper.IsMoving(ctx)
	}
	return g.IsMovingFunc(ctx)
}

// Close calls the injected Close or the real version.
func (g *Gripper) Close(ctx context.Context) error {
	if g.CloseFunc == nil {
		if g.Gripper == nil {
			return nil
		}
		return g.Gripper.Close(ctx)
	}
	return g.CloseFunc(ctx)
}

// DoCommand calls the injected DoCommand or the real version.
func (g *Gripper) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	if g.DoFunc == nil {
		return g.Gripper.DoCommand(ctx, cmd)
	}
	return g.DoFunc(ctx, cmd)
}

// Geometries returns the gripper's geometries.
func (g *Gripper) Geometries(ctx context.Context, extra map[string]interface{}) ([]spatialmath.Geometry, error) {
	if g.GeometriesFunc == nil {
		return g.Gripper.Geometries(ctx, extra)
	}
	return g.GeometriesFunc(ctx)
}

// Kinematics calls the injected Kinematics or the real version.
func (g *Gripper) Kinematics(ctx context.Context) (referenceframe.Model, error) {
	if g.KinematicsFunc == nil {
		return g.Gripper.Kinematics(ctx)
	}
	return g.KinematicsFunc(ctx)
}

// CurrentInputs calls the injected CurrentInputs or the real version.
func (g *Gripper) CurrentInputs(ctx context.Context) ([]referenceframe.Input, error) {
	if g.CurrentInputsFunc == nil {
		return g.Gripper.CurrentInputs(ctx)
	}
	return g.CurrentInputsFunc(ctx)
}

// GoToInputs calls the injected GoToInputs or the real version.
func (g *Gripper) GoToInputs(ctx context.Context, inputSteps ...[]referenceframe.Input) error {
	if g.GoToInputsFunc == nil {
		return g.Gripper.GoToInputs(ctx, inputSteps...)
	}
	return g.GoToInputsFunc(ctx, inputSteps...)
}

// Status calls the injected Status or the real version.
func (g *Gripper) Status(ctx context.Context) (map[string]interface{}, error) {
	if g.StatusFunc != nil {
		return g.StatusFunc(ctx)
	}
	if g.Gripper != nil {
		return g.Gripper.Status(ctx)
	}
	return map[string]interface{}{}, nil
}

// Get3DModels calls the injected Get3DModels or the real version, which answers Unimplemented when
// the embedded gripper has no models of its own.
func (g *Gripper) Get3DModels(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
	if g.Get3DModelsFunc != nil {
		return g.Get3DModelsFunc(ctx, extra)
	}
	if modeled, ok := g.Gripper.(resource.Modeled3D); ok {
		return modeled.Get3DModels(ctx, extra)
	}
	return nil, rdkgrpc.UnimplementedError
}
