package motionplan

import (
	"context"
	"encoding/json"
	"errors"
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
			constraints.RelativePoseConstraint = []RelativePoseConstraint{{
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
	constraints.RelativePoseConstraint = []RelativePoseConstraint{{
		FrameA: "a", FrameB: "b", PositionToleranceMM: 1, OrientationToleranceDegs: 1,
	}}

	c, err := NewConstraintChecker(
		1.0, constraints, poses, poses, fs,
		[]spatial.Geometry{}, []spatial.Geometry{}, nil, cfg(0, 40), nil, logging.NewTestLogger(t), nil,
	)
	test.That(t, err, test.ShouldBeNil)
	_, err = c.CheckStateFSConstraints(ctx, &StateFS{Configuration: cfg(10, 50.5), FS: fs})
	test.That(t, err, test.ShouldBeNil)
	// The frames coincide here, which is wrong: the 40 mm gap from the start is what has to hold.
	_, err = c.CheckStateFSConstraints(ctx, &StateFS{Configuration: cfg(10, 10), FS: fs})
	test.That(t, errors.Is(err, ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
}

func TestRelativePoseGivenOffsetMustHoldAtTheStart(t *testing.T) {
	fs, cfg := twoSliders(t)
	rp := RelativePoseConstraint{
		FrameA: "a", FrameB: "b", Offset: spatial.NewPoseFromPoint(r3.Vector{X: 40}),
		PositionToleranceMM: 1, OrientationToleranceDegs: 1,
	}
	_, err := rp.AnchorAt(fs, cfg(0, 40.5))
	test.That(t, err, test.ShouldBeNil)

	_, err = rp.AnchorAt(fs, cfg(0, 0))
	test.That(t, errors.Is(err, ErrRelativePoseConstraintViolated), test.ShouldBeTrue)
	test.That(t, err.Error(), test.ShouldContainSubstring, "at the start")
}

func TestRelativePoseJSON(t *testing.T) {
	in := Constraints{RelativePoseConstraint: []RelativePoseConstraint{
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
	test.That(t, len(out.RelativePoseConstraint), test.ShouldEqual, 2)
	test.That(t, out.RelativePoseConstraint[0].FrameB, test.ShouldEqual, "b")
	test.That(t, out.RelativePoseConstraint[0].PositionToleranceMM, test.ShouldEqual, 3)
	test.That(t, spatial.PoseAlmostEqual(out.RelativePoseConstraint[0].Offset, in.RelativePoseConstraint[0].Offset), test.ShouldBeTrue)
	test.That(t, out.RelativePoseConstraint[1].Offset, test.ShouldBeNil)
}

func TestRelativePoseCheckerRequiresTolerances(t *testing.T) {
	fs, cfg := twoSliders(t)
	poses := referenceframe.FrameSystemPoses{"a": referenceframe.NewPoseInFrame(referenceframe.World, spatial.NewZeroPose())}
	constraints := NewEmptyConstraints()
	constraints.RelativePoseConstraint = []RelativePoseConstraint{{FrameA: "a", FrameB: "b", PositionToleranceMM: 1}}
	_, err := NewConstraintChecker(
		1.0, constraints, poses, poses, fs,
		[]spatial.Geometry{}, []spatial.Geometry{}, nil, cfg(0, 0), nil, logging.NewTestLogger(t), nil,
	)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "have to be positive")
}
