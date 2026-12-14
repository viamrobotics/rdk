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

	// Offset is FrameB's pose in FrameA. Nil takes the offset at the start of each move; set it to hold one exact
	// offset across moves.
	Offset spatialmath.Pose

	// PositionToleranceMM and OrientationToleranceDegs have to be positive: with zero, no state would pass.
	PositionToleranceMM      float64
	OrientationToleranceDegs float64
}

// Validate checks that both tolerances are positive.
func (c RelativePoseConstraint) Validate() error {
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

// AnchorAt sets Offset, when the request didn't set one, to the pose FrameB has relative to FrameA at startConf.
// An Offset set in the request is kept, and startConf has to be within tolerance of it.
func (c RelativePoseConstraint) AnchorAt(
	fs *referenceframe.FrameSystem, startConf *referenceframe.LinearInputs,
) (RelativePoseConstraint, error) {
	poseA, err := fs.TransformToDQ(startConf, c.FrameA, referenceframe.World)
	if err != nil {
		return c, err
	}
	poseB, err := fs.TransformToDQ(startConf, c.FrameB, referenceframe.World)
	if err != nil {
		return c, err
	}
	if c.Offset == nil {
		c.Offset = spatialmath.PoseBetween(&poseA, &poseB)
		return c, nil
	}
	distMM, angleDegs := spatialmath.RelativePoseDeviation(&poseA, &poseB, c.Offset)
	if distMM > c.PositionToleranceMM || angleDegs > c.OrientationToleranceDegs {
		return c, fmt.Errorf("%w at the start: %s is %.2fmm / %.2f° from its offset on %s (tol %.2fmm / %.2f°)",
			ErrRelativePoseConstraintViolated, c.FrameB, distMM, angleDegs, c.FrameA, c.PositionToleranceMM, c.OrientationToleranceDegs)
	}
	return c, nil
}

// addRelativePoseConstraint chains an anchored relative-pose check ahead of the checker's topological
// constraints. Call it after addTopoConstraints, which replaces topoConstraint outright.
func (c *ConstraintChecker) addRelativePoseConstraint(rp RelativePoseConstraint) {
	prev := c.topoConstraint
	c.topoConstraint = func(state *StateFS) error {
		poseA, err := state.FS.TransformToDQ(state.Configuration, rp.FrameA, referenceframe.World)
		if err != nil {
			return err
		}
		poseB, err := state.FS.TransformToDQ(state.Configuration, rp.FrameB, referenceframe.World)
		if err != nil {
			return err
		}
		distMM, angleDegs := spatialmath.RelativePoseDeviation(&poseA, &poseB, rp.Offset)
		if distMM > rp.PositionToleranceMM {
			return fmt.Errorf("%w: %s and %s pos %.2fmm > tol %.2fmm",
				ErrRelativePoseConstraintViolated, rp.FrameA, rp.FrameB, distMM, rp.PositionToleranceMM)
		}
		if angleDegs > rp.OrientationToleranceDegs {
			return fmt.Errorf("%w: %s and %s ori %.2f° > tol %.2f°",
				ErrRelativePoseConstraintViolated, rp.FrameA, rp.FrameB, angleDegs, rp.OrientationToleranceDegs)
		}
		if prev != nil {
			return prev(state)
		}
		return nil
	}
}
