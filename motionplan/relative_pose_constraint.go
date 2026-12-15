package motionplan

import (
	"encoding/json"
	"errors"
	"fmt"

	commonpb "go.viam.com/api/common/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// ErrRelativePoseConstraintViolated tags relative-pose failures for errors.Is.
var ErrRelativePoseConstraintViolated = errors.New("relative pose constraint violated")

// RelativePoseConstraint keeps FrameB at a fixed pose relative to FrameA, within a tolerance, for the whole move.
// Goals still need a pose for both frames.
type RelativePoseConstraint struct {
	FrameA string
	FrameB string

	// Offset is FrameB's pose in FrameA.
	Offset spatialmath.Pose

	// PositionToleranceMM and OrientationToleranceDegs have to be positive: with zero, no state would pass.
	PositionToleranceMM      float64
	OrientationToleranceDegs float64
}

// Validate checks that the offset is set and both tolerances are positive.
func (c RelativePoseConstraint) Validate() error {
	if c.Offset == nil {
		return fmt.Errorf("relative pose constraint between %s and %s: offset is required", c.FrameA, c.FrameB)
	}
	if c.PositionToleranceMM <= 0 || c.OrientationToleranceDegs <= 0 {
		return fmt.Errorf("relative pose constraint between %s and %s: position_tolerance_mm and orientation_tolerance_degs have to be positive",
			c.FrameA, c.FrameB)
	}
	return nil
}

type relativePoseJSON struct {
	FrameA                   string          `json:"frame_a"`
	FrameB                   string          `json:"frame_b"`
	Offset                   json.RawMessage `json:"offset,omitempty"`
	PositionToleranceMM      float64         `json:"position_tolerance_mm,omitempty"`
	OrientationToleranceDegs float64         `json:"orientation_tolerance_degs,omitempty"`
}

// MarshalJSON writes the offset in its protobuf JSON form.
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

// UnmarshalJSON reads the offset from its protobuf JSON form.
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

// CheckAt returns an error if FrameB isn't within tolerance of Offset from FrameA at conf.
func (c RelativePoseConstraint) CheckAt(fs *referenceframe.FrameSystem, conf *referenceframe.LinearInputs) error {
	poseA, err := fs.TransformToDQ(conf, c.FrameA, referenceframe.World)
	if err != nil {
		return err
	}
	poseB, err := fs.TransformToDQ(conf, c.FrameB, referenceframe.World)
	if err != nil {
		return err
	}
	distMM, angleDegs := spatialmath.RelativePoseDeviation(&poseA, &poseB, c.Offset)
	if distMM > c.PositionToleranceMM || angleDegs > c.OrientationToleranceDegs {
		return fmt.Errorf("%w: %s is %.2fmm / %.2f° from its offset on %s (tolerance %.2fmm / %.2f°)",
			ErrRelativePoseConstraintViolated, c.FrameB, distMM, angleDegs, c.FrameA, c.PositionToleranceMM, c.OrientationToleranceDegs)
	}
	return nil
}

// addRelativePoseConstraint chains a relative-pose check ahead of the checker's topological
// constraints. Call it after addTopoConstraints, which replaces topoConstraint outright.
func (c *ConstraintChecker) addRelativePoseConstraint(rp RelativePoseConstraint) {
	prev := c.topoConstraint
	c.topoConstraint = func(state *StateFS) error {
		if err := rp.CheckAt(state.FS, state.Configuration); err != nil {
			return err
		}
		if prev != nil {
			return prev(state)
		}
		return nil
	}
}
