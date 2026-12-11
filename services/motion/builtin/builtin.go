// Package builtin implements a motion service.
package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	pb "go.viam.com/api/service/motion/v1"
	"go.viam.com/utils/trace"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/armplanning"
	"go.viam.com/rdk/operation"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/motion/builtin/servo"
	"go.viam.com/rdk/services/slam"
	"go.viam.com/rdk/services/vision"
	"go.viam.com/rdk/utils"
)

func init() {
	resource.RegisterDefaultService(
		motion.API,
		resource.DefaultServiceModel,
		resource.Registration[motion.Service, *Config]{
			Constructor: NewBuiltIn,
			WeakDependencies: []resource.Matcher{
				resource.TypeMatcher{Type: resource.APITypeComponentName},
				resource.SubtypeMatcher{Subtype: slam.SubtypeName},
				resource.SubtypeMatcher{Subtype: vision.SubtypeName},
			},
		},
	)
}

// export keys to be used with DoCommand so they can be referenced by clients.
const (
	DoPlan              = motion.DoPlan
	DoExecute           = motion.DoExecute
	DoExecuteCheckStart = motion.DoExecuteCheckStart

	DoTeleopStart  = "teleop_start"
	DoTeleopMove   = "teleop_move"
	DoTeleopStop   = "teleop_stop"
	DoTeleopStatus = "teleop_status"

	// DoStreamStatus polls the state of an arm-streaming session started via the
	// TempStreamArmJointPositions RPC.
	DoStreamStatus = "stream_status"
)

const (
	builtinOpLabel        = "motion-service"
	defaultExecuteEpsilon = 0.01 // rad or mm
)

// inputEnabledActuator is an actuator that interacts with the frame system.
// This allows us to figure out where the actuator currently is and then
// move it. Input units are always in meters or radians.
type inputEnabledActuator interface {
	resource.Actuator
	framesystem.InputEnabled
}

// Config describes how to configure the service; currently only used for specifying dependency on framesystem service.
type Config struct {
	LogFilePath string `json:"log_file_path"`

	PlanFilePath                string `json:"plan_file_path"`
	PlanDirectoryIncludeTraceID bool   `json:"plan_directory_include_trace_id"`
	LogPlannerErrors            bool   `json:"log_planner_errors"`
	LogSlowPlanThresholdMS      int    `json:"log_slow_plan_threshold_ms"`

	// StreamDiagnosticsFilePath is the directory each arm-streaming session writes its diagnostics file under when it ends.
	StreamDiagnosticsFilePath string `json:"stream_diagnostics_file_path"`
	// StreamDiagnosticsMetadataKeysToUseAsFileTags names request metadata keys whose values become tag=<value>
	// directories on the diagnostics file.
	StreamDiagnosticsMetadataKeysToUseAsFileTags []string `json:"stream_diagnostics_metadata_keys_to_use_as_file_tags"`

	// example { "arm" : { "3" : { "min" : 0, "max" : 2 } } }
	InputRangeOverride map[string]map[string]referenceframe.Limit `json:"input_range_override"`

	// TeleopInterpolateOverride controls the arm's built-in interpolation for teleop moves.
	// When false (the default) each batch of joint targets is sent with interpolate=false and
	// waitAtEnd=false, giving the lowest latency and the most responsive motion. When true,
	// targets are sent with interpolate=true and waitAtEnd=true, which produces smoother motion
	// at the cost of latency because each call blocks until the move completes. Set it when you
	// want the arm's own interpolation in place of the pipeline's EMA smoothing.
	TeleopInterpolateOverride bool `json:"teleop_interpolate_override"`
	// TeleopSmoothAlpha is the smoothing factor for the exponential moving average (EMA) the
	// pipeline applies to each joint's commanded position before sending it to the arm:
	// out = alpha*target + (1-alpha)*previous. Lower alpha means heavier smoothing (less jitter,
	// more latency); higher alpha is more responsive and closer to the raw planned motion. The
	// valid range is (0, 1]: 1 disables smoothing, and 0 (the zero value) selects the default of 0.5.
	TeleopSmoothAlpha float64 `json:"teleop_smooth_alpha"`

	// CableConstraint, MaxCableTwistDegs, CableTwistReferenceDegs and CableConstraintFrames are
	// the defaults for the planner options of the same names; a Move request's extra overrides
	// each one it sets. Setting CableConstraint true constrains every arm unless
	// CableConstraintFrames names some. Leaving it unset guesses: any arm with a camera mounted
	// downstream of it in the frame system, and no input_range_override of its own, is assumed
	// to carry that camera's cable. Set it false to turn the guess off.
	CableConstraint         *bool                `json:"cable_constraint,omitempty"`
	MaxCableTwistDegs       float64              `json:"max_cable_twist_degs"`
	CableTwistReferenceDegs map[string][]float64 `json:"cable_twist_reference_degs"`
	CableConstraintFrames   []string             `json:"cable_constraint_frames"`
}

// applyCableConstraintDefaults copies the configured cable-constraint settings into opts for
// every one the request's extra leaves unset. cameraArms are the arms guessed to carry a
// camera cable, used only when neither the request nor the config sets cable_constraint, and
// neither names the frames to constrain.
func (c *Config) applyCableConstraintDefaults(
	opts *armplanning.PlannerOptions, extra map[string]interface{}, cameraArms []string,
) error {
	_, extraFrames := extra["cable_constraint_frames"]
	if !extraFrames && c.CableConstraintFrames != nil {
		opts.CableConstraintFrames = c.CableConstraintFrames
	}
	if _, ok := extra["cable_constraint"]; !ok {
		switch {
		// Dan: Disable cable constraints by default. In its current incarnation it affected too
		// many existing machines.
		case c.CableConstraint == nil:
			return nil
		case c.CableConstraint != nil:
			opts.CableConstraint = *c.CableConstraint
		case len(cameraArms) > 0:
			opts.CableConstraint = true
			if !extraFrames && c.CableConstraintFrames == nil {
				opts.CableConstraintFrames = cameraArms
			}
		}
	}
	if _, ok := extra["max_cable_twist_degs"]; !ok && c.MaxCableTwistDegs > 0 {
		opts.MaxCableTwistDegs = c.MaxCableTwistDegs
	}
	if _, ok := extra["cable_twist_reference_degs"]; !ok && c.CableTwistReferenceDegs != nil {
		opts.CableTwistReferenceDegs = c.CableTwistReferenceDegs
	}
	if opts.CableConstraint && opts.MaxCableTwistDegs <= 0 {
		return errors.New("max_cable_twist_degs has to be positive")
	}
	return nil
}

// armsCarryingCameras returns, sorted, the arms that have a camera mounted somewhere
// downstream of them in the frame system.
func armsCarryingCameras(fs *referenceframe.FrameSystem, components map[string]resource.Resource) []string {
	cameraAPI := resource.APINamespaceRDK.WithComponentType("camera")
	found := map[string]bool{}
	for name, r := range components {
		if r.Name().API != cameraAPI {
			continue
		}
		f := fs.Frame(name)
		if f == nil {
			continue
		}
		chain, err := fs.TracebackFrame(f)
		if err != nil {
			continue
		}
		for _, ancestor := range chain[1:] {
			if _, isModel := ancestor.(referenceframe.Model); !isModel {
				continue
			}
			if a, ok := components[ancestor.Name()]; ok && a.Name().API == arm.API {
				found[ancestor.Name()] = true
			}
		}
	}
	arms := make([]string, 0, len(found))
	for name := range found {
		arms = append(arms, name)
	}
	slices.Sort(arms)
	return arms
}

func (c *Config) shouldWritePlan(start time.Time, err error) bool {
	if err != nil && c.LogPlannerErrors {
		return true
	}

	if c.LogSlowPlanThresholdMS != 0 &&
		time.Since(start) > (time.Duration(c.LogSlowPlanThresholdMS)*time.Millisecond) {
		return true
	}

	return false
}

// Validate here adds a dependency on the internal framesystem service.
func (c *Config) Validate(path string) ([]string, []string, error) {
	if c.LogPlannerErrors && c.PlanFilePath == "" {
		return nil, nil, fmt.Errorf("need a plan_file_path if you sent log_planner_errors to %v", c.LogPlannerErrors)
	}

	if c.LogSlowPlanThresholdMS != 0 && c.PlanFilePath == "" {
		return nil, nil, fmt.Errorf("need a plan_file_path if you sent LogSlowPlanThresholdMS to %v", c.LogSlowPlanThresholdMS)
	}

	if len(c.StreamDiagnosticsMetadataKeysToUseAsFileTags) > 0 && c.StreamDiagnosticsFilePath == "" {
		return nil, nil, errors.New("need a stream_diagnostics_file_path if you set stream_diagnostics_metadata_keys_to_use_as_file_tags")
	}

	// teleop_smooth_alpha must be in [0, 1]; 0 (the zero value) selects the default.
	if c.TeleopSmoothAlpha < 0 || c.TeleopSmoothAlpha > 1 {
		return nil, nil, fmt.Errorf("teleop_smooth_alpha must be in [0, 1] (0 selects the default), got %v", c.TeleopSmoothAlpha)
	}

	if c.MaxCableTwistDegs < 0 {
		return nil, nil, fmt.Errorf("max_cable_twist_degs must be positive (0 selects the default), got %v", c.MaxCableTwistDegs)
	}

	return []string{framesystem.InternalServiceName.String()}, nil, nil
}

type builtIn struct {
	resource.Named
	conf            *Config
	mu              sync.RWMutex
	fsService       framesystem.Service
	movementSensors map[string]movementsensor.MovementSensor
	slamServices    map[string]slam.Service
	visionServices  map[string]vision.Service
	components      map[string]resource.Resource
	logger          logging.Logger

	// Teleop pipeline. Protected by teleopMu (separate from mu to simplify lock ordering).
	teleopMu       sync.RWMutex
	teleopPipeline *teleopPipeline

	// Arm ownership: one holder (servo session, teleop or stream) per arm. Has its own lock.
	reg registry
	// cell is the joint snapshot shared by every servo session's clearance check.
	cell servoCell
}

// NewBuiltIn returns a new move and grab service for the given robot.
func NewBuiltIn(
	ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
) (motion.Service, error) {
	ms := &builtIn{
		Named:  conf.ResourceName().AsNamed(),
		logger: logger,
	}

	if err := ms.BuiltInReconfigure(ctx, deps, conf); err != nil {
		return nil, err
	}
	return ms, nil
}

// Reconfigure updates the motion service when the config has changed.
func (ms *builtIn) BuiltInReconfigure(
	ctx context.Context,
	deps resource.Dependencies,
	conf resource.Config,
) error {
	// Stop teleop pipeline before acquiring write lock (goroutines may hold RLock).
	ms.teleopMu.Lock()
	if ms.teleopPipeline != nil {
		ms.teleopPipeline.stop(ctx, ms)
		ms.teleopPipeline = nil
	}
	ms.teleopMu.Unlock()

	// Servo sessions this reconfigure stops are awaited after ms.mu is released (the ramp never takes it),
	// then their ended-session records dropped, so a removed arm's handle isn't kept alive.
	var stopping []*servoEntry
	var gone []string
	defer func() {
		// ponytail: if a wait times out, last may hold one stale entry per arm until the next session on that name ends.
		_ = ms.waitServos(ctx, stopping) //nolint:errcheck // waitServos logs each failure
		for _, a := range gone {
			ms.reg.forget(a)
		}
	}()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	config, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return err
	}
	ms.conf = config

	if config.LogFilePath != "" {
		fileAppender, _ := logging.NewFileAppender(config.LogFilePath)
		ms.logger.AddAppender(fileAppender)
	}
	movementSensors := make(map[string]movementsensor.MovementSensor)
	slamServices := make(map[string]slam.Service)
	visionServices := make(map[string]vision.Service)
	components := make(map[string]resource.Resource)
	for name, dep := range deps {
		switch sub := dep.(type) {
		case framesystem.Service:
			ms.fsService = sub
		case movementsensor.MovementSensor:
			movementSensors[name.Name] = sub
		case slam.Service:
			slamServices[name.Name] = sub
		case vision.Service:
			visionServices[name.Name] = sub
		default:
			components[name.Name] = dep
		}
	}
	ms.movementSensors = movementSensors
	ms.slamServices = slamServices
	ms.visionServices = visionServices
	for name := range ms.components {
		if _, ok := components[name]; !ok {
			gone = append(gone, name)
		}
	}
	ms.reg.bumpGen()
	for arm, h := range ms.reg.all(holderServo) {
		e := h.servo
		if e.session.Stopping() { // an earlier reconfigure or stop is already ending it
			stopping = append(stopping, e) // still wait, so forget runs after its release
			continue
		}
		if ms.servoSurvives(ctx, ms.components[arm], components[arm], e) {
			ms.logger.Infof("servo session %s on %q kept across reconfigure", e.id, arm)
			continue
		}
		ms.logger.Infof("servo session %s on %q stopped across reconfigure", e.id, arm)
		e.session.BeginStop(servo.StateStopped)
		stopping = append(stopping, e)
	}
	ms.components = components

	return nil
}

// servoSurvives reports whether a session started on old can keep running on cur: the same resource value
// whose kinematics config is unchanged.
func (ms *builtIn) servoSurvives(ctx context.Context, old, cur resource.Resource, e *servoEntry) bool {
	if old == nil || cur == nil || !reflect.TypeOf(cur).Comparable() || !reflect.TypeOf(old).Comparable() || old != cur {
		return false
	}
	a, ok := cur.(arm.Arm)
	if !ok {
		return false
	}
	kin, err := a.Kinematics(ctx)
	if err != nil {
		return false
	}
	cfg, err := json.Marshal(kin)
	return err == nil && bytes.Equal(cfg, e.config)
}

// Stop ramps every servo session to a stop and waits for them (motion.Service is an Actuator).
func (ms *builtIn) Stop(ctx context.Context, extra map[string]interface{}) error {
	var es []*servoEntry
	ms.reg.bumpGen()
	for _, h := range ms.reg.all(holderServo) {
		h.servo.session.BeginStop(servo.StateStopped)
		es = append(es, h.servo)
	}
	return ms.waitServos(ctx, es)
}

// IsMoving reports whether any servo session is running.
func (ms *builtIn) IsMoving(ctx context.Context) (bool, error) {
	for _, h := range ms.reg.all(holderServo) {
		if h.servo.session.Status().State == servo.StateRunning {
			return true, nil
		}
	}
	return false, nil
}

func (ms *builtIn) Close(ctx context.Context) error {
	ms.teleopMu.Lock()
	if ms.teleopPipeline != nil {
		ms.teleopPipeline.stop(ctx, ms)
		ms.teleopPipeline = nil
	}
	ms.teleopMu.Unlock()

	// Refuse starts still in flight, then stop what is visible. Each wait is bounded by the session's budget.
	ms.reg.close()
	err := ms.Stop(ctx, nil)
	ms.abortStreams(ctx)
	ms.reg.forgetAll()
	ms.stopCell()

	return err
}

func (ms *builtIn) Move(ctx context.Context, req motion.MoveReq) (bool, error) {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	operation.CancelOtherWithLabel(ctx, builtinOpLabel)

	// Servo sessions on arms in the component's chain are stopped, and their streams closed, before planning
	// starts. The wait happens under ms.mu.RLock and is bounded by waitEntry; the servo ramp and session
	// goroutine must therefore never take ms.mu.
	if err := ms.stopServoForMove(ctx, req); err != nil {
		return false, err
	}
	plan, _, err := ms.plan(ctx, req, ms.logger)
	if err != nil {
		return false, err
	}
	err = ms.execute(ctx, plan.Trajectory(), math.MaxFloat64)
	return err == nil, err
}

func (ms *builtIn) MoveOnMap(ctx context.Context, req motion.MoveOnMapReq) (motion.ExecutionID, error) {
	return uuid.Nil, fmt.Errorf("MoveOnMap not supported by builtin")
}

func (ms *builtIn) MoveOnGlobe(ctx context.Context, req motion.MoveOnGlobeReq) (motion.ExecutionID, error) {
	return uuid.Nil, fmt.Errorf("MoveOnGlobeReqe not supported by builtin")
}

// GetPose is deprecated.
func (ms *builtIn) GetPose(
	ctx context.Context,
	componentName string,
	destinationFrame string,
	supplementalTransforms []*referenceframe.LinkInFrame,
	extra map[string]interface{},
) (*referenceframe.PoseInFrame, error) {
	ms.logger.Warn("GetPose is deprecated. Please switch to using the GetPose method defined on the FrameSystem service")
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return ms.fsService.GetPose(ctx, componentName, destinationFrame, supplementalTransforms, extra)
}

func (ms *builtIn) StopPlan(
	ctx context.Context,
	req motion.StopPlanReq,
) error {
	if e, ok := ms.reg.getServo(req.ComponentName); ok {
		if e.session == nil {
			return fmt.Errorf("arm %q is starting a servo session", req.ComponentName)
		}
		e.session.BeginStop(servo.StateStopped)
		return waitEntry(ctx, &e)
	}
	return fmt.Errorf("StopPlan not supported by builtin")
}

func (ms *builtIn) ListPlanStatuses(
	ctx context.Context,
	req motion.ListPlanStatusesReq,
) ([]motion.PlanStatusWithID, error) {
	return nil, fmt.Errorf("ListPlanStatuses not supported by builtin")
}

func (ms *builtIn) PlanHistory(
	ctx context.Context,
	req motion.PlanHistoryReq,
) ([]motion.PlanWithStatus, error) {
	return nil, fmt.Errorf("PlanHistory not supported by builtin")
}

// DoCommand supports the following commands, specified through the command map
//
//   - DoPlan generates and returns a Trajectory for a given move request without executing it
//     required key: DoPlan
//     input value: a motion.MoveReq, or a protojson-encoded motionpb.MoveRequest string
//     output value: a motionplan.Trajectory, plus motion.DoPlanPartialWaypoint (the number of goals
//     solved) if the plan is partial. For MoveReq requests, the Go motion client decodes these to the
//     same types.
//
//   - DoExecute takes a Trajectory and executes it
//     required key: DoExecute
//     input value: a motionplan.Trajectory
//     output value: a bool
//
// Streaming:
//
// Arm-streaming sessions are started via the TempStreamArmJointPositions RPC (see
// motion.Service), one session per arm at a time. DoStreamStatus returns a running session's
// diagnostics, given the arm's name.
//
//	DoStreamStatus: reports the named arm's running session's diagnostics, if any. The response is
//	empty when no session is running for the arm.
//	  request:  {"stream_status": {"arm": "myArm"}}
//	  response: {
//	               "diagnostics_window_secs": 60,       // the running session's window; 0 means no
//	                                                     // details are being retained
//	               "last_window_details": {...}         // diagnostics.SingleSessionLastWindowDetails;
//	                                                     // present only when the window is positive
//	             }
func (ms *builtIn) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	// Handle teleop commands first (they manage their own locking).
	if resp, handled, err := ms.handleTeleopCommand(ctx, cmd); handled {
		return resp, err
	}

	// Handle arm-streaming commands (they manage their own locking).
	if resp, handled, err := ms.handleStreamCommand(ctx, cmd); handled {
		return resp, err
	}

	// Handle servo commands (they manage their own locking, and must not queue behind ms.mu).
	if resp, handled, err := ms.handleServoCommand(ctx, cmd); handled {
		return resp, err
	}

	ms.mu.RLock()
	defer ms.mu.RUnlock()
	resp := make(map[string]interface{}, 0)
	if req, ok := cmd[DoPlan]; ok {
		moveReq, err := planRequestFromCommand(req)
		if err != nil {
			return nil, err
		}
		plan, meta, err := ms.plan(ctx, moveReq, ms.logger)
		if err != nil {
			return nil, err
		}
		if meta != nil && meta.Partial {
			resp[motion.DoPlanPartialWaypoint] = meta.GoalsProcessed
		}
		resp[DoPlan] = plan.Trajectory()
	}
	if req, ok := cmd[DoExecute]; ok {
		var trajectory motionplan.Trajectory
		if err := mapstructure.Decode(req, &trajectory); err != nil {
			return nil, err
		}
		// if included and set to true
		epsilon := math.MaxFloat64
		if val, ok := cmd[DoExecuteCheckStart]; ok {
			// we don't actually care if the value was set.
			// just ensure we always use a non zero, non negative epsilon
			epsilon, _ = val.(float64)
			if epsilon <= 0 {
				// use default allowable error in position for an input
				epsilon = defaultExecuteEpsilon // rad OR mm
			}

			resp[DoExecuteCheckStart] = "resource at starting location"
		}
		if err := ms.execute(ctx, trajectory, epsilon); err != nil {
			return nil, err
		}
		resp[DoExecute] = true
	}
	return resp, nil
}

func planRequestFromCommand(req interface{}) (motion.MoveReq, error) {
	// In-process MoveReqs go through proto so Extra has the same JSON shape as a wire request,
	// which is what the extras parsers (e.g. armplanning.DeserializePlanState) expect.
	fromMoveReq := func(r motion.MoveReq) (motion.MoveReq, error) {
		reqPB, err := r.ToProto("")
		if err != nil {
			return motion.MoveReq{}, err
		}
		return motion.MoveReqFromProto(reqPB)
	}
	switch v := req.(type) {
	case motion.MoveReq:
		return fromMoveReq(v)
	case *motion.MoveReq:
		if v == nil {
			return motion.MoveReq{}, errors.New("nil MoveReq for DoPlan")
		}
		return fromMoveReq(*v)
	}
	s, err := utils.AssertType[string](req)
	if err != nil {
		return motion.MoveReq{}, err
	}
	var moveReqProto pb.MoveRequest
	if err := protojson.Unmarshal([]byte(s), &moveReqProto); err != nil {
		return motion.MoveReq{}, err
	}
	fields := moveReqProto.Extra.AsMap()
	if extra, err := utils.AssertType[map[string]interface{}](fields["fields"]); err == nil {
		v, err := structpb.NewStruct(extra)
		if err != nil {
			return motion.MoveReq{}, err
		}
		moveReqProto.Extra = v
	}
	return motion.MoveReqFromProto(&moveReqProto)
}

func (ms *builtIn) getFrameSystem(ctx context.Context, transforms []*referenceframe.LinkInFrame) (*referenceframe.FrameSystem, error) {
	frameSys, err := framesystem.NewFromServiceMustBeConnected(ctx, ms.fsService, transforms)
	if err != nil {
		return nil, err
	}

	for fName, mods := range ms.conf.InputRangeOverride {
		f := frameSys.Frame(fName)
		if f == nil {
			return nil, fmt.Errorf("frame (%s) in input_range_override doesn't exist", fName)
		}

		ms.logger.Debugf("limit override fName: %v mods: %v f: %v", fName, mods, f)

		sm, ok := f.(*referenceframe.SimpleModel)
		if !ok {
			return nil, fmt.Errorf("can only override joints for SimpleModel for now, not %T", f)
		}

		// Resolve override keys: match by name first, then by stringified moveable-frame index
		resolved := make(map[string]referenceframe.Limit, len(mods))
		moveableNames := sm.MoveableFrameNames()
		for key, limit := range mods {
			matched := false
			for i, name := range moveableNames {
				if key == name || key == strconv.Itoa(i) {
					resolved[name] = limit
					matched = true
					break
				}
			}
			if !matched {
				return nil, fmt.Errorf("can't find mod (%s)", key)
			}
		}

		newModel, err := referenceframe.NewModelWithLimitOverrides(sm, resolved)
		if err != nil {
			return nil, err
		}

		err = frameSys.ReplaceFrame(newModel)
		if err != nil {
			return nil, err
		}
	}

	return frameSys, nil
}

func (ms *builtIn) plan(
	ctx context.Context, req motion.MoveReq, logger logging.Logger,
) (motionplan.Plan, *armplanning.PlanMeta, error) {
	frameSys, err := ms.getFrameSystem(ctx, req.WorldState.Transforms())
	if err != nil {
		return nil, nil, err
	}

	// build maps of relevant components and inputs from initial inputs
	fsInputs, err := ms.fsService.CurrentInputs(ctx)
	if err != nil {
		return nil, nil, err
	}
	logger.CDebugf(ctx, "frame system inputs: %v", fsInputs)

	movingFrame := frameSys.Frame(req.ComponentName)
	if movingFrame == nil {
		return nil, nil, fmt.Errorf("component named %s not found in robot frame system", req.ComponentName)
	}

	startState, waypoints, err := waypointsFromRequest(req, fsInputs)
	if err != nil {
		return nil, nil, err
	}
	if len(waypoints) == 0 {
		return nil, nil, errors.New("could not find any waypoints to plan for in MoveRequest. Fill in Destination or goal_state")
	}

	// The contents of waypoints can be gigantic, and if so, making copies of `extra` becomes the majority of motion planning runtime.
	// As the meaning from `waypoints` has already been extracted above into its proper data structure, there is no longer a need to
	// keep it in `extra`.
	if req.Extra != nil {
		req.Extra["waypoints"] = nil
	}

	// re-evaluate goal poses to be in the frame of World
	// TODO (RSDK-8847) : this is a workaround to help account for us not yet being able to properly synchronize simultaneous motion across
	// multiple components. If we are moving component1, mounted on arm2, to a goal in frame of component2, which is mounted on arm2, then
	// passing that raw poseInFrame will certainly result in a plan which moves arm1 and arm2. We cannot guarantee that this plan is
	// collision-free until RSDK-8847 is complete. By transforming goals to world, only one arm should move for such a plan.
	worldWaypoints := []*armplanning.PlanState{}
	solvingFrame := referenceframe.World
	for _, wp := range waypoints {
		if wp.Poses() != nil {
			step := referenceframe.FrameSystemPoses{}
			for fName, destination := range wp.Poses() {
				tf, err := frameSys.Transform(fsInputs.ToLinearInputs(), destination, solvingFrame)
				if err != nil {
					return nil, nil, err
				}
				goalPose, _ := tf.(*referenceframe.PoseInFrame)
				step[fName] = goalPose
			}
			worldWaypoints = append(worldWaypoints, armplanning.NewPlanState(step, wp.Configuration()))
		} else {
			worldWaypoints = append(worldWaypoints, wp)
		}
	}

	planOpts, err := armplanning.NewPlannerOptionsFromExtra(req.Extra)
	if err != nil {
		return nil, nil, err
	}
	var cameraArms []string
	if ms.conf.CableConstraint == nil {
		cameraArms = slices.DeleteFunc(armsCarryingCameras(frameSys, ms.components), func(name string) bool {
			_, limited := ms.conf.InputRangeOverride[name]
			if limited {
				logger.CDebugf(ctx, "arm %s carries a camera but has an input_range_override; not assuming a camera cable", name)
			}
			return limited
		})
		if len(cameraArms) > 0 {
			logger.CDebugf(ctx, "assuming camera cables run through arms %v; set cable_constraint false to disable", cameraArms)
		}
	}
	if err := ms.conf.applyCableConstraintDefaults(planOpts, req.Extra, cameraArms); err != nil {
		return nil, nil, err
	}

	// the goal is to move the component to goalPose which is specified in coordinates of goalFrameName

	obstaclesInWorldFrame, err := req.WorldState.ObstaclesInWorldFrame(frameSys, fsInputs)
	if err != nil {
		return nil, nil, err
	}

	planRequest := &armplanning.PlanRequest{
		FrameSystem:           frameSys,
		Goals:                 worldWaypoints,
		StartState:            startState,
		ObstaclesInWorldFrame: obstaclesInWorldFrame,
		Constraints:           req.Constraints,
		PlannerOptions:        planOpts,
	}

	start := time.Now()
	plan, meta, err := armplanning.PlanMotion(ctx, logger, planRequest)
	if ms.conf.shouldWritePlan(start, err) {
		var traceID string
		if span := trace.FromContext(ctx); span != nil {
			traceID = span.SpanContext().TraceID().String()
		}

		// Extract plan tag from extra if provided
		var planTag string
		if req.Extra != nil {
			if tag, ok := req.Extra["plan_tag"].(string); ok {
				planTag = tag
			}
		}

		err := ms.writePlanRequest(planRequest, plan, meta, start, traceID, planTag, err)
		if err != nil {
			ms.logger.Warnf("couldn't write plan: %v", err)
		}
	}
	return plan, meta, err
}

// planTeleopMulti plans a trajectory for multiple components simultaneously.
// It builds a multi-frame goal from the given poses map, allowing the planner
// to find paths for all arms jointly (self-collision between the arms is still
// enforced by the frame system's default collision checking).
//
// NOTE: unlike plan(), this path intentionally omits WorldState and Constraints
// from the PlanRequest. Teleop replans continuously at interactive rates, so it
// trades external-obstacle and custom-constraint checking for planning latency.
// If a teleop deployment needs world-obstacle avoidance, that tradeoff must be
// revisited (thread WorldState/Constraints through from the component's MoveReq).
func (ms *builtIn) planTeleopMulti(
	ctx context.Context,
	goals referenceframe.FrameSystemPoses,
	extra map[string]interface{},
	frameSys *referenceframe.FrameSystem,
	fsInputs referenceframe.FrameSystemInputs,
	logger logging.Logger,
) (motionplan.Plan, error) {
	ctx, span := trace.StartSpan(ctx, "motion::builtin::planTeleopMulti")
	defer span.End()

	// Transform all goal poses to world frame.
	worldGoals := make(referenceframe.FrameSystemPoses, len(goals))
	for fName, destination := range goals {
		tf, err := frameSys.Transform(fsInputs.ToLinearInputs(), destination, referenceframe.World)
		if err != nil {
			return nil, err
		}
		goalPose, _ := tf.(*referenceframe.PoseInFrame)
		worldGoals[fName] = goalPose
	}

	startState := armplanning.NewPlanState(nil, fsInputs)
	goalState := armplanning.NewPlanState(worldGoals, nil)

	planOpts, err := armplanning.NewPlannerOptionsFromExtra(extra)
	if err != nil {
		return nil, err
	}

	planRequest := &armplanning.PlanRequest{
		FrameSystem:    frameSys,
		Goals:          []*armplanning.PlanState{goalState},
		StartState:     startState,
		PlannerOptions: planOpts,
	}

	plan, _, err := armplanning.PlanMotion(ctx, logger, planRequest)
	return plan, err
}

func (ms *builtIn) execute(ctx context.Context, trajectory motionplan.Trajectory, epsilon float64) error {
	// Batch GoToInputs calls if possible; components may want to blend between inputs
	combinedSteps := []map[string][][]referenceframe.Input{}
	currStep := map[string][][]referenceframe.Input{}
	for i, step := range trajectory {
		if i == 0 {
			for name, inputs := range step {
				if len(inputs) == 0 {
					continue
				}

				res, ok := ms.components[name]
				if !ok {
					return fmt.Errorf("plan had step for resource %s but the motion service is not aware of a component of that name", name)
				}
				ie, ok := res.(framesystem.InputEnabled)
				if !ok {
					return fmt.Errorf("plan had step for resource %s but it is not input-enabled", name)
				}
				curr, err := ie.CurrentInputs(ctx)
				if err != nil {
					return err
				}
				if referenceframe.InputsLinfDistance(curr, inputs) > epsilon {
					return fmt.Errorf("component %v is not within %v of the current position. Expected inputs %v current inputs %v",
						name, epsilon, inputs, curr)
				}
				currStep[name] = append(currStep[name], inputs)
			}
			continue
		}
		changed := ""
		if len(currStep) > 0 {
			reset := false
			// Check if the current step moves only the same components as the previous step
			// If so, batch the inputs
			for name, inputs := range step {
				if len(inputs) == 0 {
					continue
				}
				if priorInputs, ok := currStep[name]; ok {
					for i, input := range inputs {
						if input != priorInputs[len(priorInputs)-1][i] {
							if changed == "" {
								changed = name
							}
							if changed != "" && changed != name {
								// If the current step moves different components than the previous step, reset the batch
								reset = true
								break
							}
						}
					}
				} else {
					// Previously moved components are no longer moving
					reset = true
				}
				if reset {
					break
				}
			}
			if reset {
				combinedSteps = append(combinedSteps, currStep)
				currStep = map[string][][]referenceframe.Input{}
			}
			for name, inputs := range step {
				if len(inputs) == 0 {
					continue
				}
				currStep[name] = append(currStep[name], inputs)
			}
		}
	}
	combinedSteps = append(combinedSteps, currStep)

	for _, step := range combinedSteps {
		for name, inputs := range step {
			if len(inputs) == 0 {
				continue
			}
			res, ok := ms.components[name]
			if !ok {
				return fmt.Errorf("plan had step for resource %s but it was not found in the motion", name)
			}
			ie, ok := res.(framesystem.InputEnabled)
			if !ok {
				return fmt.Errorf("plan had step for resource %s but it is not input-enabled", name)
			}
			if err := ie.GoToInputs(ctx, inputs...); err != nil {
				// If there is an error on GoToInputs, stop the component if possible before returning the error
				if actuator, ok := ie.(inputEnabledActuator); ok {
					//nolint:errcheck
					_ = actuator.Stop(context.WithoutCancel(ctx), nil)
				}
				return fmt.Errorf("error moving component %s to inputs %v: %w", name, inputs, err)
			}
		}
	}
	return nil
}

func waypointsFromRequest(
	req motion.MoveReq,
	fsInputs referenceframe.FrameSystemInputs,
) (*armplanning.PlanState, []*armplanning.PlanState, error) {
	var startState *armplanning.PlanState
	var waypoints []*armplanning.PlanState
	var err error

	if startStateIface, ok := req.Extra["start_state"]; ok {
		if startStateMap, ok := startStateIface.(map[string]interface{}); ok {
			startState, err = armplanning.DeserializePlanState(startStateMap)
			if err != nil {
				return nil, nil, err
			}
		} else {
			return nil, nil, errors.New("extras start_state could not be interpreted as map[string]interface{}")
		}
		if len(startState.Configuration()) == 0 {
			return nil, nil, fmt.Errorf("can't specify start_state without joint configuration")
		}
	} else {
		startState = armplanning.NewPlanState(nil, fsInputs)
	}

	if waypointsIface, ok := req.Extra["waypoints"]; ok {
		if waypointsIfaceList, ok := waypointsIface.([]interface{}); ok {
			for _, wpIface := range waypointsIfaceList {
				if wpMap, ok := wpIface.(map[string]interface{}); ok {
					wp, err := armplanning.DeserializePlanState(wpMap)
					if err != nil {
						return nil, nil, err
					}
					waypoints = append(waypoints, wp)
				} else {
					return nil, nil, errors.New("element in extras waypoints could not be interpreted as map[string]interface{}")
				}
			}
		} else {
			return nil, nil, errors.New("Invalid 'waypoints' extra type. Expected an array")
		}
	}

	// If goal state is specified, it overrides the request goal
	if goalStateIface, ok := req.Extra["goal_state"]; ok {
		if goalStateMap, ok := goalStateIface.(map[string]interface{}); ok {
			goalState, err := armplanning.DeserializePlanState(goalStateMap)
			if err != nil {
				return nil, nil, err
			}
			waypoints = append(waypoints, goalState)
		} else {
			return nil, nil, errors.New("extras goal_state could not be interpreted as map[string]interface{}")
		}
	} else if req.Destination != nil {
		goalState := armplanning.NewPlanState(referenceframe.FrameSystemPoses{req.ComponentName: req.Destination}, nil)
		waypoints = append(waypoints, goalState)
	}
	return startState, waypoints, nil
}

func (ms *builtIn) writePlanRequest(
	req *armplanning.PlanRequest, plan motionplan.Plan, meta *armplanning.PlanMeta, start time.Time, traceID, planTag string, planError error,
) error {
	planExtra := fmt.Sprintf("-goals-%d", len(req.Goals))
	if planError != nil {
		planExtra += "-err"
	}
	if meta.GoalsCBIRRTSolved > 0 {
		planExtra = fmt.Sprintf("%v-cbirrt%d", planExtra, meta.GoalsCBIRRTSolved)
	}

	if plan != nil {
		totalL2 := 0.0

		t := plan.Trajectory()
		for idx := 1; idx < len(t); idx++ {
			for k := range t[idx] {
				myl2n := referenceframe.InputsL2Distance(t[idx-1][k], t[idx][k])
				totalL2 += myl2n
			}
		}

		planExtra += fmt.Sprintf("-traj-%d-l2-%0.2f", len(t), totalL2)
	}

	// Add plan tag to filename if provided
	if planTag != "" {
		planExtra += fmt.Sprintf("-%s", planTag)
	}

	fn := fmt.Sprintf("plan-%s-ms-%d-%s.json",
		time.Now().Format(time.RFC3339), int(time.Since(start).Milliseconds()), planExtra)

	// Type tags so data manager can infer a stable filter on arbitrary-file upload.
	const motionPlanTypeTag = "motion-plan"
	const motionPlanErrTypeTag = "motion-plan-err"
	tags := []string{}
	if plan != nil {
		tags = append(tags, "tag="+motionPlanTypeTag)
	} else {
		tags = append(tags, "tag="+motionPlanErrTypeTag)
	}
	if ms.conf.PlanDirectoryIncludeTraceID && traceID != "" {
		tags = append(tags, "tag="+traceID)
	}
	parts := append([]string{ms.conf.PlanFilePath}, tags...)
	fn = filepath.Join(append(parts, fn)...)

	dir := filepath.Dir(fn)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	ms.logger.Infof("writing plan to %s", fn)
	return req.WriteRequestAndResponseToFile(fn, plan)
}
