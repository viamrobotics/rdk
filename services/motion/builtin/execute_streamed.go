package builtin

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"go.uber.org/multierr"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/motion/builtin/streaming"
)

const (
	// streamedBatch is how many trajectory points are sent to an arm at a time.
	streamedBatch = 10
	// streamedStopTimeout bounds how long stopping the arms after a failure may take.
	streamedStopTimeout = time.Minute
)

// streamedArm is one arm's part of a trajectory that several arms move along together.
type streamedArm struct {
	name   string
	arm    arm.Arm
	points []arm.TrajectoryPoint
}

// executeStreamed runs the whole trajectory as one smooth motion if two or more components move in
// it, all of them are arms, and all of them support streaming. The arms' joints are timed together, so
// at any time every arm is at the same place along the planned path, and each arm is streamed its own
// joints. It reports whether it took the trajectory; if not, nothing has moved.
//
// Only a streamed move can keep to opts. So if they aren't nil, a lone arm is streamed too, and it's an
// error if the trajectory can't be streamed.
func (ms *builtIn) executeStreamed(
	ctx context.Context, trajectory motionplan.Trajectory, opts *arm.MoveOptions,
) (bool, error) {
	arms, waypoints, err := ms.armsAndWaypoints(ctx, trajectory)
	if err == nil && len(arms) < 2 && (opts == nil || len(arms) == 0) {
		return false, ctx.Err()
	}
	if err == nil {
		err = allStream(ctx, arms)
	}
	var points []arm.TrajectoryPoint
	if err == nil {
		limits := streaming.NewStreamOptions(motion.TempStreamOptions{MoveOptions: opts}).MoveOptions
		if points, err = streaming.TimePath(ctx, waypoints, limits); err != nil && opts == nil && ctx.Err() == nil {
			ms.logger.CWarnf(ctx, "couldn't time a streamed move: %v", err)
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		if opts != nil {
			return false, fmt.Errorf("can't move with %s, which need a streamed move: %w", motion.MoveOptionsKey, err)
		}
		ms.logger.CDebugf(ctx, "can't stream this move, moving in steps instead: %v", err)
		return false, nil
	}

	offset := 0
	for i := range arms {
		dof := len(trajectory[0][arms[i].name])
		arms[i].points = make([]arm.TrajectoryPoint, 0, len(points))
		for _, p := range points {
			arms[i].points = append(arms[i].points, arm.TrajectoryPoint{
				Time:      p.Time,
				Positions: p.Positions[offset : offset+dof],
				Constraints: &arm.KinematicConstraints{
					Velocities:    p.Constraints.Velocities[offset : offset+dof],
					Accelerations: p.Constraints.Accelerations[offset : offset+dof],
				},
			})
		}
		offset += dof
	}
	return true, streamTogether(ctx, ms.logger, arms)
}

// armsAndWaypoints returns the arms that move in trajectory, and the trajectory as waypoints of those
// arms' joints side by side. It's an error if anything else moves, or an arm has a joint that isn't
// revolute, since the timing limits are angular.
func (ms *builtIn) armsAndWaypoints(
	ctx context.Context, trajectory motionplan.Trajectory,
) ([]streamedArm, [][]referenceframe.Input, error) {
	if len(trajectory) == 0 {
		return nil, nil, nil
	}
	at := map[string][]referenceframe.Input{}
	for name, inputs := range trajectory[0] {
		at[name] = inputs
	}
	moving := map[string]bool{}
	for _, step := range trajectory {
		for name, inputs := range step {
			if len(inputs) == 0 {
				continue
			}
			if len(inputs) != len(at[name]) {
				return nil, nil, fmt.Errorf("the plan doesn't start with all of %s's joints", name)
			}
			if movesFrom(at[name], [][]referenceframe.Input{inputs}) {
				moving[name] = true
			}
		}
	}

	arms := make([]streamedArm, 0, len(moving))
	for name := range moving {
		a, ok := ms.components[name].(arm.Arm)
		if !ok {
			return nil, nil, fmt.Errorf("%s isn't an arm", name)
		}
		if !allRevolute(ctx, a, len(at[name])) {
			return nil, nil, fmt.Errorf("%s has joints that aren't revolute", name)
		}
		arms = append(arms, streamedArm{name: name, arm: a})
	}
	sort.Slice(arms, func(i, j int) bool { return arms[i].name < arms[j].name })

	waypoints := make([][]referenceframe.Input, 0, len(trajectory))
	for _, step := range trajectory {
		var wp []referenceframe.Input
		for _, a := range arms {
			if inputs := step[a.name]; len(inputs) > 0 {
				at[a.name] = inputs
			}
			wp = append(wp, at[a.name]...)
		}
		waypoints = append(waypoints, wp)
	}
	return arms, waypoints, nil
}

// allRevolute reports whether every joint of a is revolute. Like the arm client, it takes an arm
// without kinematics to be revolute.
func allRevolute(ctx context.Context, a arm.Arm, dof int) bool {
	model, err := a.Kinematics(ctx)
	if err != nil || model == nil {
		return true
	}
	revolute := referenceframe.RevoluteDoF(model)
	return len(revolute) == dof && !slices.Contains(revolute, false)
}

// allStream returns an error if any of the arms doesn't support streaming. The only way to find out is to try, so it
// opens a stream to each and ends it without sending any points. Finding out before anything moves
// matters: once one arm is moving, it's too late to choose another way.
func allStream(ctx context.Context, arms []streamedArm) error {
	errs := make([]error, len(arms))
	var wg sync.WaitGroup
	for i, a := range arms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = streamTo(ctx, a.arm, nil)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("%s doesn't support streaming: %w", arms[i].name, err)
		}
	}
	return nil
}

// streamTogether streams each arm its points, all at the same time, and waits for all of them. If any
// fails, the rest are cancelled and every one of them is stopped.
func streamTogether(ctx context.Context, logger logging.Logger, arms []streamedArm) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var once sync.Once
	var firstErr error
	var wg sync.WaitGroup
	for _, a := range arms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := streamTo(streamCtx, a.arm, a.points); err != nil {
				// The rest fail too, from being cancelled; only the first error says why.
				once.Do(func() { firstErr = fmt.Errorf("error streaming a trajectory to %s: %w", a.name, err) })
				cancel()
			}
		}()
	}
	wg.Wait()
	if firstErr == nil {
		return nil
	}

	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), streamedStopTimeout)
	defer stopCancel()
	stopErrs := make([]error, len(arms))
	for i, a := range arms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.arm.Stop(stopCtx, nil); err != nil {
				logger.CErrorf(ctx, "couldn't stop %s after a failed move: %v", a.name, err)
				stopErrs[i] = fmt.Errorf("failed to stop %s, it may still be moving: %w", a.name, err)
			}
		}()
	}
	wg.Wait()
	return multierr.Combine(append([]error{firstErr}, stopErrs...)...)
}

// streamTo streams points to a and waits for it to finish moving through them.
func streamTo(ctx context.Context, a arm.Arm, points []arm.TrajectoryPoint) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	batches := make(chan []arm.TrajectoryPoint)
	responses := make(chan arm.Response)
	returned := make(chan struct{})
	var armErr error
	var drained sync.WaitGroup
	drained.Add(1)
	go func() {
		defer drained.Done()
		for range responses {
		}
	}()
	go func() {
		defer close(returned)
		armErr = a.MoveThroughJointPositionsStreamed(ctx, batches, responses, nil)
	}()

	unsent := 0
send:
	for i := 0; i < len(points); i += streamedBatch {
		select {
		case batches <- points[i:min(i+streamedBatch, len(points))]:
		case <-returned:
			unsent = len(points) - i
			break send
		case <-ctx.Done():
			break send
		}
	}
	close(batches)
	<-returned
	close(responses)
	drained.Wait()

	if armErr != nil {
		return armErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if unsent > 0 {
		return fmt.Errorf("the arm ended the stream with %d of %d points unsent", unsent, len(points))
	}
	return nil
}
