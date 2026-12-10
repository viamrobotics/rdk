//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package armplanning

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

// timeTrajectory runs the waypoints through trajex's time-optimal generator and returns the
// uniformly sampled configurations along with each sample's time in seconds.
//
// The path is split wherever it turns back on itself by more than cuspAngleDegs. Each piece is
// timed separately, starting and ending at rest, and the pieces are played back to back.
func timeTrajectory(
	waypoints []referenceframe.FrameSystemInputs, velLimit, accelLimit, pathTolerance float64,
) ([]referenceframe.FrameSystemInputs, []float64, error) {
	if len(waypoints) == 0 {
		return nil, nil, errors.New("no waypoints")
	}

	// Frames are flattened in sorted name order so samples can be mapped back.
	frameNames := slices.Sorted(maps.Keys(waypoints[0]))
	frameDoFs := make([]int, len(frameNames))
	numDoF := 0
	for idx, name := range frameNames {
		frameDoFs[idx] = len(waypoints[0][name])
		numDoF += frameDoFs[idx]
	}

	flatWaypoints := make([][]float64, len(waypoints))
	for waypointIdx, waypoint := range waypoints {
		for _, name := range frameNames {
			flatWaypoints[waypointIdx] = append(flatWaypoints[waypointIdx], waypoint[name]...)
		}
	}

	var samples []referenceframe.FrameSystemInputs
	var times []float64
	timeOffset := 0.0
	for pieceIdx, piece := range splitAtCusps(flatWaypoints) {
		pieceSamples, pieceTimes, err := timePiece(piece, frameNames, frameDoFs, velLimit, accelLimit, pathTolerance)
		for fractionIdx := 0; err != nil && fractionIdx < len(simplifyFractions); fractionIdx++ {
			simplified := simplifyPath(piece, simplifyFractions[fractionIdx]*pathTolerance)
			pieceSamples, pieceTimes, err = timePiece(simplified, frameNames, frameDoFs, velLimit, accelLimit, pathTolerance)
		}
		if err != nil {
			return nil, nil, err
		}

		// Each piece starts where the last one ended. Skip its first sample so that configuration
		// isn't played twice.
		firstSample := 0
		if pieceIdx > 0 {
			firstSample = 1
		}
		for sampleIdx := firstSample; sampleIdx < len(pieceSamples); sampleIdx++ {
			samples = append(samples, pieceSamples[sampleIdx])
			times = append(times, timeOffset+pieceTimes[sampleIdx])
		}

		timeOffset += pieceTimes[len(pieceTimes)-1]
	}

	return samples, times, nil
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

// timePiece runs a single cusp-free piece of the path through trajex.
func timePiece(
	piece [][]float64, frameNames []string, frameDoFs []int, velLimit, accelLimit, pathTolerance float64,
) ([]referenceframe.FrameSystemInputs, []float64, error) {
	numDoF := len(piece[0])

	var flatPiece []float64
	for _, waypoint := range piece {
		flatPiece = append(flatPiece, waypoint...)
	}

	velLimits := make([]float64, numDoF)
	accelLimits := make([]float64, numDoF)
	for idx := range velLimits {
		velLimits[idx] = velLimit
		accelLimits[idx] = accelLimit
	}

	service := trajexrdk.NewService(resource.NewName(mlmodel.API, ""))
	outputs, err := service.Infer(context.Background(), map[string]*tensor.Dense{
		totg.KeyWaypointsRads: tensor.New(
			tensor.WithShape(len(piece), numDoF), tensor.WithBacking(flatPiece)),
		totg.KeyVelocityLimitsRadsPerSec: tensor.New(
			tensor.WithShape(numDoF), tensor.WithBacking(velLimits)),
		totg.KeyAccelerationLimitsRadsPerSec2: tensor.New(
			tensor.WithShape(numDoF), tensor.WithBacking(accelLimits)),
		totg.KeyPathToleranceDeltaRads: tensor.New(
			tensor.WithShape(1), tensor.WithBacking([]float64{pathTolerance})),
	})
	if err != nil {
		return nil, nil, err
	}

	times, ok := outputs[totg.KeySampleTimesSec].Data().([]float64)
	if !ok || len(times) == 0 {
		return nil, nil, errors.New("trajex output missing sample times")
	}
	flatConfigs, ok := outputs[totg.KeyConfigurationsRads].Data().([]float64)
	if !ok || len(flatConfigs) != len(times)*numDoF {
		return nil, nil, fmt.Errorf("unexpected trajex configurations size %d for %d samples", len(flatConfigs), len(times))
	}

	samples := make([]referenceframe.FrameSystemInputs, len(times))
	for sampleIdx := range samples {
		sample := referenceframe.FrameSystemInputs{}
		offset := sampleIdx * numDoF
		for nameIdx, name := range frameNames {
			sample[name] = slices.Clone(flatConfigs[offset : offset+frameDoFs[nameIdx]])
			offset += frameDoFs[nameIdx]
		}
		samples[sampleIdx] = sample
	}

	return samples, times, nil
}
