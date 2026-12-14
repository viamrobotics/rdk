package armplanning

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// A multi-goal linear move planned by tracking: per-arm local IK goal to goal, one constraint checker for
// the whole line, straightness checked by FK. Validated afterwards with the planner's per-segment checker.
func TestZZWalkGoals(t *testing.T) {
	path := os.Getenv("WALK_REQ")
	if path == "" {
		t.Skip()
	}
	f, err := os.Open(path)
	test.That(t, err, test.ShouldBeNil)
	defer f.Close()
	req, _, err := RequestFromReader(f)
	test.That(t, err, test.ShouldBeNil)
	ctx := context.Background()
	logger := logging.NewLogger("walk")
	logger.SetLevel(logging.WARN)
	fs := req.FrameSystem
	start := req.StartState.LinearConfiguration()
	sfc := req.Constraints.SharedFrames[0]
	lc := req.Constraints.LinearConstraint[0]

	t0 := time.Now()
	loose := *req
	lcons := *req.Constraints
	lcons.LinearConstraint = nil
	loose.Constraints = &lcons
	pm, err := newPlanManager(ctx, logger, &loose, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	var goalPoses []referenceframe.FrameSystemPoses
	for _, g := range req.Goals {
		p, err := g.ComputePoses(ctx, fs)
		test.That(t, err, test.ShouldBeNil)
		goalPoses = append(goalPoses, p)
	}
	psc, err := NewPlanSegmentContext(ctx, pm.pc, start, goalPoses[len(goalPoses)-1])
	test.That(t, err, test.ShouldBeNil)
	arms := []string{"", ""}
	var fol [2]follower
	for k := range 2 {
		a, err := movingArm(fs, sfc.Frames[k])
		test.That(t, err, test.ShouldBeNil)
		arms[k] = a.Name()
		fol[k], err = newFollower(fs, start, sfc.Frames[k])
		test.That(t, err, test.ShouldBeNil)
	}
	solver, err := ik.CreateNloptSolver(logger, -1, true, true, time.Second)
	test.That(t, err, test.ShouldBeNil)
	grip := func(li *referenceframe.LinearInputs) spatialmath.Pose {
		tf, err := fs.Transform(li, referenceframe.NewZeroPoseInFrame(sfc.Frames[0]), referenceframe.World)
		test.That(t, err, test.ShouldBeNil)
		return tf.(*referenceframe.PoseInFrame).Pose()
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
	solve := func(prev *referenceframe.LinearInputs, target spatialmath.Pose) (*referenceframe.LinearInputs, error) {
		cfg := prev.Copy()
		for k := range 2 {
			q, err := fol[k].solveWithin(ctx, solver, prev.Get(arms[k]), target, 0.3)
			if err != nil {
				return nil, err
			}
			cfg.Put(arms[k], q)
		}
		return cfg, nil
	}
	// off is how far the joint-interpolated grip strays from the straight line between two grip poses.
	off := func(a, b *referenceframe.LinearInputs) float64 {
		pa, pb := grip(a), grip(b)
		worst := 0.0
		for _, f := range []float64{0.25, 0.5, 0.75} {
			want := spatialmath.Interpolate(pa, pb, f)
			got := grip(lerp(a, b, f))
			worst = math.Max(worst, got.Point().Distance(want.Point()))
			worst = math.Max(worst, spatialmath.QuatToR3AA(spatialmath.OrientationBetween(got.Orientation(), want.Orientation()).Quaternion()).Norm()*180/math.Pi/lc.OrientationToleranceDegs*lc.LineToleranceMm)
		}
		return worst
	}
	traj := []*referenceframe.LinearInputs{start}
	var add func(prev *referenceframe.LinearInputs, from, to spatialmath.Pose, depth int) error
	add = func(prev *referenceframe.LinearInputs, from, to spatialmath.Pose, depth int) error {
		cfg, err := solve(prev, to)
		if err != nil {
			return err
		}
		if off(prev, cfg) > lc.LineToleranceMm*0.5 && depth < 5 {
			mid := spatialmath.Interpolate(from, to, 0.5)
			if err := add(prev, from, mid, depth+1); err != nil {
				return err
			}
			return add(traj[len(traj)-1], mid, to, depth+1)
		}
		if err := psc.CheckPath(ctx, prev, cfg, true, nil); err != nil {
			return err
		}
		traj = append(traj, cfg)
		return nil
	}
	reached := 0
	var stopErr error
	for i, g := range goalPoses {
		from := grip(traj[len(traj)-1])
		if err := add(traj[len(traj)-1], from, g[sfc.Frames[0]].Pose(), 0); err != nil {
			stopErr = err
			break
		}
		reached = i + 1
	}
	took := time.Since(t0)
	t.Logf("tracking: %d/%d goals, %d trajectory steps in %v (stop: %v)", reached, len(goalPoses), len(traj)-1, took.Round(time.Millisecond), stopErr)

	// Validate each step with the planner's own per-segment checker, linear constraint included.
	pmFull, err := newPlanManager(ctx, logger, req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	bad := 0
	var firstBad error
	for i := 1; i < len(traj); i++ {
		p := grip(traj[i])
		seg := referenceframe.FrameSystemPoses{}
		for _, fr := range sfc.Frames {
			seg[fr] = referenceframe.NewPoseInFrame(referenceframe.World, p)
		}
		sp, err := NewPlanSegmentContext(ctx, pmFull.pc, traj[i-1], seg)
		test.That(t, err, test.ShouldBeNil)
		if err := sp.CheckPath(ctx, traj[i-1], traj[i], true, nil); err != nil {
			bad++
			if firstBad == nil {
				firstBad = err
			}
		}
	}
	t.Logf("validation with the planner's checker (linear constraint on): %d of %d steps rejected; first: %v", bad, len(traj)-1, firstBad)

	t1 := time.Now()
	plan, _, err := PlanMotion(ctx, logger, req)
	n := 0
	if plan != nil {
		n = len(plan.Trajectory())
	}
	t.Logf("today's planner: %d trajectory steps in %v (err: %v)", n, time.Since(t1).Round(time.Millisecond), err)
	_ = motionplan.Constraints{}
}
