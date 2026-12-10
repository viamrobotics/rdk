//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package streaming

import (
	"context"
	"errors"
	"fmt"

	trajex "github.com/viam-modules/trajex/go"
	"github.com/viam-modules/trajex/go/totg"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/referenceframe"
)

// TimePath turns waypoints (all of the same length, in radians) into a smooth trajectory that starts
// and ends at rest, within each joint's velocity (rad/s) and acceleration (rad/s²) limit. The waypoints
// can be several arms' joints side by side, in which case the arms share one timeline and the joint
// with the least room sets the pace for all of them.
func TimePath(
	ctx context.Context, waypoints [][]referenceframe.Input, vel, acc []float64,
) ([]arm.TrajectoryPoint, error) {
	if len(waypoints) == 0 {
		return nil, errors.New("no waypoints")
	}
	dof := len(waypoints[0])
	if len(vel) != dof || len(acc) != dof {
		return nil, fmt.Errorf("%d joints but %d velocity and %d acceleration limits", dof, len(vel), len(acc))
	}
	var flat []float64
	for _, wp := range waypoints {
		flat = append(flat, wp...)
	}

	in, err := trajex.NewTensorMap()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := trajex.NewTensorMap()
	if err != nil {
		return nil, err
	}
	defer out.Close()

	if err := errors.Join(
		in.InsertFloat64s(totg.KeyWaypointsRads, []uint64{uint64(len(waypoints)), uint64(dof)}, flat),
		in.InsertFloat64s(totg.KeyVelocityLimitsRadsPerSec, []uint64{uint64(dof)}, vel),
		in.InsertFloat64s(totg.KeyAccelerationLimitsRadsPerSec2, []uint64{uint64(dof)}, acc),
		in.InsertScalarFloat64(totg.KeyPathToleranceDeltaRads, trajexPathToleranceRads),
		in.InsertScalarFloat64(totg.KeyTrajectorySamplingFreqHz, 1/defaultSendToArmInterval.Seconds()),
	); err != nil {
		return nil, err
	}
	if err := totg.Generate(ctx, in, out); err != nil {
		return nil, err
	}
	pvats, err := pvatsFromOutput(out)
	if err != nil {
		return nil, err
	}
	points := make([]arm.TrajectoryPoint, len(pvats))
	for i, p := range pvats {
		points[i] = arm.TrajectoryPoint{
			Time:        p.time,
			Positions:   p.positions,
			Constraints: &arm.KinematicConstraints{Velocities: p.velocities, Accelerations: p.accelerations},
		}
	}
	return points, nil
}
