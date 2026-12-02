package armplanning

import (
	"context"
	"testing"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	spatial "go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

func TestIKTolerances(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t).Sublogger("mp")

	m, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	test.That(t, err, test.ShouldBeNil)
	fs := referenceframe.NewEmptyFrameSystem("")
	fs.AddFrame(m, fs.World())

	goal := referenceframe.FrameSystemPoses{m.Name(): referenceframe.NewPoseInFrame(
		referenceframe.World,
		spatial.NewPoseFromProtobuf(&commonpb.Pose{X: -46, Y: 0, Z: 372, OX: -1.78, OY: -3.3, OZ: -1.11}),
	)}

	seed := referenceframe.NewLinearInputs()
	seed.Put(m.Name(), make([]referenceframe.Input, 6))

	// Create PlanRequest to use the new API
	request := &PlanRequest{
		FrameSystem:    fs,
		Goals:          []*PlanState{NewPlanState(goal, nil)},
		StartState:     NewPlanState(nil, seed.ToFrameSystemInputs()),
		PlannerOptions: NewBasicPlannerOptions(),
		Constraints:    &motionplan.Constraints{},
	}

	pc, err := NewPlanContext(ctx, logger, request, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)

	psc, err := NewPlanSegmentContext(ctx, pc, seed, goal)
	test.That(t, err, test.ShouldBeNil)

	mp, err := newCBiRRTMotionPlanner(ctx, pc, psc, logger.Sublogger("cbirrt"))
	test.That(t, err, test.ShouldBeNil)

	// Test inability to arrive at another position due to orientation
	_, err = mp.planForTest(ctx)
	test.That(t, err, test.ShouldNotBeNil)

	// Now verify that setting tolerances to zero allows the same arm to reach that position
	opt := NewBasicPlannerOptions()
	opt.GoalMetricType = motionplan.PositionOnly
	opt.SetMaxSolutions(50)

	request2 := &PlanRequest{
		FrameSystem:    fs,
		Goals:          []*PlanState{NewPlanState(goal, nil)},
		StartState:     NewPlanState(nil, seed.ToFrameSystemInputs()),
		PlannerOptions: opt,
		Constraints:    &motionplan.Constraints{},
	}

	pc2, err := NewPlanContext(ctx, logger, request2, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)

	psc2, err := NewPlanSegmentContext(ctx, pc2, seed, goal)
	test.That(t, err, test.ShouldBeNil)

	mp2, err := newCBiRRTMotionPlanner(ctx, pc2, psc2, logger.Sublogger("cbirrt"))
	test.That(t, err, test.ShouldBeNil)
	_, err = mp2.planForTest(ctx)
	test.That(t, err, test.ShouldBeNil)
}

// TestLinearConstraintHeldInWorld checks that the constraint checker measures the line in world,
// not in the goal's frame: a goal frame that moves with the configuration being checked would
// carry the line along with it and accept states far off the line.
func TestLinearConstraintHeldInWorld(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// goalFrame is the parent frame of the goal; offLine is a configuration far off the line in world.
		build func(t *testing.T, fs *referenceframe.FrameSystem, xarm referenceframe.Frame) (goalFrame string,
			offLine func(referenceframe.FrameSystemInputs))
	}{
		{"goal in the arm's own frame", func(t *testing.T, fs *referenceframe.FrameSystem, xarm referenceframe.Frame) (
			string, func(referenceframe.FrameSystemInputs),
		) {
			test.That(t, fs.AddFrame(xarm, fs.World()), test.ShouldBeNil)
			return xarm.Name(), func(cfg referenceframe.FrameSystemInputs) { cfg[xarm.Name()][0] += 0.3 }
		}},
		{"goal in a gantry frame", func(t *testing.T, fs *referenceframe.FrameSystem, xarm referenceframe.Frame) (
			string, func(referenceframe.FrameSystemInputs),
		) {
			gantry, err := referenceframe.NewTranslationalFrame("gantry", r3.Vector{X: 1}, referenceframe.Limit{Min: -1000, Max: 1000})
			test.That(t, err, test.ShouldBeNil)
			test.That(t, fs.AddFrame(gantry, fs.World()), test.ShouldBeNil)
			test.That(t, fs.AddFrame(xarm, gantry), test.ShouldBeNil)
			return gantry.Name(), func(cfg referenceframe.FrameSystemInputs) { cfg[gantry.Name()][0] += 50 }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xarm, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/xarm6.json"), "")
			test.That(t, err, test.ShouldBeNil)
			fs := referenceframe.NewEmptyFrameSystem("test")
			goalFrame, offLine := tc.build(t, fs, xarm)
			start := referenceframe.NewNeutralFrameSystemInputs(fs)

			startPose, err := fs.Transform(start.ToLinearInputs(), referenceframe.NewZeroPoseInFrame(xarm.Name()), goalFrame)
			test.That(t, err, test.ShouldBeNil)
			sp := startPose.(*referenceframe.PoseInFrame).Pose()
			goal := referenceframe.FrameSystemPoses{xarm.Name(): referenceframe.NewPoseInFrame(goalFrame,
				spatial.NewPose(sp.Point().Add(r3.Vector{Y: 100}), sp.Orientation()))}

			pc, err := NewPlanContext(ctx, logging.NewTestLogger(t), &PlanRequest{
				FrameSystem:    fs,
				Goals:          []*PlanState{NewPlanState(goal, nil)},
				StartState:     NewPlanState(nil, start),
				PlannerOptions: NewBasicPlannerOptions(),
				Constraints: &motionplan.Constraints{
					LinearConstraint: []motionplan.LinearConstraint{{LineToleranceMm: 1, OrientationToleranceDegs: 1}},
				},
			}, &PlanMeta{})
			test.That(t, err, test.ShouldBeNil)
			psc, err := NewPlanSegmentContext(ctx, pc, start.ToLinearInputs(), goal)
			test.That(t, err, test.ShouldBeNil)

			check := func(cfg referenceframe.FrameSystemInputs) error {
				_, err := psc.Checker.CheckStateFSConstraints(ctx, &motionplan.StateFS{Configuration: cfg.ToLinearInputs(), FS: fs})
				return err
			}
			test.That(t, check(start), test.ShouldBeNil)

			bad := referenceframe.NewNeutralFrameSystemInputs(fs)
			offLine(bad)
			err = check(bad)
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, "linear constraint")
		})
	}
}
