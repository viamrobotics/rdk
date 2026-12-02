package spatialmath

import (
	"math"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
)

func TestNewPoint(t *testing.T) {
	offset := NewPose(r3.Vector{X: 1, Y: 0, Z: 0}, &EulerAngles{0, 0, math.Pi})

	// test point created from NewBox method
	geometry := NewPoint(offset.Point(), "")
	test.That(t, geometry, test.ShouldResemble, &point{offset.Point(), ""})

	// test point created from GeometryCreator with offset
	geometry = NewPoint(offset.Point(), "").Transform(PoseInverse(offset))
	test.That(t, PoseAlmostCoincident(geometry.Pose(), NewZeroPose()), test.ShouldBeTrue)
}

func TestPointAlmostEqual(t *testing.T) {
	original := NewPoint(r3.Vector{}, "")
	good := NewPoint(r3.Vector{1e-18, 1e-18, 1e-18}, "")
	bad := NewPoint(r3.Vector{1e-2, 1e-2, 1e-2}, "")
	test.That(t, original.(*point).almostEqual(good), test.ShouldBeTrue)
	test.That(t, original.(*point).almostEqual(bad), test.ShouldBeFalse)
}

func TestPointVsRotatedBoxDistance(t *testing.T) {
	pose := NewPose(r3.Vector{X: 5, Y: -3, Z: 2}, &OrientationVectorDegrees{OX: 1, OY: 2, OZ: 3, Theta: 37})
	g, err := NewBox(pose, r3.Vector{X: 100, Y: 60, Z: 20}, "")
	test.That(t, err, test.ShouldBeNil)
	b := g.(*box)

	// 9 mm inside, closest to the +Z face
	inside := Compose(pose, NewPoseFromPoint(r3.Vector{X: 10, Y: 5, Z: 1})).Point()
	test.That(t, pointVsBoxDistance(inside, b), test.ShouldAlmostEqual, -9)

	// 5 mm outside the +X face
	outside := Compose(pose, NewPoseFromPoint(r3.Vector{X: 55, Y: 5, Z: 1})).Point()
	test.That(t, pointVsBoxDistance(outside, b), test.ShouldAlmostEqual, 5)

	// a sphere fully inside the rotated box is encompassed by it
	s, err := NewSphere(NewPoseFromPoint(inside), 8, "")
	test.That(t, err, test.ShouldBeNil)
	encompassed, err := s.EncompassedBy(b)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, encompassed, test.ShouldBeTrue)
}
