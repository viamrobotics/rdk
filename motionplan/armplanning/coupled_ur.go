package armplanning

import (
	"errors"
	"fmt"
	"math"
	"math/rand"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// urChain is a UR-layout arm in standard DH, lengths in mm, alpha = {pi/2, 0, 0, pi/2, -pi/2, 0}.
type urChain struct{ d1, a2, a3, d4, d5, d6 float64 }

type mat4 [4][4]float64

func dhLink(theta, d, a, alpha float64) mat4 {
	ct, st := math.Cos(theta), math.Sin(theta)
	ca, sa := math.Cos(alpha), math.Sin(alpha)
	return mat4{
		{ct, -st * ca, st * sa, a * ct},
		{st, ct * ca, -ct * sa, a * st},
		{0, sa, ca, d},
		{0, 0, 0, 1},
	}
}

func (m mat4) mul(n mat4) mat4 {
	var out mat4
	for i := range 4 {
		for j := range 4 {
			for k := range 4 {
				out[i][j] += m[i][k] * n[k][j]
			}
		}
	}
	return out
}

func (m mat4) inv() mat4 {
	var out mat4
	for i := range 3 {
		for j := range 3 {
			out[i][j] = m[j][i]
		}
		out[i][3] = -(m[0][i]*m[0][3] + m[1][i]*m[1][3] + m[2][i]*m[2][3])
	}
	out[3][3] = 1
	return out
}

func poseToMat4(p spatialmath.Pose) mat4 {
	rm := p.Orientation().RotationMatrix()
	pt := p.Point()
	var m mat4
	for i := range 3 {
		for j := range 3 {
			m[i][j] = rm.At(i, j)
		}
	}
	m[0][3], m[1][3], m[2][3], m[3][3] = pt.X, pt.Y, pt.Z, 1
	return m
}

func (c urChain) link(i int, theta float64) mat4 {
	switch i {
	case 0:
		return dhLink(theta, c.d1, 0, math.Pi/2)
	case 1:
		return dhLink(theta, 0, c.a2, 0)
	case 2:
		return dhLink(theta, 0, c.a3, 0)
	case 3:
		return dhLink(theta, c.d4, 0, math.Pi/2)
	case 4:
		return dhLink(theta, c.d5, 0, -math.Pi/2)
	default:
		return dhLink(theta, c.d6, 0, 0)
	}
}

func (c urChain) fk(q []float64) mat4 {
	t := c.link(0, q[0])
	for i := 1; i < 6; i++ {
		t = t.mul(c.link(i, q[i]))
	}
	return t
}

// solveBranch returns the closed-form solution for flange pose t on one of the 8 branches: bit 0 picks
// the shoulder, bit 1 the wrist and bit 2 the elbow. Angles are in (-pi, pi]. At the wrist singularity
// only q4+q6 is determined, so q6 is set to 0.
func (c urChain) solveBranch(t mat4, branch int) ([6]float64, bool) {
	var q [6]float64
	x6 := [2]float64{t[0][0], t[1][0]}
	y6 := [2]float64{t[0][1], t[1][1]}
	z6 := [2]float64{t[0][2], t[1][2]}
	px, py := t[0][3]-c.d6*t[0][2], t[1][3]-c.d6*t[1][2]
	r := math.Hypot(px, py)
	if r < math.Abs(c.d4) {
		return q, false
	}
	psi, off := math.Atan2(py, px), math.Asin(c.d4/r)
	q1 := psi + off
	if branch&1 != 0 {
		q1 = psi + math.Pi - off
	}
	w := [2]float64{math.Sin(q1), -math.Cos(q1)}
	q5 := math.Acos(clampUnit(z6[0]*w[0] + z6[1]*w[1]))
	if branch&2 != 0 {
		q5 = -q5
	}
	q6 := 0.0
	if s5 := math.Sin(q5); math.Abs(s5) > 1e-12 {
		q6 = math.Atan2(-(w[0]*y6[0]+w[1]*y6[1])/s5, (w[0]*x6[0]+w[1]*x6[1])/s5)
	}
	t14 := c.link(0, q1).inv().mul(t).mul(c.link(5, q6).inv()).mul(c.link(4, q5).inv())
	x, y := t14[0][3], t14[1][3]
	c3 := (x*x + y*y - c.a2*c.a2 - c.a3*c.a3) / (2 * c.a2 * c.a3)
	if c3 < -1-1e-9 || c3 > 1+1e-9 {
		return q, false
	}
	q3 := math.Acos(clampUnit(c3))
	if branch&4 != 0 {
		q3 = -q3
	}
	q2 := math.Atan2(y, x) - math.Atan2(c.a3*math.Sin(q3), c.a2+c.a3*math.Cos(q3))
	q4 := math.Atan2(t14[1][0], t14[0][0]) - q2 - q3
	for i, v := range [6]float64{q1, q2, q3, q4, q5, q6} {
		q[i] = math.Remainder(v, 2*math.Pi)
	}
	return q, true
}

func clampUnit(v float64) float64 { return math.Max(-1, math.Min(1, v)) }

// intoLimitsNear shifts each angle by a multiple of 2*pi into its limits, picking the value closest to ref.
func intoLimitsNear(q [6]float64, limits []referenceframe.Limit, ref []referenceframe.Input) ([]referenceframe.Input, bool) {
	out := make([]referenceframe.Input, 6)
	for i := range q {
		best, found := 0.0, false
		for _, k := range []float64{0, -2 * math.Pi, 2 * math.Pi, -4 * math.Pi, 4 * math.Pi} {
			v := q[i] + k
			if v < limits[i].Min || v > limits[i].Max {
				continue
			}
			if !found || math.Abs(v-ref[i]) < math.Abs(best-ref[i]) {
				best, found = v, true
			}
		}
		if !found {
			return nil, false
		}
		out[i] = best
	}
	return out, true
}

// fitURChain fits UR-layout DH lengths to an arm frame and checks them against its own kinematics.
// Flange position is linear in the six lengths for fixed joint angles, so a least-squares fit is exact
// for a UR-layout arm, and the pose check rejects anything else.
func fitURChain(arm referenceframe.Frame) (urChain, error) {
	limits := arm.DoF()
	if len(limits) != 6 {
		return urChain{}, fmt.Errorf("%q has %d joints, not 6", arm.Name(), len(limits))
	}
	rng := rand.New(rand.NewSource(1)) //nolint:gosec
	sample := func() []float64 {
		q := make([]float64, 6)
		for i, l := range limits {
			lo, hi := math.Max(l.Min, -2*math.Pi), math.Min(l.Max, 2*math.Pi)
			q[i] = lo + rng.Float64()*(hi-lo)
		}
		return q
	}
	units := []urChain{{d1: 1}, {a2: 1}, {a3: 1}, {d4: 1}, {d5: 1}, {d6: 1}}
	var ata [6][6]float64
	var atb [6]float64
	for range 60 {
		q := sample()
		pose, err := arm.Transform(q)
		if err != nil {
			return urChain{}, err
		}
		p := pose.Point()
		target := [3]float64{p.X, p.Y, p.Z}
		var cols [6][3]float64
		for i, u := range units {
			m := u.fk(q)
			cols[i] = [3]float64{m[0][3], m[1][3], m[2][3]}
		}
		for i := range 6 {
			for k := range 3 {
				atb[i] += cols[i][k] * target[k]
				for j := range 6 {
					ata[i][j] += cols[i][k] * cols[j][k]
				}
			}
		}
	}
	x, err := solve6(ata, atb)
	if err != nil {
		return urChain{}, err
	}
	chain := urChain{d1: x[0], a2: x[1], a3: x[2], d4: x[3], d5: x[4], d6: x[5]}
	for range 200 {
		q := sample()
		pose, err := arm.Transform(q)
		if err != nil {
			return urChain{}, err
		}
		got, want := chain.fk(q), poseToMat4(pose)
		var dp, tr float64
		for i := range 3 {
			dp += (got[i][3] - want[i][3]) * (got[i][3] - want[i][3])
			for k := range 3 {
				tr += got[k][i] * want[k][i]
			}
		}
		if math.Sqrt(dp) > 0.05 || math.Acos(clampUnit((tr-1)/2)) > 0.01*math.Pi/180 {
			return urChain{}, fmt.Errorf("%q is not a UR-layout arm (fit off by %.3f mm)", arm.Name(), math.Sqrt(dp))
		}
	}
	return chain, nil
}

func solve6(a [6][6]float64, b [6]float64) ([6]float64, error) {
	for col := range 6 {
		piv := col
		for r := col + 1; r < 6; r++ {
			if math.Abs(a[r][col]) > math.Abs(a[piv][col]) {
				piv = r
			}
		}
		if math.Abs(a[piv][col]) < 1e-9 {
			return b, errors.New("degenerate fit")
		}
		a[col], a[piv] = a[piv], a[col]
		b[col], b[piv] = b[piv], b[col]
		for r := range 6 {
			if r == col {
				continue
			}
			f := a[r][col] / a[col][col]
			for k := col; k < 6; k++ {
				a[r][k] -= f * a[col][k]
			}
			b[r] -= f * b[col]
		}
	}
	for i := range 6 {
		b[i] /= a[i][i]
	}
	return b, nil
}
