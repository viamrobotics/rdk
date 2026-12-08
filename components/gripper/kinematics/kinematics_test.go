package kinematics

import (
	"math"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// fingertips returns the poses of the two jaw links at an input.
func fingertips(t *testing.T, model referenceframe.Model, left, right string, in float64) (spatialmath.Pose, spatialmath.Pose) {
	t.Helper()
	gifs, err := model.Geometries([]referenceframe.Input{in})
	test.That(t, err, test.ShouldBeNil)
	var l, r spatialmath.Pose
	for _, g := range gifs.Geometries() {
		switch g.Label() {
		case "g:" + left:
			l = g.Pose()
		case "g:" + right:
			r = g.Pose()
		}
	}
	test.That(t, l, test.ShouldNotBeNil)
	test.That(t, r, test.ShouldNotBeNil)
	return l, r
}

func TestModels(t *testing.T) {
	test.That(t, Models(), test.ShouldResemble, []string{Lite6Gripper, Robotiq2F85})

	_, err := ModelFromName("not_a_gripper", "g")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "not_a_gripper")

	for _, tc := range []struct {
		model       string
		axis        func(spatialmath.Pose) float64
		left, right string
		// stroke is how far apart the jaws move between closed and open, in millimeters.
		stroke float64
	}{
		{
			model: Lite6Gripper, left: "uflite_finger1", right: "uflite_finger2", stroke: 17.8,
			axis: func(p spatialmath.Pose) float64 { return p.Point().Y },
		},
		{
			model: Robotiq2F85, left: "robotiq_85_left_finger_tip_link", right: "robotiq_85_right_finger_tip_link", stroke: 85,
			axis: func(p spatialmath.Pose) float64 { return p.Point().X },
		},
	} {
		t.Run(tc.model, func(t *testing.T) {
			model, err := ModelFromName(tc.model, "g")
			test.That(t, err, test.ShouldBeNil)
			// one input drives the fingers; the others follow it as mimics
			test.That(t, model.DoF(), test.ShouldHaveLength, 1)
			limit := model.DoF()[0]

			closedL, closedR := fingertips(t, model, tc.left, tc.right, limit.Min)
			openL, openR := fingertips(t, model, tc.left, tc.right, limit.Max)
			gap := func(l, r spatialmath.Pose) float64 { return math.Abs(tc.axis(l) - tc.axis(r)) }
			test.That(t, gap(openL, openR)-gap(closedL, closedR), test.ShouldAlmostEqual, tc.stroke, 0.5)

			// the jaws stay parallel to the base however far open they are
			for _, frac := range []float64{0, 0.5, 1} {
				l, r := fingertips(t, model, tc.left, tc.right, limit.Min+frac*(limit.Max-limit.Min))
				for _, p := range []spatialmath.Pose{l, r} {
					test.That(t, spatialmath.OrientationAlmostEqual(p.Orientation(), spatialmath.NewZeroOrientation()), test.ShouldBeTrue)
				}
			}
		})
	}
}
