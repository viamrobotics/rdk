package spatialmath

import (
	"math"
	"math/rand"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
)

func TestBasicTriangleFunctions(t *testing.T) {
	expectedPts := []r3.Vector{{0, 0, 0}, {0, 3, 0}, {3, 0, 0}}
	tri := NewTriangle(expectedPts[0], expectedPts[1], expectedPts[2])

	expectedNormal := r3.Vector{0, 0, 1}
	expectedArea := 4.5
	expectedCentroid := r3.Vector{1, 1, 0}

	t.Run("constructor", func(t *testing.T) {
		test.That(t, tri.Points(), test.ShouldResemble, expectedPts)
		// the cross product of the normal with what is expected should result in nothing
		test.That(t, tri.Normal().Cross(expectedNormal), test.ShouldResemble, r3.Vector{})
	})

	t.Run("area", func(t *testing.T) {
		test.That(t, tri.Area(), test.ShouldEqual, expectedArea)
	})

	t.Run("centroid", func(t *testing.T) {
		test.That(t, tri.Centroid(), test.ShouldResemble, expectedCentroid)
	})

	t.Run("transform", func(t *testing.T) {
		tf := NewPose(r3.Vector{1, 1, 1}, &OrientationVector{OZ: 1, Theta: math.Pi})
		transformed := tri.Transform(tf)

		// Triangle.Transform must return *Triangle (not just Geometry) - this is relied upon
		// throughout the codebase for type assertions like tri.Transform(pose).(*Triangle)
		tri2, ok := transformed.(*Triangle)
		test.That(t, ok, test.ShouldBeTrue)

		for i := range tri2.Points() {
			expected := NewPoint(expectedPts[i], "").Transform(tf).Pose().Point()
			test.That(t, R3VectorAlmostEqual(tri2.Points()[i], expected, 1e-12), test.ShouldBeTrue)
		}
	})

	t.Run("ClosestTriangleInsidePoint", func(t *testing.T) {
		t.Run("closest inside triangle point to interior point (triangle on coordinate plane)", func(t *testing.T) {
			closestPoint, isInside := ClosestTriangleInsidePoint(tri, r3.Vector{1, 1, 1})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{1, 1, 0})
			test.That(t, isInside, test.ShouldBeTrue)
		})

		t.Run("ClosestTriangleInsidePoint: interior point (triangle off coordinate plane)", func(t *testing.T) {
			rotatedPts := []r3.Vector{{0, 0, 0}, {50, 0, 0}, {0, 30, 40}}
			rotatedTri := NewTriangle(rotatedPts[0], rotatedPts[1], rotatedPts[2])
			closestPoint, isInside := ClosestTriangleInsidePoint(rotatedTri, r3.Vector{1, 3 + 4, 4 - 3})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{1, 3, 4})
			test.That(t, isInside, test.ShouldBeTrue)
		})

		t.Run("ClosestTriangleInsidePoint: point above edge", func(t *testing.T) {
			closestPoint, isInside := ClosestTriangleInsidePoint(tri, r3.Vector{2, 0, 1})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{2, 0, 0})
			test.That(t, isInside, test.ShouldBeTrue)
		})

		t.Run("ClosestTriangleInsidePoint: point above vertex", func(t *testing.T) {
			closestPoint, isInside := ClosestTriangleInsidePoint(tri, r3.Vector{0, 3, 1})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{0, 3, 0})
			test.That(t, isInside, test.ShouldBeTrue)
		})

		t.Run("ClosestTriangleInsidePoint: outside vertex (obtuse case)", func(t *testing.T) {
			_, isInside := ClosestTriangleInsidePoint(tri, r3.Vector{1, -1, 1})
			test.That(t, isInside, test.ShouldBeFalse)
		})

		t.Run("ClosestTriangleInsidePoint: outside vertex (straight case)", func(t *testing.T) {
			_, isInside := ClosestTriangleInsidePoint(tri, r3.Vector{0, 4, 0})
			test.That(t, isInside, test.ShouldBeFalse)
		})
	})

	t.Run("closestPointTrianglePoint", func(t *testing.T) {
		t.Run("closestPointTrianglePoint: interior point", func(t *testing.T) {
			closestPoint := ClosestPointTrianglePoint(tri, r3.Vector{1, 1, 1})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{1, 1, 0})
		})

		t.Run("ClosestTriangleInsidePoint: closest point is edge", func(t *testing.T) {
			closestPoint := ClosestPointTrianglePoint(tri, r3.Vector{3, 2, 1})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{2, 1, 0})
		})

		t.Run("ClosestTriangleInsidePoint: closest point is vertex", func(t *testing.T) {
			closestPoint := ClosestPointTrianglePoint(tri, r3.Vector{-1, -1, 1})
			test.That(t, closestPoint, test.ShouldResemble, r3.Vector{0, 0, 0})
		})
	})
}

// sampledBoxDistance is the smallest distance from b to a dense grid of points on tri, which can only
// overestimate the true distance and converges to it.
func sampledBoxDistance(tri *Triangle, b *box) float64 {
	const k = 60
	best := math.Inf(1)
	for i := 0; i <= k; i++ {
		for j := 0; j <= k-i; j++ {
			p := tri.p0.Add(tri.p1.Sub(tri.p0).Mul(float64(i) / k)).Add(tri.p2.Sub(tri.p0).Mul(float64(j) / k))
			best = math.Min(best, b.pointDistance(p))
		}
	}
	return best
}

func TestTriangleCollidesWithBox(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	rv := func(s float64) r3.Vector {
		return r3.Vector{X: (rng.Float64()*2 - 1) * s, Y: (rng.Float64()*2 - 1) * s, Z: (rng.Float64()*2 - 1) * s}
	}
	for i := 0; i < 2000; i++ {
		ov := &OrientationVector{OX: rng.NormFloat64(), OY: rng.NormFloat64(), OZ: rng.NormFloat64(), Theta: rng.Float64() * 360}
		g, err := NewBox(NewPose(rv(50), ov), r3.Vector{X: 5 + rng.Float64()*40, Y: 5 + rng.Float64()*40, Z: 5 + rng.Float64()*40}, "")
		test.That(t, err, test.ShouldBeNil)
		b := g.(*box)
		c := rv(60)
		tri := NewTriangle(c.Add(rv(25)), c.Add(rv(25)), c.Add(rv(25)))

		truth := sampledBoxDistance(tri, b)
		hit, dist, err := tri.CollidesWith(b, defaultCollisionBufferMM)
		test.That(t, err, test.ShouldBeNil)
		if truth == 0 {
			test.That(t, hit, test.ShouldBeTrue)
			continue
		}
		if hit {
			// Only possible when the sampling misses a contact between grid points.
			test.That(t, truth, test.ShouldBeLessThan, 1)
			continue
		}
		test.That(t, dist, test.ShouldBeLessThanOrEqualTo, truth+1e-9)
	}

	// A triangle wholly inside a box collides with it.
	g, err := NewBox(NewZeroPose(), r3.Vector{X: 100, Y: 100, Z: 100}, "")
	test.That(t, err, test.ShouldBeNil)
	hit, _, err := NewTriangle(r3.Vector{X: -10}, r3.Vector{X: 10}, r3.Vector{Y: 10}).CollidesWith(g, defaultCollisionBufferMM)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, hit, test.ShouldBeTrue)
}

func BenchmarkTriangleCollidesWithBox(b *testing.B) {
	g, _ := NewBox(NewPose(r3.Vector{X: 10}, &OrientationVector{OX: 0.3, OY: 0.5, OZ: 0.8, Theta: 30}), r3.Vector{X: 20, Y: 30, Z: 40}, "")
	tri := NewTriangle(r3.Vector{X: 40, Y: 1}, r3.Vector{X: 45, Y: 10, Z: 3}, r3.Vector{X: 50, Y: -4, Z: 8})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _, _ = tri.CollidesWith(g, defaultCollisionBufferMM)
	}
}
