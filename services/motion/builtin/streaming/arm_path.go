package streaming

import (
	"context"
	"errors"
	"fmt"

	arm "go.viam.com/rdk/components/arm"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion"
)

// ArmPath is one arm's part of a coordinated move: the joint positions it passes through and the
// limits it moves within.
type ArmPath struct {
	Arm       arm.Arm
	Waypoints [][]referenceframe.Input
	// Limits bounds the arm's joint velocities and accelerations, per joint or for all joints.
	// MaxTCPSpeedMPerSec is not supported.
	Limits arm.MoveOptions
}

// Supported reports whether a implements MoveThroughJointPositionsStreamed. It opens a stream and
// ends it before sending any point, so the arm does not move. An error other than the arm saying
// the method is unimplemented is returned as is.
func Supported(ctx context.Context, a arm.Arm) (bool, error) {
	batches := make(chan []arm.TrajectoryPoint)
	close(batches)
	responses := make(chan arm.Response)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range responses {
		}
	}()
	err := a.MoveThroughJointPositionsStreamed(ctx, batches, responses, nil)
	close(responses)
	<-drained
	if rdkgrpc.IsUnimplementedError(err) {
		return false, nil
	}
	return err == nil, err
}

// trajectoryOptions returns the options for one trajex session over every path's joints, in
// order: the streaming defaults, with each arm's limits laid out per joint.
func trajectoryOptions(paths []ArmPath) (StreamOptions, error) {
	opts := NewStreamOptions(motion.TempStreamOptions{})
	opts.DiagnosticsWindow = 0
	opts.MoveOptions = arm.MoveOptions{}
	for _, p := range paths {
		if len(p.Waypoints) == 0 {
			return StreamOptions{}, fmt.Errorf("arm %q has no waypoints", p.Arm.Name().ShortName())
		}
		if p.Limits.MaxTCPSpeedMPerSec != nil {
			return StreamOptions{}, fmt.Errorf("arm %q: max_tcp_speed is not supported when moving several arms together",
				p.Arm.Name().ShortName())
		}
		joints := len(p.Waypoints[0])
		vel, err := perJoint(p.Limits.MaxVelRadsJoints, p.Limits.MaxVelRads, joints)
		if err != nil {
			return StreamOptions{}, fmt.Errorf("arm %q max velocity: %w", p.Arm.Name().ShortName(), err)
		}
		acc, err := perJoint(p.Limits.MaxAccRadsJoints, p.Limits.MaxAccRads, joints)
		if err != nil {
			return StreamOptions{}, fmt.Errorf("arm %q max acceleration: %w", p.Arm.Name().ShortName(), err)
		}
		opts.MoveOptions.MaxVelRadsJoints = append(opts.MoveOptions.MaxVelRadsJoints, vel...)
		opts.MoveOptions.MaxAccRadsJoints = append(opts.MoveOptions.MaxAccRadsJoints, acc...)
	}
	if err := opts.Validate(); err != nil {
		return StreamOptions{}, err
	}
	return opts, nil
}

func perJoint(joints []float64, all float64, dof int) ([]float64, error) {
	if len(joints) > 0 {
		if len(joints) != dof {
			return nil, fmt.Errorf("has %d per-joint limits, but the arm has %d joints", len(joints), dof)
		}
		return joints, nil
	}
	if all <= 0 {
		return nil, errors.New("must be set and positive")
	}
	out := make([]float64, dof)
	for i := range out {
		out[i] = all
	}
	return out, nil
}

// concatWaypoints returns the paths' waypoints joined into one joint vector per waypoint, in the
// order of paths.
func concatWaypoints(paths []ArmPath) ([][]referenceframe.Input, error) {
	n := len(paths[0].Waypoints)
	out := make([][]referenceframe.Input, n)
	for _, p := range paths {
		if len(p.Waypoints) != n {
			return nil, fmt.Errorf("arm %q has %d waypoints, but arm %q has %d",
				p.Arm.Name().ShortName(), len(p.Waypoints), paths[0].Arm.Name().ShortName(), n)
		}
		for i, wp := range p.Waypoints {
			if len(wp) != len(p.Waypoints[0]) {
				return nil, fmt.Errorf("arm %q waypoint %d has %d joints, but its first has %d",
					p.Arm.Name().ShortName(), i, len(wp), len(p.Waypoints[0]))
			}
			out[i] = append(out[i], wp...)
		}
	}
	return out, nil
}
