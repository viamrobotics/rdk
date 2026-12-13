//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package streaming

import (
	"context"
	"errors"

	trajex "github.com/viam-modules/trajex/go"
	"github.com/viam-modules/trajex/go/totg"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/referenceframe"
)

// TimePath turns waypoints (all of the same length, in radians) into a smooth trajectory that starts
// and ends at rest, with every joint within limits' MaxVelRads and MaxAccRads. The waypoints can be
// several arms' joints side by side, in which case the arms share one timeline.
func TimePath(
	ctx context.Context, waypoints [][]referenceframe.Input, limits arm.MoveOptions,
) ([]arm.TrajectoryPoint, error) {
	if len(waypoints) == 0 {
		return nil, errors.New("no waypoints")
	}
	dof := len(waypoints[0])
	var flat, vel, acc []float64
	for _, wp := range waypoints {
		flat = append(flat, wp...)
	}
	for range dof {
		vel = append(vel, limits.MaxVelRads)
		acc = append(acc, limits.MaxAccRads)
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
