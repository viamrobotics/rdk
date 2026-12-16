package armplanning

import (
	"math"

	"gonum.org/v1/gonum/mat"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

const relativePoseProjectionIters = 20

// projectOntoRelativePoses moves cfg onto every relative-pose constraint with Levenberg-Marquardt on
// each link's error: position in mm and rotation in degrees, each over its tolerance. Returns nil
// when it can't get within tolerance.
func (psc *PlanSegmentContext) projectOntoRelativePoses(
	cfg *referenceframe.LinearInputs, rps []motionplan.RelativePoseConstraint,
) *referenceframe.LinearInputs {
	pc := psc.pc
	limits := pc.lis.GetLimits()
	residual := func(x []float64) []float64 {
		in, err := pc.lis.FloatsToInputs(x)
		if err != nil {
			return nil
		}
		r := make([]float64, 0, 6*len(rps))
		for _, rp := range rps {
			a, err := pc.fs.TransformToDQ(in, rp.FrameA, referenceframe.World)
			if err != nil {
				return nil
			}
			b, err := pc.fs.TransformToDQ(in, rp.FrameB, referenceframe.World)
			if err != nil {
				return nil
			}
			d := spatialmath.PoseDelta(spatialmath.Compose(&a, rp.Offset), &b)
			p := d.Point()
			aa := spatialmath.QuatToR4AA(d.Orientation().Quaternion())
			deg := utils.RadToDeg(aa.Theta)
			r = append(r,
				p.X/rp.PositionToleranceMM, p.Y/rp.PositionToleranceMM, p.Z/rp.PositionToleranceMM,
				deg*aa.RX/rp.OrientationToleranceDegs, deg*aa.RY/rp.OrientationToleranceDegs, deg*aa.RZ/rp.OrientationToleranceDegs)
		}
		return r
	}
	within := func(x []float64) *referenceframe.LinearInputs {
		in, err := pc.lis.FloatsToInputs(x)
		if err != nil {
			return nil
		}
		for _, rp := range rps {
			if rp.CheckAt(pc.fs, in) != nil {
				return nil
			}
		}
		return in
	}
	sumSq := func(r []float64) float64 {
		s := 0.0
		for _, v := range r {
			s += v * v
		}
		return s
	}

	x := cfg.GetLinearizedInputs()
	r := residual(x)
	if r == nil {
		return nil
	}
	cost, lambda := sumSq(r), 1e-3
	n, m := len(x), len(r)
	jac := mat.NewDense(m, n, nil)
	for range relativePoseProjectionIters {
		if in := within(x); in != nil {
			return in
		}
		for j := range n {
			const h = 1e-6
			orig := x[j]
			x[j] += h
			rh := residual(x)
			x[j] = orig
			if rh == nil {
				return nil
			}
			for i := range m {
				jac.Set(i, j, (rh[i]-r[i])/h)
			}
		}
		var jtj mat.Dense
		jtj.Mul(jac.T(), jac)
		var jtr mat.VecDense
		jtr.MulVec(jac.T(), mat.NewVecDense(m, r))

		improved := false
		for range 8 {
			a := mat.DenseCopyOf(&jtj)
			for j := range n {
				a.Set(j, j, a.At(j, j)*(1+lambda)+lambda)
			}
			var step mat.VecDense
			if err := step.SolveVec(a, &jtr); err != nil {
				lambda *= 10
				continue
			}
			next := make([]float64, n)
			for j := range next {
				next[j] = math.Max(limits[j].Min, math.Min(limits[j].Max, x[j]-step.AtVec(j)))
			}
			rn := residual(next)
			if rn == nil {
				return nil
			}
			if c := sumSq(rn); c < cost {
				x, r, cost = next, rn, c
				lambda = math.Max(lambda/10, 1e-9)
				improved = true
				break
			}
			lambda *= 10
		}
		if !improved {
			break
		}
	}
	return within(x)
}
