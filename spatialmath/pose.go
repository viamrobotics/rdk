// Package spatialmath defines spatial mathematical operations.
// Poses represent a position in 6 degrees of freedom, i.e. a position and an orientation.
// Positions are represented as r3 Vectors, while Orientations are an interface able to be represented
// many different ways. This package provides various Orientation implementations as well as the ability to perform
// a variety of useful operations on Poses and Orientations.
package spatialmath

import (
	"errors"
	"math"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
	"gonum.org/v1/gonum/num/dualquat"
	"gonum.org/v1/gonum/num/quat"

	"go.viam.com/rdk/utils"
)

// defaultDistanceEpsilon represents the acceptable discrepancy between two floats
// representing spatial coordinates wherein the coordinates should be
// considered equivalent.
const defaultDistanceEpsilon = 1e-8

// Pose represents a 6dof pose, position and orientation, with respect to the origin.
// The Point() method returns the position in (x,y,z) mm coordinates,
// and the Orientation() method returns an Orientation object, which has methods to parametrize
// the rotation in multiple different representations.
type Pose interface {
	Point() r3.Vector
	Orientation() Orientation
}

// PoseMap encodes the orientation interface to something serializable and human readable.
func PoseMap(p Pose) (map[string]interface{}, error) {
	oc, err := NewOrientationConfig(p.Orientation().AxisAngles())
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"point":       p.Point(),
		"orientation": oc,
	}, nil
}

// NewZeroPose returns a pose at (0,0,0) with same orientation as whatever frame it is placed in.
func NewZeroPose() Pose {
	return newDualQuaternion()
}

// NewPose takes in a position and orientation and returns a Pose.
func NewPose(p r3.Vector, o Orientation) Pose {
	if o == nil {
		return NewPoseFromPoint(p)
	}
	q := newDualQuaternion()
	q.Real = o.Quaternion()
	q.SetTranslation(p)
	return q
}

// NewPoseFromPoint takes in a cartesian (x,y,z) and stores it as a vector.
// It will have the same orientation as the frame it is in reference to.
func NewPoseFromPoint(point r3.Vector) Pose {
	q := newDualQuaternion()
	q.SetTranslation(point)
	return q
}

// NewPoseFromOrientation takes in an orientation and returns a Pose.
// It will have the same position as the frame it is in reference to.
func NewPoseFromOrientation(o Orientation) Pose {
	q := newDualQuaternion()
	q.Real = o.Quaternion()
	return q
}

// NewPoseFromProtobuf creates a new pose from a protobuf pose.
func NewPoseFromProtobuf(pos *commonpb.Pose) Pose {
	return newDualQuaternionFromProtobuf(pos)
}

// NewPoseFromDH creates a new pose from denavit hartenberg parameters.
func NewPoseFromDH(a, d, alpha float64) Pose {
	return newDualQuaternionFromDH(a, d, alpha)
}

// Compose treats Poses as functions A(x) and B(x), and produces a new function C(x) = A(B(x)).
// It converts the poses to dual quaternions and multiplies them together, normalizes the transform and returns a new Pose.
// Composition does not commute in general, i.e. you cannot guarantee ABx == BAx.
func Compose(a, b Pose) Pose {
	return &DualQuaternion{DualQuaternionFromPose(a).Transformation(DualQuaternionFromPose(b).Number)}
}

// TransformPointByPose returns pt transformed by pose. Equivalent to
// Compose(pose, NewPoseFromPoint(pt)).Point() but avoids two intermediate
// *DualQuaternion heap allocations on the *DualQuaternion fast path.
func TransformPointByPose(pose Pose, pt r3.Vector) r3.Vector {
	if dq, ok := pose.(*DualQuaternion); ok {
		return TransformPoint(dq.Real, dq.Point(), pt)
	}
	return TransformPoint(pose.Orientation().Quaternion(), pose.Point(), pt)
}

// PoseBetween returns the difference between two dualQuaternions, that is, the dq which if multiplied by one will give the other.
// Example: if PoseBetween(a, b) = c, then Compose(a, c) = b.
func PoseBetween(a, b Pose) Pose {
	invA := &DualQuaternion{dualquat.ConjQuat(DualQuaternionFromPose(a).Number)}
	result := &DualQuaternion{invA.Transformation(DualQuaternionFromPose(b).Number)}
	return result
}

// PoseBetweenInverse returns an origin pose which when composed with the first parameter, yields the second.
// Example: if PoseBetweenInverse(a, b) = c, then Compose(c, a) = b
// PoseBetweenInverse(a, b) is equivalent to Compose(b, PoseInverse(a)).
func PoseBetweenInverse(a, b Pose) Pose {
	result := &DualQuaternion{DualQuaternionFromPose(b).Transformation(dualquat.ConjQuat(DualQuaternionFromPose(a).Number))}
	return result
}

// RelativePoseDeviation is how far b is from a composed with offset, in mm and degrees.
func RelativePoseDeviation(a, b, offset Pose) (distMM, angleDegs float64) {
	want := Compose(a, offset)
	return b.Point().Distance(want.Point()), math.Abs(utils.RadToDeg(QuatToR4AA(QuatBetween(want.Orientation(), b.Orientation())).Theta))
}

// PoseDelta returns the difference between two dualQuaternion. Useful for measuring distances, NOT to be used for spatial transformations.
// We use quaternion/angle axis for this because distances are well-defined.
func PoseDelta(a, b Pose) Pose {
	return &distancePose{
		orientation: quat.Mul(b.Orientation().Quaternion(), quat.Conj(a.Orientation().Quaternion())),
		point:       b.Point().Sub(a.Point()),
	}
}

// PoseToProtobuf converts a pose to the pose format protobuf expects (which is as OrientationVectorDegrees).
func PoseToProtobuf(p Pose) *commonpb.Pose {
	final := &commonpb.Pose{}
	pt := p.Point()
	final.X = pt.X
	final.Y = pt.Y
	final.Z = pt.Z
	poseOV := p.Orientation().OrientationVectorDegrees()
	final.Theta = poseOV.Theta
	final.OX = poseOV.OX
	final.OY = poseOV.OY
	final.OZ = poseOV.OZ
	return final
}

// PoseInverse will return the inverse of a pose. So if a given pose p is the pose of A relative to B, PoseInverse(p) will give
// the pose of B relative to A.
func PoseInverse(p Pose) Pose {
	return newDualQuaternionFromPose(p).Invert()
}

// Interpolate will return a new Pose that has been interpolated the set amount between two poses.
// Note that position and orientation are interpolated separately, then the two are combined.
// Note that slerp(q1, q2) != slerp(q2, q1)
// p1 and p2 are the two poses to interpolate between, by is a float representing the amount to interpolate between them.
// by == 0 will return p1, by == 1 will return p2, and by == 0.5 will return the pose halfway between them.
func Interpolate(p1, p2 Pose, by float64) Pose {
	p2Orient := p2.Orientation().Quaternion()
	if QuatBetween(p1.Orientation(), p2.Orientation()).Real < 0 {
		p2Orient = quat.Scale(-1, p2Orient)
	}
	intQ := newDualQuaternion()
	intQ.Real = slerp(p1.Orientation().Quaternion(), p2Orient, by)

	intQ.SetTranslation(r3.Vector{
		(p1.Point().X + (p2.Point().X-p1.Point().X)*by),
		(p1.Point().Y + (p2.Point().Y-p1.Point().Y)*by),
		(p1.Point().Z + (p2.Point().Z-p1.Point().Z)*by),
	})
	return intQ
}

// PoseAlmostEqual will return a bool describing whether 2 poses are approximately the same.
func PoseAlmostEqual(a, b Pose) bool {
	return PoseAlmostCoincident(a, b) && OrientationAlmostEqual(a.Orientation(), b.Orientation())
}

// PoseAlmostEqualEps will return a bool describing whether 2 poses are approximately the same.
func PoseAlmostEqualEps(a, b Pose, epsilon float64) bool {
	return PoseAlmostCoincidentEps(a, b, epsilon) && OrientationAlmostEqualEps(a.Orientation(), b.Orientation(), epsilon)
}

// PoseAlmostCoincident will return a bool describing whether 2 poses approximately are at the same 3D coordinate location.
// This uses the same epsilon as the default value for the Viam IK solver.
func PoseAlmostCoincident(a, b Pose) bool {
	return PoseAlmostCoincidentEps(a, b, defaultDistanceEpsilon)
}

// PoseAlmostCoincidentEps will return a bool describing whether 2 poses approximately are at the same 3D coordinate location.
// This uses a passed in epsilon value.
func PoseAlmostCoincidentEps(a, b Pose, epsilon float64) bool {
	if a == nil {
		return b == nil
	} else if b == nil {
		return false
	}

	return R3VectorAlmostEqual(a.Point(), b.Point(), epsilon)
}

// PathLengthMm returns the total Euclidean distance in millimeters traversed by a sequence of poses, summing the
// straight-line distances between consecutive poses. Orientation is ignored. Returns 0 for fewer than two poses.
func PathLengthMm(poses []Pose) float64 {
	var total float64
	for i := 1; i < len(poses); i++ {
		total += poses[i].Point().Sub(poses[i-1].Point()).Norm()
	}
	return total
}

// distancePose holds an already computed pose and orientation. It is not efficient to do spatial math on a
// distancePose, use a dualQuaternion instead.
// A distancePose is useful when you need to return e.g. a computed point within a pose without converting back to a DQ.
type distancePose struct {
	point       r3.Vector
	orientation quat.Number
}

func (d *distancePose) Point() r3.Vector {
	return d.point
}

func (d *distancePose) Orientation() Orientation {
	return (*Quaternion)(&d.orientation)
}

// Hash returns a hash value for this distance pose.
func (d *distancePose) Hash() int {
	return HashPose(d)
}

// ResetPoseDQTranslation takes a Pose that must be a dualQuaternion and reset's it's translation.
func ResetPoseDQTranslation(p Pose, v r3.Vector) {
	q, ok := p.(*DualQuaternion)
	if !ok {
		panic("ResetPoseDQTranslation has to be passed a dual quaternion")
	}
	q.SetTranslation(v)
}

// ProjectOrientationTo2dRotation takes a pose whose orientation is not pointing at a pole and collapses its orientation into a single
// rotation around the Z axis. This is useful for determining things like heading on a map if the component reporting heading is askew.
func ProjectOrientationTo2dRotation(pose Pose) (Pose, error) {
	orient := pose.Orientation().OrientationVectorRadians() // OV is easy to check if we are in plane
	if orient.OX == 0 && orient.OY == 0 {
		return pose, nil
	}

	// This is the vector in which a base would move if it had no changed orientation
	adjPt := NewPoseFromPoint(r3.Vector{0, 1, 0})
	// This is the vector a base would follow based on the reported orientation, were it unencumbered by things like gravity or the ground
	newAdjPt := Compose(NewPoseFromOrientation(orient), adjPt).Point()
	if 1-math.Abs(newAdjPt.Z) < orientationVectorPoleRadius {
		if newAdjPt.Z > 0 {
			return nil, errors.New("orientation appears to be pointing straight up, cannot project to 2d")
		}
		return nil, errors.New("orientation appears to be pointing straight down, cannot project to 2d")
	}
	// This is the vector across the ground of the above hypothetical vector, projected onto the X-Y plane.
	// adjPt starts at +Y, so a pure Z rotation of psi sends it to (-sin(psi), cos(psi), 0); atan2(-X, Y) recovers psi.
	// Argument order matters here: swapping it collapses to psi-90deg and makes this discontinuous with the
	// in-plane early return above.
	theta := math.Atan2(-newAdjPt.X, newAdjPt.Y)
	return NewPose(pose.Point(), &OrientationVector{OZ: 1, Theta: theta}), nil
}

// HashPose returns a hash value for the given pose.
func HashPose(p Pose) int {
	hash := 0

	pp := p.Point()

	hash += (5 * (int(pp.X*10) + 100)) * 2
	hash += (6 * (int(pp.Y*10) + 10221)) * 3
	hash += (7 * (int(pp.Z*10) + 2124)) * 4

	o := p.Orientation().OrientationVectorDegrees()
	hash += (8 * (int(o.OX*100) + 2313)) * 5
	hash += (9 * (int(o.OY*100) + 3133)) * 6
	hash += (10 * (int(o.OZ*100) + 2931)) * 7
	hash += (11 * (int(o.Theta*10) + 6315)) * 8

	return hash
}
