package builtin

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.viam.com/test"
	goutils "go.viam.com/utils"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
)

// fakeSim answers the clock source commands like a simulator that reaches any time asked
// for at once and holds there.
type fakeSim struct {
	mu         sync.Mutex
	simSeconds float64
	waitedFor  []float64
	timeAsked  int
}

func (s *fakeSim) do(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if target, ok := cmd[waitForSimTimeCommand].(float64); ok {
		s.waitedFor = append(s.waitedFor, target)
		if target > s.simSeconds {
			s.simSeconds = target
		}
		return map[string]interface{}{simTimeSecondsKey: s.simSeconds, simTimeReachedKey: true}, nil
	}
	if _, ok := cmd[getSimTimeCommand]; ok {
		s.timeAsked++
		return map[string]interface{}{simTimeSecondsKey: s.simSeconds}, nil
	}
	return nil, errors.New("unexpected command")
}

func (s *fakeSim) lastWaitedFor() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waitedFor) == 0 {
		return -1
	}
	return s.waitedFor[len(s.waitedFor)-1]
}

func TestClockSource(t *testing.T) {
	logger := logging.NewTestLogger(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	follow := func(world resource.Resource, captureClock *data.SimCaptureClock) func() {
		follower := goutils.NewBackgroundStoppableWorkers(func(ctx context.Context) {
			followSimClock(ctx, world, captureClock, logger)
		})
		return follower.Stop
	}
	tick := func(t *testing.T, ticks <-chan time.Time) time.Time {
		t.Helper()
		select {
		case at := <-ticks:
			return at
		case <-time.After(5 * time.Second):
			t.Fatal("no tick")
			return time.Time{}
		}
	}

	t.Run("is resolved by name", func(t *testing.T) {
		world := inject.NewGenericComponent("sim-world")
		deps := resource.Dependencies{generic.Named("sim-world"): world}
		test.That(t, clockSourceFromDeps("sim-world", deps, logger), test.ShouldEqual, world)
		test.That(t, clockSourceFromDeps("missing", deps, logger), test.ShouldBeNil)
		test.That(t, clockSourceFromDeps("", deps, logger), test.ShouldBeNil)
	})

	t.Run("runs the simulator to each reading's time and holds it until the reading is done", func(t *testing.T) {
		sim := &fakeSim{simSeconds: 10}
		world := inject.NewGenericComponent("sim-world")
		world.DoFunc = sim.do
		captureClock := data.NewSimCaptureClock(start)
		ticks, done, stopTicker := captureClock.Ticker(50 * time.Millisecond)
		defer stopTicker()
		defer follow(world, captureClock)()

		for i := 1; i <= 3; i++ {
			mark := start.Add(time.Duration(i) * 50 * time.Millisecond)
			test.That(t, tick(t, ticks), test.ShouldEqual, mark)
			test.That(t, captureClock.Now(), test.ShouldEqual, mark)
			// The reading is not done, so the simulator must not be sent past it.
			time.Sleep(30 * time.Millisecond)
			test.That(t, sim.lastWaitedFor(), test.ShouldAlmostEqual, 10+float64(i)*0.05, 1e-9)
			done()
		}
	})

	t.Run("follows the simulator's time while nothing is waiting for a reading", func(t *testing.T) {
		sim := &fakeSim{simSeconds: 10}
		world := inject.NewGenericComponent("sim-world")
		world.DoFunc = sim.do
		captureClock := data.NewSimCaptureClock(start)
		defer follow(world, captureClock)()

		// The first answer is where the clock starts from; only later ones move it.
		testutils.WaitForAssertionWithSleep(t, 10*time.Millisecond, 500, func(tb testing.TB) {
			tb.Helper()
			sim.mu.Lock()
			defer sim.mu.Unlock()
			test.That(tb, sim.timeAsked, test.ShouldBeGreaterThan, 0)
		})
		sim.mu.Lock()
		sim.simSeconds = 12.5
		sim.mu.Unlock()
		testutils.WaitForAssertionWithSleep(t, 10*time.Millisecond, 500, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, captureClock.Now(), test.ShouldEqual, start.Add(2500*time.Millisecond))
		})
		test.That(t, sim.lastWaitedFor(), test.ShouldEqual, -1)
	})

	t.Run("holds the capture clock still while the simulator cannot be read", func(t *testing.T) {
		var asked sync.WaitGroup
		asked.Add(2)
		var once [2]sync.Once
		calls := 0
		broken := inject.NewGenericComponent("broken")
		broken.DoFunc = func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
			if calls < len(once) {
				once[calls].Do(asked.Done)
				calls++
			}
			return map[string]interface{}{simTimeSecondsKey: "not a number"}, nil
		}
		captureClock := data.NewSimCaptureClock(start)
		defer follow(broken, captureClock)()

		asked.Wait()
		test.That(t, captureClock.Now(), test.ShouldEqual, start)
	})
}
