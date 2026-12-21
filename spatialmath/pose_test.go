package spatialmath

import (
	"math"
	"math/rand"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
	"gonum.org/v1/gonum/num/dualquat"
	"gonum.org/v1/gonum/num/quat"

	"go.viam.com/rdk/utils"
)

func TestBasicPoseConstruction(t *testing.T) {
	p := NewZeroPose()
	// Should return an identity dual quat
	test.That(t, p.Orientation().OrientationVectorRadians(), test.ShouldResemble, &OrientationVector{0, 0, 0, 1})

	// point at +Y, rotate 90 degrees
	ov := &OrientationVector{math.Pi / 2, 0, 1, 0}
	ov.Normalize()

	p = NewPose(r3.Vector{1, 2, 3}, ov)
	ovCompare(t, p.Orientation().OrientationVectorRadians(), ov)
	ptCompare(t, p.Point(), r3.Vector{1, 2, 3})

	aa := QuatToR4AA(ov.Quaternion())
	p = NewPose(r3.Vector{1, 2, 3}, &R4AA{aa.Theta, aa.RX, aa.RY, aa.RZ})
	ptCompare(t, p.Point(), r3.Vector{1, 2, 3})
	ovCompare(t, p.Orientation().OrientationVectorRadians(), ov)

	p = NewPoseFromPoint(r3.Vector{1, 2, 3})
	ptCompare(t, p.Point(), r3.Vector{1, 2, 3})
	test.That(t, p.Orientation().OrientationVectorRadians(), test.ShouldResemble, &OrientationVector{0, 0, 0, 1})

	p1 := NewPose(r3.Vector{1, 2, 3}, ov)
	p2 := NewPoseFromPoint(r3.Vector{1, 2, 3})
	pComp := Compose(p1, p2)
	ptCompare(t, pComp.Point(), r3.Vector{0, 5, 5})

	p2 = NewPose(r3.Vector{2, 3, 4}, ov)
	delta := PoseDelta(p1, p2)
	ptCompare(t, delta.Point(), r3.Vector{1.0, 1.0, 1.0})
	ovCompare(t, delta.Orientation().OrientationVectorRadians(), NewOrientationVector())

	p2 = NewPoseFromPoint(r3.Vector{2, 3, 4})

	pb := PoseBetween(p1, p2)
	test.That(t, PoseAlmostEqual(Compose(p1, pb), p2), test.ShouldBeTrue)
	pbi := PoseBetweenInverse(p1, p2)
	test.That(t, PoseAlmostEqual(Compose(pbi, p1), p2), test.ShouldBeTrue)
	pbi2 := Compose(p2, PoseInverse(p1))
	test.That(t, PoseAlmostEqual(pbi, pbi2), test.ShouldBeTrue)

	p = NewPoseFromOrientation(&R4AA{0, 4, 5, 6})
	test.That(t, p.Orientation().OrientationVectorRadians(), test.ShouldResemble, &OrientationVector{0, 0, 0, 1})
}

func ptCompare(t *testing.T, p1, p2 r3.Vector) {
	t.Helper()
	test.That(t, p1.X, test.ShouldAlmostEqual, p2.X)
	test.That(t, p1.Y, test.ShouldAlmostEqual, p2.Y)
	test.That(t, p1.Z, test.ShouldAlmostEqual, p2.Z)
}

func TestDualQuatTransform(t *testing.T) {
	// Start with point [3, 4, 5] - Rotate by 180 degrees around x-axis and then displace by [4,2,6]
	pt := NewPoseFromPoint(r3.Vector{3., 4., 5.}) // starting point
	tr := &DualQuaternion{dualquat.Number{Real: quat.Number{Real: 0, Imag: 1}}}
	tr.SetTranslation(r3.Vector{4., 2., 6.})

	trAA := NewPose(r3.Vector{4., 2., 6.}, &R4AA{math.Pi, 1, 0, 0}) // same transformation from axis angle
	// ensure transformation is the same between both definitions
	test.That(t, tr.Real.Real, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Real.Real)
	test.That(t, tr.Real.Imag, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Real.Imag)
	test.That(t, tr.Real.Jmag, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Real.Jmag)
	test.That(t, tr.Real.Kmag, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Real.Kmag)
	test.That(t, tr.Dual.Real, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Dual.Real)
	test.That(t, tr.Dual.Imag, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Dual.Imag)
	test.That(t, tr.Dual.Jmag, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Dual.Jmag)
	test.That(t, tr.Dual.Kmag, test.ShouldAlmostEqual, newDualQuaternionFromPose(trAA).Dual.Kmag)

	expectedPose := NewPoseFromPoint(r3.Vector{7., -2., 1.})
	expectedPoint := expectedPose.Point()
	transformedPoint := Compose(tr, pt).Point()
	test.That(t, transformedPoint.X, test.ShouldAlmostEqual, expectedPoint.X)
	test.That(t, transformedPoint.Y, test.ShouldAlmostEqual, expectedPoint.Y)
	test.That(t, transformedPoint.Z, test.ShouldAlmostEqual, expectedPoint.Z)
}

func TestPoseInterpolation(t *testing.T) {
	p1 := NewPoseFromPoint(r3.Vector{1, 2, 3})
	p2 := NewPoseFromPoint(r3.Vector{3, 6, 9})
	intP := Interpolate(p1, p2, 0.5)
	ptCompare(t, intP.Point(), r3.Vector{2, 4, 6})

	p1 = NewPoseFromPoint(r3.Vector{0, 0, 0})
	p2 = NewPoseFromPoint(r3.Vector{10, 100, 1000})
	intP = Interpolate(p1, p2, 0.33)
	ptCompare(t, intP.Point(), r3.Vector{3.3, 33, 330})

	ov := &OrientationVector{math.Pi / 2, 0, 0, -1}
	ov.Normalize()
	p1 = NewPose(r3.Vector{100, 100, 200}, ov)
	p2 = NewPose(r3.Vector{100, 200, 200}, ov)
	intP = Interpolate(p1, p2, 0.1)
	ptCompare(t, intP.Point(), r3.Vector{100, 110, 200})

	// Set up from/to dual quats with the same real orientation but flipped signs
	// p1 and p2 have a OV of OX: -1
	// And so should all intermediate poses
	p1 = &DualQuaternion{dualquat.Number{
		Real: quat.Number{0, 0.7071, 0, -0.7071},
		Dual: quat.Number{352.1382097850126, -5.310529463390053, -66.47154194130341, -5.30562208840844},
	}}
	p3 := &DualQuaternion{dualquat.Number{
		Real: quat.Number{0, -0.7071, 0, 0.7071},
		Dual: quat.Number{-253.144227664784, 5.303300858899092, 165.46298679765218, 5.303300858899096},
	}}

	intP = Interpolate(p1, p3, 0.4)
	test.That(t, OrientationAlmostEqual(p1.Orientation(), intP.Orientation()), test.ShouldBeTrue)
	intP = Interpolate(p1, p3, 0.5)
	test.That(t, OrientationAlmostEqual(p1.Orientation(), intP.Orientation()), test.ShouldBeTrue)
	intP = Interpolate(p1, p3, 0.6)
	test.That(t, OrientationAlmostEqual(p1.Orientation(), intP.Orientation()), test.ShouldBeTrue)
}

func TestLidarPose(t *testing.T) {
	ea := NewEulerAngles()
	// 45 degrees above horizon
	// Positive pitch rotation rotates from the default of pointing up at the +Z axis, forwards towards the +X axis.
	ea.Pitch = math.Pi / 4
	// Point to the left (at positive Y axis)
	ea.Yaw = math.Pi / 2

	// lidar sees a point 400mm away
	dist := 400.

	pose1 := NewPoseFromOrientation(ea)
	pose2 := NewPoseFromPoint(r3.Vector{0, 0, dist})
	seenPoint := Compose(pose1, pose2).Point()

	expectPoint := r3.Vector{0, 282.842712474619, 282.842712474619}

	test.That(t, expectPoint.X, test.ShouldAlmostEqual, seenPoint.X)
	test.That(t, expectPoint.Y, test.ShouldAlmostEqual, seenPoint.Y)
	test.That(t, expectPoint.Z, test.ShouldAlmostEqual, seenPoint.Z)
}

func TestPoseAlmostEqual(t *testing.T) {
	p1 := NewPoseFromPoint(r3.Vector{1.0, 2.0, 3.0})
	p2 := NewPoseFromPoint(r3.Vector{1.0000000001, 1.999999999, 3.0000000001})
	p3 := NewPoseFromPoint(r3.Vector{1.0000001, 2.999999, 3.0000001})
	test.That(t, PoseAlmostCoincident(p1, p2), test.ShouldBeTrue)
	test.That(t, PoseAlmostCoincident(p1, p3), test.ShouldBeFalse)
}

var (
	ov  = &OrientationVector{math.Pi / 2, 0, 0, -1}
	p1b = NewPose(r3.Vector{1, 2, 3}, ov)
	p2b = NewPose(r3.Vector{2, 3, 4}, ov)
)

func BenchmarkDeltaPose(b *testing.B) {
	for n := 0; n < b.N; n++ {
		PoseDelta(p1b, p2b)
	}
}

func BenchmarkPoseBetween(b *testing.B) {
	for n := 0; n < b.N; n++ {
		PoseBetween(p1b, p2b)
	}
}

var result Pose

func BenchmarkCompose(b *testing.B) {
	r := rand.New(rand.NewSource(517))
	var x Pose
	numIter := 10000
	poses := [][]Pose{}

	for i := 0; i < numIter; i++ {
		p1 := randPose(r)
		p2 := randPose(r)
		poses = append(poses, []Pose{p1, p2})
	}
	for i := 0; len(poses) < b.N; i++ {
		poses = append(poses, []Pose{poses[i][0], poses[i][1]})
	}

	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		x = Compose(poses[n][0], poses[n][1])
	}
	// Prevent compiler from interfering with benchmark
	result = x
}

func randPose(r *rand.Rand) Pose {
	ov := &OrientationVector{2 * math.Pi * (r.Float64() - 0.5), r.Float64() - 0.5, r.Float64() - 0.5, r.Float64() - 0.5}
	return NewPose(r3.Vector{300 * (r.Float64() - 0.5), 300 * (r.Float64() - 0.5), 300 * (r.Float64() - 0.5)}, ov)
}

func TestInterpolateSand1(t *testing.T) {
	a := NewPose(
		r3.Vector{X: -290.100000, Y: 720.000000, Z: -185.600000},
		&OrientationVectorDegrees{OZ: -1.000000, Theta: -90.000000},
	)

	b := NewPose(
		r3.Vector{X: -370.100000, Y: 720.000000, Z: -185.600000},
		&OrientationVectorDegrees{OZ: -1.000000, Theta: -90.000136},
	)

	x := Interpolate(a, b, .5)
	y := Interpolate(a, b, .75)

	test.That(t, x.Point().Distance(y.Point()), test.ShouldAlmostEqual, y.Point().Distance(b.Point()), .00001)
}

func TestProjectOrientationTo2dRotation(t *testing.T) {
	// A pure yaw must survive the projection unchanged, and must not depend on whether the
	// component happens to be perfectly level: an infinitesimal tilt takes the general code path
	// while a perfectly level pose takes the in-plane early return, and the two must agree.
	for _, yawDeg := range []float64{0, 30, 90, 180, -45, -170} {
		yaw := utils.DegToRad(yawDeg)
		for _, pitch := range []float64{0, 1e-12, 1e-6, 0.02, 0.3} {
			pose := NewPose(r3.Vector{1, 2, 3}, &EulerAngles{Yaw: yaw, Pitch: pitch})
			projected, err := ProjectOrientationTo2dRotation(pose)
			test.That(t, err, test.ShouldBeNil)

			// position is carried through untouched
			test.That(t, projected.Point().Distance(pose.Point()), test.ShouldAlmostEqual, 0, 1e-9)

			ov := projected.Orientation().OrientationVectorDegrees()
			// the result is a pure rotation about +Z
			test.That(t, ov.OX, test.ShouldAlmostEqual, 0, 1e-8)
			test.That(t, ov.OY, test.ShouldAlmostEqual, 0, 1e-8)
			test.That(t, ov.OZ, test.ShouldAlmostEqual, 1, 1e-8)
			// and it preserves the heading
			test.That(t, utils.DegToRad(ov.Theta), test.ShouldAlmostEqual, yaw, 1e-6)
		}
	}
}

func TestProjectOrientationTo2dRotationPoles(t *testing.T) {
	// Pointing the "forward" axis straight up or down has no ground projection.
	for _, roll := range []float64{math.Pi / 2, -math.Pi / 2} {
		_, err := ProjectOrientationTo2dRotation(NewPoseFromOrientation(&EulerAngles{Roll: roll}))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "cannot project to 2d")
	}
}

func TestPathLengthMm(t *testing.T) {
	test.That(t, PathLengthMm(nil), test.ShouldEqual, 0)
	test.That(t, PathLengthMm([]Pose{NewPoseFromPoint(r3.Vector{X: 5})}), test.ShouldEqual, 0)

	poses := []Pose{
		NewPoseFromPoint(r3.Vector{}),
		NewPoseFromPoint(r3.Vector{X: 3, Y: 4}),
		NewPose(r3.Vector{X: 3, Y: 4, Z: 12}, &OrientationVectorDegrees{OX: 1, Theta: 90}),
		NewPoseFromPoint(r3.Vector{X: 3, Y: 4, Z: 12}),
	}
	test.That(t, PathLengthMm(poses), test.ShouldAlmostEqual, 17)
}

func TestRelativePoseDeviation(t *testing.T) {
	offset := NewPose(r3.Vector{X: 150, Y: 40}, &OrientationVectorDegrees{OX: 0.3, OZ: 1, Theta: 20})
	for _, a := range []Pose{
		NewZeroPose(),
		NewPose(r3.Vector{X: -300, Y: 900, Z: 1200}, &OrientationVectorDegrees{OY: -1, OZ: 0.2, Theta: 75}),
		NewPose(r3.Vector{Z: 500}, &OrientationVectorDegrees{OX: 1, Theta: -130}),
	} {
		held := Compose(a, offset)
		distMM, angleDegs := RelativePoseDeviation(a, held, offset)
		test.That(t, distMM, test.ShouldAlmostEqual, 0, 1e-6)
		test.That(t, angleDegs, test.ShouldAlmostEqual, 0, 1e-6)

		slipped := Compose(held, NewPoseFromPoint(r3.Vector{X: 3, Y: 4}))
		distMM, angleDegs = RelativePoseDeviation(a, slipped, offset)
		test.That(t, distMM, test.ShouldAlmostEqual, 5, 1e-6)
		test.That(t, angleDegs, test.ShouldAlmostEqual, 0, 1e-6)

		twisted := Compose(held, NewPoseFromOrientation(&R4AA{Theta: 3 * math.Pi / 180, RZ: 1}))
		distMM, angleDegs = RelativePoseDeviation(a, twisted, offset)
		test.That(t, distMM, test.ShouldAlmostEqual, 0, 1e-6)
		test.That(t, angleDegs, test.ShouldAlmostEqual, 3, 1e-6)

		distMM, _ = RelativePoseDeviation(a, held, NewZeroPose())
		test.That(t, distMM, test.ShouldAlmostEqual, math.Hypot(150, 40), 1e-6)
	}
}
