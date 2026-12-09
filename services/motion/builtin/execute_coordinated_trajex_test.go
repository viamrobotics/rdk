//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package builtin

import (
	"context"
	"math"
	"sync"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/testutils/inject"
)

func TestExecuteStreamsSeveralArmsAsOneTrajectory(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, rec := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero, "idle": zero})
	var mu sync.Mutex
	streamed := map[string][]arm.TrajectoryPoint{}
	for _, name := range []string{"body", "arm", "idle"} {
		ms.components[name].(*inject.Arm).MoveThroughJointPositionsStreamedFunc = func(
			ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
		) error {
			for batch := range batches {
				mu.Lock()
				streamed[name] = append(streamed[name], batch...)
				mu.Unlock()
			}
			return nil
		}
	}

	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero, "idle": zero},
		{"body": {0.2, 0}, "arm": {0, -0.1}, "idle": zero},
		{"body": {0.4, 0}, "arm": {0, -0.1}, "idle": zero},
	}
	limits := arm.MoveOptions{MaxVelRads: 10, MaxAccRads: 10}
	moveOptions := map[string]arm.MoveOptions{"body": limits, "arm": limits, "idle": limits}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, moveOptions), test.ShouldBeNil)

	test.That(t, rec.calls, test.ShouldBeEmpty)
	test.That(t, streamed["idle"], test.ShouldBeEmpty)
	body, armPoints := streamed["body"], streamed["arm"]
	test.That(t, len(body), test.ShouldBeGreaterThan, 2)
	test.That(t, len(armPoints), test.ShouldEqual, len(body))
	for i := range body {
		test.That(t, armPoints[i].Time, test.ShouldEqual, body[i].Time)
	}
	test.That(t, float64(body[len(body)-1].Positions[0]), test.ShouldAlmostEqual, 0.4, 1e-6)
	test.That(t, float64(armPoints[len(armPoints)-1].Positions[1]), test.ShouldAlmostEqual, -0.1, 1e-6)
}
