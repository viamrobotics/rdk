package spatialmath

import (
	"errors"
	"math"

	"github.com/go-gl/mathgl/mgl64"
	"github.com/golang/geo/r3"
	"gonum.org/v1/gonum/num/quat"

	"go.viam.com/rdk/utils"
)

// orientationVectorPoleRadius is how close OZ must be to +/-1 in order to use pole math for computing theta.
// An orientation vector with OZ=+/-1 is effectively a gimbal-locked euler angle. As such, when pointed at OZ=+/-1, Theta values are
// computed differently than otherwise, and are discontinuous. The determining factor for which method of computing theta is used is
// 1 - abs(OZ) > OrientationVectorPoleRadius. Inside the pole radius Theta is measured as if the longitude of OX/OY were zero, but
// OX/OY still give the direction the orientation points.
const orientationVectorPoleRadius = 0.0001

// inPoleRadius reports whether ov, once normalized, is within orientationVectorPoleRadius of +/-Z. QuatToOV makes the same call
// on the exact values it outputs, so encoding and decoding agree on theta's convention even at the edge of the pole radius.
func inPoleRadius(ov OrientationVector) bool {
	ov.Normalize()
	return 1-math.Abs(ov.OZ) <= orientationVectorPoleRadius
}

// OrientationVector containing ox, oy, oz, theta represents an orientation vector
// Structured similarly to an angle axis, an orientation vector works differently. Rather than representing an orientation
// with an arbitrary axis and a rotation around it from an origin, an orientation vector represents orientation
// such that the ox/oy/oz components represent the point on the cartesian unit sphere at which your end effector is pointing
// from the origin, and that unit vector forms an axis around which theta rotates. This means that incrementing/decrementing
// theta will perform an in-line rotation of the end effector.
// Theta is defined as rotation between two planes: the plane defined by the origin, the point (0,0,1), and the rx,ry,rz
// point, and the plane defined by the origin, the rx,ry,rz point, and the new local Z axis. So if theta is kept at
// zero as the north/south pole is circled, the Roll will correct itself to remain in-line.
type OrientationVector struct {
	Theta float64 `json:"th"`
	OX    float64 `json:"x"`
	OY    float64 `json:"y"`
	OZ    float64 `json:"z"`
}

// OrientationVectorDegrees is the orientation vector between two objects, but expressed in degrees rather than radians.
// Because protobuf Pose is in degrees, this is necessary.
type OrientationVectorDegrees struct {
	Theta float64 `json:"th"`
	OX    float64 `json:"x"`
	OY    float64 `json:"y"`
	OZ    float64 `json:"z"`
}

// NewOrientationVector Creates a zero-initialized OrientationVector.
func NewOrientationVector() *OrientationVector {
	return &OrientationVector{Theta: 0, OX: 0, OY: 0, OZ: 1}
}

// IsValid returns an error if configuration is invalid.
func (ovd *OrientationVectorDegrees) IsValid() error {
	if ovd.computeNormal() == 0.0 { // avoid division by zero
		return errors.New("OrientationVectorDegrees has a normal of 0, probably X, Y, and Z are all 0")
	}
	return nil
}

// IsValid returns an error if configuration is invalid.
func (ov *OrientationVector) IsValid() error {
	if ov.computeNormal() == 0.0 { // avoid division by zero
		return errors.New("OrientationVector has a normal of 0, probably X, Y, and Z are all 0")
	}
	return nil
}

// Degrees converts the OrientationVector to an OrientationVectorDegrees.
func (ov *OrientationVector) Degrees() *OrientationVectorDegrees {
	return &OrientationVectorDegrees{Theta: utils.RadToDeg(ov.Theta), OX: ov.OX, OY: ov.OY, OZ: ov.OZ}
}

func (ovd *OrientationVectorDegrees) computeNormal() float64 {
	return math.Sqrt(ovd.OX*ovd.OX + ovd.OY*ovd.OY + ovd.OZ*ovd.OZ)
}

func (ov *OrientationVector) computeNormal() float64 {
	return math.Sqrt(ov.OX*ov.OX + ov.OY*ov.OY + ov.OZ*ov.OZ)
}

// Vector returns the vector component of the orientation vector.
func (ovd *OrientationVectorDegrees) Vector() r3.Vector {
	return r3.Vector{ovd.OX, ovd.OY, ovd.OZ}
}

// Vector returns the vector component of the orientation vector.
func (ov *OrientationVector) Vector() r3.Vector {
	return r3.Vector{ov.OX, ov.OY, ov.OZ}
}

// Normalize scales the x, y, and z components of an Orientation Vector to be on the unit sphere.
func (ovd *OrientationVectorDegrees) Normalize() {
	norm := ovd.computeNormal()
	if norm == 0.0 { // avoid division by zero
		// Vector not set, use default
		ovd.OZ = 1
		return
	}
	ovd.OX /= norm
	ovd.OY /= norm
	ovd.OZ /= norm
}

// Normalize scales the x, y, and z components of an Orientation Vector to be on the unit sphere.
func (ov *OrientationVector) Normalize() {
	norm := ov.computeNormal()
	if norm == 0.0 { // avoid division by zero
		// Vector not set, use default
		ov.OZ = 1
		return
	}
	ov.OX /= norm
	ov.OY /= norm
	ov.OZ /= norm
}

// EulerAngles returns orientation in Euler angle representation.
func (ov *OrientationVector) EulerAngles() *EulerAngles {
	return QuatToEulerAngles(ov.Quaternion())
}

// Quaternion returns orientation in quaternion representation.
func (ov *OrientationVector) Quaternion() quat.Number {
	// Decide before normalizing in place: QuatToOV decides on these exact values, and normalizing twice can move OZ by an ulp.
	pole := inPoleRadius(*ov)
	// make sure OrientationVector is normalized first
	ov.Normalize()

	// atan2(hypot(x, y), z) ranges from 0 (north pole) to pi (south pole) with full precision near the poles
	lat := math.Atan2(math.Hypot(ov.OX, ov.OY), ov.OZ)

	// atan x/y removes some sign information so we use atan2 to do it properly
	lon := math.Atan2(ov.OY, ov.OX)
	theta := ov.Theta

	if pole {
		// Near a pole theta is measured as if lon were 0 (see QuatToOV). Rz(lon) Ry(lat) Rz(theta -/+ lon) keeps that meaning,
		// is continuous through the pole, and still points along OX/OY rather than always leaning toward +X.
		if ov.OZ > 0 {
			theta -= lon
		} else {
			theta += lon
		}
	}

	var q quat.Number
	// Since the "default" orientation is pointed at the Z axis, we use ZYZ rotation order to properly represent the OV
	q1 := mgl64.AnglesToQuat(lon, lat, theta, mgl64.ZYZ)
	q.Real = q1.W
	q.Imag = q1.X()
	q.Jmag = q1.Y()
	q.Kmag = q1.Z()

	return q
}

// OrientationVectorRadians returns orientation as an orientation vector (in radians).
func (ov *OrientationVector) OrientationVectorRadians() *OrientationVector {
	return ov
}

// OrientationVectorDegrees returns orientation as an orientation vector (in degrees).
func (ov *OrientationVector) OrientationVectorDegrees() *OrientationVectorDegrees {
	return ov.Degrees()
}

// AxisAngles returns the orientation in axis angle representation.
func (ov *OrientationVector) AxisAngles() *R4AA {
	return QuatToR4AA(ov.Quaternion())
}

// RotationMatrix returns the orientation in rotation matrix representation.
func (ov *OrientationVector) RotationMatrix() *RotationMatrix {
	return QuatToRotationMatrix(ov.Quaternion())
}

// NewOrientationVectorDegrees Creates a zero-initialized OrientationVectorDegrees.
func NewOrientationVectorDegrees() *OrientationVectorDegrees {
	return &OrientationVectorDegrees{Theta: 0, OX: 0, OY: 0, OZ: 1}
}

// Radians converts a OrientationVectorDegrees to an OrientationVector.
func (ovd *OrientationVectorDegrees) Radians() *OrientationVector {
	return &OrientationVector{Theta: utils.DegToRad(ovd.Theta), OX: ovd.OX, OY: ovd.OY, OZ: ovd.OZ}
}

// EulerAngles returns orientation in Euler angle representation.
func (ovd *OrientationVectorDegrees) EulerAngles() *EulerAngles {
	return QuatToEulerAngles(ovd.Quaternion())
}

// Quaternion returns orientation in quaternion representation.
func (ovd *OrientationVectorDegrees) Quaternion() quat.Number {
	return ovd.Radians().Quaternion()
}

// OrientationVectorRadians returns orientation as an orientation vector (in radians).
func (ovd *OrientationVectorDegrees) OrientationVectorRadians() *OrientationVector {
	return ovd.Radians()
}

// OrientationVectorDegrees returns orientation as an orientation vector (in degrees).
func (ovd *OrientationVectorDegrees) OrientationVectorDegrees() *OrientationVectorDegrees {
	return ovd
}

// AxisAngles returns the orientation in axis angle representation.
func (ovd *OrientationVectorDegrees) AxisAngles() *R4AA {
	return QuatToR4AA(ovd.Quaternion())
}

// RotationMatrix returns the orientation in rotation matrix representation.
func (ovd *OrientationVectorDegrees) RotationMatrix() *RotationMatrix {
	return QuatToRotationMatrix(ovd.Quaternion())
}

// Hash returns a hash value for this orientation vector.
func (ov *OrientationVector) Hash() int {
	hash := 0
	hash += (5 * (int(ov.Theta*1000) + 1000)) * 2
	hash += (6 * (int(ov.OX*1000) + 2000)) * 3
	hash += (7 * (int(ov.OY*1000) + 3000)) * 4
	hash += (8 * (int(ov.OZ*1000) + 4000)) * 5
	return hash
}

// Hash returns a hash value for this orientation vector.
func (ovd *OrientationVectorDegrees) Hash() int {
	hash := 0
	hash += (5 * (int(ovd.Theta*100) + 1000)) * 2
	hash += (6 * (int(ovd.OX*1000) + 2000)) * 3
	hash += (7 * (int(ovd.OY*1000) + 3000)) * 4
	hash += (8 * (int(ovd.OZ*1000) + 4000)) * 5
	return hash
}
