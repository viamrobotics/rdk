//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package streaming

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
)

func TestRunTrajectoryMovesArmsTogether(t *testing.T) {
	slow, recSlow := newNamedFakeStreamingArm("slow")
	fast, recFast := newNamedFakeStreamingArm("fast")
	err := RunTrajectory(context.Background(), logging.NewTestLogger(t), []ArmPath{
		{
			Arm:       slow,
			Waypoints: [][]referenceframe.Input{{0}, {1}},
			Limits:    arm.MoveOptions{MaxVelRads: 10, MaxAccRads: 10},
		},
		{
			Arm:       fast,
			Waypoints: [][]referenceframe.Input{{0, 0}, {0.5, -0.5}},
			Limits:    arm.MoveOptions{MaxVelRads: 100, MaxAccRads: 100},
		},
	})
	test.That(t, err, test.ShouldBeNil)

	flatten := func(batches [][]arm.TrajectoryPoint) []arm.TrajectoryPoint {
		var out []arm.TrajectoryPoint
		for _, b := range batches {
			out = append(out, b...)
		}
		return out
	}
	slowPoints, fastPoints := flatten(recSlow.get()), flatten(recFast.get())
	test.That(t, len(fastPoints), test.ShouldEqual, len(slowPoints))
	for i := range slowPoints {
		// Both arms are at the same fraction of their move at every moment.
		test.That(t, fastPoints[i].Time, test.ShouldEqual, slowPoints[i].Time)
		progress := float64(slowPoints[i].Positions[0])
		test.That(t, float64(fastPoints[i].Positions[0])/0.5, test.ShouldAlmostEqual, progress, 1e-6)
		test.That(t, float64(fastPoints[i].Positions[1])/-0.5, test.ShouldAlmostEqual, progress, 1e-6)
	}
	last := len(slowPoints) - 1
	test.That(t, float64(slowPoints[last].Positions[0]), test.ShouldAlmostEqual, 1, 1e-6)
	// The slow arm's limits set the pace: 1 rad from rest to rest at 10 rad/s^2 takes 2*sqrt(1/10)s.
	test.That(t, slowPoints[last].Time, test.ShouldBeGreaterThanOrEqualTo, 600*time.Millisecond)
}

func TestRunTrajectoryStopsEveryArmWhenOneFails(t *testing.T) {
	armErr := errors.New("arm rejected the trajectory")
	failing, recFailing := newNamedFakeStreamingArm("failing")
	failing.MoveThroughJointPositionsStreamedFunc = func(
		ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
	) error {
		<-batches
		return armErr
	}
	healthy, recHealthy := newNamedFakeStreamingArm("healthy")

	err := RunTrajectory(context.Background(), logging.NewTestLogger(t), []ArmPath{
		{Arm: failing, Waypoints: [][]referenceframe.Input{{0}, {1}}, Limits: arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 1}},
		{Arm: healthy, Waypoints: [][]referenceframe.Input{{0}, {1}}, Limits: arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 1}},
	})
	test.That(t, errors.Is(err, armErr), test.ShouldBeTrue)
	test.That(t, recFailing.stopCalls(), test.ShouldEqual, 1)
	test.That(t, recHealthy.stopCalls(), test.ShouldEqual, 1)
}
