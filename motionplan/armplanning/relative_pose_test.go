package armplanning

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	frame "go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// The request is two arms holding one board; compliance_origin and compliance_arm_right_origin are the same
// point on it. The board slides 26 cm and turns 15 degrees, which no straight-line move can do.

func readTwoArmRequest(t *testing.T) *PlanRequest {
	t.Helper()
	req, err := ReadRequestFromFile("data/sanding-two-arm-imaging-relative-pose.json")
	test.That(t, err, test.ShouldBeNil)
	return req
}

// relativePoseDrift is the furthest rp.FrameB strays from rp.Offset on rp.FrameA along the plan,
// sampled between steps too since the arms move in joint space there.
func relativePoseDrift(
	t *testing.T, req *PlanRequest, plan motionplan.Plan, rp motionplan.RelativePoseConstraint,
) (distMM, angleDegs float64) {
	t.Helper()
	fs := req.FrameSystem
	pose := func(in *frame.LinearInputs, name string) spatialmath.Pose {
		tf, err := fs.Transform(in, frame.NewZeroPoseInFrame(name), frame.World)
		test.That(t, err, test.ShouldBeNil)
		return tf.(*frame.PoseInFrame).Pose()
	}

	const substeps = 10
	traj := plan.Trajectory()
	for i := 1; i < len(traj); i++ {
		for s := 0; s <= substeps; s++ {
			in := traj[i-1].ToLinearInputs()
			for name, b := range traj[i] {
				a := traj[i-1][name]
				v := make([]frame.Input, len(b))
				for j := range b {
					v[j] = a[j] + (b[j]-a[j])*float64(s)/substeps
				}
				in.Put(name, v)
			}
			stepDistMM, stepAngleDegs := spatialmath.RelativePoseDeviation(pose(in, rp.FrameA), pose(in, rp.FrameB), rp.Offset)
			distMM, angleDegs = math.Max(distMM, stepDistMM), math.Max(angleDegs, stepAngleDegs)
		}
	}
	return distMM, angleDegs
}

func TestRelativePoseTwoArmMove(t *testing.T) {
	if IsTooSmallForCache() {
		t.Skip()
		return
	}
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	// The same move linked the only way main can: each grip held to its own straight line.
	line := readTwoArmRequest(t)
	line.Constraints = &motionplan.Constraints{
		LinearConstraint: []motionplan.LinearConstraint{{LineToleranceMm: 8, OrientationToleranceDegs: 8}},
	}
	_, _, err := PlanMotion(ctx, logger, line)
	test.That(t, err, test.ShouldNotBeNil)

	req := readTwoArmRequest(t)
	plan, _, err := PlanMotion(ctx, logger, req)
	test.That(t, err, test.ShouldBeNil)
	rp := req.Constraints.RelativePoseConstraint[0]
	distMM, angleDegs := relativePoseDrift(t, req, plan, rp)
	test.That(t, distMM, test.ShouldBeLessThanOrEqualTo, rp.PositionToleranceMM)
	test.That(t, angleDegs, test.ShouldBeLessThanOrEqualTo, rp.OrientationToleranceDegs)
}

// The planner aims for the link's offset, not anywhere in the band: before, every seed of this move
// drifted 2.3-3.0mm against a 3mm tolerance.
func TestRelativePoseHeldNearOffset(t *testing.T) {
	if IsTooSmallForCache() {
		t.Skip()
		return
	}
	for seed := range 3 {
		req := readTwoArmRequest(t)
		req.PlannerOptions.RandomSeed = seed
		plan, _, err := PlanMotion(context.Background(), logging.NewTestLogger(t), req)
		test.That(t, err, test.ShouldBeNil)
		rp := req.Constraints.RelativePoseConstraint[0]
		distMM, angleDegs := relativePoseDrift(t, req, plan, rp)
		test.That(t, distMM, test.ShouldBeLessThanOrEqualTo, 2*relativePoseHoldFraction*rp.PositionToleranceMM)
		test.That(t, angleDegs, test.ShouldBeLessThanOrEqualTo, 2*relativePoseHoldFraction*rp.OrientationToleranceDegs)
	}
}

func TestRelativePoseIsEnforced(t *testing.T) {
	if IsTooSmallForCache() {
		t.Skip()
		return
	}
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	apart := readTwoArmRequest(t)
	goal := apart.Goals[0].poses["compliance_arm_right_origin"]
	apart.Goals[0].poses["compliance_arm_right_origin"] = frame.NewPoseInFrame(frame.World,
		spatialmath.Compose(goal.Pose(), spatialmath.NewPoseFromPoint(r3.Vector{Y: 20})))
	apart.PlannerOptions.Timeout = 5
	_, _, err := PlanMotion(ctx, logger, apart)
	test.That(t, err, test.ShouldNotBeNil)

	offsetOff := readTwoArmRequest(t)
	offsetOff.Constraints.RelativePoseConstraint[0].Offset = spatialmath.NewPoseFromPoint(r3.Vector{X: 100})
	_, _, err = PlanMotion(ctx, logger, offsetOff)
	test.That(t, errors.Is(err, motionplan.ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
	test.That(t, err.Error(), test.ShouldContainSubstring, "start state")
}

func TestRelativePoseRequiresOffset(t *testing.T) {
	req := readTwoArmRequest(t)
	req.Constraints.RelativePoseConstraint[0].Offset = nil
	_, _, err := PlanMotion(context.Background(), logging.NewTestLogger(t), req)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "offset is required")
}

func TestRelativePoseRequiresTolerances(t *testing.T) {
	req := readTwoArmRequest(t)
	req.Constraints.RelativePoseConstraint[0].OrientationToleranceDegs = 0
	_, _, err := PlanMotion(context.Background(), logging.NewTestLogger(t), req)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "have to be positive")
}

func TestRelativePoseRequiresKnownFrames(t *testing.T) {
	for _, edit := range []func(*motionplan.RelativePoseConstraint){
		func(rp *motionplan.RelativePoseConstraint) { rp.FrameA = "missing" },
		func(rp *motionplan.RelativePoseConstraint) { rp.FrameB = "missing" },
	} {
		req := readTwoArmRequest(t)
		edit(&req.Constraints.RelativePoseConstraint[0])
		_, _, err := PlanMotion(context.Background(), logging.NewTestLogger(t), req)
		test.That(t, err.Error(), test.ShouldContainSubstring, frame.NewFrameMissingError("missing").Error())
	}
}
