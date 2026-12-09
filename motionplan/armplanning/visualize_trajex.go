//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package armplanning

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/viam-modules/trajex/go/totg"
	trajexrdk "github.com/viam-modules/trajex/go/totg/rdk"
	"gorgonia.org/tensor"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/mlmodel"
)

// timeTrajectory runs the waypoints through trajex's time-optimal generator and returns the
// uniformly sampled configurations along with each sample's time in seconds.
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

	flatWaypoints := make([]float64, 0, len(waypoints)*numDoF)
	for _, waypoint := range waypoints {
		for _, name := range frameNames {
			flatWaypoints = append(flatWaypoints, waypoint[name]...)
		}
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
			tensor.WithShape(len(waypoints), numDoF), tensor.WithBacking(flatWaypoints)),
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
	if !ok {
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
