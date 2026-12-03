package referenceframe_test

import (
	"fmt"

	"go.viam.com/rdk/referenceframe"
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
