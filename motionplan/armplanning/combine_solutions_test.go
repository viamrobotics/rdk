package armplanning

import (
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

func TestCombineAcrossGoals(t *testing.T) {
	inputs := func(left, right, other float64) *referenceframe.LinearInputs {
		return referenceframe.FrameSystemInputs{
			"left":  {left, left},
			"right": {right, right},
			"other": {other},
		}.ToLinearInputs()
	}
	start := inputs(0, 0, 7)
	groups := [][]string{{"left"}, {"right"}}

	t.Run("pairs each group's nearest joints from different solutions", func(t *testing.T) {
		solutions := []*referenceframe.LinearInputs{inputs(0.1, 3, 9), inputs(3, 0.2, 9)}
		combined := combineAcrossGoals(start, solutions, groups)
		test.That(t, len(combined), test.ShouldEqual, 4)
		// "other" is in no group.
		test.That(t, combined[0].ToFrameSystemInputs(), test.ShouldResemble, inputs(0.1, 0.2, 7).ToFrameSystemInputs())
	})

	t.Run("treats near-identical joints as one", func(t *testing.T) {
		solutions := []*referenceframe.LinearInputs{inputs(0.1, 3, 9), inputs(0.1+defaultSimScore/4, 0.2, 9)}
		test.That(t, len(combineAcrossGoals(start, solutions, groups)), test.ShouldEqual, 2)
	})

	t.Run("stays within the limit", func(t *testing.T) {
		var solutions []*referenceframe.LinearInputs
		for i := range 20 {
			solutions = append(solutions, inputs(float64(i+1), float64(i+1), 9))
		}
		combined := combineAcrossGoals(start, solutions, groups)
		test.That(t, len(combined), test.ShouldEqual, maxCombinedSolutions)
		test.That(t, combined[0].ToFrameSystemInputs(), test.ShouldResemble, inputs(1, 1, 7).ToFrameSystemInputs())
	})

	t.Run("needs two groups and two solutions", func(t *testing.T) {
		solutions := []*referenceframe.LinearInputs{inputs(0.1, 3, 9), inputs(3, 0.2, 9)}
		test.That(t, combineAcrossGoals(start, solutions, nil), test.ShouldBeNil)
		test.That(t, combineAcrossGoals(start, solutions, groups[:1]), test.ShouldBeNil)
		test.That(t, combineAcrossGoals(start, solutions[:1], groups), test.ShouldBeNil)
	})
}

func TestIndependentJointGroups(t *testing.T) {
	fs := readTwoArmRequest(t).FrameSystem

	groupsFor := func(goalFrames ...string) [][]string {
		goal := referenceframe.FrameSystemPoses{}
		for _, name := range goalFrames {
			goal[name] = referenceframe.NewPoseInFrame(referenceframe.World, spatialmath.NewZeroPose())
		}
		chains, err := motionChainsFromPlanState(fs, goal)
		test.That(t, err, test.ShouldBeNil)
		return chains.independentJointGroups()
	}

	t.Run("one group per arm when each goal has its own arm", func(t *testing.T) {
		groups := groupsFor("compliance_origin", "compliance_arm_right_origin")
		test.That(t, len(groups), test.ShouldEqual, 2)
		test.That(t, append(groups[0], groups[1]...), test.ShouldContain, "arm-left")
		test.That(t, append(groups[0], groups[1]...), test.ShouldContain, "arm-right")
		test.That(t, len(groups[0]), test.ShouldEqual, 1)
		test.That(t, len(groups[1]), test.ShouldEqual, 1)
	})

	t.Run("nil for a single goal", func(t *testing.T) {
		test.That(t, groupsFor("compliance_origin"), test.ShouldBeNil)
	})

	t.Run("nil when two goals share an arm", func(t *testing.T) {
		test.That(t, groupsFor("compliance_origin", "arm-left"), test.ShouldBeNil)
	})
}
