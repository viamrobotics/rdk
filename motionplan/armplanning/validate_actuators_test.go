package armplanning

import (
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// actuatorTestFrameSystem builds:
//
//	world
//	├── armA ── gripperA            (gripperA is static)
//	├── armB
//	└── gantry ── armC              (armC is also actuated)
func actuatorTestFrameSystem(t *testing.T) *referenceframe.FrameSystem {
	t.Helper()

	fs := referenceframe.NewEmptyFrameSystem("test")
	limit := referenceframe.Limit{Min: -1, Max: 1}

	addFrame := func(frame referenceframe.Frame, err error, parent referenceframe.Frame) {
		t.Helper()
		test.That(t, err, test.ShouldBeNil)
		test.That(t, fs.AddFrame(frame, parent), test.ShouldBeNil)
	}

	armA, err := referenceframe.NewTranslationalFrame("armA", r3.Vector{X: 1}, limit)
	addFrame(armA, err, fs.World())
	gripperA, err := referenceframe.NewStaticFrame("gripperA", spatialmath.NewPoseFromPoint(r3.Vector{Z: 10}))
	addFrame(gripperA, err, armA)
	armB, err := referenceframe.NewTranslationalFrame("armB", r3.Vector{X: 1}, limit)
	addFrame(armB, err, fs.World())
	gantry, err := referenceframe.NewTranslationalFrame("gantry", r3.Vector{Y: 1}, limit)
	addFrame(gantry, err, fs.World())
	armC, err := referenceframe.NewTranslationalFrame("armC", r3.Vector{X: 1}, limit)
	addFrame(armC, err, gantry)

	return fs
}

func actuatorTestRequest(
	fs *referenceframe.FrameSystem, linear bool, goals ...[]string,
) *PlanRequest {
	req := &PlanRequest{FrameSystem: fs, Constraints: &motionplan.Constraints{}}
	if linear {
		req.Constraints.LinearConstraint = []motionplan.LinearConstraint{{LineToleranceMm: 1}}
	}

	for _, frameNames := range goals {
		poses := referenceframe.FrameSystemPoses{}
		for _, frameName := range frameNames {
			poses[frameName] = referenceframe.NewPoseInFrame(referenceframe.World, spatialmath.NewZeroPose())
		}
		req.Goals = append(req.Goals, NewPlanState(poses, nil))
	}

	return req
}

func TestNewActuatorChains(t *testing.T) {
	chains, err := newActuatorChains(actuatorTestFrameSystem(t))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(chains), test.ShouldEqual, 3)

	// The gantry has an actuated descendant, so it is not the end of a chain.
	test.That(t, chains[0].actuator, test.ShouldEqual, "armA")
	test.That(t, chains[0].frames, test.ShouldResemble, map[string]struct{}{"armA": {}, "gripperA": {}})
	test.That(t, chains[1].actuator, test.ShouldEqual, "armB")
	test.That(t, chains[1].frames, test.ShouldResemble, map[string]struct{}{"armB": {}})
	test.That(t, chains[2].actuator, test.ShouldEqual, "armC")
	test.That(t, chains[2].frames, test.ShouldResemble, map[string]struct{}{"armC": {}})
}

func TestValidateAllActuatorsNamedInGoals(t *testing.T) {
	fs := actuatorTestFrameSystem(t)

	// An attached frame stands in for its actuator, as long as every goal uses the same one.
	valid := actuatorTestRequest(fs, true,
		[]string{"gripperA", "armB", "armC"},
		[]string{"gripperA", "armB", "armC"})
	test.That(t, validateAllActuatorsNamedInGoals([]*PlanRequest{valid}), test.ShouldBeNil)

	switched := actuatorTestRequest(fs, true,
		[]string{"armA", "armB", "armC"},
		[]string{"gripperA", "armB", "armC"})
	err := validateAllActuatorsNamedInGoals([]*PlanRequest{switched})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "goal 1")
	test.That(t, err.Error(), test.ShouldContainSubstring, `"gripperA" after "armA"`)

	missing := actuatorTestRequest(fs, true,
		[]string{"armA", "armB", "armC"},
		[]string{"armB", "armC"})
	err = validateAllActuatorsNamedInGoals([]*PlanRequest{missing})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "goal 1")
	test.That(t, err.Error(), test.ShouldContainSubstring, `"armA"`)

	doubled := actuatorTestRequest(fs, true, []string{"armA", "gripperA", "armB", "armC"})
	err = validateAllActuatorsNamedInGoals([]*PlanRequest{doubled})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "[armA gripperA]")

	// Without linear constraints, goals may name any subset of frames.
	unconstrained := actuatorTestRequest(fs, false, []string{"armA"}, []string{"armB"})
	test.That(t, validateAllActuatorsNamedInGoals([]*PlanRequest{unconstrained}), test.ShouldBeNil)

	nilConstraints := actuatorTestRequest(fs, false, []string{"armA"})
	nilConstraints.Constraints = nil
	test.That(t, validateAllActuatorsNamedInGoals([]*PlanRequest{nilConstraints}), test.ShouldBeNil)
}
