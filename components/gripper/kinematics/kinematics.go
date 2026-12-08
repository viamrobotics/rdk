// Package kinematics holds the kinematics models of the real grippers the simulated gripper can
// stand in for. Each model drives its fingers from a single input, the others following it as
// mimic joints, and runs that input from fully closed at its minimum to fully open at its maximum.
package kinematics

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"

	"go.viam.com/rdk/referenceframe"
)

// The gripper models that can be emulated, as spelled in the `gripper-model` config attribute.
const (
	// Lite6Gripper is UFactory's parallel gripper for the Lite 6 arm, from xArm-Developer/xarm_ros2.
	Lite6Gripper = "lite6_gripper"
	// Robotiq2F85 is Robotiq's 2F-85 adaptive gripper, from PickNikRobotics/ros2_robotiq_gripper.
	// Upstream drives its knuckle from 0 (open) to 0.8 radians (closed); this model flips that
	// joint's axis and sign, and every mimic multiplier with it, so the linkage moves the same way
	// but its input runs closed to open like every Viam gripper's.
	Robotiq2F85 = "robotiq_2f85"
)

//go:embed lite6_gripper.json
var lite6GripperJSON []byte

//go:embed robotiq_2f85.json
var robotiq2F85JSON []byte

var modelJSON = map[string][]byte{
	Lite6Gripper: lite6GripperJSON,
	Robotiq2F85:  robotiq2F85JSON,
}

// Models returns the gripper models that can be emulated, sorted.
func Models() []string {
	return slices.Sorted(maps.Keys(modelJSON))
}

// ModelFromName returns the kinematics model for the given gripper model, built under the given
// resource name.
func ModelFromName(gripperModel, name string) (referenceframe.Model, error) {
	kinematicsJSON, ok := modelJSON[gripperModel]
	if !ok {
		return nil, fmt.Errorf("unsupported gripper-model %q, supported models are %v", gripperModel, Models())
	}
	return referenceframe.UnmarshalModelJSON(kinematicsJSON, name)
}
