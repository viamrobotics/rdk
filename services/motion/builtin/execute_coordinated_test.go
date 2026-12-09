package builtin

import (
	"context"
	"math"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/utils"
)

func TestMoveOptionsFromExtra(t *testing.T) {
	got, err := moveOptionsFromExtra(map[string]interface{}{
		MoveOptionsKey: map[string]interface{}{
			"body": map[string]interface{}{"max_vel_degs_per_sec": 90.0, "max_acc_degs_per_sec2": 180.0},
			"arm":  map[string]interface{}{"max_vel_degs_per_sec_joints": []interface{}{45.0, 90.0}},
		},
	})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got["body"].MaxVelRads, test.ShouldAlmostEqual, utils.DegToRad(90))
	test.That(t, got["body"].MaxAccRads, test.ShouldAlmostEqual, utils.DegToRad(180))
	test.That(t, got["arm"].MaxVelRadsJoints, test.ShouldResemble, []float64{utils.DegToRad(45), utils.DegToRad(90)})

	got, err = moveOptionsFromExtra(map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, got, test.ShouldBeNil)

	_, err = moveOptionsFromExtra(map[string]interface{}{MoveOptionsKey: "fast"})
	test.That(t, err, test.ShouldNotBeNil)

	_, err = moveOptionsFromExtra(map[string]interface{}{
		MoveOptionsKey: map[string]interface{}{"arm": map[string]interface{}{"max_speed": 1.0}},
	})
	test.That(t, err, test.ShouldNotBeNil)
}

func TestExecuteFallsBackToLockstepWhenAnArmCannotStream(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, rec := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
	setStreamed := func(name string, err error) {
		ms.components[name].(*inject.Arm).MoveThroughJointPositionsStreamedFunc = func(
			ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
		) error {
			for range batches {
			}
			return err
		}
	}
	setStreamed("arm", nil)
	setStreamed("body", rdkgrpc.UnimplementedError)

	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": {0.2, 0}, "arm": {0, -0.1}},
	}
	limits := arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 1}
	moveOptions := map[string]arm.MoveOptions{"body": limits, "arm": limits}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, moveOptions), test.ShouldBeNil)

	test.That(t, rec.maxInFlight, test.ShouldEqual, 2)
	test.That(t, rec.moves("body", zero)[len(rec.moves("body", zero))-1], test.ShouldResemble, []referenceframe.Input{0.2, 0})
	test.That(t, rec.moves("arm", zero)[len(rec.moves("arm", zero))-1], test.ShouldResemble, []referenceframe.Input{0, -0.1})
}

func TestMovingComponents(t *testing.T) {
	traj := motionplan.Trajectory{
		{"a": {0}, "b": {0}, "c": {0}, "frame": {}},
		{"a": {0}, "b": {1}, "c": {0}, "frame": {}},
		{"a": {1}, "b": {1}, "c": {0}, "frame": {}},
	}
	test.That(t, movingComponents(traj), test.ShouldResemble, []string{"a", "b"})
	test.That(t, movingComponents(nil), test.ShouldBeNil)
}
