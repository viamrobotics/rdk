package capture

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"go.viam.com/test"
	"go.viam.com/utils/testutils"

	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
)

// fakeSim is a clock source whose simulated time moves only when a pause command or the test
// moves it.
type fakeSim struct {
	*fakeResource

	mu sync.Mutex
	// now is the simulated time. A pause command runs it to the first whole physicsStep at or
	// after the time asked for.
	now         time.Duration
	physicsStep time.Duration
	paused      bool
	// reportSkew is added to the time the sim answers with, as floating point error is.
	reportSkew time.Duration
	// resumes counts the resume commands.
	resumes int
	// resuming, when set, makes the next resume command send here and then never reach the
	// sim: it fails once its context ends.
	resuming chan struct{}
	// failNext fails the next pause command, and abortNext has the next one answer that it
	// did not pause. failResume fails the next resume command. failAll fails every command
	// while it is set.
	failNext   error
	abortNext  bool
	failResume error
	failAll    error

	// waiting, when set, makes a pause command for a time not yet reached send that time here
	// and then wait to be told on arrive that the sim got there.
	waiting chan time.Duration
	arrive  chan struct{}
}

func newFakeSim(now time.Duration) *fakeSim {
	return &fakeSim{fakeResource: newFakeRes("world"), now: now, physicsStep: time.Millisecond}
}

func (s *fakeSim) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	// As over gRPC, a command whose context has ended never reaches the sim.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failAll != nil {
		return nil, s.failAll
	}
	if cmd[SimCommandKey] == ResumeSimTimeCommand {
		if s.resuming != nil {
			resuming := s.resuming
			s.resuming = nil
			s.mu.Unlock()
			resuming <- struct{}{}
			<-ctx.Done()
			s.mu.Lock()
			return nil, ctx.Err()
		}
		if s.failResume != nil {
			err := s.failResume
			s.failResume = nil
			return nil, err
		}
		s.paused = false
		s.resumes++
		return map[string]interface{}{}, nil
	}

	if s.failNext != nil {
		err := s.failNext
		s.failNext = nil
		return nil, err
	}
	if s.abortNext {
		s.abortNext = false
		s.paused = false
		return map[string]interface{}{SimTimeKey: s.now.Seconds(), PausedKey: false}, nil
	}

	target := time.Duration(math.Round(cmd[SimTimeKey].(float64) * float64(time.Second)))
	if s.now < target {
		s.paused = false
		if s.waiting != nil {
			s.mu.Unlock()
			err := s.awaitArrival(ctx, target)
			s.mu.Lock()
			if err != nil {
				return nil, err
			}
		}
		s.now = target
		if past := target % s.physicsStep; past != 0 {
			s.now += s.physicsStep - past
		}
	}
	s.paused = true
	return map[string]interface{}{SimTimeKey: (s.now + s.reportSkew).Seconds(), PausedKey: true}, nil
}

func (s *fakeSim) awaitArrival(ctx context.Context, target time.Duration) error {
	select {
	case s.waiting <- target:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.arrive:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *fakeSim) state() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now, s.paused
}

var simClockTestStart = time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

// newTestSimClock returns a clock following sim, whose timeline starts at simClockTestStart
// when the sim first reports its time.
func newTestSimClock(t *testing.T, sim *fakeSim) *simClock {
	t.Helper()
	return newTestSimClockIn(t, sim, t.TempDir())
}

// newTestSimClockIn returns a clock following sim that keeps its state in captureDir, as a
// clock started by a viam-server with that capture directory does. Its wall clock stands still
// at simClockTestStart.
func newTestSimClockIn(t *testing.T, sim *fakeSim, captureDir string) *simClock {
	t.Helper()
	wallClock := clock.NewMock()
	wallClock.Set(simClockTestStart)
	clk := newSimClock(wallClock, logging.NewTestLogger(t))
	clk.follow(sim, filepath.Join(captureDir, data.CaptureClockStateFile))
	t.Cleanup(func() { clk.follow(nil, "") })
	return clk
}

// newTestTicker returns a ticker that is stopped before its clock is, as a collector's is.
func newTestTicker(t *testing.T, clk *simClock, interval time.Duration) data.CaptureTicker {
	t.Helper()
	ticker := clk.newTicker(float64(time.Second) / float64(interval))
	t.Cleanup(ticker.Stop)
	return ticker
}

// newTestTickerAtHz returns the ticker of a collector configured to capture at hz.
func newTestTickerAtHz(t *testing.T, clk *simClock, hz float32) data.CaptureTicker {
	t.Helper()
	ticker := clk.atRate(hz).NewTicker()
	t.Cleanup(ticker.Stop)
	return ticker
}

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting to receive")
		panic("unreachable")
	}
}

func TestSimClock(t *testing.T) {
	t.Run("readings are due at multiples of their interval, of an instant the sim is paused at", func(t *testing.T) {
		started := 3210 * time.Millisecond
		sim := newFakeSim(started)
		clk := newTestSimClock(t, sim)
		fast := newTestTicker(t, clk, 50*time.Millisecond)
		slow := newTestTicker(t, clk, 100*time.Millisecond)

		for simTime := 3250 * time.Millisecond; simTime <= 4*time.Second; simTime += 50 * time.Millisecond {
			at := receive(t, fast.C())
			test.That(t, at, test.ShouldEqual, simClockTestStart.Add(simTime-started))
			if simTime%(100*time.Millisecond) == 0 {
				test.That(t, receive(t, slow.C()), test.ShouldEqual, at)
				slow.Done()
			}
			// The sim stays where it is until every reading of the instant is done.
			now, paused := sim.state()
			test.That(t, now, test.ShouldEqual, simTime)
			test.That(t, paused, test.ShouldBeTrue)
			fast.Done()
		}
	})

	t.Run("readings are stamped with where the sim paused when its steps miss the time asked for", func(t *testing.T) {
		sim := newFakeSim(0)
		sim.physicsStep = 30 * time.Millisecond
		ticker := newTestTicker(t, newTestSimClock(t, sim), 50*time.Millisecond)

		for _, simTimeMs := range []int{60, 120, 150, 210, 270, 300} {
			simTime := time.Duration(simTimeMs) * time.Millisecond
			test.That(t, receive(t, ticker.C()), test.ShouldEqual, simClockTestStart.Add(simTime))
			ticker.Done()
		}
	})

	for _, tc := range []struct {
		fastHz, slowHz float32
		together       time.Duration
	}{
		{fastHz: 30, slowHz: 10, together: 100 * time.Millisecond},
		{fastHz: 0.5, slowHz: 0.1, together: 10 * time.Second},
	} {
		t.Run(fmt.Sprintf("readings at %v Hz and %v Hz that are due together are of one instant", tc.fastHz, tc.slowHz), func(t *testing.T) {
			// Far enough in that readings a whole number of nanoseconds apart, or at the
			// float32 nearest their rate, would have drifted off each other.
			clk := newTestSimClock(t, newFakeSim(1000*time.Second))
			fast := newTestTickerAtHz(t, clk, tc.fastHz)
			slow := newTestTickerAtHz(t, clk, tc.slowHz)

			together := simClockTestStart.Add(tc.together)
			at := receive(t, fast.C())
			for at.Before(together) {
				fast.Done()
				at = receive(t, fast.C())
			}
			test.That(t, at, test.ShouldEqual, together)
			test.That(t, receive(t, slow.C()), test.ShouldEqual, together)
		})
	}

	for _, skew := range []time.Duration{300 * time.Nanosecond, -300 * time.Nanosecond} {
		t.Run("floating point error in the sim's time does not reach timestamps: "+skew.String(), func(t *testing.T) {
			sim := newFakeSim(time.Second)
			sim.reportSkew = skew
			ticker := newTestTicker(t, newTestSimClock(t, sim), 50*time.Millisecond)

			last := receive(t, ticker.C())
			ticker.Done()
			for range 3 {
				at := receive(t, ticker.C())
				test.That(t, at.Sub(last), test.ShouldEqual, 50*time.Millisecond)
				last = at
				ticker.Done()
			}
		})
	}

	t.Run("timestamps carry on when the sim restarts or fails", func(t *testing.T) {
		sim := newFakeSim(5 * time.Second)
		ticker := newTestTicker(t, newTestSimClock(t, sim), 50*time.Millisecond)
		last := receive(t, ticker.C())

		for _, disrupt := range []func(){
			func() { sim.now, sim.abortNext = 0, true },
			func() { sim.failNext = errors.New("sim is down") },
		} {
			sim.mu.Lock()
			disrupt()
			sim.mu.Unlock()
			ticker.Done()

			at := receive(t, ticker.C())
			test.That(t, at.Sub(last), test.ShouldEqual, 50*time.Millisecond)
			last = at
		}
		now, _ := sim.state()
		test.That(t, now, test.ShouldEqual, 100*time.Millisecond)
	})

	t.Run("a ticker added while the sim runs to a later time is scheduled from where the sim is", func(t *testing.T) {
		sim := newFakeSim(0)
		sim.waiting, sim.arrive = make(chan time.Duration), make(chan struct{})
		clk := newTestSimClock(t, sim)

		newTestTicker(t, clk, 10*time.Second)
		test.That(t, receive(t, sim.waiting), test.ShouldEqual, 10*time.Second)

		sim.mu.Lock()
		sim.now = 3210 * time.Millisecond
		sim.mu.Unlock()
		fast := newTestTicker(t, clk, 50*time.Millisecond)
		test.That(t, receive(t, sim.waiting), test.ShouldEqual, 3250*time.Millisecond)
		sim.arrive <- struct{}{}
		test.That(t, receive(t, fast.C()), test.ShouldEqual, simClockTestStart.Add(3250*time.Millisecond))
	})

	t.Run("a ticker added where the sim is paused for a reading does not read that instant again", func(t *testing.T) {
		sim := newFakeSim(time.Second)
		sim.reportSkew = -300 * time.Nanosecond
		clk := newTestSimClock(t, sim)
		replaced := newTestTicker(t, clk, 50*time.Millisecond)
		last := receive(t, replaced.C())

		// As when capture control rebuilds a collector: the new one starts before the old one
		// stops.
		ticker := newTestTicker(t, clk, 50*time.Millisecond)
		replaced.Stop()
		test.That(t, receive(t, ticker.C()).Sub(last), test.ShouldEqual, 50*time.Millisecond)
	})

	t.Run("the sim is told to run on once nothing is capturing", func(t *testing.T) {
		sim := newFakeSim(0)
		clk := newTestSimClock(t, sim)
		ticker := newTestTicker(t, clk, 50*time.Millisecond)
		receive(t, ticker.C())
		ticker.Stop()
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			_, paused := sim.state()
			test.That(tb, paused, test.ShouldBeFalse)
		})
	})

	t.Run("the sim is told to run on when the clock stops following it", func(t *testing.T) {
		sim := newFakeSim(0)
		sim.waiting, sim.arrive = make(chan time.Duration), make(chan struct{})
		clk := newTestSimClock(t, sim)
		newTestTicker(t, clk, 50*time.Millisecond)
		receive(t, sim.waiting)

		clk.follow(nil, "")
		sim.mu.Lock()
		defer sim.mu.Unlock()
		test.That(t, sim.resumes, test.ShouldEqual, 1)
	})

	t.Run("the sim is told to run on again when the clock stops before its resume command got through", func(t *testing.T) {
		sim := newFakeSim(0)
		resuming := make(chan struct{})
		sim.resuming = resuming
		clk := newTestSimClock(t, sim)
		ticker := newTestTicker(t, clk, 50*time.Millisecond)
		receive(t, ticker.C())
		ticker.Stop()
		receive(t, resuming)

		clk.follow(nil, "")
		_, paused := sim.state()
		test.That(t, paused, test.ShouldBeFalse)
	})

	t.Run("a resume command that fails is sent again", func(t *testing.T) {
		sim := newFakeSim(0)
		ticker := newTestTicker(t, newTestSimClock(t, sim), 50*time.Millisecond)
		receive(t, ticker.C())
		sim.mu.Lock()
		sim.failResume = errors.New("sim is busy")
		sim.mu.Unlock()
		ticker.Stop()
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			_, paused := sim.state()
			test.That(tb, paused, test.ShouldBeFalse)
		})
	})

	t.Run("failing to pause and failing to resume are each warned of, whichever is first", func(t *testing.T) {
		sim := newFakeSim(0)
		logger, logs := logging.NewObservedTestLogger(t)
		clk := newSimClock(clock.NewMock(), logger)
		clk.follow(sim, filepath.Join(t.TempDir(), data.CaptureClockStateFile))
		t.Cleanup(func() { clk.follow(nil, "") })
		setFailAll := func(err error) {
			sim.mu.Lock()
			defer sim.mu.Unlock()
			sim.failAll = err
		}
		waitForWarnings := func(command string, count int) {
			t.Helper()
			testutils.WaitForAssertion(t, func(tb testing.TB) {
				tb.Helper()
				test.That(tb, logs.FilterMessageSnippet("did not take the command to "+command).Len(), test.ShouldEqual, count)
			})
		}

		ticker := newTestTicker(t, clk, 50*time.Millisecond)
		receive(t, ticker.C())
		setFailAll(errors.New("sim is down"))
		ticker.Done()
		waitForWarnings("pause", 1)
		ticker.Stop()
		waitForWarnings("resume", 1)

		setFailAll(nil)
		ticker = newTestTicker(t, clk, 50*time.Millisecond)
		receive(t, ticker.C())
		setFailAll(errors.New("sim is down again"))
		ticker.Stop()
		waitForWarnings("resume", 2)
		newTestTicker(t, clk, 50*time.Millisecond)
		waitForWarnings("pause", 2)
	})

	t.Run("a clock started after another stopped carries on from its last timestamp", func(t *testing.T) {
		captureDir := t.TempDir()
		clk := newTestSimClockIn(t, newFakeSim(0), captureDir)
		ticker := newTestTicker(t, clk, time.Hour)
		last := receive(t, ticker.C())
		ticker.Stop()
		clk.follow(nil, "")

		ticker = newTestTicker(t, newTestSimClockIn(t, newFakeSim(0), captureDir), time.Hour)
		next := receive(t, ticker.C())
		test.That(t, next, test.ShouldHappenAfter, last)
		// Only a clock that did not get to stop leaves a stretch of its timeline unused.
		test.That(t, next.Sub(last), test.ShouldBeLessThan, time.Hour+time.Second)
	})

	t.Run("a clock started later carries on after the timestamps of the one before it", func(t *testing.T) {
		captureDir := t.TempDir()
		// The wall clock stands still, so the sim's time carries these timestamps ahead of it.
		// The last reading is never done, as when a viam-server is killed.
		ticker := newTestTicker(t, newTestSimClockIn(t, newFakeSim(0), captureDir), time.Hour)
		last := receive(t, ticker.C())
		for range 2 {
			ticker.Done()
			last = receive(t, ticker.C())
		}
		test.That(t, last, test.ShouldEqual, simClockTestStart.Add(3*time.Hour))

		ticker = newTestTicker(t, newTestSimClockIn(t, newFakeSim(0), captureDir), time.Hour)
		test.That(t, receive(t, ticker.C()), test.ShouldHappenAfter, last)
	})

	t.Run("no timestamp is given out until the clock can save how far its timestamps reach", func(t *testing.T) {
		// A file where the capture directory should be keeps the clock from saving anything.
		captureDir := filepath.Join(t.TempDir(), "capture")
		test.That(t, os.WriteFile(captureDir, nil, 0o600), test.ShouldBeNil)
		ticker := newTestTicker(t, newTestSimClockIn(t, newFakeSim(0), captureDir), 50*time.Millisecond)

		select {
		case at := <-ticker.C():
			t.Fatalf("got timestamp %s that a clock started later could repeat", at)
		case <-time.After(3 * simClockRetryInterval):
		}

		test.That(t, os.Remove(captureDir), test.ShouldBeNil)
		test.That(t, receive(t, ticker.C()), test.ShouldEqual, simClockTestStart.Add(50*time.Millisecond))
	})
}
