//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package builtin

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/testutils/inject"
)

// streamRecorder logs the points streamed to each arm.
type streamRecorder struct {
	mu     sync.Mutex
	points map[string][]arm.TrajectoryPoint
	stops  map[string]int
}

// addStreaming makes every one of the service's arms accept streams. If fail is an arm's name, that
// arm returns failErr after its first batch, and the others wait to be cancelled.
func addStreaming(ms *builtIn, fail string, failErr error) *streamRecorder {
	rec := &streamRecorder{points: map[string][]arm.TrajectoryPoint{}, stops: map[string]int{}}
	for name, c := range ms.components {
		inj := c.(*inject.Arm)
		inj.MoveThroughJointPositionsStreamedFunc = func(
			ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
		) error {
			got := false
			for batch := range batches {
				got = true
				rec.mu.Lock()
				rec.points[name] = append(rec.points[name], batch...)
				rec.mu.Unlock()
				if name == fail {
					return failErr
				}
				responses <- arm.Response{}
			}
			if got && fail != "" {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		inj.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			rec.stops[name]++
			return nil
		}
	}
	return rec
}

func TestExecuteStreamsArmsTogether(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, goTo := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero, "head": zero})
	rec := addStreaming(ms, "", nil)

	// A straight path in three pieces, so every point of it should be on the line arm[1] = -body[0]/2.
	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero, "head": zero},
		{"body": {0.1, 0}, "arm": {0, -0.05}, "head": zero},
		{"body": {0.2, 0}, "arm": {0, -0.1}, "head": zero},
		{"body": {0.6, 0}, "arm": {0, -0.3}, "head": zero},
	}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)

	test.That(t, goTo.calls, test.ShouldBeEmpty)
	test.That(t, rec.points["head"], test.ShouldBeEmpty)
	body, moved := rec.points["body"], rec.points["arm"]
	test.That(t, len(body), test.ShouldBeGreaterThan, 100)
	test.That(t, len(moved), test.ShouldEqual, len(body))
	for i := range body {
		test.That(t, moved[i].Time, test.ShouldEqual, body[i].Time)
		test.That(t, moved[i].Positions[1], test.ShouldAlmostEqual, -body[i].Positions[0]/2, 1e-6)
		if i == 0 {
			test.That(t, body[i].Time, test.ShouldEqual, 0)
			continue
		}
		test.That(t, body[i].Time, test.ShouldBeGreaterThan, body[i-1].Time)
		test.That(t, body[i].Positions[0]-body[i-1].Positions[0], test.ShouldBeLessThan, 0.01)
		// It only rests at the two ends.
		if i > 5 && i < len(body)-5 {
			test.That(t, body[i].Constraints.Velocities[0], test.ShouldBeGreaterThan, 0)
		}
	}
	end := len(body) - 1
	test.That(t, body[0].Positions[0], test.ShouldAlmostEqual, 0)
	test.That(t, body[end].Positions[0], test.ShouldAlmostEqual, 0.6, 1e-6)
	test.That(t, body[end].Constraints.Velocities[0], test.ShouldAlmostEqual, 0, 1e-3)
	test.That(t, rec.stops, test.ShouldBeEmpty)
}

func TestExecuteStreamedHoldsAnArmMissingFromAStep(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, _ := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
	rec := addStreaming(ms, "", nil)
	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": {0.2, 0}, "arm": {0.2, 0}},
		{"arm": {0.4, 0}},
	}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)
	body, moved := rec.points["body"], rec.points["arm"]
	test.That(t, body[len(body)-1].Positions[0], test.ShouldAlmostEqual, 0.2, 1e-6)
	test.That(t, moved[len(moved)-1].Positions[0], test.ShouldAlmostEqual, 0.4, 1e-6)
}

func TestExecuteStreamedStopsEveryArmOnError(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, goTo := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
	errBoom := errors.New("boom")
	rec := addStreaming(ms, "arm", errBoom)
	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": {0.6, 0}, "arm": {0.6, 0}},
	}
	err := ms.execute(context.Background(), traj, math.MaxFloat64, nil)
	test.That(t, errors.Is(err, errBoom), test.ShouldBeTrue)
	test.That(t, err.Error(), test.ShouldContainSubstring, "arm")
	test.That(t, rec.stops, test.ShouldResemble, map[string]int{"body": 1, "arm": 1})
	test.That(t, goTo.calls, test.ShouldBeEmpty)
}

func TestExecuteStepsIfOneArmCannotStream(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, goTo := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
	unimplemented := ms.components["arm"].(*inject.Arm).MoveThroughJointPositionsStreamedFunc
	rec := addStreaming(ms, "", nil)
	var tries atomic.Int32
	ms.components["arm"].(*inject.Arm).MoveThroughJointPositionsStreamedFunc = func(
		ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
	) error {
		tries.Add(1)
		return unimplemented(ctx, batches, responses, extra)
	}
	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": {0.2, 0}, "arm": {0.2, 0}},
	}
	test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)
	test.That(t, tries.Load(), test.ShouldEqual, 1)
	test.That(t, rec.points, test.ShouldBeEmpty) // the arm that can stream didn't move ahead
	test.That(t, len(goTo.moves("body", zero)), test.ShouldEqual, 4)
	test.That(t, len(goTo.moves("arm", zero)), test.ShouldEqual, 4)
}

func TestExecuteStreamedStopsWhenCancelled(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	ms, _ := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
	rec := addStreaming(ms, "nobody", nil) // both wait to be cancelled
	ctx, cancel := context.WithCancel(context.Background())
	for _, c := range ms.components {
		inj := c.(*inject.Arm)
		stream := inj.MoveThroughJointPositionsStreamedFunc
		inj.MoveThroughJointPositionsStreamedFunc = func(
			ctx context.Context, batches <-chan []arm.TrajectoryPoint, responses chan<- arm.Response, extra map[string]interface{},
		) error {
			relay := make(chan []arm.TrajectoryPoint)
			go func() {
				defer close(relay)
				for b := range batches {
					relay <- b
					cancel()
				}
			}()
			return stream(ctx, relay, responses, extra)
		}
	}
	defer cancel()
	traj := motionplan.Trajectory{
		{"body": zero, "arm": zero},
		{"body": {0.6, 0}, "arm": {0.6, 0}},
	}
	err := ms.execute(ctx, traj, math.MaxFloat64, nil)
	test.That(t, errors.Is(err, context.Canceled), test.ShouldBeTrue)
	test.That(t, rec.stops, test.ShouldResemble, map[string]int{"body": 1, "arm": 1})
}

func TestExecuteStreamedKeepsToMoveOptions(t *testing.T) {
	zero := []referenceframe.Input{0, 0}
	opts := &arm.MoveOptions{MaxVelRads: 1, MaxAccRads: 2}
	fastest := func(points []arm.TrajectoryPoint) (vel, acc float64) {
		for _, p := range points {
			vel = max(vel, math.Abs(p.Constraints.Velocities[0]))
			acc = max(acc, math.Abs(p.Constraints.Accelerations[0]))
		}
		return vel, acc
	}

	t.Run("several arms", func(t *testing.T) {
		ms, goTo := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
		rec := addStreaming(ms, "", nil)
		traj := motionplan.Trajectory{
			{"body": zero, "arm": zero},
			{"body": {1.5, 0}, "arm": {0.75, 0}},
		}
		test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, opts), test.ShouldBeNil)
		vel, acc := fastest(rec.points["body"])
		test.That(t, vel, test.ShouldAlmostEqual, 1, 0.02)
		test.That(t, acc, test.ShouldAlmostEqual, 2, 0.04)
		vel, _ = fastest(rec.points["arm"])
		test.That(t, vel, test.ShouldAlmostEqual, 0.5, 0.01)
		test.That(t, goTo.calls, test.ShouldBeEmpty)
	})

	t.Run("one arm", func(t *testing.T) {
		traj := motionplan.Trajectory{
			{"body": zero, "arm": zero},
			{"body": {1.5, 0}, "arm": zero},
		}
		ms, goTo := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
		rec := addStreaming(ms, "", nil)
		test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, nil), test.ShouldBeNil)
		test.That(t, rec.points, test.ShouldBeEmpty)
		test.That(t, goTo.calls, test.ShouldNotBeEmpty)

		ms, goTo = newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
		rec = addStreaming(ms, "", nil)
		test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, opts), test.ShouldBeNil)
		vel, _ := fastest(rec.points["body"])
		test.That(t, vel, test.ShouldAlmostEqual, 1, 0.02)
		test.That(t, rec.points["arm"], test.ShouldBeEmpty)
		test.That(t, goTo.calls, test.ShouldBeEmpty)
	})

	t.Run("only a speed", func(t *testing.T) {
		ms, _ := newLockstepService(t, map[string][]referenceframe.Input{"body": zero, "arm": zero})
		rec := addStreaming(ms, "", nil)
		traj := motionplan.Trajectory{
			{"body": zero, "arm": zero},
			{"body": {0.6, 0}, "arm": {0.6, 0}},
		}
		test.That(t, ms.execute(context.Background(), traj, math.MaxFloat64, &arm.MoveOptions{MaxVelRads: 0.1}), test.ShouldBeNil)
		vel, acc := fastest(rec.points["body"])
		test.That(t, vel, test.ShouldAlmostEqual, 0.1, 0.002)
		test.That(t, acc, test.ShouldAlmostEqual, 10*math.Pi/180, 0.005)
	})
}
