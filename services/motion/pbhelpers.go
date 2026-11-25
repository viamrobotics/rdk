package motion

import (
	"math"

	"github.com/golang/geo/r3"
	"github.com/google/uuid"
	geo "github.com/kellydunn/golang-geo"
	"github.com/pkg/errors"
	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/service/motion/v1"
	vprotoutils "go.viam.com/utils/protoutils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// ErrEmptyComponentName is returned when a component name is empty.
var ErrEmptyComponentName = errors.New("component name cannot be empty")

// ToProto converts a MoveReq to a pb.MoveRequest
// the name argument should correspond to the name of the motion service the request will be used with.
func (r MoveReq) ToProto(name string) (*pb.MoveRequest, error) {
	if r.Constraints != nil && len(r.Constraints.FrozenFrameConstraint) > 0 {
		return nil, errors.New("frozen_frame_constraints are only supported by armplanning and cannot be sent over the motion service API")
	}
	ext, err := vprotoutils.StructToStructPb(r.Extra)
	if err != nil {
		return nil, err
	}
	worldStateMsg, err := r.WorldState.ToProtobuf()
	if err != nil {
		return nil, err
	}
	reqPB := &pb.MoveRequest{
		Name:          name,
		ComponentName: r.ComponentName,
		WorldState:    worldStateMsg,
		Constraints:   r.Constraints.ToProtobuf(),
		Extra:         ext,
	}
	if r.Destination != nil {
		// Destination is not needed if goal_state present. Validation on receiving end.
		reqPB.Destination = referenceframe.PoseInFrameToProtobuf(r.Destination)
	}

	return reqPB, nil
}

// MoveReqFromProto converts a pb.MoveRequest to a MoveReq struct.
func MoveReqFromProto(req *pb.MoveRequest) (MoveReq, error) {
	worldState, err := referenceframe.WorldStateFromProtobuf(req.GetWorldState())
	if err != nil {
		return MoveReq{}, err
	}
	dst := req.GetDestination()
	var destination *referenceframe.PoseInFrame
	if dst != nil {
		// Destination is not needed if goal_state present. Validation on receiving end.
		destination = referenceframe.ProtobufToPoseInFrame(req.GetDestination())
	}

	return MoveReq{
		req.GetComponentName(),
		destination,
		worldState,
		motionplan.ConstraintsFromProtobuf(req.GetConstraints()),
		req.Extra.AsMap(),
	}, nil
}

// planWithStatusFromProto converts a *pb.PlanWithStatus to a PlanWithStatus.
func planWithStatusFromProto(pws *pb.PlanWithStatus) (PlanWithStatus, error) {
	if pws == nil {
		return PlanWithStatus{}, errors.New("received nil *pb.PlanWithStatus")
	}

	plan, err := planFromProto(pws.Plan)
	if err != nil {
		return PlanWithStatus{}, err
	}

	status, err := planStatusFromProto(pws.Status)
	if err != nil {
		return PlanWithStatus{}, err
	}
	statusHistory := []PlanStatus{}
	statusHistory = append(statusHistory, status)
	for _, s := range pws.StatusHistory {
		ps, err := planStatusFromProto(s)
		if err != nil {
			return PlanWithStatus{}, err
		}
		statusHistory = append(statusHistory, ps)
	}

	return PlanWithStatus{
		Plan:          plan,
		StatusHistory: statusHistory,
	}, nil
}

// planStatusFromProto converts a *pb.PlanStatus to a PlanStatus.
func planStatusFromProto(ps *pb.PlanStatus) (PlanStatus, error) {
	if ps == nil {
		return PlanStatus{}, errors.New("received nil *pb.PlanStatus")
	}

	return PlanStatus{
		State:     planStateFromProto(ps.State),
		Reason:    ps.Reason,
		Timestamp: ps.Timestamp.AsTime(),
	}, nil
}

// planStatusWithIDFromProto converts a *pb.PlanStatus to a PlanStatus.
func planStatusWithIDFromProto(ps *pb.PlanStatusWithID) (PlanStatusWithID, error) {
	if ps == nil {
		return PlanStatusWithID{}, errors.New("received nil *pb.PlanStatusWithID")
	}

	planID, err := uuid.Parse(ps.PlanId)
	if err != nil {
		return PlanStatusWithID{}, err
	}

	executionID, err := uuid.Parse(ps.ExecutionId)
	if err != nil {
		return PlanStatusWithID{}, err
	}

	status, err := planStatusFromProto(ps.Status)
	if err != nil {
		return PlanStatusWithID{}, err
	}

	if ps.ComponentName == "" {
		return PlanStatusWithID{}, ErrEmptyComponentName
	}

	return PlanStatusWithID{
		PlanID:        planID,
		ComponentName: ps.ComponentName,
		ExecutionID:   executionID,
		Status:        status,
	}, nil
}

// planFromProto converts a *pb.Plan to a Plan.
func planFromProto(p *pb.Plan) (PlanWithMetadata, error) {
	if p == nil {
		return PlanWithMetadata{}, errors.New("received nil *pb.Plan")
	}

	id, err := uuid.Parse(p.Id)
	if err != nil {
		return PlanWithMetadata{}, err
	}

	executionID, err := uuid.Parse(p.ExecutionId)
	if err != nil {
		return PlanWithMetadata{}, err
	}

	if p.ComponentName == "" {
		return PlanWithMetadata{}, ErrEmptyComponentName
	}

	plan := PlanWithMetadata{
		ID:            id,
		ComponentName: p.ComponentName,
		ExecutionID:   executionID,
	}

	if len(p.Steps) == 0 {
		return plan, nil
	}

	steps := motionplan.Path{}
	for _, s := range p.Steps {
		step, err := motionplan.FrameSystemPosesFromProto(s)
		if err != nil {
			return PlanWithMetadata{}, err
		}
		steps = append(steps, step)
	}
	plan.Plan = motionplan.NewSimplePlan(steps, nil)
	return plan, nil
}

// planStateFromProto converts a pb.PlanState to a PlanState.
func planStateFromProto(ps pb.PlanState) PlanState {
	switch ps {
	case pb.PlanState_PLAN_STATE_IN_PROGRESS:
		return PlanStateInProgress
	case pb.PlanState_PLAN_STATE_STOPPED:
		return PlanStateStopped
	case pb.PlanState_PLAN_STATE_SUCCEEDED:
		return PlanStateSucceeded
	case pb.PlanState_PLAN_STATE_FAILED:
		return PlanStateFailed
	case pb.PlanState_PLAN_STATE_UNSPECIFIED:
		return PlanStateUnspecified
	default:
		return PlanStateUnspecified
	}
}

// toProto converts a MoveOnGlobeRequest to a *pb.MoveOnGlobeRequest.
func (r MoveOnGlobeReq) toProto(name string) (*pb.MoveOnGlobeRequest, error) {
	ext, err := vprotoutils.StructToStructPb(r.Extra)
	if err != nil {
		return nil, err
	}

	if r.Destination == nil {
		return nil, errors.New("must provide a destination")
	}

	req := &pb.MoveOnGlobeRequest{
		Name:               name,
		ComponentName:      r.ComponentName,
		Destination:        &commonpb.GeoPoint{Latitude: r.Destination.Lat(), Longitude: r.Destination.Lng()},
		MovementSensorName: r.MovementSensorName,
		Extra:              ext,
	}

	if !math.IsNaN(r.Heading) {
		req.Heading = &r.Heading
	}

	if r.MotionCfg != nil {
		req.MotionConfiguration = r.MotionCfg.toProto()
	}

	if len(r.Obstacles) > 0 {
		obstaclesProto := make([]*commonpb.GeoGeometry, 0, len(r.Obstacles))
		for _, obstacle := range r.Obstacles {
			obstaclesProto = append(obstaclesProto, referenceframe.GeoGeometryToProtobuf(obstacle))
		}
		req.Obstacles = obstaclesProto
	}
	if len(r.BoundingRegions) > 0 {
		obstaclesProto := make([]*commonpb.GeoGeometry, 0, len(r.BoundingRegions))
		for _, obstacle := range r.BoundingRegions {
			obstaclesProto = append(obstaclesProto, referenceframe.GeoGeometryToProtobuf(obstacle))
		}
		req.BoundingRegions = obstaclesProto
	}
	return req, nil
}

func moveOnGlobeRequestFromProto(req *pb.MoveOnGlobeRequest) (MoveOnGlobeReq, error) {
	if req == nil {
		return MoveOnGlobeReq{}, errors.New("received nil *pb.MoveOnGlobeRequest")
	}

	if req.Destination == nil {
		return MoveOnGlobeReq{}, errors.New("must provide a destination")
	}

	// Optionals
	heading := math.NaN()
	if req.Heading != nil {
		heading = req.GetHeading()
	}
	obstaclesProto := req.GetObstacles()
	obstacles := make([]*spatialmath.GeoGeometry, 0, len(obstaclesProto))
	for _, eachProtoObst := range obstaclesProto {
		convObst, err := referenceframe.GeoGeometryFromProtobuf(eachProtoObst)
		if err != nil {
			return MoveOnGlobeReq{}, err
		}
		obstacles = append(obstacles, convObst)
	}

	boundingRegionGeometriesProto := req.GetBoundingRegions()
	boundingRegionGeometries := make([]*spatialmath.GeoGeometry, 0, len(boundingRegionGeometriesProto))
	for _, eachProtoObst := range boundingRegionGeometriesProto {
		convObst, err := referenceframe.GeoGeometryFromProtobuf(eachProtoObst)
		if err != nil {
			return MoveOnGlobeReq{}, err
		}
		boundingRegionGeometries = append(boundingRegionGeometries, convObst)
	}

	protoComponentName := req.GetComponentName()
	if protoComponentName == "" {
		return MoveOnGlobeReq{}, ErrEmptyComponentName
	}
	componentName := protoComponentName
	destination := geo.NewPoint(req.GetDestination().GetLatitude(), req.GetDestination().GetLongitude())
	protoMovementSensorName := req.GetMovementSensorName()
	if protoMovementSensorName == "" {
		return MoveOnGlobeReq{}, errors.New("movement sensor name cannot be empty")
	}
	movementSensorName := protoMovementSensorName
	motionCfg := configurationFromProto(req.MotionConfiguration)

	return MoveOnGlobeReq{
		ComponentName:      componentName,
		Destination:        destination,
		Heading:            heading,
		MovementSensorName: movementSensorName,
		Obstacles:          obstacles,
		MotionCfg:          motionCfg,
		BoundingRegions:    boundingRegionGeometries,
		Extra:              req.Extra.AsMap(),
	}, nil
}

func (req PlanHistoryReq) toProto(name string) (*pb.GetPlanRequest, error) {
	ext, err := vprotoutils.StructToStructPb(req.Extra)
	if err != nil {
		return nil, err
	}

	var executionIDPtr *string
	if req.ExecutionID != uuid.Nil {
		executionID := req.ExecutionID.String()
		executionIDPtr = &executionID
	}
	return &pb.GetPlanRequest{
		Name:          name,
		ComponentName: req.ComponentName,
		LastPlanOnly:  req.LastPlanOnly,
		Extra:         ext,
		ExecutionId:   executionIDPtr,
	}, nil
}

func getPlanRequestFromProto(req *pb.GetPlanRequest) (PlanHistoryReq, error) {
	if req.GetComponentName() == "" {
		return PlanHistoryReq{}, ErrEmptyComponentName
	}

	executionID := uuid.Nil
	if executionIDStr := req.GetExecutionId(); executionIDStr != "" {
		id, err := uuid.Parse(executionIDStr)
		if err != nil {
			return PlanHistoryReq{}, err
		}
		executionID = id
	}

	return PlanHistoryReq{
		ComponentName: req.GetComponentName(),
		LastPlanOnly:  req.GetLastPlanOnly(),
		ExecutionID:   executionID,
		Extra:         req.Extra.AsMap(),
	}, nil
}

func moveOnMapRequestFromProto(req *pb.MoveOnMapRequest) (MoveOnMapReq, error) {
	if req == nil {
		return MoveOnMapReq{}, errors.New("received nil *pb.MoveOnMapRequest")
	}
	if req.GetDestination() == nil {
		return MoveOnMapReq{}, errors.New("received nil *commonpb.Pose for destination")
	}
	protoComponentName := req.GetComponentName()
	if protoComponentName == "" {
		return MoveOnMapReq{}, ErrEmptyComponentName
	}
	protoSlamServiceName := req.GetSlamServiceName()
	if protoSlamServiceName == "" {
		return MoveOnMapReq{}, errors.New("SlamService name cannot be empty")
	}
	geoms := []spatialmath.Geometry{}
	if obs := req.GetObstacles(); len(obs) > 0 {
		convertedGeom, err := referenceframe.NewGeometriesFromProto(obs)
		if err != nil {
			return MoveOnMapReq{}, errors.Wrap(err, "cannot convert obstacles into geometries")
		}
		geoms = convertedGeom
	}
	return MoveOnMapReq{
		ComponentName: protoComponentName,
		Destination:   spatialmath.NewPoseFromProtobuf(req.GetDestination()),
		SlamName:      protoSlamServiceName,
		MotionCfg:     configurationFromProto(req.MotionConfiguration),
		Obstacles:     geoms,
		Extra:         req.Extra.AsMap(),
	}, nil
}

func (r MoveOnMapReq) toProto(name string) (*pb.MoveOnMapRequest, error) {
	ext, err := vprotoutils.StructToStructPb(r.Extra)
	if err != nil {
		return nil, err
	}
	if r.Destination == nil {
		return nil, errors.New("must provide a destination")
	}
	req := &pb.MoveOnMapRequest{
		Name:            name,
		ComponentName:   r.ComponentName,
		Destination:     spatialmath.PoseToProtobuf(r.Destination),
		SlamServiceName: r.SlamName,
		Obstacles:       referenceframe.NewGeometriesToProto(r.Obstacles),
		Extra:           ext,
	}

	if r.MotionCfg != nil {
		req.MotionConfiguration = r.MotionCfg.toProto()
	}

	return req, nil
}

func tempStreamOptionsToProto(o TempStreamOptions) *pb.TempStreamOptions {
	streamOpts := &pb.TempStreamOptions{
		ArmSideTargetRunwayMs: o.ArmSideTargetRunwayMs,
		SendToArmIntervalMs:   o.SendToArmIntervalMs,
		DiagnosticsWindowSecs: o.DiagnosticsWindowSecs,
	}
	if o.MoveOptions != nil {
		streamOpts.MoveOptions = o.MoveOptions.ToProtobuf()
	}
	return streamOpts
}

func tempStreamOptionsFromProto(o *pb.TempStreamOptions) TempStreamOptions {
	if o == nil {
		return TempStreamOptions{}
	}
	return TempStreamOptions{
		ArmSideTargetRunwayMs: o.ArmSideTargetRunwayMs,
		SendToArmIntervalMs:   o.SendToArmIntervalMs,
		DiagnosticsWindowSecs: o.DiagnosticsWindowSecs,
		MoveOptions:           arm.MoveOptionsFromProtobuf(o.MoveOptions),
	}
}

func tempStreamResponseToProto(r TempStreamResponse) *pb.TempStreamArmJointPositionsResponse {
	return &pb.TempStreamArmJointPositionsResponse{MotionSideCurrentRunwayMs: r.MotionSideCurrentRunwayMs}
}

func tempStreamResponseFromProto(r *pb.TempStreamArmJointPositionsResponse) TempStreamResponse {
	return TempStreamResponse{MotionSideCurrentRunwayMs: r.MotionSideCurrentRunwayMs}
}

func servoConfigToProto(c ServoConfig) *pb.StreamServoRequest_Init {
	init := &pb.StreamServoRequest_Init{
		Mode:                    pb.ServoMode(c.Mode),
		MaxAngularVelDegsPerSec: c.MaxAngularVelDegsPerSec,
		TimeoutMs:               c.TimeoutMs,
		MaxTargetStepMm:         c.MaxTargetStepMM,
		MaxTargetStepDeg:        c.MaxTargetStepDeg,
	}
	if c.Limits != nil {
		init.Limits = c.Limits.ToProtobuf()
	}
	return init
}

func servoConfigFromProto(i *pb.StreamServoRequest_Init) ServoConfig {
	return ServoConfig{
		Mode:                    ServoMode(i.GetMode()),
		Limits:                  arm.MoveOptionsFromProtobuf(i.GetLimits()),
		MaxAngularVelDegsPerSec: i.MaxAngularVelDegsPerSec,
		TimeoutMs:               i.TimeoutMs,
		MaxTargetStepMM:         i.MaxTargetStepMm,
		MaxTargetStepDeg:        i.MaxTargetStepDeg,
	}
}

func vector3ToProto(v r3.Vector) *commonpb.Vector3 {
	return &commonpb.Vector3{X: v.X, Y: v.Y, Z: v.Z}
}

func servoTwistToProto(t *ServoTwist) *pb.Twist {
	if t == nil {
		return nil
	}
	return &pb.Twist{
		LinearMmPerSec:    vector3ToProto(t.LinearMMPerSec),
		AngularDegsPerSec: vector3ToProto(t.AngularDegsPerSec),
		ReferenceFrame:    t.ReferenceFrame,
	}
}

func servoTwistFromProto(t *pb.Twist) *ServoTwist {
	if t == nil {
		return nil
	}
	lin, ang := t.GetLinearMmPerSec(), t.GetAngularDegsPerSec()
	return &ServoTwist{
		LinearMMPerSec:    r3.Vector{X: lin.GetX(), Y: lin.GetY(), Z: lin.GetZ()},
		AngularDegsPerSec: r3.Vector{X: ang.GetX(), Y: ang.GetY(), Z: ang.GetZ()},
		ReferenceFrame:    t.GetReferenceFrame(),
	}
}

// servoUpdateToProto errors unless exactly one of u.Target and u.Velocity is set.
func servoUpdateToProto(u ServoUpdate) (*pb.StreamServoRequest_Update, error) {
	switch {
	case u.Target != nil && u.Velocity == nil:
		return &pb.StreamServoRequest_Update{Command: &pb.StreamServoRequest_Update_Target{
			Target: &pb.PoseTarget{
				Pose:        referenceframe.PoseInFrameToProtobuf(u.Target),
				FeedForward: servoTwistToProto(u.FeedForward),
			},
		}}, nil
	case u.Velocity != nil && u.Target == nil && u.FeedForward == nil:
		return &pb.StreamServoRequest_Update{Command: &pb.StreamServoRequest_Update_Velocity{
			Velocity: servoTwistToProto(u.Velocity),
		}}, nil
	default:
		return nil, errors.New("servo update must set exactly one of Target and Velocity, and FeedForward only with Target")
	}
}

// servoUpdateFromProto returns an InvalidArgument error when the command is unset or malformed.
func servoUpdateFromProto(u *pb.StreamServoRequest_Update) (ServoUpdate, error) {
	switch c := u.GetCommand().(type) {
	case *pb.StreamServoRequest_Update_Target:
		if c.Target.GetPose().GetPose() == nil {
			return ServoUpdate{}, status.Error(codes.InvalidArgument, "Update.target.pose is required")
		}
		return ServoUpdate{
			Target:      referenceframe.ProtobufToPoseInFrame(c.Target.GetPose()),
			FeedForward: servoTwistFromProto(c.Target.FeedForward),
		}, nil
	case *pb.StreamServoRequest_Update_Velocity:
		if c.Velocity == nil {
			return ServoUpdate{}, status.Error(codes.InvalidArgument, "Update.velocity is required")
		}
		return ServoUpdate{Velocity: servoTwistFromProto(c.Velocity)}, nil
	default:
		return ServoUpdate{}, status.Error(codes.InvalidArgument, "Update has no command")
	}
}

func servoResponseToProto(r ServoResponse) *pb.StreamServoResponse {
	switch {
	case r.Started != nil:
		s := r.Started
		return &pb.StreamServoResponse{Message: &pb.StreamServoResponse_Started_{Started: &pb.StreamServoResponse_Started{
			Limits:                  s.Limits.ToProtobuf(),
			MaxAngularVelDegsPerSec: s.MaxAngularVelDegsPerSec,
			TimeoutMs:               s.TimeoutMs,
			RateHz:                  s.RateHz,
		}}}
	case r.Status != nil:
		s := r.Status
		st := &pb.StreamServoResponse_Status{
			State:    pb.ServoState(s.State),
			ErrMm:    s.ErrMM,
			ErrDeg:   s.ErrDeg,
			Ack:      s.Ack,
			Rejected: s.Rejected,
		}
		for _, l := range s.LimitedBy {
			st.LimitedBy = append(st.LimitedBy, pb.ServoLimit(l))
		}
		return &pb.StreamServoResponse{Message: &pb.StreamServoResponse_Status_{Status: st}}
	default:
		return &pb.StreamServoResponse{}
	}
}

func servoResponseFromProto(r *pb.StreamServoResponse) ServoResponse {
	switch m := r.GetMessage().(type) {
	case *pb.StreamServoResponse_Started_:
		s := m.Started
		out := &ServoStarted{
			MaxAngularVelDegsPerSec: s.GetMaxAngularVelDegsPerSec(),
			TimeoutMs:               s.GetTimeoutMs(),
			RateHz:                  s.GetRateHz(),
		}
		if l := arm.MoveOptionsFromProtobuf(s.GetLimits()); l != nil {
			out.Limits = *l
		}
		return ServoResponse{Started: out}
	case *pb.StreamServoResponse_Status_:
		s := m.Status
		out := &ServoStatus{
			State:    ServoState(s.GetState()),
			ErrMM:    s.GetErrMm(),
			ErrDeg:   s.GetErrDeg(),
			Ack:      s.Ack,
			Rejected: s.Rejected,
		}
		for _, l := range s.GetLimitedBy() {
			out.LimitedBy = append(out.LimitedBy, ServoLimit(l))
		}
		return ServoResponse{Status: out}
	default:
		return ServoResponse{}
	}
}
