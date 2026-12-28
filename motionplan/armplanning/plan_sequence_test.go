package armplanning

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// unplannableThirdRequest is a three-request xarm6 sequence whose last request has no goals, so it
// fails validation from any start and planning backtracks all the way to the first request.
func unplannableThirdRequest(t *testing.T) []*PlanRequest {
	t.Helper()
	model, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/xarm6.json"), "arm")
	test.That(t, err, test.ShouldBeNil)
	fs := referenceframe.NewEmptyFrameSystem("")
	test.That(t, fs.AddFrame(model, fs.World()), test.ShouldBeNil)

	jointGoal := func(goal []float64) *PlanRequest {
		req := &PlanRequest{FrameSystem: fs, PlannerOptions: NewBasicPlannerOptions()}
		if goal != nil {
			req.Goals = []*PlanState{NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": goal})}
		}
		return req
	}
	requests := []*PlanRequest{
		jointGoal([]float64{0.2, 0.5, -1.0, 0, 0.5, 0}),
		jointGoal([]float64{0.2, 0.3, -0.8, 0, 0.5, 0}),
		jointGoal(nil),
	}
	requests[0].StartState = NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": {0, 0.5, -1.0, 0, 0.5, 0}})
	return requests
}

// TestPlanMotionSequenceBacktrackBranchFactor checks how many endings each start state gets. With a
// branch factor of n, request 0 is planned n times, request 1 n times per request 0 plan, and
// request 2 once per request 1 plan.
func TestPlanMotionSequenceBacktrackBranchFactor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opts     *SequenceOptions
		expected [3]int
	}{
		{name: "default", expected: [3]int{2, 8, 8}},
		{name: "five", opts: &SequenceOptions{BacktrackBranchFactor: 5}, expected: [3]int{4, 24, 24}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, metas, err := PlanMotionSequence(context.Background(), logging.NewTestLogger(t), unplannableThirdRequest(t),
				tc.opts)
			test.That(t, err, test.ShouldNotBeNil)
			for i, backtracks := range tc.expected {
				test.That(t, metas[i].BacktrackCounter, test.ShouldEqual, backtracks)
			}
		})
	}
}

// TestPlanMotionSequenceIgnoresReturnPartialPlan checks that a request PlanMotion plans partially
// fails within a sequence, without changing the caller's shared PlannerOptions.
func TestPlanMotionSequenceIgnoresReturnPartialPlan(t *testing.T) {
	requests := unplannableThirdRequest(t)[:2]
	shared := NewBasicPlannerOptions()
	shared.ReturnPartialPlan = true
	for _, req := range requests {
		req.PlannerOptions = shared
	}
	tenMetersAway := NewPlanState(referenceframe.FrameSystemPoses{
		"arm": referenceframe.NewPoseInFrame(referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: 10000})),
	}, nil)
	requests[0].Goals = append(requests[0].Goals, tenMetersAway)

	_, meta, err := PlanMotion(context.Background(), logging.NewTestLogger(t), &PlanRequest{
		FrameSystem: requests[0].FrameSystem, StartState: requests[0].StartState, Goals: requests[0].Goals, PlannerOptions: shared,
	})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, meta.Partial, test.ShouldBeTrue)

	_, _, err = PlanMotionSequence(context.Background(), logging.NewTestLogger(t), requests, nil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, shared.ReturnPartialPlan, test.ShouldBeTrue)
}

// TestPlanMotionSequenceStopsOnDoneContext checks that a done context ends the sequence with
// ctx.Err() instead of backtracking.
func TestPlanMotionSequenceStopsOnDoneContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, metas, err := PlanMotionSequence(ctx, logging.NewTestLogger(t), unplannableThirdRequest(t), nil)
	test.That(t, errors.Is(err, context.Canceled), test.ShouldBeTrue)
	for _, meta := range metas {
		if meta != nil {
			test.That(t, meta.BacktrackCounter, test.ShouldEqual, 0)
		}
	}
}

// TestPlanMotionSequenceReportsFurthestFailure checks that a sequence names the request it could not
// get past and why, rather than the request it backtracked to before giving up.
func TestPlanMotionSequenceReportsFurthestFailure(t *testing.T) {
	requests := unplannableThirdRequest(t)
	_, _, reason := PlanMotion(context.Background(), logging.NewTestLogger(t), &PlanRequest{
		FrameSystem: requests[2].FrameSystem, StartState: requests[0].StartState, PlannerOptions: requests[2].PlannerOptions,
	})
	test.That(t, reason, test.ShouldNotBeNil)

	_, _, err := PlanMotionSequence(context.Background(), logging.NewTestLogger(t), requests, nil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldEqual, "could not plan request 3/3: "+reason.Error())
}

// TestPlanMotionSequenceKeepsConstraintFailure checks that callers can still get at the colliding
// geometries when a request in the middle of a sequence has a goal inside an obstacle.
func TestPlanMotionSequenceKeepsConstraintFailure(t *testing.T) {
	requests := unplannableThirdRequest(t)
	fs := requests[0].FrameSystem
	end := referenceframe.FrameSystemInputs{"arm": {0.6, 0.3, -0.8, 0, 0.5, 0}}
	poses, err := end.ComputePoses(fs)
	test.That(t, err, test.ShouldBeNil)
	goal := poses["arm"]
	box, err := spatialmath.NewBox(goal.Pose(), r3.Vector{X: 60, Y: 60, Z: 60}, "shelf")
	test.That(t, err, test.ShouldBeNil)
	requests[2].Goals = []*PlanState{NewPlanState(referenceframe.FrameSystemPoses{"arm": goal}, nil)}
	requests[2].ObstaclesInWorldFrame = referenceframe.NewGeometriesInFrame(referenceframe.World, []spatialmath.Geometry{box})

	_, _, err = PlanMotionSequence(context.Background(), logging.NewTestLogger(t), requests, nil)
	var constraintErr *IkConstraintError
	test.That(t, errors.As(err, &constraintErr), test.ShouldBeTrue)
	test.That(t, err.Error(), test.ShouldContainSubstring, "could not plan request 3/3: ")
	test.That(t, err.Error(), test.ShouldContainSubstring, "shelf")
}
