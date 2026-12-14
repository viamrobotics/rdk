package spatialmath

import (
	"math/rand"
	"testing"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
)

// The separating-axis early exit must never disagree with the mesh path on the yes/no answer.
func TestZZTriBoxSAT(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	v := func(s float64) r3.Vector { return r3.Vector{X: (rng.Float64() - 0.5) * s, Y: (rng.Float64() - 0.5) * s, Z: (rng.Float64() - 0.5) * s} }
	early, hits, wrong, loose := 0, 0, 0, 0.0
	const n = 200000
	for range n {
		pose := NewPose(v(300), &OrientationVectorDegrees{OX: rng.Float64() - 0.5, OY: rng.Float64() - 0.5, OZ: rng.Float64() + 0.1, Theta: rng.Float64() * 360})
		g, err := NewBox(pose, r3.Vector{X: 10 + rng.Float64()*200, Y: 10 + rng.Float64()*200, Z: 10 + rng.Float64()*200}, "")
		test.That(t, err, test.ShouldBeNil)
		b := g.(*box)
		c := v(500)
		tri := NewTriangle(c.Add(v(150)), c.Add(v(150)), c.Add(v(150)))
		buf := []float64{0, 1e-8, 5, 20}[rng.Intn(4)]
		hit, dist, err := b.toMesh().CollidesWith(tri, buf)
		test.That(t, err, test.ShouldBeNil)
		if hit {
			hits++
		}
		sep := triangleBoxSeparation(tri, b)
		if sep > buf {
			early++
			if hit {
				wrong++
			}
			if !hit && sep > dist+1e-6 {
				loose = max(loose, sep-dist)
			}
		}
	}
	t.Logf("%d cases: %d collide; early exit on %d (%.0f%% of the non-colliding); wrong answers %d; separation ever above the mesh distance by %.3g mm",
		n, hits, early, 100*float64(early)/float64(n-hits), wrong, loose)
	test.That(t, wrong, test.ShouldEqual, 0)
}
