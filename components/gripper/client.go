// Package gripper contains a gRPC based gripper client.
package gripper

import (
	"context"
	"sync"

	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/component/gripper/v1"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/logging"
	rprotoutils "go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
)

// client implements GripperServiceClient.
type client struct {
	resource.Named
	resource.TriviallyCloseable
	name   string
	client pb.GripperServiceClient
	logger logging.Logger

	mu    sync.Mutex
	model referenceframe.Model
}

// NewClientFromConn constructs a new Client from connection passed in.
func NewClientFromConn(
	ctx context.Context,
	conn rpc.ClientConn,
	remoteName string,
	name resource.Name,
	logger logging.Logger,
) (Gripper, error) {
	return &client{
		Named:  name.PrependRemote(remoteName).AsNamed(),
		name:   name.Name,
		client: pb.NewGripperServiceClient(conn),
		logger: logger,
	}, nil
}

// Reconfigure invalidates the cached `model` value. It's expected to be invoked when this `client`
// represents an rdk <-> modular gripper connection and the gripper rebuilds.
func (c *client) Reconfigure(ctx context.Context, deps resource.Dependencies, conf resource.Config) error {
	c.mu.Lock()
	c.model = nil
	c.mu.Unlock()

	return nil
}

func (c *client) Open(ctx context.Context, extra map[string]interface{}) error {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return err
	}
	_, err = c.client.Open(ctx, &pb.OpenRequest{
		Name:  c.name,
		Extra: ext,
	})
	return err
}

func (c *client) Grab(ctx context.Context, extra map[string]interface{}) (bool, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return false, err
	}
	resp, err := c.client.Grab(ctx, &pb.GrabRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return false, err
	}
	return resp.Success, nil
}

func (c *client) IsHoldingSomething(ctx context.Context, extra map[string]interface{}) (HoldingStatus, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return HoldingStatus{}, err
	}
	resp, err := c.client.IsHoldingSomething(ctx, &pb.IsHoldingSomethingRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return HoldingStatus{}, err
	}
	return HoldingStatus{
		IsHoldingSomething: resp.IsHoldingSomething,
		Meta:               resp.Meta.AsMap(),
	}, nil
}

func (c *client) SetPercentOpen(ctx context.Context, percentOpen float64, extra map[string]interface{}) error {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return err
	}
	_, err = c.client.SetPercentOpen(ctx, &pb.SetPercentOpenRequest{
		Name:        c.name,
		PercentOpen: percentOpen,
		Extra:       ext,
	})
	return err
}

func (c *client) PercentOpen(ctx context.Context, extra map[string]interface{}) (float64, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.GetPercentOpen(ctx, &pb.GetPercentOpenRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return 0, err
	}
	return resp.PercentOpen, nil
}

func (c *client) Properties(ctx context.Context, extra map[string]interface{}) (Properties, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return Properties{}, err
	}
	resp, err := c.client.GetProperties(ctx, &pb.GetPropertiesRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return Properties{}, err
	}
	return Properties{PercentOpenSupported: resp.PercentOpenSupported}, nil
}

func (c *client) Stop(ctx context.Context, extra map[string]interface{}) error {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return err
	}
	_, err = c.client.Stop(ctx, &pb.StopRequest{
		Name:  c.name,
		Extra: ext,
	})
	return err
}

func (c *client) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	return rprotoutils.DoFromResourceClient(ctx, c.client, c.name, cmd)
}

func (c *client) Status(ctx context.Context) (map[string]interface{}, error) {
	return rprotoutils.GetStatusFromResourceClient(ctx, c.client, c.name)
}

func (c *client) IsMoving(ctx context.Context) (bool, error) {
	resp, err := c.client.IsMoving(ctx, &pb.IsMovingRequest{Name: c.name})
	if err != nil {
		return false, err
	}
	return resp.IsMoving, nil
}

func (c *client) Geometries(ctx context.Context, extra map[string]interface{}) ([]spatialmath.Geometry, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetGeometries(ctx, &commonpb.GetGeometriesRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return nil, err
	}
	return referenceframe.NewGeometriesFromProto(resp.GetGeometries())
}

// Get3DModels returns the 3D models of the gripper.
func (c *client) Get3DModels(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Get3DModels(ctx, &commonpb.Get3DModelsRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return nil, err
	}
	return resp.GetModels(), nil
}

func (c *client) Kinematics(ctx context.Context) (referenceframe.Model, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// if a model has been cached just return that
	if c.model != nil {
		return c.model, nil
	}
	// attempt to get kinematics the correct way
	resp, err := c.client.GetKinematics(ctx, referenceframe.KinematicsRequest(c.name))
	if err == nil {
		model, err := referenceframe.KinematicModelFromProtobuf(c.name, resp)
		if err != nil {
			return nil, err
		}
		c.model = model
		return c.model, nil
	}
	// fall back on the old method of providing a model
	geometries, err := c.Geometries(ctx, nil)
	if err == nil {
		return MakeModel(c.name, geometries)
	}
	// if all else fails, we don't want this to error, return a simple model
	return referenceframe.NewSimpleModel(c.name), nil
}

func (c *client) CurrentInputs(ctx context.Context) ([]referenceframe.Input, error) {
	resp, err := c.client.GetCurrentInputs(ctx, &pb.GetCurrentInputsRequest{Name: c.name})
	if err != nil {
		return nil, err
	}
	inputs := make([]referenceframe.Input, len(resp.Values))
	for i, v := range resp.Values {
		inputs[i] = referenceframe.Input(v)
	}
	return inputs, nil
}

func (c *client) GoToInputs(ctx context.Context, inputSteps ...[]referenceframe.Input) error {
	for _, inputs := range inputSteps {
		values := make([]float64, len(inputs))
		for i, in := range inputs {
			values[i] = float64(in)
		}
		if _, err := c.client.GoToInputs(ctx, &pb.GoToInputsRequest{
			Name:   c.name,
			Values: values,
		}); err != nil {
			return err
		}
	}
	return nil
}
