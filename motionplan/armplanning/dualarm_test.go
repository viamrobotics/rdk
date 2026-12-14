package armplanning

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	frame "go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// Two UR20s holding one bar: compliance_origin on the first arm and compliance_origin_arm2 on the
// second are the same point on the bar.
const (
	dualarmGripA = "compliance_origin"
	dualarmGripB = "compliance_origin_arm2"

	dualarmPosTolMM  = 2.0
	dualarmOriTolDeg = 0.15
)

func loadDualarmFixture(t *testing.T) (*frame.FrameSystem, frame.FrameSystemInputs) {
	t.Helper()
	fsBytes, err := os.ReadFile(filepath.Join("testdata", "dualarm", "frame_system.json"))
	test.That(t, err, test.ShouldBeNil)
	var fs frame.FrameSystem
	test.That(t, json.Unmarshal(fsBytes, &fs), test.ShouldBeNil)
	inpBytes, err := os.ReadFile(filepath.Join("testdata", "dualarm", "frame_system_inputs.json"))
	test.That(t, err, test.ShouldBeNil)
	var startInputs frame.FrameSystemInputs
	test.That(t, json.Unmarshal(inpBytes, &startInputs), test.ShouldBeNil)
	return &fs, startInputs
}

func worldPoseOf(t *testing.T, fs *frame.FrameSystem, in *frame.LinearInputs, name string) spatialmath.Pose {
	t.Helper()
	tf, err := fs.Transform(in, frame.NewZeroPoseInFrame(name), frame.World)
	test.That(t, err, test.ShouldBeNil)
	return tf.(*frame.PoseInFrame).Pose()
}

// maxRelativePoseDrift is how far frameB strays from offset on frameA along traj, sampling between
// steps since the arms move in joint space there.
func maxRelativePoseDrift(
	t *testing.T, fs *frame.FrameSystem, traj motionplan.Trajectory, frameA, frameB string, offset spatialmath.Pose,
) (mm, deg float64) {
	t.Helper()
	const substeps = 10
	for i := 1; i < len(traj); i++ {
		for s := 0; s <= substeps; s++ {
			li := traj[i-1].ToLinearInputs()
			for name, b := range traj[i] {
				a := traj[i-1][name]
				v := make([]frame.Input, len(b))
				for j := range b {
					v[j] = a[j] + (b[j]-a[j])*float64(s)/substeps
				}
				li.Put(name, v)
			}
			devMM, devRad := motionplan.RelativePoseDeviation(worldPoseOf(t, fs, li, frameA), worldPoseOf(t, fs, li, frameB), offset)
			mm, deg = math.Max(mm, devMM), math.Max(deg, devRad*180/math.Pi)
		}
	}
	return mm, deg
}

// TestDualarmRelativePoseCoincidentGrips moves the bar in a straight line, split into waypoints, with
// the two grips held together.
func TestDualarmRelativePoseCoincidentGrips(t *testing.T) {
	fs, startInputs := loadDualarmFixture(t)
	start := worldPoseOf(t, fs, startInputs.ToLinearInputs(), dualarmGripA)

	end := spatialmath.NewPose(start.Point().Add(r3.Vector{X: -300, Y: -50, Z: 60}), start.Orientation())
	const nWaypoints = 10
	var goals []*PlanState
	for i := 1; i <= nWaypoints; i++ {
		p := spatialmath.Interpolate(start, end, float64(i)/nWaypoints)
		goals = append(goals, &PlanState{poses: frame.FrameSystemPoses{
			dualarmGripA: frame.NewPoseInFrame(frame.World, p),
			dualarmGripB: frame.NewPoseInFrame(frame.World, p),
		}})
	}
	plan, _, err := PlanMotion(context.Background(), logging.NewTestLogger(t), &PlanRequest{
		FrameSystem: fs,
		Goals:       goals,
		StartState:  &PlanState{structuredConfiguration: startInputs},
		Constraints: &motionplan.Constraints{RelativePoses: []motionplan.RelativePoseConstraint{{
			FrameA: dualarmGripA, FrameB: dualarmGripB, Offset: spatialmath.NewZeroPose(),
			PositionToleranceMM: dualarmPosTolMM, OrientationToleranceDegs: dualarmOriTolDeg,
		}}},
		PlannerOptions: NewBasicPlannerOptions(),
	})
	test.That(t, err, test.ShouldBeNil)

	traj := plan.Trajectory()
	mm, deg := maxRelativePoseDrift(t, fs, traj, dualarmGripA, dualarmGripB, spatialmath.NewZeroPose())
	t.Logf("%d steps, worst grip separation %.2fmm, %.3f°", len(traj), mm, deg)
	test.That(t, mm, test.ShouldBeLessThanOrEqualTo, dualarmPosTolMM)
	test.That(t, deg, test.ShouldBeLessThanOrEqualTo, dualarmOriTolDeg)
	final := worldPoseOf(t, fs, traj[len(traj)-1].ToLinearInputs(), dualarmGripA)
	test.That(t, final.Point().Sub(end.Point()).Norm(), test.ShouldBeLessThan, 1.0)
}

// TestDualarmRelativePoseHoldsAnOffset links the first arm's grip to the second arm's flange, which
// sits at an offset from it, and turns the pair while moving it. The offset frame has to swing on an
// arc to keep its relative pose, which no per-frame constraint can ask for.
func TestDualarmRelativePoseHoldsAnOffset(t *testing.T) {
	const flangeB = "arm-2"
	fs, startInputs := loadDualarmFixture(t)
	startLI := startInputs.ToLinearInputs()
	start := worldPoseOf(t, fs, startLI, dualarmGripA)
	offset := spatialmath.PoseBetween(start, worldPoseOf(t, fs, startLI, flangeB))
	test.That(t, offset.Point().Norm(), test.ShouldBeGreaterThan, 50)

	const turnDeg = 12.0
	end := spatialmath.Compose(
		spatialmath.NewPoseFromPoint(r3.Vector{X: -250, Y: -40, Z: 40}),
		spatialmath.Compose(start, spatialmath.NewPoseFromOrientation(&spatialmath.R4AA{Theta: turnDeg * math.Pi / 180, RZ: 1})),
	)
	const nWaypoints = 10
	var goals []*PlanState
	for i := 1; i <= nWaypoints; i++ {
		p := spatialmath.Interpolate(start, end, float64(i)/nWaypoints)
		goals = append(goals, &PlanState{poses: frame.FrameSystemPoses{
			dualarmGripA: frame.NewPoseInFrame(frame.World, p),
			flangeB:      frame.NewPoseInFrame(frame.World, spatialmath.Compose(p, offset)),
		}})
	}
	plan, _, err := PlanMotion(context.Background(), logging.NewTestLogger(t), &PlanRequest{
		FrameSystem: fs,
		Goals:       goals,
		StartState:  &PlanState{structuredConfiguration: startInputs},
		// No offset given: the one at the start is what must hold.
		Constraints: &motionplan.Constraints{RelativePoses: []motionplan.RelativePoseConstraint{{
			FrameA: dualarmGripA, FrameB: flangeB,
			PositionToleranceMM: dualarmPosTolMM, OrientationToleranceDegs: dualarmOriTolDeg,
		}}},
		PlannerOptions: NewBasicPlannerOptions(),
	})
	test.That(t, err, test.ShouldBeNil)

	traj := plan.Trajectory()
	mm, deg := maxRelativePoseDrift(t, fs, traj, dualarmGripA, flangeB, offset)
	final := worldPoseOf(t, fs, traj[len(traj)-1].ToLinearInputs(), dualarmGripA)
	turned := math.Abs(spatialmath.OrientationBetween(start.Orientation(), final.Orientation()).AxisAngles().Theta) * 180 / math.Pi
	t.Logf("%d steps, offset %.0fmm, pair turned %.1f°, worst drift from the offset %.2fmm, %.3f°",
		len(traj), offset.Point().Norm(), turned, mm, deg)
	test.That(t, turned, test.ShouldAlmostEqual, turnDeg, 0.5)
	test.That(t, mm, test.ShouldBeLessThanOrEqualTo, dualarmPosTolMM)
	test.That(t, deg, test.ShouldBeLessThanOrEqualTo, dualarmOriTolDeg)
}

// TestDualarmRelativePoseIsEnforced: the two moves above keep the grips together through their goals
// alone, so this checks the planner refuses what the constraint forbids.
func TestDualarmRelativePoseIsEnforced(t *testing.T) {
	fs, startInputs := loadDualarmFixture(t)
	start := worldPoseOf(t, fs, startInputs.ToLinearInputs(), dualarmGripA)
	request := func(offset, goalB spatialmath.Pose) *PlanRequest {
		goalA := spatialmath.NewPose(start.Point().Add(r3.Vector{X: -30}), start.Orientation())
		return &PlanRequest{
			FrameSystem: fs,
			Goals: []*PlanState{{poses: frame.FrameSystemPoses{
				dualarmGripA: frame.NewPoseInFrame(frame.World, goalA),
				dualarmGripB: frame.NewPoseInFrame(frame.World, spatialmath.Compose(goalA, goalB)),
			}}},
			StartState: &PlanState{structuredConfiguration: startInputs},
			Constraints: &motionplan.Constraints{RelativePoses: []motionplan.RelativePoseConstraint{{
				FrameA: dualarmGripA, FrameB: dualarmGripB, Offset: offset,
				PositionToleranceMM: dualarmPosTolMM, OrientationToleranceDegs: dualarmOriTolDeg,
			}}},
			PlannerOptions: NewBasicPlannerOptions(),
		}
	}
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	_, _, err := PlanMotion(ctx, logger, request(nil, spatialmath.NewZeroPose()))
	test.That(t, err, test.ShouldBeNil)

	// A goal that pulls the grips 20 mm apart can't be reached without breaking the link.
	apart := request(nil, spatialmath.NewPoseFromPoint(r3.Vector{Y: 20}))
	apart.PlannerOptions.Timeout = 5
	_, _, err = PlanMotion(ctx, logger, apart)
	test.That(t, err, test.ShouldNotBeNil)

	// A given offset the start doesn't satisfy fails before any planning.
	_, _, err = PlanMotion(ctx, logger, request(spatialmath.NewPoseFromPoint(r3.Vector{X: 100}), spatialmath.NewZeroPose()))
	test.That(t, errors.Is(err, motionplan.ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
	test.That(t, err.Error(), test.ShouldContainSubstring, "at the start")
}
