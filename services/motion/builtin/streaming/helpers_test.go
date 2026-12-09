package streaming

import (
	"context"
	"sync"
	"time"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/testutils/inject"
)

type fakeStreamRecorder struct {
	mu      sync.Mutex
	batches [][]arm.TrajectoryPoint
	stops   int
}

func (r *fakeStreamRecorder) get() [][]arm.TrajectoryPoint {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.batches
}

// stopCalls returns how many times the arm's Stop was called.
func (r *fakeStreamRecorder) stopCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stops
}

func newFakeStreamingArm() (*inject.Arm, *fakeStreamRecorder) {
	return newNamedFakeStreamingArm("test-arm")
}

func newNamedFakeStreamingArm(name string) (*inject.Arm, *fakeStreamRecorder) {
	rec := &fakeStreamRecorder{}
	inj := inject.NewArm(name)
	inj.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.stops++
		return nil
	}
	inj.MoveThroughJointPositionsStreamedFunc = func(
		ctx context.Context,
		batches <-chan []arm.TrajectoryPoint,
		responses chan<- arm.Response,
		extra map[string]interface{},
	) error {
		// Honor the interface contract: return only once the trajectory is done, not
		// when the input stream closes. Playback is simulated against a wall clock
		// anchored at the first batch; after the input stream closes, wait out
		// whatever trajectory time remains (or bail on ctx cancellation, like a real
		// driver interrupting a move).
		var started time.Time
		var lastPointTime time.Duration
		for batch := range batches {
			if started.IsZero() {
				started = time.Now()
			}
			rec.mu.Lock()
			rec.batches = append(rec.batches, batch)
			rec.mu.Unlock()
			if len(batch) > 0 {
				lastPointTime = batch[len(batch)-1].Time
			}
		}
		if started.IsZero() {
			return nil
		}
		remaining := lastPointTime - time.Since(started)
		if remaining <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(remaining):
			return nil
		}
	}
	return inj, rec
}
