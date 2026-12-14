package motionplan

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	spatial "go.viam.com/rdk/spatialmath"
)

func twoSliders(t *testing.T) (*referenceframe.FrameSystem, func(a, b float64) *referenceframe.LinearInputs) {
	t.Helper()
	fs := referenceframe.NewEmptyFrameSystem("test")
	for _, name := range []string{"a", "b"} {
		f, err := referenceframe.NewTranslationalFrame(name, r3.Vector{X: 1}, referenceframe.Limit{Min: -1000, Max: 1000})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, fs.AddFrame(f, fs.World()), test.ShouldBeNil)
	}
	return fs, func(a, b float64) *referenceframe.LinearInputs {
		return referenceframe.FrameSystemInputs{"a": {a}, "b": {b}}.ToLinearInputs()
	}
}

// TestRelativePoseConstraintSurvivesTopoSetup guards against the relative-pose check being registered
// and then overwritten when the rest of the topological constraints are built, which let planners
// pull rigidly coupled frames apart.
func TestRelativePoseConstraintSurvivesTopoSetup(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	fs, cfg := twoSliders(t)
	poses := referenceframe.FrameSystemPoses{"a": referenceframe.NewPoseInFrame(referenceframe.World, spatial.NewZeroPose())}

	for _, tc := range []struct {
		name        string
		orientation bool
	}{
		{"relative pose only", false},
		{"alongside an orientation constraint", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			constraints := NewEmptyConstraints()
			constraints.RelativePoses = []RelativePoseConstraint{{
				FrameA: "a", FrameB: "b", PositionToleranceMM: 1, OrientationToleranceDegs: 1,
			}}
			if tc.orientation {
				constraints.AddOrientationConstraint(OrientationConstraint{OrientationToleranceDegs: 5})
			}
			c, err := NewConstraintChecker(
				1.0, constraints, poses, poses, fs,
				[]spatial.Geometry{}, []spatial.Geometry{}, nil, cfg(0, 0), nil, logger, nil,
			)
			test.That(t, err, test.ShouldBeNil)

			_, err = c.CheckStateFSConstraints(ctx, &StateFS{Configuration: cfg(10, 10.5), FS: fs})
			test.That(t, err, test.ShouldBeNil)

			_, err = c.CheckStateFSConstraints(ctx, &StateFS{Configuration: cfg(10, 60), FS: fs})
			test.That(t, errors.Is(err, ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
		})
	}
}

func TestRelativePoseDefaultOffsetIsTheStartOffset(t *testing.T) {
	ctx := context.Background()
	fs, cfg := twoSliders(t)
	poses := referenceframe.FrameSystemPoses{"a": referenceframe.NewPoseInFrame(referenceframe.World, spatial.NewZeroPose())}
	constraints := NewEmptyConstraints()
	constraints.RelativePoses = []RelativePoseConstraint{{FrameA: "a", FrameB: "b", PositionToleranceMM: 1, OrientationToleranceDegs: 1}}

	// b starts 40 mm ahead of a, so that gap is what must hold.
	c, err := NewConstraintChecker(
		1.0, constraints, poses, poses, fs,
		[]spatial.Geometry{}, []spatial.Geometry{}, nil, cfg(0, 40), nil, logging.NewTestLogger(t), nil,
	)
	test.That(t, err, test.ShouldBeNil)
	_, err = c.CheckStateFSConstraints(ctx, &StateFS{Configuration: cfg(10, 50.5), FS: fs})
	test.That(t, err, test.ShouldBeNil)
	_, err = c.CheckStateFSConstraints(ctx, &StateFS{Configuration: cfg(10, 10), FS: fs})
	test.That(t, errors.Is(err, ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
}

func TestRelativePoseGivenOffsetMustHoldAtTheStart(t *testing.T) {
	fs, cfg := twoSliders(t)
	rp := RelativePoseConstraint{
		FrameA: "a", FrameB: "b", Offset: spatial.NewPoseFromPoint(r3.Vector{X: 40}),
		PositionToleranceMM: 1, OrientationToleranceDegs: 1,
	}
	_, err := rp.Resolve(fs, cfg(0, 40.5))
	test.That(t, err, test.ShouldBeNil)

	_, err = rp.Resolve(fs, cfg(0, 0))
	test.That(t, errors.Is(err, ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
	test.That(t, err.Error(), test.ShouldContainSubstring, "at the start")

	_, err = RelativePoseConstraint{FrameA: "a", FrameB: "missing"}.Resolve(fs, cfg(0, 0))
	test.That(t, err, test.ShouldNotBeNil)
}

// An offset frame swings on an arc when the pair rotates; the deviation must follow it.
func TestRelativePoseDeviationWithOffsetAndRotation(t *testing.T) {
	offset := spatial.NewPose(r3.Vector{X: 150, Y: 40}, &spatial.OrientationVectorDegrees{OX: 0.3, OZ: 1, Theta: 20})
	for _, a := range []spatial.Pose{
		spatial.NewZeroPose(),
		spatial.NewPose(r3.Vector{X: -300, Y: 900, Z: 1200}, &spatial.OrientationVectorDegrees{OY: -1, OZ: 0.2, Theta: 75}),
		spatial.NewPose(r3.Vector{Z: 500}, &spatial.OrientationVectorDegrees{OX: 1, Theta: -130}),
	} {
		held := spatial.Compose(a, offset)
		mm, rad := RelativePoseDeviation(a, held, offset)
		test.That(t, mm, test.ShouldAlmostEqual, 0, 1e-6)
		test.That(t, rad, test.ShouldAlmostEqual, 0, 1e-6)

		slipped := spatial.Compose(held, spatial.NewPoseFromPoint(r3.Vector{X: 3, Y: 4}))
		mm, rad = RelativePoseDeviation(a, slipped, offset)
		test.That(t, mm, test.ShouldAlmostEqual, 5, 1e-6)
		test.That(t, rad, test.ShouldAlmostEqual, 0, 1e-6)

		twisted := spatial.Compose(held, spatial.NewPoseFromOrientation(&spatial.R4AA{Theta: 3 * math.Pi / 180, RZ: 1}))
		mm, rad = RelativePoseDeviation(a, twisted, offset)
		test.That(t, mm, test.ShouldAlmostEqual, 0, 1e-6)
		test.That(t, rad*180/math.Pi, test.ShouldAlmostEqual, 3, 1e-6)

		// Without the offset the same held pose reads as far off, which is what coincident frames would see.
		mm, _ = RelativePoseDeviation(a, held, spatial.NewZeroPose())
		test.That(t, mm, test.ShouldAlmostEqual, math.Hypot(150, 40), 1e-6)
	}
}

func TestRelativePoseJSON(t *testing.T) {
	in := Constraints{RelativePoses: []RelativePoseConstraint{
		{
			FrameA: "a", FrameB: "b", PositionToleranceMM: 3, OrientationToleranceDegs: 0.5,
			Offset: spatial.NewPose(r3.Vector{X: 150, Y: 40}, &spatial.OrientationVectorDegrees{OZ: 1, Theta: 20}),
		},
		{FrameA: "a", FrameB: "c"},
	}}
	data, err := json.Marshal(in)
	test.That(t, err, test.ShouldBeNil)
	var out Constraints
	test.That(t, json.Unmarshal(data, &out), test.ShouldBeNil)
	test.That(t, len(out.RelativePoses), test.ShouldEqual, 2)
	test.That(t, out.RelativePoses[0].FrameB, test.ShouldEqual, "b")
	test.That(t, out.RelativePoses[0].PositionToleranceMM, test.ShouldEqual, 3)
	test.That(t, spatial.PoseAlmostEqual(out.RelativePoses[0].Offset, in.RelativePoses[0].Offset), test.ShouldBeTrue)
	test.That(t, out.RelativePoses[1].Offset, test.ShouldBeNil)

	// Saved plan requests carry the older key; it loads as a zero offset.
	legacy := `{"linear_constraints":[{"LineToleranceMm":1,"OrientationToleranceDegs":2}],
		"shared_frames":[{"Frames":["a","b"],"PositionToleranceMM":3,"OrientationToleranceDegs":0.5}]}`
	var old Constraints
	test.That(t, json.Unmarshal([]byte(legacy), &old), test.ShouldBeNil)
	test.That(t, len(old.LinearConstraint), test.ShouldEqual, 1)
	test.That(t, len(old.RelativePoses), test.ShouldEqual, 1)
	rp := old.RelativePoses[0]
	test.That(t, rp.FrameA, test.ShouldEqual, "a")
	test.That(t, rp.FrameB, test.ShouldEqual, "b")
	test.That(t, rp.PositionToleranceMM, test.ShouldEqual, 3)
	test.That(t, rp.OrientationToleranceDegs, test.ShouldEqual, 0.5)
	test.That(t, spatial.PoseAlmostEqual(rp.Offset, spatial.NewZeroPose()), test.ShouldBeTrue)
}
