package streaming

import (
	"context"
	"errors"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion/builtin/streaming/diagnostics"
	"go.viam.com/rdk/testutils/inject"
)

func TestTrajectoryOptionsLaysOutLimitsPerJoint(t *testing.T) {
	a, _ := newNamedFakeStreamingArm("a")
	b, _ := newNamedFakeStreamingArm("b")
	paths := []ArmPath{
		{Arm: a, Waypoints: [][]referenceframe.Input{{0, 0}}, Limits: arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 2}},
		{Arm: b, Waypoints: [][]referenceframe.Input{{0, 0, 0}}, Limits: arm.MoveOptions{
			MaxVelRadsJoints: []float64{3, 4, 5},
			MaxAccRadsJoints: []float64{6, 7, 8},
		}},
	}
	opts, err := trajectoryOptions(paths)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, opts.MoveOptions.MaxVelRadsJoints, test.ShouldResemble, []float64{1, 1, 3, 4, 5})
	test.That(t, opts.MoveOptions.MaxAccRadsJoints, test.ShouldResemble, []float64{2, 2, 6, 7, 8})
}

func TestTrajectoryOptionsRejectsUnusableLimits(t *testing.T) {
	a, _ := newNamedFakeStreamingArm("a")
	tcp := 0.5
	for _, tc := range []struct {
		name   string
		limits arm.MoveOptions
		errMsg string
	}{
		{"no velocity", arm.MoveOptions{MaxAccRads: 1}, "max velocity: must be set"},
		{"per-joint count", arm.MoveOptions{MaxVelRadsJoints: []float64{1}, MaxAccRads: 1}, "has 1 per-joint limits, but the arm has 2"},
		{"tcp speed", arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 1, MaxTCPSpeedMPerSec: &tcp}, "max_tcp_speed is not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := trajectoryOptions([]ArmPath{{Arm: a, Waypoints: [][]referenceframe.Input{{0, 0}}, Limits: tc.limits}})
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, tc.errMsg)
		})
	}
}

func TestConcatWaypoints(t *testing.T) {
	a, _ := newNamedFakeStreamingArm("a")
	b, _ := newNamedFakeStreamingArm("b")
	got, err := concatWaypoints([]ArmPath{
		{Arm: a, Waypoints: [][]referenceframe.Input{{1}, {2}}},
		{Arm: b, Waypoints: [][]referenceframe.Input{{10, 20}, {30, 40}}},
	})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldResemble, [][]referenceframe.Input{{1, 10, 20}, {2, 30, 40}})

	_, err = concatWaypoints([]ArmPath{
		{Arm: a, Waypoints: [][]referenceframe.Input{{1}, {2}}},
		{Arm: b, Waypoints: [][]referenceframe.Input{{10, 20}}},
	})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `arm "b" has 1 waypoints, but arm "a" has 2`)
}

func TestSupported(t *testing.T) {
	otherErr := errors.New("arm is e-stopped")
	for _, tc := range []struct {
		name      string
		streamErr error
		supported bool
		err       error
	}{
		{"implemented", nil, true, nil},
		{"unimplemented", rdkgrpc.UnimplementedError, false, nil},
		{"other error", otherErr, false, otherErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var points int
			inj := inject.NewArm("a")
			inj.MoveThroughJointPositionsStreamedFunc = func(
				ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
			) error {
				for batch := range batches {
					points += len(batch)
				}
				responses <- arm.Response{}
				return tc.streamErr
			}
			supported, err := Supported(context.Background(), inj)
			test.That(t, supported, test.ShouldEqual, tc.supported)
			test.That(t, err, test.ShouldEqual, tc.err)
			test.That(t, points, test.ShouldEqual, 0)
		})
	}
}

func TestArmGroupSendsEachArmItsJoints(t *testing.T) {
	a, recA := newNamedFakeStreamingArm("a")
	b, recB := newNamedFakeStreamingArm("b")
	ctx := context.Background()
	g := newArmGroup(ctx, []armJoints{{arm: a, joints: 1}, {arm: b, joints: 2}}, diagnostics.New(0))

	test.That(t, g.send(ctx, []pvat{{
		positions:     []float64{1, 2, 3},
		velocities:    []float64{4, 5, 6},
		accelerations: []float64{7, 8, 9},
	}}), test.ShouldBeNil)
	test.That(t, g.close(), test.ShouldBeNil)

	pointA, pointB := recA.get()[0][0], recB.get()[0][0]
	test.That(t, pointA.Positions, test.ShouldResemble, []referenceframe.Input{1})
	test.That(t, pointA.Constraints.Velocities, test.ShouldResemble, []float64{4})
	test.That(t, pointA.Constraints.Accelerations, test.ShouldResemble, []float64{7})
	test.That(t, pointB.Positions, test.ShouldResemble, []referenceframe.Input{2, 3})
	test.That(t, pointB.Constraints.Velocities, test.ShouldResemble, []float64{5, 6})
	test.That(t, pointB.Constraints.Accelerations, test.ShouldResemble, []float64{8, 9})
}
