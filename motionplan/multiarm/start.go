package multiarm

import (
	"context"
	"errors"
	"sync"
	"time"

	goutils "go.viam.com/utils"

	"go.viam.com/rdk/components/arm"
)

// StartAtExtraKey is the extra a driver may honor on MoveThroughJointPositionsStreamed to pin the
// trajectory's t=0 to a wall-clock time, in Unix microseconds. Releasing the calls together is not
// enough: each arm starts only after taking in its trajectory, which takes longer, and varies more
// between arms, the longer the trajectory. A driver that ignores it starts when its stream opens.
const StartAtExtraKey = "start_at_unix_us"

// unwindGrace is how long fire waits for the arm calls to return after cancelling them.
const unwindGrace = 2 * time.Second

// startLead is how far ahead fire sets the shared start: enough for every arm to take in its
// trajectory first (measured ~3.5 µs per point on a Fairino FR20).
func startLead(points int) time.Duration {
	return 20*time.Millisecond + time.Duration(points)*8*time.Microsecond
}

var (
	errNoOps            = errors.New("no arms to move")
	errFireTimeout      = errors.New("arms did not finish their trajectories in time")
	errAtLeastTwoPoints = errors.New("trajectory needs at least two points")
)

// streamer is the part of arm.Arm that plays a timed trajectory.
type streamer interface {
	MoveThroughJointPositionsStreamed(
		ctx context.Context,
		batches <-chan []arm.TrajectoryPoint,
		responses chan<- arm.Response,
		extra map[string]interface{},
	) error
}

type op struct {
	arm        streamer
	trajectory []arm.TrajectoryPoint
}

// fire releases every op at once with one shared start time, lead from now (startLead when zero),
// and returns when all finish, the first error, or a timeout. slack is how long past the last
// trajectory point to wait before calling an arm wedged.
func fire(ctx context.Context, ops []op, lead, slack time.Duration) error {
	if len(ops) == 0 {
		return errNoOps
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	points := 0
	for _, o := range ops {
		points = max(points, len(o.trajectory))
	}
	if lead <= 0 {
		lead = startLead(points)
	}
	startAt := time.Now().Add(lead)

	signal := make(chan struct{})
	var firstErr error
	var errOnce sync.Once
	setErr := func(e error) {
		errOnce.Do(func() { firstErr = e })
	}

	var wg sync.WaitGroup
	for _, o := range ops {
		wg.Add(1)
		goutils.PanicCapturingGo(func() {
			defer wg.Done()
			<-signal
			if err := stream(ctx, o.arm, o.trajectory, map[string]interface{}{StartAtExtraKey: startAt.UnixMicro()}); err != nil {
				setErr(err)
				cancel()
			}
		})
	}

	close(signal)

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		return firstErr
	case <-time.After(time.Until(startAt) + maxTrajectoryEnd(ops) + slack):
		cancel()
		select {
		case <-waitDone:
		case <-time.After(unwindGrace):
		}
		return errFireTimeout
	}
}

func maxTrajectoryEnd(ops []op) time.Duration {
	var end time.Duration
	for _, o := range ops {
		if n := len(o.trajectory); n > 0 {
			end = max(end, o.trajectory[n-1].Time)
		}
	}
	return end
}

// stream sends a whole timed trajectory to one arm as a single batch and waits for it to finish.
func stream(ctx context.Context, a streamer, traj []arm.TrajectoryPoint, extra map[string]interface{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(traj) < 2 {
		return errAtLeastTwoPoints
	}

	batches := make(chan []arm.TrajectoryPoint, 1)
	responses := make(chan arm.Response, 64)

	done := make(chan struct{})
	var callErr error
	go func() {
		callErr = a.MoveThroughJointPositionsStreamed(ctx, batches, responses, extra)
		close(done)
	}()

	drainDone := make(chan struct{})
	go func() {
		// Drain so the arm never blocks on an unread response.
		for range responses {
		}
		close(drainDone)
	}()

	batches <- traj
	close(batches)

	<-done
	close(responses)
	<-drainDone

	return callErr
}
