package armplanning

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

type smoothNodeJSON struct {
	Inputs referenceframe.FrameSystemInputs `json:"inputs"`
}

func loadTestSmoothNodes(t testing.TB) []*node {
	t.Helper()
	data, err := os.ReadFile("data/smooth-nodes.json")
	test.That(t, err, test.ShouldBeNil)

	var raw []smoothNodeJSON
	test.That(t, json.Unmarshal(data, &raw), test.ShouldBeNil)

	nodes := make([]*node, len(raw))
	for i, r := range raw {
		nodes[i] = &node{
			inputs: r.Inputs.ToLinearInputs(),
		}
	}
	return nodes
}

func TestSmoothPlans1(t *testing.T) {
	t.Parallel()
	testSmoothNodes := loadTestSmoothNodes(t)
	test.That(t, len(testSmoothNodes), test.ShouldEqual, 62)

	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	req, err := ReadRequestFromFile("data/wine-crazy-touch.json")
	test.That(t, err, test.ShouldBeNil)
	req.myTestOptions.doNotCloseObstacles = true

	pc, err := NewPlanContext(ctx, logger, req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)

	psc, err := NewPlanSegmentContext(ctx, pc, req.StartState.LinearConfiguration(), req.Goals[0].Poses())
	test.That(t, err, test.ShouldBeNil)

	// Convert []*node to []referenceframe.FrameSystemInputs for smoothPath
	inputSlice := make([]*referenceframe.LinearInputs, len(testSmoothNodes))
	for i, n := range testSmoothNodes {
		inputSlice[i] = n.inputs
	}

	nodes, _, err := smoothPath(ctx, psc, inputSlice)
	test.That(t, err, test.ShouldBeNil)

	for idx, n := range nodes {
		logger.Infof("%d : %v", idx, n.Get("arm-left"))
	}
	// Smoothing reduces 62 waypoints to 3, then addCloseObstacleWaypoints adds 5 more
	// where the path comes within 5mm of obstacles
	test.That(t, len(nodes), test.ShouldEqual, 3)
}

func TestSmoothMultiArms(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	fs, startJoints, goalJoints, req := nudgeBlockedScene(t)
	idle, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/xarm6.json"), "idle")
	test.That(t, err, test.ShouldBeNil)

	req.StartState = NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": startJoints})
	req.Goals = []*PlanState{NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": goalJoints})}

	plan, _, err := PlanMotion(ctx, logger.Sublogger("origPlanning"), req)
	test.That(t, err, test.ShouldBeNil)

	// The purpose of the "nudgeBlockedScene" is requiring the arm to work around a slight
	// obstacle. Resulting in an intermediate waypoint that cannot be removed/smoothed.
	traj := plan.Trajectory()
	test.That(t, len(traj), test.ShouldBeGreaterThanOrEqualTo, 3)

	logger.Info("OrigTrajOnlyArm:", traj)

	// Create a frame for mounting the idle frame that's far from the original arm. Such that they
	// are obviously isolated.
	idleMount, err := referenceframe.NewStaticFrame("idle-mount", spatialmath.NewPoseFromPoint(r3.Vector{X: 2000}))
	test.That(t, err, test.ShouldBeNil)

	// Alter the framesystem to include a new arm.
	err = fs.AddFrame(idleMount, fs.World())
	test.That(t, err, test.ShouldBeNil)

	err = fs.AddFrame(idle, idleMount)
	test.That(t, err, test.ShouldBeNil)

	// Also rebuild the plan request and contexts to include this arm's start/end states.
	req.StartState = NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": startJoints, "idle": startJoints})
	req.Goals = []*PlanState{NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": goalJoints, "idle": startJoints})}

	planMeta := PlanMeta{}
	pc, err := NewPlanContext(ctx, logger.Sublogger("smoothing"), req, &planMeta)
	test.That(t, err, test.ShouldBeNil)

	goalsAsPoses, err := req.Goals[0].ComputePoses(ctx, fs)
	test.That(t, err, test.ShouldBeNil)

	psc, err := NewPlanSegmentContext(ctx, pc, req.StartState.LinearConfiguration(), goalsAsPoses)
	test.That(t, err, test.ShouldBeNil)

	// Fabricte a solution with the real arm solution, and an unnecessary movement for the "idle"
	// arm.
	//
	// Notably, the all-0 value for this is different from the `startJoints` values. Resulting in an
	// unsmoothed motion that can benefit from smoothing.
	unnecessaryStep := make([]referenceframe.Input, len(startJoints))
	test.That(t, unnecessaryStep, test.ShouldNotResemble, startJoints)
	for trajIdx := range traj {
		if trajIdx == 0 || trajIdx+1 == len(traj) {
			// Declare that the idle arm starts and ends at the same position.
			traj[trajIdx]["idle"] = startJoints
		} else {
			traj[trajIdx]["idle"] = unnecessaryStep
		}
	}

	trajAsLinearInputs := make([]*referenceframe.LinearInputs, len(traj))
	for trajIdx, fsi := range traj {
		trajAsLinearInputs[trajIdx] = fsi.ToLinearInputs()
	}

	logger.Info("OrigTraj:", trajAsLinearInputs)
	smoothingFails := smoothPathSimple(ctx, psc, trajAsLinearInputs)
	logger.Info("Incomplete smooth:", smoothingFails)

	// Rename the variable for legitibility -- the function modifies in place.
	smoothingSucceeds := smoothingFails
	// But if we do an arm-aware pass, the idle arm should stay in its start/goal position.
	smoothMultiArms(ctx, psc, smoothingSucceeds)
	for _, step := range smoothingSucceeds {
		test.That(t, step.Get("idle"), test.ShouldResemble, startJoints)
	}
}

// pinningSegmentContext builds a scene with a slider carrying a box ("mover",
// the frame the goal names) and a second slider carrying a box across its path
// ("blocker", which no goal names, so smoothing tries to hold it still). The
// blocker only has to retract 30mm to let the mover by.
func pinningSegmentContext(t *testing.T) *PlanSegmentContext {
	t.Helper()
	ctx := context.Background()
	fs := referenceframe.NewEmptyFrameSystem("pinning")

	moverBox, err := spatialmath.NewBox(spatialmath.NewZeroPose(), r3.Vector{X: 20, Y: 20, Z: 20}, "moverBox")
	test.That(t, err, test.ShouldBeNil)
	mover, err := referenceframe.NewTranslationalFrameWithGeometry(
		"mover", r3.Vector{X: 1}, referenceframe.Limit{Min: 0, Max: 1000}, moverBox,
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.AddFrame(mover, fs.World()), test.ShouldBeNil)

	blockerBox, err := spatialmath.NewBox(
		spatialmath.NewPoseFromPoint(r3.Vector{X: 500}), r3.Vector{X: 20, Y: 20, Z: 20}, "blockerBox",
	)
	test.That(t, err, test.ShouldBeNil)
	blocker, err := referenceframe.NewTranslationalFrameWithGeometry(
		"blocker", r3.Vector{Y: 1}, referenceframe.Limit{Min: 0, Max: 1000}, blockerBox,
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.AddFrame(blocker, fs.World()), test.ShouldBeNil)

	goalPose, err := mover.Transform([]referenceframe.Input{800})
	test.That(t, err, test.ShouldBeNil)

	req := &PlanRequest{
		FrameSystem: fs,
		StartState:  NewPlanState(nil, referenceframe.FrameSystemInputs{"mover": {0}, "blocker": {0}}),
		Goals: []*PlanState{NewPlanState(
			referenceframe.FrameSystemPoses{"mover": referenceframe.NewPoseInFrame(referenceframe.World, goalPose)}, nil,
		)},
		PlannerOptions: NewBasicPlannerOptions(),
	}

	pc, err := NewPlanContext(ctx, logging.NewTestLogger(t), req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	goalPoses, err := req.Goals[0].ComputePoses(ctx, fs)
	test.That(t, err, test.ShouldBeNil)
	psc, err := NewPlanSegmentContext(ctx, pc, req.StartState.LinearConfiguration(), goalPoses)
	test.That(t, err, test.ShouldBeNil)
	return psc
}

func pinningStep(mover, blocker float64) *referenceframe.LinearInputs {
	return referenceframe.FrameSystemInputs{"mover": {mover}, "blocker": {blocker}}.ToLinearInputs()
}

// Pinning a step rewrites the segment leaving it, so the segment where the
// pinned components finally travel is not the one the search validated. When
// that segment is blocked the pin must be undone: a path only the smoother
// believes in is rejected by the full-resolution pass, failing a solved plan.
func TestTryOnlyMovingComponentsKeepsPathValid(t *testing.T) {
	ctx := context.Background()
	psc := pinningSegmentContext(t)

	steps := []*referenceframe.LinearInputs{pinningStep(0, 0), pinningStep(200, 30), pinningStep(800, 30)}
	for i := 1; i < len(steps); i++ {
		test.That(t, psc.CheckPath(ctx, steps[i-1], steps[i], true, nil), test.ShouldBeNil)
	}
	// Holding the blocker still is fine up to the second waypoint and blocked past it.
	test.That(t, psc.CheckPath(ctx, pinningStep(0, 0), pinningStep(200, 0), true, nil), test.ShouldBeNil)
	test.That(t, psc.CheckPath(ctx, pinningStep(200, 0), pinningStep(800, 0), true, nil), test.ShouldNotBeNil)

	smoothed := tryOnlyMovingComponentsThatNeedToMove(ctx, psc, steps)
	for i := 1; i < len(smoothed); i++ {
		test.That(t, psc.CheckPath(ctx, smoothed[i-1], smoothed[i], true, nil), test.ShouldBeNil)
	}
	test.That(t, smoothed[1].Get("blocker"), test.ShouldResemble, []referenceframe.Input{30})
}

// The same scene with the blocker already clear of the mover's path: the
// unnecessary motion must still be pinned out.
func TestTryOnlyMovingComponentsPinsWhenSafe(t *testing.T) {
	ctx := context.Background()
	psc := pinningSegmentContext(t)

	steps := []*referenceframe.LinearInputs{pinningStep(0, 100), pinningStep(200, 130), pinningStep(800, 100)}

	smoothed := tryOnlyMovingComponentsThatNeedToMove(ctx, psc, steps)
	for _, s := range smoothed {
		test.That(t, s.Get("blocker"), test.ShouldResemble, []referenceframe.Input{100})
	}
	// Pinning works on a copy, so the caller's path is untouched.
	test.That(t, steps[1].Get("blocker"), test.ShouldResemble, []referenceframe.Input{130})
}

func BenchmarkSmoothPlans1(b *testing.B) {
	// go test -bench Smooth -benchtime 5s -cpuprofile cpu.out && go tool pprof cpu.out
	testSmoothNodes := loadTestSmoothNodes(b)
	test.That(b, len(testSmoothNodes), test.ShouldEqual, 62)

	ctx := context.Background()
	logger := logging.NewTestLogger(b)

	req, err := ReadRequestFromFile("data/wine-crazy-touch.json")
	req.myTestOptions.doNotCloseObstacles = true
	test.That(b, err, test.ShouldBeNil)

	pc, err := NewPlanContext(ctx, logger, req, &PlanMeta{})
	test.That(b, err, test.ShouldBeNil)

	psc, err := NewPlanSegmentContext(ctx, pc, req.StartState.LinearConfiguration(), req.Goals[0].Poses())
	test.That(b, err, test.ShouldBeNil)

	// Convert []*node to []referenceframe.FrameSystemInputs for smoothPath
	inputSlice := make([]*referenceframe.LinearInputs, len(testSmoothNodes))
	for i, n := range testSmoothNodes {
		inputSlice[i] = n.inputs
	}

	b.ResetTimer()
	for b.Loop() {
		nodes, _, err := smoothPath(ctx, psc, inputSlice)
		test.That(b, err, test.ShouldBeNil)
		test.That(b, len(nodes), test.ShouldEqual, 5)
	}
}
