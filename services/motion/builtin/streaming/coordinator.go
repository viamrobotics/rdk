//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package streaming

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/multierr"

	arm "go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/motion/builtin/streaming/diagnostics"
)

// Run executes a streaming session through one trajex session and one arm stream RPC.
// If jpCh is closed, it samples everything out of the trajex session and sends it to the
// arm, then waits for the arm to have finished executing before returning.
//
// --- An important note on backpressure --
//
// The arm provides backpressure to sampling out of trajex in that `Run` maintains an
// estimate of how much runway the arm has buffered on its side, and only samples out of
// trajex enough to keep that runway topped up to the user-configured ArmSideTargetRunway.
//
// This motion service returns the runway buffered on its side via 'acks', which the caller
// can use asa backpressure mechanism: the client can wait to send the next target until the
// runway is under the client's desired threshold. Otherwise, if the client sends
// joint positions faster than the arm executes them as per the trajectory output by trajex,
// trajectory simply accumulates inside the trajex session.
// Note that if, on the other hand, the client sends joint positions *slower* than the arm
// executes them (as per the trajectory output by trajex), `Run` will run out of pvat points
// to send to the arm, and the arm will (typically, depending on the arm implementation) fault.
func Run(
	ctx context.Context,
	logger logging.Logger,
	a arm.Arm,
	opts StreamOptions,
	jpCh <-chan []referenceframe.Input,
	seed []referenceframe.Input,
	diagnostics *diagnostics.SingleSessionDiagnostics,
	acks chan<- motion.TempStreamResponse,
) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	if acks == nil {
		return errors.New("streaming: acks channel must be non-nil")
	}

	return runOnArms(ctx, []armJoints{{arm: a, joints: len(seed)}}, diagnostics, func(ctx context.Context, arms *armGroup) error {
		ts := &trajexSession{logger: logger, opts: opts, diagnostics: diagnostics}
		if opts.MoveOptions.MaxTCPSpeedMPerSec != nil {
			model, err := a.Kinematics(ctx)
			if err != nil {
				return fmt.Errorf("get the arm's kinematics for max_tcp_speed: %w", err)
			}
			ts.model = model
		}
		if err := ts.startSession(seed); err != nil {
			return fmt.Errorf("startSession (seed=%v): %w", seed, err)
		}
		defer ts.close()
		return followTargets(ctx, ts, arms, opts, jpCh, diagnostics, acks)
	})
}

func followTargets(
	ctx context.Context,
	ts *trajexSession,
	arms *armGroup,
	opts StreamOptions,
	jpCh <-chan []referenceframe.Input,
	diagnostics *diagnostics.SingleSessionDiagnostics,
	acks chan<- motion.TempStreamResponse,
) error {
	targetRunway := opts.ArmSideTargetRunway

	sendToArmTicker := time.NewTicker(opts.SendToArmInterval)
	defer sendToArmTicker.Stop()

	for {
		select {
		// Cancel was called.
		case <-ctx.Done():
			return ctx.Err()

		// A new set of joint positions is available.
		case jp, ok := <-jpCh:
			if !ok {
				// jpCh closed: no more targets can arrive, so nothing can pivot the remaining
				// trajectory. Send all of it to the arm now.
				return sendRest(ctx, ts, arms, targetRunway)
			}
			diagnostics.RecordReceivedJointPositionTargetEvent()

			// Add the new joint positions to the trajex session.
			if err := ts.addJointPositionsToSession(ctx, jp); err != nil {
				return fmt.Errorf("addJointPositionsToSession (lastJointPositions=%v): %w", ts.lastJointPositions, err)
			}

			diagnostics.RecordArmRunway(arms.currentEstimatedRunwayInArm())
			trajexRunway := ts.trajexRunway()
			diagnostics.RecordTrajexRunway(trajexRunway)
			runwayMs := int32(trajexRunway.Milliseconds())
			select {
			case acks <- motion.TempStreamResponse{MotionSideCurrentRunwayMs: &runwayMs}:
			case <-ctx.Done():
				return ctx.Err()
			}

			// Top up in case we missed the last tick.
			if err := topUp(ctx, ts, arms, targetRunway); err != nil {
				return err
			}

		// Time to check whether the arm's runway needs topping up.
		case <-sendToArmTicker.C:
			diagnostics.RecordArmRunway(arms.currentEstimatedRunwayInArm())
			diagnostics.RecordTrajexRunway(ts.trajexRunway())
			if err := topUp(ctx, ts, arms, targetRunway); err != nil {
				return err
			}
		}
	}
}

// TrajexAvailable reports whether this build includes trajex, which RunTrajectory needs.
const TrajexAvailable = true

// RunTrajectory moves several arms through their paths together, as one motion: at every moment
// all arms are at the same point along their paths, so waypoint i of every path is passed at the
// same time. It derives a single time-optimal trajectory over all of the arms' joints at once,
// within each joint's limits, so the arm whose joints need longest sets the pace for the others,
// and streams each arm its own part of it on a shared clock. Corners between waypoints are blended
// within trajex's path tolerance rather than passed exactly. It returns once every arm has
// finished, and if any arm fails it stops all of them.
func RunTrajectory(ctx context.Context, logger logging.Logger, paths []ArmPath) error {
	opts, err := trajectoryOptions(paths)
	if err != nil {
		return err
	}
	waypoints, err := concatWaypoints(paths)
	if err != nil {
		return err
	}
	members := make([]armJoints, len(paths))
	for i, p := range paths {
		members[i] = armJoints{arm: p.Arm, joints: len(p.Waypoints[0])}
	}
	diag := diagnostics.New(0)
	return runOnArms(ctx, members, diag, func(ctx context.Context, arms *armGroup) error {
		ts := &trajexSession{logger: logger, opts: opts, diagnostics: diag}
		if err := ts.startSession(waypoints[0]); err != nil {
			return fmt.Errorf("startSession (start=%v): %w", waypoints[0], err)
		}
		defer ts.close()
		for _, wp := range waypoints[1:] {
			if err := ts.addJointPositionsToSession(ctx, wp); err != nil {
				return fmt.Errorf("addJointPositionsToSession (lastJointPositions=%v): %w", ts.lastJointPositions, err)
			}
		}
		return sendRest(ctx, ts, arms, opts.ArmSideTargetRunway)
	})
}

// runOnArms opens a stream to each arm and runs body, which sends the arms their trajectory.
// When body succeeds, runOnArms waits for every arm to finish executing it. When body or any arm
// fails, it ends every stream and stops every arm, so no arm is left following a trajectory that
// the others have abandoned.
func runOnArms(
	ctx context.Context,
	members []armJoints,
	diagnostics *diagnostics.SingleSessionDiagnostics,
	body func(context.Context, *armGroup) error,
) error {
	// Derive a cancelable ctx so error returns can end the arm RPCs.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	arms := newArmGroup(ctx, members, diagnostics)

	stopAfter := func(err error) error {
		if stopErr := arms.stop(ctx); stopErr != nil {
			return multierr.Combine(err, fmt.Errorf("failed to stop arm, arm not guaranteed to be stopped: %w", stopErr))
		}
		return fmt.Errorf("arm stopped after session error: %w", err)
	}

	if err := body(ctx, arms); err != nil {
		// Cancel first so that the RPCs get interrupted. arms.close() will typically return a
		// cancellation error (due to the cancel()), but if an arm independently errored just
		// before cancel(), arms.close() will return that error instead.
		cancel()
		if closeErr := arms.close(); closeErr != nil {
			err = multierr.Combine(err, fmt.Errorf("failed to close arm stream: %w", closeErr))
		}
		return stopAfter(err)
	}
	// Close first to signal that the RPCs can finish. This blocks until every arm reports that
	// it has completed executing its stream.
	if closeErr := arms.close(); closeErr != nil {
		return stopAfter(fmt.Errorf("failed to close arm stream: %w", closeErr))
	}
	return nil
}

func topUp(ctx context.Context, ts *trajexSession, arms *armGroup, targetRunway time.Duration) error {
	deficit := targetRunway - arms.currentEstimatedRunwayInArm()
	if deficit <= 0 {
		return nil
	}
	pvats, err := ts.sampleAtLeast(ctx, deficit)
	if err != nil {
		return fmt.Errorf("sample (lastJointPositions=%v): %w", ts.lastJointPositions, err)
	}
	return arms.send(ctx, pvats)
}

// sendRest samples everything left in ts and sends it to the arms in targetRunway-sized batches,
// as fast as the arms accept it.
func sendRest(ctx context.Context, ts *trajexSession, arms *armGroup, targetRunway time.Duration) error {
	for {
		pvats, err := ts.sampleAtLeast(ctx, targetRunway)
		if err != nil {
			return fmt.Errorf("sample (lastJointPositions=%v): %w", ts.lastJointPositions, err)
		}
		if len(pvats) == 0 {
			return nil
		}
		if err := arms.send(ctx, pvats); err != nil {
			return err
		}
	}
}
