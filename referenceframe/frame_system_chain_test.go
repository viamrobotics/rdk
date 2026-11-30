package referenceframe

import (
	"math/rand"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	spatial "go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// randomFrameSystemInputs draws inputs for every frame of the frame system that takes any.
func randomFrameSystemInputs(fs *FrameSystem, rng *rand.Rand) *LinearInputs {
	li := NewLinearInputs()
	for _, name := range fs.FrameNames() {
		if f := fs.Frame(name); len(f.DoF()) > 0 {
			li.Put(name, RandomFrameInputs(f, rng))
		}
	}
	return li
}

// assertChainComposesInFrameSystem composes the chain at random inputs and checks it against the
// frame system's own transform of tip into base.
func assertChainComposesInFrameSystem(
	t *testing.T, fs *FrameSystem, chain []ChainFrame, schema *LinearInputsSchema, base, tip string, seed int64,
) {
	t.Helper()
	assertChainFrames(t, chain)
	rng := rand.New(rand.NewSource(seed))
	for range 10 {
		li := randomFrameSystemInputs(fs, rng)
		want, err := fs.Transform(li, NewPoseInFrame(tip, spatial.NewZeroPose()), base)
		test.That(t, err, test.ShouldBeNil)
		lin, err := schema.GetLinearInputs(li.ToFrameSystemInputs())
		test.That(t, err, test.ShouldBeNil)
		got := composeChain(t, chain, lin.GetLinearizedInputs())
		test.That(t, spatial.PoseAlmostEqualEps(got, want.(*PoseInFrame).Pose(), 1e-6), test.ShouldBeTrue)
	}
}

// The chain from a base frame composes to the tip in that base's frame, which is what a tool
// speed cap relative to a moving carriage wants, and its inputs are the parts it moves, whole.
func TestFrameSystemChainFrom(t *testing.T) {
	gantry, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/example_gantry.json"), "")
	test.That(t, err, test.ShouldBeNil)
	arm, err := ParseModelJSONFile(utils.ResolveFile("components/arm/kinematics/ur5e.json"), "")
	test.That(t, err, test.ShouldBeNil)
	gripper, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"), "")
	test.That(t, err, test.ShouldBeNil)
	mountPose := spatial.NewPose(r3.Vector{X: 120, Y: -40, Z: 25}, &spatial.EulerAngles{Roll: 0.4, Pitch: -0.2, Yaw: 2.1})
	parts := []*FrameSystemPart{
		{FrameConfig: NewLinkInFrame(World, spatial.NewZeroPose(), "gantry", nil), ModelFrame: gantry},
		{FrameConfig: NewLinkInFrame("gantry", mountPose, "mount", nil)},
		{FrameConfig: NewLinkInFrame("mount", spatial.NewPoseFromPoint(r3.Vector{Z: 60}), "arm", nil), ModelFrame: arm},
		{FrameConfig: NewLinkInFrame("arm", spatial.NewPoseFromPoint(r3.Vector{Z: 20}), "hand", nil), ModelFrame: gripper},
		{FrameConfig: NewLinkInFrame(World, spatial.NewPoseFromPoint(r3.Vector{X: 2000}), "other", nil), ModelFrame: arm},
	}
	fs, err := NewFrameSystem("machine", parts, nil)
	test.That(t, err, test.ShouldBeNil)

	for i, tc := range []struct {
		base  string
		first string
		parts []string
	}{
		{"", "gantry_origin", []string{"gantry", "arm"}},
		{"gantry", "mount_origin", []string{"arm"}},
		{"mount", "arm_origin", []string{"arm"}},
		{"arm_origin", "base_link", []string{"arm"}},
		{"arm", "hand_origin", []string{}},
	} {
		t.Run("from "+tc.base, func(t *testing.T) {
			chain, schema, err := fs.ChainFrom(tc.base, "hand")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, chainNames(chain)[0], test.ShouldEqual, tc.first)
			test.That(t, chainNames(chain)[len(chain)-1], test.ShouldEqual, "tcp")
			test.That(t, schema.FrameNamesInOrder(), test.ShouldResemble, tc.parts)
			base := tc.base
			if base == "" {
				base = World
			}
			assertChainComposesInFrameSystem(t, fs, chain, schema, base, "hand", int64(i))
		})
	}

	// the arm's joints index the arm's span of the schema, after the gantry's inputs
	whole, schema, err := fs.ChainFrom(World, "hand")
	test.That(t, err, test.ShouldBeNil)
	var offsets []int
	for _, cf := range whole {
		if _, ok := cf.Frame.(RevoluteFrame); ok {
			offsets = append(offsets, cf.Offset)
		}
	}
	n := len(gantry.DoF())
	test.That(t, offsets, test.ShouldResemble, []int{n, n + 1, n + 2, n + 3, n + 4, n + 5})
	test.That(t, len(schema.GetLimits()), test.ShouldEqual, n+6)

	// a part as the tip means its output frame, and a base inside a part cuts the chain there
	viaPart, _, err := fs.ChainFrom("arm", "hand")
	test.That(t, err, test.ShouldBeNil)
	viaFrame, _, err := fs.ChainFrom("arm:ee_link", "hand:tcp")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(viaFrame), test.ShouldResemble, chainNames(viaPart))
	inside, _, err := fs.ChainFrom("arm:wrist_3_joint", "hand")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(inside)[:2], test.ShouldResemble, []string{"ee_link", "hand_origin"})

	// a mimic joint's source is in the schema even though it is off the path
	finger, schema, err := fs.ChainFrom("hand:base", "hand:right_finger")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(finger), test.ShouldResemble, []string{"right_joint", "right_finger"})
	test.That(t, schema.FrameNamesInOrder(), test.ShouldResemble, []string{"hand"})
	test.That(t, finger[0].Mimic, test.ShouldResemble, &MimicInput{Source: 0, ValueMultiplier: 1})
	assertChainComposesInFrameSystem(t, fs, finger, schema, "hand:base", "hand:right_finger", 29)

	other, schema, err := fs.ChainFrom("", "other")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(other)[0], test.ShouldEqual, "other_origin")
	test.That(t, schema.FrameNamesInOrder(), test.ShouldResemble, []string{"other"})
	assertChainComposesInFrameSystem(t, fs, other, schema, World, "other", 31)

	same, schema, err := fs.ChainFrom("hand", "hand")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, same, test.ShouldBeEmpty)
	test.That(t, schema.FrameNamesInOrder(), test.ShouldBeEmpty)

	_, _, err = fs.ChainFrom("other", "hand")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `"other" is not between "hand" and the world frame`)
	_, _, err = fs.ChainFrom("hand:left_finger", "hand:right_finger")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "not between")
	_, _, err = fs.ChainFrom("nowhere", "hand")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "nowhere")
	_, _, err = fs.ChainFrom("", "nowhere")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "nowhere")
}

// A part built over a frame system of parts is flattened twice over, and the frame system's
// inputs reach only one part down, so a chain stops short of a joint inside the inner part.
func TestFrameSystemChainFromStopsAtAPartInsideAPart(t *testing.T) {
	gripper, err := ParseModelJSONFile(utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json"), "")
	test.That(t, err, test.ShouldBeNil)
	inner := NewEmptyFrameSystem("inner")
	wrist, err := NewRotationalFrame("wrist", spatial.R4AA{RY: 1}, Limit{Min: -1, Max: 1})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, inner.AddFrame(wrist, inner.World()), test.ShouldBeNil)
	test.That(t, inner.AddFrame(NewNamedFrame(gripper, "grip"), wrist), test.ShouldBeNil)
	tool, err := NewModel("tool", inner, "grip")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(tool.DoF()), test.ShouldEqual, 2)

	outer := NewEmptyFrameSystem("outer")
	test.That(t, outer.AddFrame(NewNamedFrame(tool, "tool"), outer.World()), test.ShouldBeNil)

	chain, schema, err := outer.ChainFrom("", "tool:grip:base")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, chainNames(chain), test.ShouldResemble, []string{"wrist", "base"})
	test.That(t, schema.FrameNamesInOrder(), test.ShouldResemble, []string{"tool"})
	assertChainComposesInFrameSystem(t, outer, chain, schema, World, "tool:grip:base", 37)

	_, _, err = outer.ChainFrom("", "tool:grip:left_finger")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `"tool:grip:left_joint" is inside part "tool:grip" inside part "tool"`)
}
