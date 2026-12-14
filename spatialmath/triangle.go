package spatialmath

import (
	"encoding/json"
	"fmt"
	"math"
	"os"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
)

var triBoxSAT = os.Getenv("RDK_TRI_BOX_SAT") != "0"

// Triangle is three points and a normal vector.
// Triangle implements the Geometry interface.
type Triangle struct {
	p0 r3.Vector
	p1 r3.Vector
	p2 r3.Vector

	normal r3.Vector
	label  string
}

// NewTriangle creates a Triangle from three points. The Normal is computed; directionality is random.
func NewTriangle(p0, p1, p2 r3.Vector) *Triangle {
	return &Triangle{
		p0:     p0,
		p1:     p1,
		p2:     p2,
		normal: PlaneNormal(p0, p1, p2),
		label:  "",
	}
}

// NewLabeledTriangle creates a Triangle with a label.
func NewLabeledTriangle(p0, p1, p2 r3.Vector, label string) *Triangle {
	return &Triangle{
		p0:     p0,
		p1:     p1,
		p2:     p2,
		normal: PlaneNormal(p0, p1, p2),
		label:  label,
	}
}

// Points returns the three points associated with the triangle.
func (t *Triangle) Points() []r3.Vector {
	return []r3.Vector{t.p0, t.p1, t.p2}
}

// Normal returns the triangle's normal vector.
func (t *Triangle) Normal() r3.Vector {
	return t.normal
}

// Area calculates the area of a triangle using the cross product method.
// Returns the area as a float64.
func (t *Triangle) Area() float64 {
	pts := t.Points()
	// Calculate two edges
	edge1 := pts[1].Sub(pts[0])
	edge2 := pts[2].Sub(pts[0])
	// Area is half the magnitude of the cross product of two edges
	return edge1.Cross(edge2).Norm() / 2.0
}

// Centroid calculates the point that represents the centroid of the triangle.
func (t *Triangle) Centroid() r3.Vector {
	return t.p0.Add(t.p1).Add(t.p2).Mul(1. / 3.)
}

// Transform premultiplies the triangle's points with a transform, allowing the triangle to be moved in space.
func (t *Triangle) Transform(toPremultiply Pose) Geometry {
	q := toPremultiply.Orientation().Quaternion()
	trans := toPremultiply.Point()
	return NewLabeledTriangle(
		TransformPoint(q, trans, t.p0),
		TransformPoint(q, trans, t.p1),
		TransformPoint(q, trans, t.p2),
		t.label,
	)
}

// ClosestTriangleInsidePoint returns the closest point on a triangle IF AND ONLY IF the query point's projection overlaps the triangle.
// Otherwise it will return the query point.
// To visualize this- if one draws a tetrahedron using the triangle and the query point, all angles from the triangle to the query point
// must be <= 90 degrees.
func ClosestTriangleInsidePoint(t *Triangle, point r3.Vector) (r3.Vector, bool) {
	eps := 1e-6

	// Parametrize the triangle s.t. a point inside the triangle is
	// Q = p0 + u * e0 + v * e1, when 0 <= u <= 1, 0 <= v <= 1, and
	// 0 <= u + v <= 1. Let e0 = (p1 - p0) and e1 = (p2 - p0).
	// We analytically minimize the distance between the point pt and Q.
	e0 := t.p1.Sub(t.p0)
	e1 := t.p2.Sub(t.p0)
	a := e0.Norm2()
	b := e0.Dot(e1)
	c := e1.Norm2()
	d := point.Sub(t.p0)
	// The determinant is 0 only if the angle between e1 and e0 is 0
	// (i.e. the triangle has overlapping lines).
	det := (a*c - b*b)
	u := (c*e0.Dot(d) - b*e1.Dot(d)) / det
	v := (-b*e0.Dot(d) + a*e1.Dot(d)) / det
	inside := (0 <= u+eps) && (u <= 1+eps) && (0 <= v+eps) && (v <= 1+eps) && (u+v <= 1+eps)
	return t.p0.Add(e0.Mul(u)).Add(e1.Mul(v)), inside
}

// ClosestPointTrianglePoint takes a point, and returns the closest point on the triangle to the given point.
func ClosestPointTrianglePoint(t *Triangle, point r3.Vector) r3.Vector {
	pts := t.Points()
	closestPtInside, inside := ClosestTriangleInsidePoint(t, point)
	if inside {
		return closestPtInside
	}

	// If the closest point is outside the triangle, it must be on an edge, so we
	// check each triangle edge for a closest point to the point pt.
	closestPt := ClosestPointSegmentPoint(pts[0], pts[1], point)
	bestDist := point.Sub(closestPt).Norm2()

	newPt := ClosestPointSegmentPoint(pts[1], pts[2], point)
	if newDist := point.Sub(newPt).Norm2(); newDist < bestDist {
		closestPt = newPt
		bestDist = newDist
	}

	newPt = ClosestPointSegmentPoint(pts[2], pts[0], point)
	if newDist := point.Sub(newPt).Norm2(); newDist < bestDist {
		return newPt
	}
	return closestPt
}

// Pose returns a pose representing the triangle's position and orientation.
// Position is the centroid, orientation is derived from the normal vector.
func (t *Triangle) Pose() Pose {
	return NewPose(t.Centroid(), &OrientationVector{OX: t.normal.X, OY: t.normal.Y, OZ: t.normal.Z})
}

// Label returns the label of this triangle.
func (t *Triangle) Label() string {
	return t.label
}

// SetLabel sets the label of this triangle.
func (t *Triangle) SetLabel(label string) {
	if t != nil {
		t.label = label
	}
}

// String returns a human readable string that represents the triangle.
func (t *Triangle) String() string {
	return fmt.Sprintf("Type: Triangle | P0: (%.1f, %.1f, %.1f) | P1: (%.1f, %.1f, %.1f) | P2: (%.1f, %.1f, %.1f)",
		t.p0.X, t.p0.Y, t.p0.Z, t.p1.X, t.p1.Y, t.p1.Z, t.p2.X, t.p2.Y, t.p2.Z)
}

// CollidesWith checks if this triangle collides with another geometry.
func (t *Triangle) CollidesWith(g Geometry, collisionBufferMM float64) (bool, float64, error) {
	switch other := g.(type) {
	case *Triangle:
		collides, dist := t.collidesWithTriangle(other, collisionBufferMM)
		return collides, dist, nil
	case *sphere:
		collides, dist := t.collidesWithSphere(other, collisionBufferMM)
		return collides, dist, nil
	case *box:
		return t.collidesWithBox(other, collisionBufferMM)
	case *capsule:
		collides, dist := t.collidesWithCapsule(other, collisionBufferMM)
		return collides, dist, nil
	case *point:
		return t.collidesWithPoint(other, collisionBufferMM)
	case *Mesh:
		// Delegate to mesh (which iterates its triangles)
		return other.CollidesWith(t, collisionBufferMM)
	case *Cylinder:
		return other.CollidesWith(t, collisionBufferMM)
	default:
		return true, collisionBufferMM, newCollisionTypeUnsupportedError(t, g)
	}
}

// collidesWithTriangle checks collision between two triangles.
//
// Structured to avoid the redundancy in the prior implementation. Previously the
// function called ClosestPointsSegmentTriangle 6× (each segment against the other
// triangle, both directions), and each call internally did 3 segment-segment
// edge checks — for 18 CPSS calls covering only 9 unique edge-edge pairs.
//
// We now split the work into:
//   - Phase 1: 6 segment-vs-triangle-plane checks (3 segments of each side,
//     needed both directions since each plane is different). Catches the case
//     where one triangle's segment projects onto the other's interior face.
//   - Phase 2: 9 unique edge-edge CPSS calls. Edge-edge distance is symmetric,
//     so once per (edge_of_t, edge_of_other) pair is enough.
//
// Compared to the old code this halves CPSS calls in the non-coplanar case,
// which is the dominant cost in mesh-vs-mesh collision queries.
func (t *Triangle) collidesWithTriangle(other *Triangle, collisionBufferMM float64) (bool, float64) {
	bufferN2 := collisionBufferMM * collisionBufferMM
	minDistN2 := math.Inf(1)

	tCache := computeTriCache(t)
	oCache := computeTriCache(other)

	// --- Phase 1a: each edge of t projected onto the plane of other. ---
	// When the projection lies inside other's triangle, the segment-plane point
	// pair is the closest pair for that segment-vs-other-face contact mode.
	if d, hit := planeProjDistN2(t.p0, t.p1, other, &oCache, bufferN2); hit {
		return true, -1
	} else if d < minDistN2 {
		minDistN2 = d
	}
	if d, hit := planeProjDistN2(t.p1, t.p2, other, &oCache, bufferN2); hit {
		return true, -1
	} else if d < minDistN2 {
		minDistN2 = d
	}
	if d, hit := planeProjDistN2(t.p2, t.p0, other, &oCache, bufferN2); hit {
		return true, -1
	} else if d < minDistN2 {
		minDistN2 = d
	}

	// --- Phase 1b: each edge of other projected onto the plane of t. ---
	if d, hit := planeProjDistN2(other.p0, other.p1, t, &tCache, bufferN2); hit {
		return true, -1
	} else if d < minDistN2 {
		minDistN2 = d
	}
	if d, hit := planeProjDistN2(other.p1, other.p2, t, &tCache, bufferN2); hit {
		return true, -1
	} else if d < minDistN2 {
		minDistN2 = d
	}
	if d, hit := planeProjDistN2(other.p2, other.p0, t, &tCache, bufferN2); hit {
		return true, -1
	} else if d < minDistN2 {
		minDistN2 = d
	}

	// --- Phase 2: 9 unique edge-edge pairs. ---
	// Cache each t-edge's direction vector and squared length once so the inner
	// loop's CPSS calls don't recompute them.
	type edgeCache struct {
		p0, p1, dir r3.Vector
		n2          float64
	}
	tEdges := [3]edgeCache{
		{t.p0, t.p1, tCache.e0, tCache.a},
		{t.p1, t.p2, t.p2.Sub(t.p1), 0},
		{t.p2, t.p0, r3.Vector{X: -tCache.e1.X, Y: -tCache.e1.Y, Z: -tCache.e1.Z}, tCache.c},
	}
	tEdges[1].n2 = tEdges[1].dir.Norm2()
	oEdges := [3]edgeCache{
		{other.p0, other.p1, oCache.e0, oCache.a},
		{other.p1, other.p2, other.p2.Sub(other.p1), 0},
		{other.p2, other.p0, r3.Vector{X: -oCache.e1.X, Y: -oCache.e1.Y, Z: -oCache.e1.Z}, oCache.c},
	}
	oEdges[1].n2 = oEdges[1].dir.Norm2()

	for i := range tEdges {
		te := &tEdges[i]
		for j := range oEdges {
			oe := &oEdges[j]
			sp, tp := closestPointsSegmentSegmentCached(te.p0, te.p1, te.dir, te.n2, oe.p0, oe.p1)
			d := sp.Sub(tp).Norm2()
			if d <= bufferN2 {
				return true, -1
			}
			if d < minDistN2 {
				minDistN2 = d
			}
		}
	}

	return false, math.Sqrt(minDistN2)
}

// planeProjDistN2 projects a segment onto a triangle's plane and, if the
// projected point lies inside the triangle, returns the squared distance from
// segment to triangle. If the projection is outside the triangle, returns +Inf
// (meaning "no candidate from this contact mode"); the caller is expected to
// pick up the edge-edge case separately. The bool return is true iff the
// candidate distance is ≤ the squared buffer (collision).
func planeProjDistN2(start, end r3.Vector, tri *Triangle, tc *triCache, bufferN2 float64) (float64, bool) {
	sp := closestSegPointToPlane(start, end, tri.p0, tri.normal)
	tp, inside := closestTriInsidePointCached(tri, tc, sp)
	if !inside {
		return math.Inf(1), false
	}
	d := sp.Sub(tp).Norm2()
	return d, d <= bufferN2
}

// collidesWithSphere checks if triangle collides with a sphere.
func (t *Triangle) collidesWithSphere(s *sphere, collisionBufferMM float64) (bool, float64) {
	closestPt := ClosestPointTrianglePoint(t, s.Pose().Point())
	dist := closestPt.Sub(s.Pose().Point()).Norm() - s.radius
	if dist <= collisionBufferMM {
		return true, -1
	}
	return false, dist
}

// collidesWithBox checks if triangle collides with a box.
func (t *Triangle) collidesWithBox(b *box, collisionBufferMM float64) (bool, float64, error) {
	// A separating axis with a gap over the buffer settles it without the mesh machinery; the gap along any
	// axis is a lower bound on the distance.
	if triBoxSAT {
		if sep := triangleBoxSeparation(t, b); sep > collisionBufferMM {
			return false, sep, nil
		}
	}
	// Convert box to mesh and check collision
	boxMesh := b.toMesh()
	return boxMesh.CollidesWith(t, collisionBufferMM)
}

// triangleBoxSeparation returns the largest gap between t and b along the 13 separating-axis candidates
// (box axes, triangle normal, edge cross products); it is negative when none separates them.
func triangleBoxSeparation(t *Triangle, b *box) float64 {
	return pointsBoxSeparation(t.p0, t.p1, t.p2, b)
}

// pointsBoxSeparation takes the triangle by value so hot callers don't have to heap-allocate one.
func pointsBoxSeparation(p0, p1, p2 r3.Vector, b *box) float64 {
	m := b.rotationMatrix().mat
	h := b.halfSize
	var v [3][3]float64
	for i, p := range [3]r3.Vector{p0, p1, p2} {
		dx, dy, dz := p.X-b.centerPt.X, p.Y-b.centerPt.Y, p.Z-b.centerPt.Z
		v[i] = [3]float64{dx*m[0] + dy*m[1] + dz*m[2], dx*m[3] + dy*m[4] + dz*m[5], dx*m[6] + dy*m[7] + dz*m[8]}
	}
	best := math.Inf(-1)
	axis := func(ax, ay, az float64) {
		n := math.Sqrt(ax*ax + ay*ay + az*az)
		if n < 1e-12 {
			return
		}
		ax, ay, az = ax/n, ay/n, az/n
		lo, hi := math.Inf(1), math.Inf(-1)
		for i := range v {
			d := v[i][0]*ax + v[i][1]*ay + v[i][2]*az
			lo, hi = math.Min(lo, d), math.Max(hi, d)
		}
		r := h[0]*math.Abs(ax) + h[1]*math.Abs(ay) + h[2]*math.Abs(az)
		best = math.Max(best, math.Max(lo-r, -hi-r))
	}
	axis(1, 0, 0)
	axis(0, 1, 0)
	axis(0, 0, 1)
	var e [3][3]float64
	for i := range e {
		j := (i + 1) % 3
		e[i] = [3]float64{v[j][0] - v[i][0], v[j][1] - v[i][1], v[j][2] - v[i][2]}
	}
	axis(e[0][1]*e[1][2]-e[0][2]*e[1][1], e[0][2]*e[1][0]-e[0][0]*e[1][2], e[0][0]*e[1][1]-e[0][1]*e[1][0])
	for i := range e {
		axis(0, -e[i][2], e[i][1])
		axis(e[i][2], 0, -e[i][0])
		axis(-e[i][1], e[i][0], 0)
	}
	return best
}

// collidesWithCapsule checks if triangle collides with a capsule.
func (t *Triangle) collidesWithCapsule(c *capsule, collisionBufferMM float64) (bool, float64) {
	// Find closest points between capsule's central segment and triangle
	segA := c.segA
	segB := c.segB
	bestSegPt, bestTriPt := ClosestPointsSegmentTriangle(segA, segB, t)
	dist := bestSegPt.Sub(bestTriPt).Norm() - c.radius
	if dist <= collisionBufferMM {
		return true, -1
	}
	return false, dist
}

// collidesWithPoint checks if triangle collides with a point.
func (t *Triangle) collidesWithPoint(p *point, collisionBufferMM float64) (bool, float64, error) {
	closestPt := ClosestPointTrianglePoint(t, p.position)
	dist := closestPt.Sub(p.position).Norm()
	if dist <= collisionBufferMM {
		return true, -1, nil
	}
	return false, dist, nil
}

// DistanceFrom returns the minimum distance from this triangle to another geometry.
func (t *Triangle) DistanceFrom(g Geometry) (float64, error) {
	switch other := g.(type) {
	case *Triangle:
		_, dist := t.collidesWithTriangle(other, 0)
		return dist, nil
	case *sphere:
		_, dist := t.collidesWithSphere(other, 0)
		return dist, nil
	case *point:
		_, dist, err := t.collidesWithPoint(other, 0)
		if err != nil {
			return math.Inf(1), err
		}
		return dist, nil
	case *capsule:
		_, dist := t.collidesWithCapsule(other, 0)
		return dist, nil
	case *box:
		_, dist, err := other.toMesh().CollidesWith(t, 0)
		if err != nil {
			return math.Inf(1), err
		}
		return dist, err
	case *Mesh:
		return other.DistanceFrom(t)
	case *Cylinder:
		return other.DistanceFrom(t)
	default:
		return math.Inf(-1), newCollisionTypeUnsupportedError(t, g)
	}
}

// EncompassedBy returns true if all three vertices are inside the other geometry.
func (t *Triangle) EncompassedBy(g Geometry) (bool, error) {
	switch other := g.(type) {
	case *point:
		return false, nil
	case *Mesh:
		return false, nil // Meshes have no volume
	case *Triangle:
		return false, nil // Triangles have no volume
	case *sphere, *box, *capsule:
		// Check if all 3 points collide with the geometry (are inside)
		for _, pt := range t.Points() {
			pointGeom := NewPoint(pt, "")
			collides, _, err := pointGeom.CollidesWith(other, defaultCollisionBufferMM)
			if err != nil {
				return false, err
			}
			if !collides {
				return false, nil
			}
		}
		return true, nil
	case *Cylinder:
		for _, pt := range t.Points() {
			if !other.containsPoint(pt) {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, newCollisionTypeUnsupportedError(t, g)
	}
}

// ToPoints converts a triangle geometry into []r3.Vector.
// Returns the three vertices of the triangle.
func (t *Triangle) ToPoints(resolution float64) []r3.Vector {
	return t.Points()
}

// ToProtobuf converts the triangle to a Geometry proto message.
// Triangles don't have a dedicated protobuf type, so we return nil.
func (t *Triangle) ToProtobuf() *commonpb.Geometry {
	// Triangles are not directly representable in the protobuf Geometry type.
	// They are typically part of a Mesh. Return nil.
	return nil
}

// MarshalJSON serializes the triangle to JSON.
func (t *Triangle) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]interface{}{
		"type":   "triangle",
		"p0":     map[string]float64{"x": t.p0.X, "y": t.p0.Y, "z": t.p0.Z},
		"p1":     map[string]float64{"x": t.p1.X, "y": t.p1.Y, "z": t.p1.Z},
		"p2":     map[string]float64{"x": t.p2.X, "y": t.p2.Y, "z": t.p2.Z},
		"normal": map[string]float64{"x": t.normal.X, "y": t.normal.Y, "z": t.normal.Z},
		"label":  t.label,
	})
}

// Hash returns a hash value for this triangle.
func (t *Triangle) Hash() int {
	hash := 0
	hash += (5 * (int(t.p0.X*10) + 1000)) * 2
	hash += (6 * (int(t.p0.Y*10) + 10221)) * 3
	hash += (7 * (int(t.p0.Z*10) + 2124)) * 4
	hash += (8 * (int(t.p1.X*10) + 5000)) * 5
	hash += (9 * (int(t.p1.Y*10) + 6000)) * 6
	hash += (10 * (int(t.p1.Z*10) + 7000)) * 7
	hash += (11 * (int(t.p2.X*10) + 8000)) * 8
	hash += (12 * (int(t.p2.Y*10) + 9000)) * 9
	hash += (13 * (int(t.p2.Z*10) + 10000)) * 10
	return hash
}
