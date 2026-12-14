package armplanning

import (
	"context"
	"errors"
	"math"
	"os"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

var errTrackNotApplicable = errors.New("tracking applies to one shared-frames constraint with a linear constraint")

func trackEnabled() bool { return os.Getenv("RDK_TRACK") == "1" }

// planTrack plans a multi-goal linear move for a shared-frames pair by tracking: each arm is solved by local
// IK from goal to goal, one constraint checker covers the whole line, and straightness is checked by FK.
// Like planMultiWaypoint it returns the trajectory so far and how many goals it reached, even with an error.
func planTrack(ctx context.Context, logger logging.Logger, request *PlanRequest) ([]*referenceframe.LinearInputs, int, error) {
	c := request.Constraints
	if c == nil || len(c.SharedFrames) != 1 || len(c.LinearConstraint) != 1 || len(c.PseudolinearConstraint) != 0 ||
		len(c.OrientationConstraint) != 0 {
		return nil, 0, errTrackNotApplicable
	}
	sfc, lc := c.SharedFrames[0], c.LinearConstraint[0]
	if len(sfc.Frames) != 2 {
		return nil, 0, errTrackNotApplicable
	}
	fs := request.FrameSystem
	start := request.StartState.LinearConfiguration()

	// The line is checked here by FK, so the shared checker carries everything but the linear constraint,
	// which the planner defines per segment.
	loose := *request
	lcons := *c
	lcons.LinearConstraint = nil
	loose.Constraints = &lcons
	pm, err := newPlanManager(ctx, logger, &loose, &PlanMeta{})
	if err != nil {
		return nil, 0, err
	}
	var targets []spatialmath.Pose
	var last referenceframe.FrameSystemPoses
	for _, g := range request.Goals {
		p, err := g.ComputePoses(ctx, fs)
		if err != nil {
			return nil, 0, err
		}
		pif, ok := p[sfc.Frames[0]]
		if !ok || pif.Parent() != referenceframe.World {
			return nil, 0, errTrackNotApplicable
		}
		targets, last = append(targets, pif.Pose()), p
	}
	if len(targets) == 0 {
		return nil, 0, errTrackNotApplicable
	}
	psc, err := NewPlanSegmentContext(ctx, pm.pc, start, last)
	if err != nil {
		return nil, 0, err
	}
	var arms [2]string
	var fol [2]follower
	for k := range 2 {
		arm, err := movingArm(fs, sfc.Frames[k])
		if err != nil {
			return nil, 0, errTrackNotApplicable
		}
		arms[k] = arm.Name()
		if fol[k], err = newFollower(fs, start, sfc.Frames[k]); err != nil {
			return nil, 0, err
		}
	}
	solver, err := ik.CreateNloptSolver(logger, -1, true, true, time.Second)
	if err != nil {
		return nil, 0, err
	}
	grip := func(li *referenceframe.LinearInputs) (spatialmath.Pose, error) {
		tf, err := fs.Transform(li, referenceframe.NewZeroPoseInFrame(sfc.Frames[0]), referenceframe.World)
		if err != nil {
			return nil, err
		}
		return tf.(*referenceframe.PoseInFrame).Pose(), nil
	}
	lerp := func(a, b *referenceframe.LinearInputs, f float64) *referenceframe.LinearInputs {
		out := a.Copy()
		for _, n := range arms {
			x, y := a.Get(n), b.Get(n)
			v := make([]referenceframe.Input, len(x))
			for j := range x {
				v[j] = x[j] + (y[j]-x[j])*f
			}
			out.Put(n, v)
		}
		return out
	}
	// off is how far the joint-interpolated grip strays from the straight line between two grip poses, with
	// orientation error scaled into the line tolerance's units.
	off := func(a, b *referenceframe.LinearInputs) (float64, error) {
		pa, err := grip(a)
		if err != nil {
			return 0, err
		}
		pb, err := grip(b)
		if err != nil {
			return 0, err
		}
		worst := 0.0
		for _, f := range []float64{0.25, 0.5, 0.75} {
			want := spatialmath.Interpolate(pa, pb, f)
			got, err := grip(lerp(a, b, f))
			if err != nil {
				return 0, err
			}
			worst = math.Max(worst, got.Point().Distance(want.Point()))
			if lc.OrientationToleranceDegs > 0 {
				deg := spatialmath.QuatToR3AA(spatialmath.OrientationBetween(got.Orientation(), want.Orientation()).Quaternion()).Norm() * 180 / math.Pi
				worst = math.Max(worst, deg/lc.OrientationToleranceDegs*lc.LineToleranceMm)
			}
		}
		return worst, nil
	}
	traj := []*referenceframe.LinearInputs{start}
	var add func(from, to spatialmath.Pose, depth int) error
	add = func(from, to spatialmath.Pose, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		prev := traj[len(traj)-1]
		cfg := prev.Copy()
		var solveErr error
		for k := range 2 {
			q, err := fol[k].solveWithin(ctx, solver, prev.Get(arms[k]), to, 0.3)
			if err != nil {
				solveErr = err
				break
			}
			cfg.Put(arms[k], q)
		}
		d := math.Inf(1)
		if solveErr == nil {
			var err error
			if d, err = off(prev, cfg); err != nil {
				return err
			}
		}
		// A far target is out of the local solve's reach; halving the step brings it back in.
		if solveErr != nil && (depth >= 8 || from.Point().Distance(to.Point()) < 1) {
			return solveErr
		}
		if solveErr != nil || (d > lc.LineToleranceMm*0.5 && depth < 5) {
			mid := spatialmath.Interpolate(from, to, 0.5)
			if err := add(from, mid, depth+1); err != nil {
				return err
			}
			return add(mid, to, depth+1)
		}
		if err := psc.CheckPath(ctx, prev, cfg, true, nil); err != nil {
			return err
		}
		traj = append(traj, cfg)
		return nil
	}
	for i, target := range targets {
		from, err := grip(traj[len(traj)-1])
		if err != nil {
			return traj, i, err
		}
		keep := len(traj)
		if err := add(from, target, 0); err != nil {
			return traj[:keep], i, err
		}
	}
	return traj, len(targets), nil
}
