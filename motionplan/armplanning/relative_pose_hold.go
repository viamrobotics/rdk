package armplanning

import (
	"context"
	"math"
	"slices"
	"time"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

const (
	// relativePoseHoldFraction is the share of its tolerance a relative-pose link may use along a
	// path before holdRelativePoses moves or adds waypoints to pull it back.
	relativePoseHoldFraction = 0.1
	relativePoseHoldMaxDepth = 6
	relativePoseHoldSamples  = 16
)

func (psc *PlanSegmentContext) relativePoses() []motionplan.RelativePoseConstraint {
	if psc.pc.request.Constraints == nil {
		return nil
	}
	return psc.pc.request.Constraints.RelativePoseConstraint
}

// configLinkDrift is the largest share of its tolerance any relative-pose link uses at c.
func (psc *PlanSegmentContext) configLinkDrift(c *referenceframe.LinearInputs) float64 {
	worst := 0.0
	for _, rp := range psc.relativePoses() {
		poseA, err := psc.pc.fs.TransformToDQ(c, rp.FrameA, referenceframe.World)
		if err != nil {
			return math.Inf(1)
		}
		poseB, err := psc.pc.fs.TransformToDQ(c, rp.FrameB, referenceframe.World)
		if err != nil {
			return math.Inf(1)
		}
		distMM, angleDegs := spatialmath.RelativePoseDeviation(&poseA, &poseB, rp.Offset)
		worst = max(worst, distMM/rp.PositionToleranceMM, angleDegs/rp.OrientationToleranceDegs)
	}
	return worst
}

// linkDrift is configLinkDrift's worst along the straight joint-space path from a to b.
func (psc *PlanSegmentContext) linkDrift(a, b *referenceframe.LinearInputs) float64 {
	worst := 0.0
	for k := 0; k <= relativePoseHoldSamples; k++ {
		c, err := referenceframe.InterpolateFS(psc.pc.fs, a, b, float64(k)/relativePoseHoldSamples)
		if err != nil {
			return math.Inf(1)
		}
		worst = max(worst, psc.configLinkDrift(c))
	}
	return worst
}

func (psc *PlanSegmentContext) pathLinkDrift(path []*referenceframe.LinearInputs) float64 {
	worst := 0.0
	for i := 1; i < len(path); i++ {
		worst = max(worst, psc.linkDrift(path[i-1], path[i]))
	}
	return worst
}

// loosensLink reports whether swapping oldPath for newPath lets a relative-pose link drift further;
// the constraint check passes any shortcut inside the tolerance.
func (psc *PlanSegmentContext) loosensLink(oldPath, newPath []*referenceframe.LinearInputs) bool {
	if len(psc.relativePoses()) == 0 {
		return false
	}
	return psc.pathLinkDrift(newPath) > max(relativePoseHoldFraction, psc.pathLinkDrift(oldPath))
}

// holdRelativePoses pulls a path's relative-pose links toward their offsets: every planning stage
// accepts anything inside the tolerance, so a path otherwise uses all of it.
func holdRelativePoses(ctx context.Context, psc *PlanSegmentContext, steps []*referenceframe.LinearInputs) []*referenceframe.LinearInputs {
	if len(psc.relativePoses()) == 0 || len(steps) < 2 {
		return steps
	}
	// Not exact: the full deviation rarely reaches the exact solver's stop value; the drift checks judge the result.
	solver, err := ik.CreateNloptSolver(psc.pc.logger, 1, false, true, time.Second)
	if err != nil {
		return steps
	}
	metric := psc.topoProjectionMetric()

	steps = slices.Clone(steps)
	for i := 1; i+1 < len(steps); i++ {
		if psc.configLinkDrift(steps[i]) <= relativePoseHoldFraction {
			continue
		}
		projected := psc.projectOntoConstraints(ctx, solver, metric, steps[i])
		if projected == nil || psc.configLinkDrift(projected) >= psc.configLinkDrift(steps[i]) ||
			psc.CheckPath(ctx, steps[i-1], projected, true, nil) != nil || psc.CheckPath(ctx, projected, steps[i+1], false, nil) != nil {
			continue
		}
		steps[i] = projected
	}

	// The arms move in joint space between waypoints, so a segment between held waypoints can still bow.
	held := []*referenceframe.LinearInputs{steps[0]}
	for i := 1; i < len(steps); i++ {
		held = append(held, psc.holdSegment(ctx, solver, metric, steps[i-1], steps[i], 0)...)
	}
	if len(held) != len(steps) {
		psc.pc.logger.Debugf("holdRelativePoses: added %d waypoints (%d -> %d)", len(held)-len(steps), len(steps), len(held))
	}
	return held
}

// holdSegment returns the waypoints after a up to and including b, splitting a->b at a projected
// midpoint until each piece holds the links. A piece that can't be split validly is kept as is.
func (psc *PlanSegmentContext) holdSegment(
	ctx context.Context, solver *ik.NloptIK, metric motionplan.StateFSMetric, a, b *referenceframe.LinearInputs, depth int,
) []*referenceframe.LinearInputs {
	if depth >= relativePoseHoldMaxDepth || ctx.Err() != nil || psc.linkDrift(a, b) <= relativePoseHoldFraction {
		return []*referenceframe.LinearInputs{b}
	}
	mid, err := referenceframe.InterpolateFS(psc.pc.fs, a, b, 0.5)
	if err != nil {
		return []*referenceframe.LinearInputs{b}
	}
	mid = psc.projectOntoConstraints(ctx, solver, metric, mid)
	if mid == nil || psc.CheckPath(ctx, a, mid, true, nil) != nil || psc.CheckPath(ctx, mid, b, false, nil) != nil {
		return []*referenceframe.LinearInputs{b}
	}
	return append(psc.holdSegment(ctx, solver, metric, a, mid, depth+1), psc.holdSegment(ctx, solver, metric, mid, b, depth+1)...)
}
