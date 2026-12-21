package referenceframe_test

import (
	"fmt"

	"github.com/golang/geo/r3"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

//nolint:forbidigo // an example test prints what godoc shows as its output
func printChain(chain []referenceframe.ChainFrame) {
	for _, cf := range chain {
		switch {
		case cf.Mimic != nil:
			fmt.Println(cf.Frame.Name(), "follows input", cf.Mimic.Source)
		case len(cf.Frame.DoF()) > 0:
			fmt.Println(cf.Frame.Name(), "input", cf.Offset)
		default:
			fmt.Println(cf.Frame.Name())
		}
	}
}

// A joint's line says where its input sits in the model's input vector.
func ExampleSimpleModel_Chain() {
	arm, _ := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	chain, _ := arm.Chain()
	printChain(chain)
	// Output:
	// base_link
	// shoulder_pan_joint input 0
	// shoulder_link
	// shoulder_lift_joint input 1
	// upper_arm_link
	// elbow_joint input 2
	// forearm_link
	// wrist_1_joint input 3
	// wrist_1_link
	// wrist_2_joint input 4
	// wrist_2_link
	// wrist_3_joint input 5
	// ee_link
}

// A joint that follows another has no input of its own and says which input it follows.
func ExampleSimpleModel_Chain_mimic() {
	serial, _ := referenceframe.ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_serial.json"), "")
	chain, _ := serial.Chain()
	printChain(chain)
	// Output:
	// link0
	// joint1 input 0
	// link1
	// joint2 input 1
	// link2
	// joint3 follows input 0
	// link3
}

// A frame inside a part is named part:frame, and the schema says which parts' inputs the chain's
// offsets index. The gripper's finger follows the gripper's one input, so only the gripper is in it.
func ExampleFrameSystem_ChainFrom() {
	arm, _ := referenceframe.ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	hand, _ := referenceframe.ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"), "")
	onTable := referenceframe.NewLinkInFrame(referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{Z: 100}), "arm", nil)
	onFlange := referenceframe.NewLinkInFrame("arm", spatialmath.NewPoseFromPoint(r3.Vector{Z: 20}), "hand", nil)
	fs, _ := referenceframe.NewFrameSystem("machine", []*referenceframe.FrameSystemPart{
		{FrameConfig: onTable, ModelFrame: arm},
		{FrameConfig: onFlange, ModelFrame: hand},
	}, nil)
	chain, schema, _ := fs.ChainFrom("arm:wrist_3_joint", "hand:right_finger")
	printChain(chain)
	fmt.Println("inputs of", schema.FrameNamesInOrder())
	// Output:
	// ee_link
	// hand_origin
	// base
	// right_joint follows input 0
	// right_finger
	// inputs of [hand]
}
