package armplanning

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// TestPlanMotionJointGoalAlreadyAtTarget covers the no-op case where every
// actuated frame's joint goal already matches the start configuration.
func TestPlanMotionJointGoalAlreadyAtTarget(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.Background()

	model, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/xarm6.json"), "arm")
	test.That(t, err, test.ShouldBeNil)
	fs := referenceframe.NewEmptyFrameSystem("")
	test.That(t, fs.AddFrame(model, fs.World()), test.ShouldBeNil)

	joints := []float64{0, 0.5, -1.0, 0, 0.5, 0}

	req := &PlanRequest{
		FrameSystem:    fs,
		StartState:     NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": joints}),
		Goals:          []*PlanState{NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": joints})},
		PlannerOptions: NewBasicPlannerOptions(),
	}

	plan, _, err := PlanMotion(ctx, logger, req)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, plan, test.ShouldNotBeNil)

	traj := plan.Trajectory()
	test.That(t, traj, test.ShouldHaveLength, 1)
	test.That(t, traj[0]["arm"], test.ShouldResemble, joints)
}

// TestPlanMotionFailsOnDoneContext checks that a done context is reported as an error rather than
// as a plan that stops short of its goals.
func TestPlanMotionFailsOnDoneContext(t *testing.T) {
	model, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/xarm6.json"), "arm")
	test.That(t, err, test.ShouldBeNil)
	fs := referenceframe.NewEmptyFrameSystem("")
	test.That(t, fs.AddFrame(model, fs.World()), test.ShouldBeNil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err = PlanMotion(ctx, logging.NewTestLogger(t), &PlanRequest{
		FrameSystem:    fs,
		StartState:     NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": {0, 0.5, -1.0, 0, 0.5, 0}}),
		Goals:          []*PlanState{NewPlanState(nil, referenceframe.FrameSystemInputs{"arm": {0.2, 0.5, -1.0, 0, 0.5, 0}})},
		PlannerOptions: NewBasicPlannerOptions(),
	})
	test.That(t, errors.Is(err, context.Canceled), test.ShouldBeTrue)
}

func TestLinearConstraintGoalInNonWorldFrame(t *testing.T) {
	logger := logging.NewTestLogger(t)
	for _, tc := range []struct {
		name   string
		parent func() (referenceframe.Frame, error)
	}{
		{"static frame", func() (referenceframe.Frame, error) {
			return referenceframe.NewStaticFrame("carriage", spatialmath.NewPoseFromPoint(r3.Vector{X: 300, Y: -200}))
		}},
		{"free gantry", func() (referenceframe.Frame, error) {
			return referenceframe.NewTranslationalFrame("carriage", r3.Vector{X: 1}, referenceframe.Limit{Min: -1000, Max: 1000})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, err := tc.parent()
			test.That(t, err, test.ShouldBeNil)
			xarm, err := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/xarm6.json"), "")
			test.That(t, err, test.ShouldBeNil)
			fs := referenceframe.NewEmptyFrameSystem("test")
			test.That(t, fs.AddFrame(parent, fs.World()), test.ShouldBeNil)
			test.That(t, fs.AddFrame(xarm, parent), test.ShouldBeNil)
			inputs := referenceframe.NewNeutralFrameSystemInputs(fs)

			poseIn := func(cfg referenceframe.FrameSystemInputs, pif *referenceframe.PoseInFrame, dst string) spatialmath.Pose {
				tf, err := fs.Transform(cfg.ToLinearInputs(), pif, dst)
				test.That(t, err, test.ShouldBeNil)
				return tf.(*referenceframe.PoseInFrame).Pose()
			}
			startInParent := poseIn(inputs, referenceframe.NewZeroPoseInFrame(xarm.Name()), parent.Name())
			goal := referenceframe.NewPoseInFrame(parent.Name(),
				spatialmath.NewPose(startInParent.Point().Add(r3.Vector{Y: 100}), startInParent.Orientation()))

			plan, _, err := PlanMotion(context.Background(), logger, &PlanRequest{
				FrameSystem: fs,
				Goals:       []*PlanState{{poses: referenceframe.FrameSystemPoses{xarm.Name(): goal}}},
				StartState:  &PlanState{structuredConfiguration: inputs},
				Constraints: &motionplan.Constraints{
					LinearConstraint: []motionplan.LinearConstraint{{LineToleranceMm: 1, OrientationToleranceDegs: 1}},
				},
			})
			test.That(t, err, test.ShouldBeNil)

			worldPoint := func(cfg referenceframe.FrameSystemInputs) r3.Vector {
				return poseIn(cfg, referenceframe.NewZeroPoseInFrame(xarm.Name()), referenceframe.World).Point()
			}
			from := worldPoint(inputs)
			to := poseIn(inputs, goal, referenceframe.World).Point()
			traj := plan.Trajectory()
			for _, step := range traj {
				test.That(t, spatialmath.DistToLineSegment(from, to, worldPoint(step)), test.ShouldBeLessThan, 1.5)
			}
			test.That(t, worldPoint(traj[len(traj)-1]).Distance(to), test.ShouldBeLessThan, 0.1)
		})
	}
}
