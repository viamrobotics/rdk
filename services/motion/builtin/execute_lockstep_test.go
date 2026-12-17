package builtin

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/testutils/inject"
)

type goToCall struct {
	name   string
	target []referenceframe.Input
}

// lockstepRecorder is a set of fake input-enabled components that log every GoToInputs call, in the
// order the calls start, and how many ran at once.
type lockstepRecorder struct {
	mu          sync.Mutex
	pos         map[string][]referenceframe.Input
	calls       []goToCall
	inFlight    int
	maxInFlight int
}

func newLockstepService(t *testing.T, start map[string][]referenceframe.Input) (*builtIn, *lockstepRecorder) {
	t.Helper()
	rec := &lockstepRecorder{pos: map[string][]referenceframe.Input{}}
	components := map[string]resource.Resource{}
	for name, inputs := range start {
		rec.pos[name] = inputs
		inj := inject.NewArm(name)
		inj.CurrentInputsFunc = func(ctx context.Context) ([]referenceframe.Input, error) {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			return rec.pos[name], nil
		}
		inj.GoToInputsFunc = func(ctx context.Context, steps ...[]referenceframe.Input) error {
			target := steps[len(steps)-1]
			rec.mu.Lock()
			rec.calls = append(rec.calls, goToCall{name: name, target: target})
			rec.inFlight++
			rec.maxInFlight = max(rec.maxInFlight, rec.inFlight)
			rec.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			rec.mu.Lock()
			rec.inFlight--
			rec.pos[name] = target
			rec.mu.Unlock()
			return nil
		}
		inj.KinematicsFunc = func(ctx context.Context) (referenceframe.Model, error) { return nil, nil }
		inj.MoveThroughJointPositionsStreamedFunc = func(
			ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
		) error {
			return grpc.UnimplementedError
		}
		inj.StopFunc = func(ctx context.Context, extra map[string]interface{}) error { return nil }
		components[name] = inj
	}
	return &builtIn{logger: logging.NewTestLogger(t), components: components}, rec
}

// moves returns the targets of name's calls that changed its position, in order.
func (rec *lockstepRecorder) moves(name string, from []referenceframe.Input) [][]referenceframe.Input {
	var out [][]referenceframe.Input
	for _, c := range rec.calls {
		if c.name != name {
			continue
		}
		if referenceframe.InputsLinfDistance(c.target, from) > 1e-9 {
			out = append(out, c.target)
		}
		from = c.target
	}
	return out
}

func TestExecuteMovesComponentsInLockstep(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, rec := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})

	// Both move in one step: the body 0.2 in its first input, the arm -0.1 in its second.
	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": {0.2, 0}, "arm": {0, -0.1}},
	}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)

	bodyMoves, armMoves := rec.moves("body", zero), rec.moves("arm", zero)
	test.That(t, len(bodyMoves), test.ShouldEqual, 4)
	test.That(t, len(armMoves), test.ShouldEqual, 4)
	for i := range 4 {
		f := float64(i+1) / 4
		test.That(t, bodyMoves[i][0], test.ShouldAlmostEqual, 0.2*f)
		test.That(t, armMoves[i][1], test.ShouldAlmostEqual, -0.1*f)
	}

	// The components ran at the same time, and neither ever got more than one sub-step ahead.
	test.That(t, rec.maxInFlight, test.ShouldEqual, 2)
	nBody, nArm := 0, 0
	last := map[string][]referenceframe.Input{"body": zero, "arm": zero}
	for _, c := range rec.calls {
		if referenceframe.InputsLinfDistance(c.target, last[c.name]) > 1e-9 {
			if c.name == "body" {
				nBody++
			} else {
				nArm++
			}
		}
		last[c.name] = c.target
		test.That(t, math.Abs(float64(nBody-nArm)), test.ShouldBeLessThanOrEqualTo, 1)
	}
}

func TestExecuteSendsASingleMovingComponentItsWholeMove(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, rec := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})

	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": zero, "arm": {0.5, 0.5}},
	}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)

	test.That(t, rec.moves("arm", zero), test.ShouldResemble, [][]referenceframe.Input{{0.5, 0.5}})
	test.That(t, rec.moves("body", zero), test.ShouldBeEmpty)
}

func TestExecuteTreatsDifferencesWithinEpsilonAsHoldingStill(t *testing.T) {
	armAt := []referenceframe.Input{0.7510296, -0.4410902, -0.3528706, -0.0411158, -1.6270344, -0.7482801}
	armGoal := []referenceframe.Input{0.75104, -0.441098, -0.352875, -0.040852, -1.627043, -0.748302} // 2.6e-4 rad off
	armPose := []referenceframe.Input{0.601, -0.199337, -0.220189, 0.157477, -1.237763, -0.614333}

	for _, tc := range []struct {
		name               string
		gantryFrom, gantry []referenceframe.Input
		armTo              []referenceframe.Input
		moving             string
	}{
		{"gantry travels", []referenceframe.Input{100}, []referenceframe.Input{900}, armGoal, "gantry"},
		{"arm travels", []referenceframe.Input{4099.998}, []referenceframe.Input{4100}, armPose, "arm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, rec := newLockstepService(t, map[string][]referenceframe.Input{"gantry": tc.gantryFrom, "arm": armAt})
			traj := motionplan.Trajectory{
				{"gantry": tc.gantryFrom, "arm": armAt},
				{"gantry": tc.gantry, "arm": tc.armTo},
			}
			test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)

			from := map[string][]referenceframe.Input{"gantry": tc.gantryFrom, "arm": armAt}
			test.That(t, rec.moves(tc.moving, from[tc.moving]), test.ShouldResemble, [][]referenceframe.Input{traj[1][tc.moving]})
			test.That(t, rec.maxInFlight, test.ShouldEqual, 1)
		})
	}
}

func TestExecuteFailsIfItCannotKeepToMoveOptions(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	opts := &arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 2}
	ms, rec := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})

	// These fake arms can't stream.
	for _, end := range []map[string][]referenceframe.Input{
		{"body": {0.2, 0}, "arm": {0.2, 0}},
		{"body": {0.2, 0}, "arm": zero},
	} {
		err := ms.execute(context.Background(), motionplan.Trajectory{{"body": zero, "arm": zero}, end}, math.MaxFloat64, opts)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "move_options")
		test.That(t, rec.calls, test.ShouldBeEmpty)
	}
}

func TestMoveRejectsBadMoveOptions(t *testing.T) {
	ms := &builtIn{logger: logging.NewTestLogger(t)}
	bad := map[string]interface{}{"max_speed": 30}
	_, err := ms.Move(context.Background(), motion.MoveReq{Extra: map[string]interface{}{motion.MoveOptionsKey: bad}})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "move_options")
	_, err = ms.DoCommand(context.Background(), map[string]interface{}{
		DoExecute: motionplan.Trajectory{}, motion.MoveOptionsKey: bad,
	})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "move_options")
}
