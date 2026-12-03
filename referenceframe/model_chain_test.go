package referenceframe

import (
	"math/rand"
	"path/filepath"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	spatial "go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// A caller picks the revolute and prismatic frames out of a chain with interfaces of its own.
type (
	revolute interface {
		RotationAxis() r3.Vector
	}
	prismatic interface {
		TranslationAxis() r3.Vector
	}
)

// composeChain does by hand what Transform does.
func composeChain(t *testing.T, chain []ChainFrame, inputs []Input) spatial.Pose {
	t.Helper()
	pose := spatial.NewZeroPose()
	for _, cf := range chain {
		frameInputs := []Input{}
		switch dof := len(cf.Frame.DoF()); {
		case cf.Mimic != nil:
			test.That(t, cf.Offset, test.ShouldEqual, -1)
			frameInputs = []Input{cf.Mimic.ValueMultiplier*inputs[cf.Mimic.Source] + cf.Mimic.ValueOffset}
		case dof == 0:
		default:
			frameInputs = inputs[cf.Offset : cf.Offset+dof]
		}
		step, err := cf.Frame.Transform(frameInputs)
		test.That(t, err, test.ShouldBeNil)
		pose = spatial.Compose(pose, step)
	}
	return pose
}

func assertChainFrames(t *testing.T, chain []ChainFrame) {
	t.Helper()
	for _, cf := range chain {
		if asFlattenableModel(cf.Frame) != nil {
			continue
		}
		_, named := cf.Frame.(*namedFrame)
		test.That(t, named, test.ShouldBeFalse)
		switch f := cf.Frame.(type) {
		case revolute:
			test.That(t, len(cf.Frame.DoF()), test.ShouldEqual, 1)
			test.That(t, f.RotationAxis().Norm(), test.ShouldAlmostEqual, 1, 1e-9)
		case prismatic:
			test.That(t, len(cf.Frame.DoF()), test.ShouldEqual, 1)
			test.That(t, f.TranslationAxis().Norm(), test.ShouldAlmostEqual, 1, 1e-9)
		default:
			test.That(t, len(f.DoF()), test.ShouldNotEqual, 1)
		}
	}
}

func assertChainMatchesTransform(t *testing.T, m Model, seed int64) {
	t.Helper()
	chain, err := m.Chain()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chain, test.ShouldNotBeEmpty)
	assertChainFrames(t, chain)
	rng := rand.New(rand.NewSource(seed))
	for range 25 {
		inputs := RandomFrameInputs(m, rng)
		want, err := m.Transform(inputs)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, spatial.PoseAlmostEqualEps(composeChain(t, chain, inputs), want, 1e-6), test.ShouldBeTrue)
	}
}

func TestChainMatchesTransformForShippedModels(t *testing.T) {
	armFiles, err := filepath.Glob(filepath.Join(utils.ResolveFile("components/arm/kinematics"), "*.json"))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(armFiles), test.ShouldBeGreaterThan, 5)
	files := armFiles
	files = append(files,
		utils.ResolveFile("referenceframe/testfiles/ur5e.urdf"),
		utils.ResolveFile("referenceframe/testfiles/example_gantry.json"),
		utils.ResolveFile("referenceframe/testfiles/test_mimic_serial.json"),
		utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"),
	)
	for i, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			m, err := KinematicModelFromFile(file, "")
			test.That(t, err, test.ShouldBeNil)
			assertChainMatchesTransform(t, m, int64(i))
		})
	}
}

// The gripper's tcp hangs off its base, so neither finger joint is on its chain, while the serial
// model's mimic joint comes with a source instead of an offset.
func TestChainOffsetsShowBranchesAndMimics(t *testing.T) {
	gripper, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"), "")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(gripper.DoF()), test.ShouldEqual, 1)

	tcp, err := gripper.Chain()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(tcp), test.ShouldResemble, []string{"base", "tcp"})

	serial, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_serial.json"), "")
	test.That(t, err, test.ShouldBeNil)
	chain, err := serial.Chain()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(chain), test.ShouldResemble, []string{"link0", "joint1", "link1", "joint2", "link2", "joint3", "link3"})
	test.That(t, chain[1].Offset, test.ShouldEqual, 0)
	test.That(t, chain[3].Offset, test.ShouldEqual, 1)
	test.That(t, chain[5].Mimic, test.ShouldResemble, &MimicInput{Source: 0, ValueMultiplier: -1})
}

func chainNames(chain []ChainFrame) []string {
	names := make([]string, 0, len(chain))
	for _, cf := range chain {
		names = append(names, cf.Frame.Name())
	}
	return names
}

// A model built over a frame system of parts holds each part's model as one frame, and the chain
// hands it the part's inputs whole.
func TestChainHoldsAPartAsOneFrame(t *testing.T) {
	arm, err := ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	test.That(t, err, test.ShouldBeNil)
	gripper, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"), "")
	test.That(t, err, test.ShouldBeNil)

	mount := spatial.NewPose(r3.Vector{X: 100, Y: 50, Z: 10}, &spatial.OrientationVectorDegrees{OZ: 1, Theta: 90})
	parts := []*FrameSystemPart{
		{FrameConfig: NewLinkInFrame(World, mount, "arm", nil), ModelFrame: arm},
		{FrameConfig: NewLinkInFrame("arm", spatial.NewPoseFromPoint(r3.Vector{Z: 20}), "hand", nil), ModelFrame: gripper},
	}
	probe := NewLinkInFrame("hand", spatial.NewPoseFromPoint(r3.Vector{Z: 30}), "probe", nil)
	fs, err := NewFrameSystem("machine", parts, []*LinkInFrame{probe})
	test.That(t, err, test.ShouldBeNil)
	composed, err := NewModel("composed", fs, "probe")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(composed.DoF()), test.ShouldEqual, 7)

	chain, err := composed.Chain()
	test.That(t, err, test.ShouldBeNil)
	assertChainFrames(t, chain)
	test.That(t, chainNames(chain), test.ShouldResemble, []string{"arm_origin", "arm", "hand_origin", "hand", "probe_origin", "probe"})
	test.That(t, asFlattenableModel(chain[1].Frame), test.ShouldEqual, arm)
	test.That(t, len(chain[1].Frame.DoF()), test.ShouldEqual, 6)
	test.That(t, chain[1].Offset, test.ShouldEqual, 0)
	test.That(t, len(chain[3].Frame.DoF()), test.ShouldEqual, 1)
	test.That(t, chain[3].Offset, test.ShouldEqual, 6)

	rng := rand.New(rand.NewSource(7))
	for range 10 {
		inputs := RandomFrameInputs(composed, rng)
		li := NewLinearInputs()
		li.Put("arm", inputs[:6])
		li.Put("hand", inputs[6:])
		want, err := fs.Transform(li, NewPoseInFrame("probe", spatial.NewZeroPose()), World)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, spatial.PoseAlmostEqualEps(composeChain(t, chain, inputs), want.(*PoseInFrame).Pose(), 1e-6), test.ShouldBeTrue)
	}
}

// A renamed frame hides the axis methods, which is why Chain unwraps it.
func TestAxisMethods(t *testing.T) {
	limit := Limit{Min: -1, Max: 1}
	rot, err := NewRotationalFrame("rot", spatial.R4AA{RX: 0, RY: 0, RZ: 2}, limit)
	test.That(t, err, test.ShouldBeNil)
	turns, ok := rot.(revolute)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, turns.RotationAxis(), test.ShouldResemble, r3.Vector{Z: 1})
	_, ok = rot.(prismatic)
	test.That(t, ok, test.ShouldBeFalse)

	slide, err := NewTranslationalFrame("slide", r3.Vector{Y: 3}, limit)
	test.That(t, err, test.ShouldBeNil)
	slides, ok := slide.(prismatic)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, slides.TranslationAxis(), test.ShouldResemble, r3.Vector{Y: 1})
	_, ok = slide.(revolute)
	test.That(t, ok, test.ShouldBeFalse)

	static, err := NewStaticFrame("static", spatial.NewPoseFromPoint(r3.Vector{Z: 5}))
	test.That(t, err, test.ShouldBeNil)
	_, ok = static.(revolute)
	test.That(t, ok, test.ShouldBeFalse)
	_, ok = static.(prismatic)
	test.That(t, ok, test.ShouldBeFalse)

	renamed := NewNamedFrame(rot, "j1")
	_, ok = renamed.(revolute)
	test.That(t, ok, test.ShouldBeFalse)
	model, err := NewSerialModel("built", []Frame{renamed, static})
	test.That(t, err, test.ShouldBeNil)
	chain, err := model.Chain()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(chain), test.ShouldResemble, []string{"rot", "static"})
	_, ok = chain[0].Frame.(revolute)
	test.That(t, ok, test.ShouldBeTrue)
	assertChainMatchesTransform(t, model, 3)
}

// A gripper without geometry is a model with no frames, and a part with such a model composes
// like any other.
func TestChainOfNothingIsEmpty(t *testing.T) {
	empty := NewSimpleModel("empty")
	chain, err := empty.Chain()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chain, test.ShouldBeEmpty)
	pose, err := empty.Transform(nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, spatial.PoseAlmostEqual(pose, spatial.NewZeroPose()), test.ShouldBeTrue)

	arm, err := ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	test.That(t, err, test.ShouldBeNil)

	parts := []*FrameSystemPart{
		{FrameConfig: NewLinkInFrame(World, spatial.NewZeroPose(), "arm", nil), ModelFrame: arm},
		{FrameConfig: NewLinkInFrame("arm", spatial.NewPoseFromPoint(r3.Vector{Z: 20}), "hand", nil), ModelFrame: NewSimpleModel("hand")},
	}
	probe := NewLinkInFrame("hand", spatial.NewPoseFromPoint(r3.Vector{Z: 30}), "probe", nil)
	fs, err := NewFrameSystem("machine", parts, []*LinkInFrame{probe})
	test.That(t, err, test.ShouldBeNil)
	composed, err := NewModel("composed", fs, "probe")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(composed.DoF()), test.ShouldEqual, 6)
	assertChainMatchesTransform(t, composed, 13)
}

// A frame parented inside a part, as a config can parent a probe to hand:right_finger, sits past
// inputs the model hands to the part whole, so the model has no chain to it. Transform used to
// walk there with the wrong inputs.
func TestChainRefusesAPathInsideAPart(t *testing.T) {
	arm, err := ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	test.That(t, err, test.ShouldBeNil)
	gripper, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"), "")
	test.That(t, err, test.ShouldBeNil)
	parts := []*FrameSystemPart{
		{FrameConfig: NewLinkInFrame(World, spatial.NewPoseFromPoint(r3.Vector{X: 100}), "arm", nil), ModelFrame: arm},
		{FrameConfig: NewLinkInFrame("arm", spatial.NewPoseFromPoint(r3.Vector{Z: 20}), "hand", nil), ModelFrame: gripper},
		{FrameConfig: NewLinkInFrame("hand:right_finger", spatial.NewPoseFromPoint(r3.Vector{Z: 30}), "probe", nil)},
	}
	fs, err := NewFrameSystem("machine", parts, nil)
	test.That(t, err, test.ShouldBeNil)
	_, err = NewModel("composed", fs, "probe")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `"hand:right_finger"`)
	test.That(t, err.Error(), test.ShouldContainSubstring, `inside part "hand"`)
}

func TestChainCarriesAFrameWithSeveralInputs(t *testing.T) {
	free, err := NewPoseFrame("free", nil)
	test.That(t, err, test.ShouldBeNil)
	tip, err := NewStaticFrame("tip", spatial.NewPoseFromPoint(r3.Vector{Z: 10}))
	test.That(t, err, test.ShouldBeNil)
	model, err := NewSerialModel("free", []Frame{free, tip})
	test.That(t, err, test.ShouldBeNil)
	chain, err := model.Chain()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(chain), test.ShouldResemble, []string{"free", "tip"})
	test.That(t, len(chain[0].Frame.DoF()), test.ShouldEqual, 7)
	test.That(t, chain[0].Offset, test.ShouldEqual, 0)
	_, turns := chain[0].Frame.(revolute)
	_, slides := chain[0].Frame.(prismatic)
	test.That(t, turns || slides, test.ShouldBeFalse)
	rng := rand.New(rand.NewSource(19))
	for range 10 {
		inputs := RandomFrameInputs(model, rng)
		want, err := model.Transform(inputs)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, spatial.PoseAlmostEqualEps(composeChain(t, chain, inputs), want, 1e-6), test.ShouldBeTrue)
	}
}
