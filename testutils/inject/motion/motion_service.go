//go:build !no_cgo

// Package inject separates the injected motion service from the rest of the injected packages to isolate an NLopt dependency.
package inject

import (
	"context"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/motion"
)

// MotionService represents a fake instance of an motion
// service.
type MotionService struct {
	motion.Service
	name     resource.Name
	MoveFunc func(
		ctx context.Context,
		req motion.MoveReq,
	) (bool, error)
	MoveOnMapFunc func(
		ctx context.Context,
		req motion.MoveOnMapReq,
	) (motion.ExecutionID, error)
	MoveOnGlobeFunc func(
		ctx context.Context,
		req motion.MoveOnGlobeReq,
	) (motion.ExecutionID, error)
	GetPoseFunc func(
		ctx context.Context,
		componentName string,
		destinationFrame string,
		supplementalTransforms []*referenceframe.LinkInFrame,
		extra map[string]interface{},
	) (*referenceframe.PoseInFrame, error)
	StopPlanFunc func(
		ctx context.Context,
		req motion.StopPlanReq,
	) error
	ListPlanStatusesFunc func(
		ctx context.Context,
		req motion.ListPlanStatusesReq,
	) ([]motion.PlanStatusWithID, error)
	PlanHistoryFunc func(
		ctx context.Context,
		req motion.PlanHistoryReq,
	) ([]motion.PlanWithStatus, error)
	TempStreamArmJointPositionsFunc func(
		ctx context.Context,
		armName string,
		opts motion.TempStreamOptions,
		targets <-chan []referenceframe.Input,
		responses chan<- motion.TempStreamResponse,
		extra map[string]interface{},
	) error
	StreamMoveFunc func(
		ctx context.Context,
		componentName string,
		cfg motion.StreamMoveConfig,
		updates <-chan motion.StreamMoveUpdate,
		responses chan<- motion.StreamMoveResponse,
		extra map[string]interface{},
	) error
	DoCommandFunc func(
		ctx context.Context,
		cmd map[string]interface{}) (map[string]interface{}, error,
	)
	StatusFunc func(ctx context.Context) (map[string]interface{}, error)
	CloseFunc  func(ctx context.Context) error
}

// NewMotionService returns a new injected motion service.
func NewMotionService(name string) *MotionService {
	return &MotionService{name: motion.Named(name)}
}

// Name returns the name of the resource.
func (mgs *MotionService) Name() resource.Name {
	return mgs.name
}

// Move calls the injected Move or the real variant.
func (mgs *MotionService) Move(ctx context.Context, req motion.MoveReq) (bool, error) {
	if mgs.MoveFunc == nil {
		return mgs.Service.Move(ctx, req)
	}
	return mgs.MoveFunc(ctx, req)
}

// MoveOnMap calls the injected MoveOnMap or the real variant.
func (mgs *MotionService) MoveOnMap(
	ctx context.Context,
	req motion.MoveOnMapReq,
) (motion.ExecutionID, error) {
	if mgs.MoveOnMapFunc == nil {
		return mgs.Service.MoveOnMap(ctx, req)
	}
	return mgs.MoveOnMapFunc(ctx, req)
}

// MoveOnGlobe calls the injected MoveOnGlobe or the real variant.
func (mgs *MotionService) MoveOnGlobe(ctx context.Context, req motion.MoveOnGlobeReq) (motion.ExecutionID, error) {
	if mgs.MoveOnGlobeFunc == nil {
		return mgs.Service.MoveOnGlobe(ctx, req)
	}
	return mgs.MoveOnGlobeFunc(ctx, req)
}

// GetPose calls the injected GetPose or the real variant.
func (mgs *MotionService) GetPose(
	ctx context.Context,
	componentName string,
	destinationFrame string,
	supplementalTransforms []*referenceframe.LinkInFrame,
	extra map[string]interface{},
) (*referenceframe.PoseInFrame, error) {
	if mgs.GetPoseFunc == nil {
		return mgs.Service.GetPose(ctx, componentName, destinationFrame, supplementalTransforms, extra)
	}
	return mgs.GetPoseFunc(ctx, componentName, destinationFrame, supplementalTransforms, extra)
}

// StopPlan calls the injected StopPlan or the real variant.
func (mgs *MotionService) StopPlan(
	ctx context.Context,
	req motion.StopPlanReq,
) error {
	if mgs.StopPlanFunc == nil {
		return mgs.Service.StopPlan(ctx, req)
	}
	return mgs.StopPlanFunc(ctx, req)
}

// ListPlanStatuses calls the injected ListPlanStatuses or the real variant.
func (mgs *MotionService) ListPlanStatuses(
	ctx context.Context,
	req motion.ListPlanStatusesReq,
) ([]motion.PlanStatusWithID, error) {
	if mgs.ListPlanStatusesFunc == nil {
		return mgs.Service.ListPlanStatuses(ctx, req)
	}
	return mgs.ListPlanStatusesFunc(ctx, req)
}

// PlanHistory calls the injected PlanHistory or the real variant.
func (mgs *MotionService) PlanHistory(
	ctx context.Context,
	req motion.PlanHistoryReq,
) ([]motion.PlanWithStatus, error) {
	if mgs.PlanHistoryFunc == nil {
		return mgs.Service.PlanHistory(ctx, req)
	}
	return mgs.PlanHistoryFunc(ctx, req)
}

// TempStreamArmJointPositions calls the injected TempStreamArmJointPositions or the real variant.
func (mgs *MotionService) TempStreamArmJointPositions(
	ctx context.Context,
	armName string,
	opts motion.TempStreamOptions,
	targets <-chan []referenceframe.Input,
	responses chan<- motion.TempStreamResponse,
	extra map[string]interface{},
) error {
	if mgs.TempStreamArmJointPositionsFunc == nil {
		return mgs.Service.TempStreamArmJointPositions(ctx, armName, opts, targets, responses, extra)
	}
	return mgs.TempStreamArmJointPositionsFunc(ctx, armName, opts, targets, responses, extra)
}

// StreamMove calls the injected StreamMove or the real variant.
func (mgs *MotionService) StreamMove(
	ctx context.Context,
	componentName string,
	cfg motion.StreamMoveConfig,
	updates <-chan motion.StreamMoveUpdate,
	responses chan<- motion.StreamMoveResponse,
	extra map[string]interface{},
) error {
	if mgs.StreamMoveFunc == nil {
		return mgs.Service.StreamMove(ctx, componentName, cfg, updates, responses, extra)
	}
	return mgs.StreamMoveFunc(ctx, componentName, cfg, updates, responses, extra)
}

// DoCommand calls the injected DoCommand or the real variant.
func (mgs *MotionService) DoCommand(ctx context.Context,
	cmd map[string]interface{},
) (map[string]interface{}, error) {
	if mgs.DoCommandFunc == nil {
		return mgs.Service.DoCommand(ctx, cmd)
	}
	return mgs.DoCommandFunc(ctx, cmd)
}

// Status calls the injected Status or the real version.
func (mgs *MotionService) Status(ctx context.Context) (map[string]interface{}, error) {
	if mgs.StatusFunc != nil {
		return mgs.StatusFunc(ctx)
	}
	if mgs.Service != nil {
		return mgs.Service.Status(ctx)
	}
	return map[string]interface{}{}, nil
}

// Close calls the injected Close or the real version.
func (mgs *MotionService) Close(ctx context.Context) error {
	if mgs.CloseFunc == nil {
		if mgs.Service == nil {
			return nil
		}
		return mgs.Service.Close(ctx)
	}
	return mgs.CloseFunc(ctx)
}
