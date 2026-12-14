package motionplan

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	commonpb "go.viam.com/api/common/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// ErrRelativePoseConstraintViolated tags every relative-pose failure so callers can tell it apart
// from other constraint violations with errors.Is.
var ErrRelativePoseConstraintViolated = errors.New("relative pose constraint violated")

// RelativePoseConstraint keeps FrameB at a fixed pose relative to FrameA, within a tolerance, for the
// whole move. Two arms holding one object is the zero-offset case: both grip frames coincide.
type RelativePoseConstraint struct {
	FrameA string
	FrameB string

	// Offset is FrameB's pose in FrameA. Nil means the offset the frames have in the move's start state.
	Offset spatialmath.Pose

	// PositionToleranceMM is how far FrameB may be from where the offset puts it (mm).
	PositionToleranceMM float64

	// OrientationToleranceDegs is how far FrameB may be rotated from where the offset puts it.
	OrientationToleranceDegs float64
}

// DefaultRelativePosePositionToleranceMM suits a soft or compliant grip.
const DefaultRelativePosePositionToleranceMM = 10.0

// DefaultRelativePoseOrientationToleranceDegs suits a soft or compliant grip.
const DefaultRelativePoseOrientationToleranceDegs = 2.0

type relativePoseJSON struct {
	FrameA                   string          `json:"frame_a"`
	FrameB                   string          `json:"frame_b"`
	Offset                   json.RawMessage `json:"offset,omitempty"`
	PositionToleranceMM      float64         `json:"position_tolerance_mm,omitempty"`
	OrientationToleranceDegs float64         `json:"orientation_tolerance_degs,omitempty"`
}

// MarshalJSON writes the offset through its protobuf representation, as PoseInFrame does.
func (c RelativePoseConstraint) MarshalJSON() ([]byte, error) {
	out := relativePoseJSON{
		FrameA: c.FrameA, FrameB: c.FrameB,
		PositionToleranceMM: c.PositionToleranceMM, OrientationToleranceDegs: c.OrientationToleranceDegs,
	}
	if c.Offset != nil {
		offset, err := protojson.Marshal(spatialmath.PoseToProtobuf(c.Offset))
		if err != nil {
			return nil, err
		}
		out.Offset = offset
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads what MarshalJSON writes.
func (c *RelativePoseConstraint) UnmarshalJSON(data []byte) error {
	var in relativePoseJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	*c = RelativePoseConstraint{
		FrameA: in.FrameA, FrameB: in.FrameB,
		PositionToleranceMM: in.PositionToleranceMM, OrientationToleranceDegs: in.OrientationToleranceDegs,
	}
	if len(in.Offset) > 0 {
		var offset commonpb.Pose
		if err := protojson.Unmarshal(in.Offset, &offset); err != nil {
			return err
		}
		c.Offset = spatialmath.NewPoseFromProtobuf(&offset)
	}
	return nil
}

// Tolerances returns the position (mm) and orientation (rad) tolerances, with defaults applied.
func (c RelativePoseConstraint) Tolerances() (posMM, oriRad float64) {
	posMM = c.PositionToleranceMM
	if posMM <= 0 {
		posMM = DefaultRelativePosePositionToleranceMM
	}
	oriRad = utils.DegToRad(c.OrientationToleranceDegs)
	if oriRad <= 0 {
		oriRad = utils.DegToRad(DefaultRelativePoseOrientationToleranceDegs)
	}
	return posMM, oriRad
}

// RelativePoseDeviation is how far b is from where offset puts it relative to a: a distance in mm and
// an angle in radians.
func RelativePoseDeviation(a, b, offset spatialmath.Pose) (mm, rad float64) {
	return poseDeviation(spatialmath.Compose(a, offset), b)
}

func poseDeviation(want, got spatialmath.Pose) (mm, rad float64) {
	return got.Point().Sub(want.Point()).Norm(),
		math.Abs(spatialmath.OrientationBetween(want.Orientation(), got.Orientation()).AxisAngles().Theta)
}

// IsZeroOffset reports whether the constraint's frames must coincide, which lets hot paths skip
// composing the offset.
func (c RelativePoseConstraint) IsZeroOffset() bool {
	return c.Offset != nil && spatialmath.PoseAlmostEqual(c.Offset, spatialmath.NewZeroPose())
}

func worldPose(fs *referenceframe.FrameSystem, cfg *referenceframe.LinearInputs, frame string) (spatialmath.Pose, error) {
	pif, err := fs.Transform(cfg, referenceframe.NewZeroPoseInFrame(frame), referenceframe.World)
	if err != nil {
		return nil, err
	}
	return pif.(*referenceframe.PoseInFrame).Pose(), nil
}

// Resolve returns the constraint with its offset filled in. With no offset given it takes the one the
// frames have at start; with one given, start must already be within tolerance of it.
func (c RelativePoseConstraint) Resolve(
	fs *referenceframe.FrameSystem, start *referenceframe.LinearInputs,
) (RelativePoseConstraint, error) {
	for _, name := range []string{c.FrameA, c.FrameB} {
		if fs.Frame(name) == nil {
			return c, fmt.Errorf("relative-pose constraint: frame %q not in frame system", name)
		}
	}
	a, err := worldPose(fs, start, c.FrameA)
	if err != nil {
		return c, err
	}
	b, err := worldPose(fs, start, c.FrameB)
	if err != nil {
		return c, err
	}
	if c.Offset == nil {
		c.Offset = spatialmath.PoseBetween(a, b)
		return c, nil
	}
	posTol, oriTol := c.Tolerances()
	if mm, rad := RelativePoseDeviation(a, b, c.Offset); mm > posTol || rad > oriTol {
		return c, fmt.Errorf("%w at the start: %s is %.2fmm / %.2f° from its offset on %s (tol %.2fmm / %.2f°)",
			ErrRelativePoseConstraintViolated, c.FrameB, mm, utils.RadToDeg(rad), c.FrameA, posTol, utils.RadToDeg(oriTol))
	}
	return c, nil
}

func newRelativePoseConstraintCheck(c RelativePoseConstraint) (StateFSConstraint, error) {
	if c.Offset == nil {
		return nil, errors.New("relative-pose constraint has no offset; resolve it against the start state first")
	}
	posTol, oriTol := c.Tolerances()
	coincide := c.IsZeroOffset()
	return func(state *StateFS) error {
		want, err := worldPose(state.FS, state.Configuration, c.FrameA)
		if err != nil {
			return err
		}
		b, err := worldPose(state.FS, state.Configuration, c.FrameB)
		if err != nil {
			return err
		}
		if !coincide {
			want = spatialmath.Compose(want, c.Offset)
		}
		mm, rad := poseDeviation(want, b)
		if mm > posTol {
			return fmt.Errorf("%w: %s↔%s pos %.2fmm > tol %.2fmm",
				ErrRelativePoseConstraintViolated, c.FrameA, c.FrameB, mm, posTol)
		}
		if rad > oriTol {
			return fmt.Errorf("%w: %s↔%s ori %.2f° > tol %.2f°",
				ErrRelativePoseConstraintViolated, c.FrameA, c.FrameB, utils.RadToDeg(rad), utils.RadToDeg(oriTol))
		}
		return nil
	}, nil
}

// AddRelativePoseConstraint registers a relative-pose check with the checker's topological constraint
// chain. The constraint must already be resolved.
func (c *ConstraintChecker) AddRelativePoseConstraint(rp RelativePoseConstraint) error {
	check, err := newRelativePoseConstraintCheck(rp)
	if err != nil {
		return err
	}
	prev := c.topoConstraint
	c.topoConstraint = func(state *StateFS) error {
		if err := check(state); err != nil {
			return err
		}
		if prev != nil {
			return prev(state)
		}
		return nil
	}
	return nil
}
