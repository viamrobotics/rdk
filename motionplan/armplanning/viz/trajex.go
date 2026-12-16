//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package viz

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/viam-modules/trajex/go/totg"
	trajexrdk "github.com/viam-modules/trajex/go/totg/rdk"
	"gorgonia.org/tensor"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/mlmodel"
)

const (
	// cuspAngleDegs is how sharply the path must turn, in joint space, for the arm to be brought to
	// a stop there. TOTG can only blend corners at speed, so it rejects reversals as infeasible.
	cuspAngleDegs = 170.0
	// dedupWaypointRads matches trajex's own default for collapsing adjacent waypoints.
	dedupWaypointRads = 1e-5
)

// simplifyFractions are how far, as a fraction of the path tolerance, a piece may be simplified
// when trajex rejects it as is. Planned waypoints are dense and slightly noisy, and TOTG can find a
// run of tiny corners infeasible even when the shape is smooth.
var simplifyFractions = []float64{0.1, 0.25, 0.5}

// timeTrajectory times trajectory for playback. With opts.TrajexTiming it runs the trajectory
// through trajex's time-optimal generator and returns uniformly sampled states. If trajex is off or
// can't time the trajectory, it paces by opts.FramePeriod instead.
func timeTrajectory(
	fs *referenceframe.FrameSystem, trajectory motionplan.Trajectory, opts Options, logger logging.Logger,
) ([]pvat, error) {
	if opts.TrajexTiming {
		timed, err := trajexTimeTrajectory(trajectory, opts.Limits)
		if err == nil {
			return timed, nil
		}
		logger.Warnf("Not retiming with trajex, using fixed frame period: %v", err)
	}

	return periodTimeTrajectory(fs, trajectory, opts.FramePeriod)
}

// trajexTimeTrajectory runs the waypoints through trajex.
//
// The path is split wherever it turns back on itself by more than cuspAngleDegs. Each piece is
// timed separately, starting and ending at rest, and the pieces are played back to back.
func trajexTimeTrajectory(waypoints []referenceframe.FrameSystemInputs, limits TrajexLimits) ([]pvat, error) {
	if len(waypoints) == 0 {
		return nil, errors.New("no waypoints")
	}

	layout := newFrameLayout(waypoints[0])
	velLimits, accelLimits, err := limits.resolve(layout)
	if err != nil {
		return nil, err
	}

	flatWaypoints := make([][]float64, len(waypoints))
	for waypointIdx, waypoint := range waypoints {
		for _, frame := range layout {
			flatWaypoints[waypointIdx] = append(flatWaypoints[waypointIdx], waypoint[frame.name]...)
		}
	}

	var timed []pvat
	timeOffset := 0.0
	for pieceIdx, piece := range splitAtCusps(flatWaypoints) {
		pieceTimed, err := timePiece(piece, layout, velLimits, accelLimits, limits.PathTolerance)
		for fractionIdx := 0; err != nil && fractionIdx < len(simplifyFractions); fractionIdx++ {
			simplified := simplifyPath(piece, simplifyFractions[fractionIdx]*limits.PathTolerance)
			pieceTimed, err = timePiece(simplified, layout, velLimits, accelLimits, limits.PathTolerance)
		}
		if err != nil {
			return nil, err
		}

		// Each piece starts where the last one ended. Skip its first sample so that configuration
		// isn't played twice.
		firstSample := 0
		if pieceIdx > 0 {
			firstSample = 1
		}
		for _, sample := range pieceTimed[firstSample:] {
			sample.Time += timeOffset
			timed = append(timed, sample)
		}

		timeOffset += pieceTimed[len(pieceTimed)-1].Time
	}

	return timed, nil
}

// frameDoFs is how many degrees of freedom a frame has.
type frameDoFs struct {
	name string
	dofs int
}

// frameLayout is how a configuration of the whole frame system is flattened for trajex: frame after
// frame, in sorted name order.
type frameLayout []frameDoFs

func newFrameLayout(inputs referenceframe.FrameSystemInputs) frameLayout {
	var layout frameLayout
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		layout = append(layout, frameDoFs{name: name, dofs: len(inputs[name])})
	}

	return layout
}

// resolve expands the limits to one velocity and one acceleration per degree of freedom, in the
// order of layout.
func (limits TrajexLimits) resolve(layout frameLayout) (velocities, accelerations []float64, err error) {
	if limits.PathTolerance <= 0 {
		return nil, nil, errors.New("trajex path tolerance must be positive")
	}

	for _, frame := range layout {
		perFrame := limits.PerFrame[frame.name]
		for _, check := range []struct {
			kind     string
			override []float64
		}{{"velocity", perFrame.Velocity}, {"acceleration", perFrame.Acceleration}} {
			if check.override != nil && len(check.override) != frame.dofs {
				return nil, nil, fmt.Errorf("frame %q has %d degrees of freedom but %d %s limits",
					frame.name, frame.dofs, len(check.override), check.kind)
			}
		}

		for dofIdx := 0; dofIdx < frame.dofs; dofIdx++ {
			velocity, acceleration := limits.Velocity, limits.Acceleration
			if perFrame.Velocity != nil {
				velocity = perFrame.Velocity[dofIdx]
			}
			if perFrame.Acceleration != nil {
				acceleration = perFrame.Acceleration[dofIdx]
			}
			if velocity <= 0 || acceleration <= 0 {
				return nil, nil, fmt.Errorf("frame %q joint %d needs positive limits, have velocity %v and acceleration %v",
					frame.name, dofIdx, velocity, acceleration)
			}

			velocities = append(velocities, velocity)
			accelerations = append(accelerations, acceleration)
		}
	}

	return velocities, accelerations, nil
}

// splitAtCusps drops adjacent duplicates, then cuts the path at every waypoint where it turns by
// more than cuspAngleDegs. The cusp waypoint ends one piece and starts the next.
func splitAtCusps(waypoints [][]float64) [][][]float64 {
	deduped := [][]float64{waypoints[0]}
	for _, waypoint := range waypoints[1:] {
		if maxAbsDiff(waypoint, deduped[len(deduped)-1]) > dedupWaypointRads {
			deduped = append(deduped, waypoint)
		}
	}

	cosCusp := math.Cos(cuspAngleDegs * math.Pi / 180)
	var pieces [][][]float64
	pieceStart := 0
	for idx := 1; idx+1 < len(deduped); idx++ {
		var dot, incomingNormSq, outgoingNormSq float64
		for dofIdx := range deduped[idx] {
			incoming := deduped[idx][dofIdx] - deduped[idx-1][dofIdx]
			outgoing := deduped[idx+1][dofIdx] - deduped[idx][dofIdx]
			dot += incoming * outgoing
			incomingNormSq += incoming * incoming
			outgoingNormSq += outgoing * outgoing
		}

		if dot/math.Sqrt(incomingNormSq*outgoingNormSq) < cosCusp {
			pieces = append(pieces, deduped[pieceStart:idx+1])
			pieceStart = idx
		}
	}

	return append(pieces, deduped[pieceStart:])
}

// simplifyPath is Ramer-Douglas-Peucker: it drops waypoints that lie within epsilon (euclidean, in
// joint space) of the line between the kept ones around them. The first and last waypoints stay.
func simplifyPath(waypoints [][]float64, epsilon float64) [][]float64 {
	if len(waypoints) < 3 {
		return waypoints
	}

	first, last := waypoints[0], waypoints[len(waypoints)-1]
	farthestDist, farthestIdx := 0.0, 0
	for idx := 1; idx+1 < len(waypoints); idx++ {
		if dist := distanceToSegment(waypoints[idx], first, last); dist > farthestDist {
			farthestDist, farthestIdx = dist, idx
		}
	}
	if farthestDist <= epsilon {
		return [][]float64{first, last}
	}

	before := simplifyPath(waypoints[:farthestIdx+1], epsilon)
	after := simplifyPath(waypoints[farthestIdx:], epsilon)
	return append(before[:len(before):len(before)], after[1:]...)
}

func distanceToSegment(point, segStart, segEnd []float64) float64 {
	var segLenSq, alongSeg float64
	for idx := range point {
		segLenSq += (segEnd[idx] - segStart[idx]) * (segEnd[idx] - segStart[idx])
		alongSeg += (point[idx] - segStart[idx]) * (segEnd[idx] - segStart[idx])
	}

	fraction := 0.0
	if segLenSq > 0 {
		fraction = math.Max(0, math.Min(1, alongSeg/segLenSq))
	}

	var distSq float64
	for idx := range point {
		closest := segStart[idx] + fraction*(segEnd[idx]-segStart[idx])
		distSq += (point[idx] - closest) * (point[idx] - closest)
	}

	return math.Sqrt(distSq)
}

func maxAbsDiff(left, right []float64) float64 {
	maxDiff := 0.0
	for idx := range left {
		maxDiff = math.Max(maxDiff, math.Abs(left[idx]-right[idx]))
	}

	return maxDiff
}

// timePiece runs a single cusp-free piece of the path through trajex. The limits hold one entry per
// degree of freedom, frame after frame.
func timePiece(
	piece [][]float64, layout frameLayout, velLimits, accelLimits []float64, pathTolerance float64,
) ([]pvat, error) {
	numDoF := len(piece[0])

	var flatPiece []float64
	for _, waypoint := range piece {
		flatPiece = append(flatPiece, waypoint...)
	}

	service := trajexrdk.NewService(resource.NewName(mlmodel.API, ""))
	outputs, err := service.Infer(context.Background(), map[string]*tensor.Dense{
		totg.KeyWaypointsRads: tensor.New(
			tensor.WithShape(len(piece), numDoF), tensor.WithBacking(flatPiece),
		),
		totg.KeyVelocityLimitsRadsPerSec: tensor.New(
			tensor.WithShape(numDoF), tensor.WithBacking(velLimits),
		),
		totg.KeyAccelerationLimitsRadsPerSec2: tensor.New(
			tensor.WithShape(numDoF), tensor.WithBacking(accelLimits),
		),
		totg.KeyPathToleranceDeltaRads: tensor.New(
			tensor.WithShape(1), tensor.WithBacking([]float64{pathTolerance}),
		),
	})
	if err != nil {
		return nil, err
	}

	times, ok := outputs[totg.KeySampleTimesSec].Data().([]float64)
	if !ok || len(times) == 0 {
		return nil, errors.New("trajex output missing sample times")
	}
	var perDoF [3][]float64
	for kindIdx, key := range []string{
		totg.KeyConfigurationsRads, totg.KeyVelocitiesRadsPerSec, totg.KeyAccelerationsRadsPerSec2,
	} {
		perDoF[kindIdx], ok = outputs[key].Data().([]float64)
		if !ok || len(perDoF[kindIdx]) != len(times)*numDoF {
			return nil, fmt.Errorf("unexpected trajex %s size %d for %d samples", key, len(perDoF[kindIdx]), len(times))
		}
	}

	timed := make([]pvat, len(times))
	for sampleIdx, sampleTime := range times {
		timed[sampleIdx].Time = sampleTime

		var states [3]referenceframe.FrameSystemInputs
		for kindIdx := range states {
			states[kindIdx] = referenceframe.FrameSystemInputs{}
			offset := sampleIdx * numDoF
			for _, frame := range layout {
				states[kindIdx][frame.name] = slices.Clone(perDoF[kindIdx][offset : offset+frame.dofs])
				offset += frame.dofs
			}
		}
		timed[sampleIdx].Position, timed[sampleIdx].Velocity, timed[sampleIdx].Acceleration = states[0], states[1], states[2]
	}

	return timed, nil
}
