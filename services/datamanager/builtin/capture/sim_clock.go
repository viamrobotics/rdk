package capture

import (
	"context"
	"math"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/pkg/errors"
	goutils "go.viam.com/utils"

	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
)

// The DoCommands a clock source serves. A clock source is the simulator resource whose simulated
// time capture runs on.
const (
	// SimCommandKey is the key of a command's name.
	SimCommandKey = "command"
	// PauseAtSimTimeCommand has the clock source run until its simulated time reaches the
	// SimTimeKey of the command, pause there, and then answer. A time it has already reached
	// pauses it where it is. It stays paused until the next command. A new command replaces
	// one it has not finished. If its simulated time went backwards since the last command, or
	// does on the way, it answers at once. Were it to run on to the time asked for, the start
	// of a restarted simulation would go uncaptured.
	PauseAtSimTimeCommand = "pause_at_sim_time"
	// ResumeSimTimeCommand has the clock source run on, with no time to pause at.
	ResumeSimTimeCommand = "resume_sim_time"
	// SimTimeKey is a simulated time in seconds. The answer to PauseAtSimTimeCommand has the
	// clock source's time as it answers.
	SimTimeKey = "sim_time_s"
	// PausedKey is in the answer to PauseAtSimTimeCommand: whether the clock source is paused.
	// It is false when the clock source gave up waiting to reach the time, which it still
	// pauses at.
	PausedKey = "paused"
)

const (
	// simTimeTolerance is how far from the time asked for a clock source may pause and still
	// have its readings stamped with exactly that time, and how far apart reading times may be
	// and still be of one instant. It absorbs the floating point error of a clock that sums
	// physics steps, and is far below any physics step.
	simTimeTolerance = time.Microsecond
	// simClockRetryInterval is the wait before asking again a clock source that failed or did
	// not pause, so one that answers without waiting is not asked in a tight loop.
	simClockRetryInterval = 100 * time.Millisecond
	// simClockReleaseTimeout bounds how long a clock that stops following its source waits for
	// readings in flight, and then for the source to take the resume command.
	simClockReleaseTimeout = 5 * time.Second
	// simClockMarkReserve is how far past its latest timestamp a clock sets its mark, so that
	// it saves the mark once per this much of its timeline and not once per reading. A clock
	// that stops gives back the part it did not use. One that does not get to, as when
	// viam-server is killed, has the clock started after it skip that part.
	simClockMarkReserve = time.Minute
	// unscheduled is the next reading time of a ticker that has none yet.
	unscheduled = time.Duration(-1)
)

// simClock runs collectors on the simulated time of a clock source. atRate gives each collector
// its data.CaptureClock.
//
// A collector's readings are due at every whole number of periods of its rate in simulated
// time. For each such time the clock has the source run to it and pause, delivers the time to
// every ticker due then, and waits for their readings before sending the source on to the next
// one. A reading is therefore of the instant it is stamped with, and readings due together are
// of one instant.
//
// Timestamps are simulated time laid on a timeline that starts at the wall clock's time when
// the source first reports its own. The timeline does not go backwards, even when the
// simulation restarts. Nor does a clock started later go back over it, however this one
// stopped: a clock keeps its timestamps before a mark it has saved to a file, and starts its
// timeline no earlier than the mark it finds there.
type simClock struct {
	clk    clock.Clock
	logger logging.Logger

	// follower paces source. Both are nil while the clock follows nothing. markPath is the
	// file the mark is saved to, and markSaved whether it holds mark. They are only touched by
	// follow, which is not safe for concurrent use, and by the follower.
	follower  *goutils.StoppableWorkers
	source    resource.Resource
	markPath  string
	markSaved bool

	mu sync.Mutex
	// simTime is the latest simulated time the source reported, and epoch the timestamp of
	// simulated time zero, which is the zero time until the source first reports.
	simTime time.Duration
	epoch   time.Time
	// mark is later than every timestamp of this clock, and of the clocks whose mark it read.
	mark    time.Time
	tickers map[*simTicker]struct{}
	// inFlight is the number of delivered times whose readings are not done.
	inFlight int
	// changed is signaled when inFlight drops to zero and when a ticker is added.
	changed chan struct{}
	// interruptStep, while the source is running to the next reading time, cancels that
	// command so a ticker added meanwhile is scheduled from where the source is now.
	interruptStep context.CancelFunc
}

func newSimClock(clk clock.Clock, logger logging.Logger) *simClock {
	return &simClock{
		clk:     clk,
		logger:  logger,
		tickers: map[*simTicker]struct{}{},
		changed: make(chan struct{}, 1),
	}
}

// simTicker is one collector's schedule on a simClock. next and inFlight are guarded by
// clock.mu.
type simTicker struct {
	clock *simClock
	// hz is the readings per simulated second.
	hz float64
	c  chan time.Time
	// next is the simulated time of the next reading, or unscheduled.
	next time.Duration
	// inFlight is whether the reading for the last time delivered is not done.
	inFlight bool
}

// simClockRate is the data.CaptureClock of a collector that captures hz times per simulated
// second.
type simClockRate struct {
	clock *simClock
	hz    float64
}

// NewTicker implements data.CaptureClock.
func (r simClockRate) NewTicker() data.CaptureTicker { return r.clock.newTicker(r.hz) }

// atRate returns the data.CaptureClock of a collector configured to capture hz times per
// simulated second.
func (s *simClock) atRate(hz float32) data.CaptureClock {
	// The rate as it was configured: 0.1, and not the float32 nearest it, whose readings
	// would drift off those of the rates they are due together with. What FormatFloat
	// writes always parses.
	configured, _ := strconv.ParseFloat(strconv.FormatFloat(float64(hz), 'g', -1, 32), 64) //nolint:errcheck
	return simClockRate{s, configured}
}

func (s *simClock) newTicker(hz float64) data.CaptureTicker {
	t := &simTicker{clock: s, hz: hz, c: make(chan time.Time, 1), next: unscheduled}
	s.mu.Lock()
	s.tickers[t] = struct{}{}
	interruptStep := s.interruptStep
	s.mu.Unlock()
	if interruptStep != nil {
		interruptStep()
	}
	s.signalChanged()
	return t
}

func (t *simTicker) C() <-chan time.Time { return t.c }

func (t *simTicker) Done() { t.clock.settle(t, false) }

func (t *simTicker) Stop() { t.clock.settle(t, true) }

// readingTime returns the simulated time of the ticker's k-th reading. It is counted from the
// rate and not added up from an interval: 30 Hz has no interval in whole nanoseconds, and its
// readings would drift off those of 10 Hz that they are due together with.
func (t *simTicker) readingTime(k int64) time.Duration {
	return time.Duration(math.Round(float64(k) * float64(time.Second) / t.hz))
}

// firstAfter returns the time of the ticker's first reading after simTime.
func (t *simTicker) firstAfter(simTime time.Duration) time.Duration {
	k := int64(simTime.Seconds() * t.hz)
	for t.readingTime(k) > simTime {
		k--
	}
	for t.readingTime(k) <= simTime {
		k++
	}
	return t.readingTime(k)
}

func (s *simClock) settle(t *simTicker, stop bool) {
	s.mu.Lock()
	if stop {
		delete(s.tickers, t)
	}
	if t.inFlight {
		t.inFlight = false
		s.inFlight--
	}
	idle := s.inFlight == 0
	s.mu.Unlock()
	if idle {
		s.signalChanged()
	}
}

func (s *simClock) signalChanged() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// follow has the clock pace source in place of any source it followed before, and lets that
// one run on. It saves its mark to markPath. A nil source stops the clock. Tickers and the
// timeline carry over.
func (s *simClock) follow(source resource.Resource, markPath string) {
	if source == s.source && markPath == s.markPath {
		return
	}
	if s.follower != nil {
		s.follower.Stop()
		s.follower = nil
		s.tightenMark()
	}
	s.source, s.markPath = source, markPath
	if source == nil {
		return
	}

	saved := s.readMark()
	s.mu.Lock()
	// A later mark the clock already has, from another file, is saved to this one before the
	// clock gives out another timestamp.
	s.markSaved = !saved.Before(s.mark)
	if s.markSaved {
		s.mark = saved
	}
	s.mu.Unlock()
	s.follower = goutils.NewBackgroundStoppableWorkers(func(ctx context.Context) { s.run(ctx, source) })
}

// tightenMark saves a mark just past the clock's latest timestamp, in place of one that
// reserves timeline the clock has not used. A clock started later then carries on from there.
func (s *simClock) tightenMark() {
	s.mu.Lock()
	mark := s.epoch.Add(s.simTime).Add(time.Nanosecond)
	tighter := !s.epoch.IsZero() && mark.Before(s.mark)
	s.mu.Unlock()
	if !tighter {
		return
	}
	// A mark that does not save leaves the one saved before, which holds as well.
	if err := writeFileAtomic(s.markPath, []byte(mark.UTC().Format(time.RFC3339Nano))); err != nil {
		return
	}
	s.mu.Lock()
	s.mark = mark
	s.mu.Unlock()
	s.markSaved = true
}

// readMark returns the mark saved at markPath, or the zero time if there is none.
func (s *simClock) readMark() time.Time {
	saved, err := os.ReadFile(s.markPath)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}
	}
	var mark time.Time
	if err == nil {
		mark, err = time.Parse(time.RFC3339Nano, string(saved))
	}
	if err != nil {
		s.logger.Warnw("could not read how far earlier capture timestamps reached; new ones may repeat them",
			"path", s.markPath, "error", err)
	}
	return mark
}

// now returns the latest time on the timeline: the timestamp of the simulated time the source
// last reported, which is that of the latest readings. It does not move while nothing is
// capturing, as the source then runs on unobserved. Until the source first reports, it is the
// earliest time the timeline can start at.
func (s *simClock) now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch.IsZero() {
		return s.startLocked()
	}
	return s.epoch.Add(s.simTime)
}

// startLocked returns where a timeline that started now would start: at the wall clock's time,
// or at the mark if earlier timestamps ran ahead of the wall clock.
func (s *simClock) startLocked() time.Time {
	if now := s.clk.Now(); now.After(s.mark) {
		return now
	}
	return s.mark
}

func (s *simClock) run(ctx context.Context, source resource.Resource) {
	// held is whether source may be paused for this clock: it was told to pause and has not
	// been told to resume since.
	held := false
	// synced is whether the clock knows where source is: paused where it last answered from,
	// or running to the time last asked for.
	synced := false
	// pauseFailing and resumeFailing are whether source is not taking that command, and unsaved
	// whether the mark is not saving. Each is warned of once.
	pauseFailing, resumeFailing, unsaved := false, false, false
	defer func() {
		if held {
			s.release(source)
		}
	}()

	for {
		if !s.awaitReadings(ctx) {
			return
		}

		s.mu.Lock()
		if len(s.tickers) == 0 {
			s.mu.Unlock()
			var retry <-chan time.Time
			if held {
				err := resume(ctx, source)
				held, synced = err != nil, false
				if held {
					// The source stays paused with nothing capturing until it takes the command.
					retry = time.After(simClockRetryInterval)
					if !resumeFailing && ctx.Err() == nil {
						s.logger.Warnw("clock source did not take the command to resume; its simulation stays paused until it does",
							"clock_source", source.Name(), "error", err)
					}
					resumeFailing = true
				} else {
					pauseFailing, resumeFailing = false, false
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-s.changed:
			case <-retry:
			}
			continue
		}
		// Without a time to step to, the clock pauses source where it is to learn its time.
		// Simulated time zero is a time every source has reached.
		step := synced && s.allScheduledLocked()
		var target time.Duration
		pauseCtx, cancelPause := context.WithCancel(ctx)
		if step {
			target = s.nextDueLocked()
			s.interruptStep = cancelPause
		}
		s.mu.Unlock()

		held = true
		simTime, paused, err := pauseAt(pauseCtx, source, target)
		interrupted := pauseCtx.Err() != nil
		s.mu.Lock()
		s.interruptStep = nil
		s.mu.Unlock()
		cancelPause()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			synced = false
			if interrupted {
				continue
			}
			if !pauseFailing {
				s.logger.Warnw("clock source did not take the command to pause; capture waits until it does",
					"clock_source", source.Name(), "error", err)
			}
			pauseFailing = true
			if !goutils.SelectContextOrWait(ctx, simClockRetryInterval) {
				return
			}
			continue
		}
		pauseFailing, resumeFailing = false, false

		// A source that reports itself paused short of the time asked for was paused by
		// something else. Its readings wait until it gets there.
		arrived := paused && simTime >= target-simTimeTolerance
		if step && arrived && simTime <= target+simTimeTolerance {
			// Readings are stamped with exactly the time asked for. A source whose physics
			// steps do not land on it pauses further past it, and its readings are stamped
			// with where it really is.
			simTime = target
		}
		restarted, err := s.observe(simTime)
		if err != nil {
			if !unsaved {
				s.logger.Warnw("could not save how far capture timestamps reach; capture waits until it can",
					"path", s.markPath, "error", err)
			}
			unsaved = true
			if !goutils.SelectContextOrWait(ctx, simClockRetryInterval) {
				return
			}
			continue
		}
		unsaved = false

		s.mu.Lock()
		if restarted {
			// Every reading time is of the run that ended.
			for t := range s.tickers {
				t.next = unscheduled
			}
		}
		switch {
		case !arrived:
		case step && !restarted:
			s.deliverLocked(simTime)
		default:
			s.scheduleLocked(simTime)
			synced = true
		}
		s.mu.Unlock()

		// A restart is followed up at once: the new run goes uncaptured until the clock has
		// the source pause again.
		if !arrived && !restarted && !goutils.SelectContextOrWait(ctx, simClockRetryInterval) {
			return
		}
	}
}

// awaitReadings waits for the readings of every delivered time to be done. It returns false
// if ctx ended first.
func (s *simClock) awaitReadings(ctx context.Context) bool {
	for {
		s.mu.Lock()
		inFlight := s.inFlight
		s.mu.Unlock()
		if inFlight == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-s.changed:
		}
	}
}

// observe moves the timeline to the simulated time source reported. It returns true if that
// time went backwards, which is a simulation that restarted: the timeline then carries on
// from where it was, so no timestamp repeats. The timeline only moves once a mark past where
// it moves to is saved, and observe fails if that could not be.
func (s *simClock) observe(simTime time.Duration) (bool, error) {
	s.mu.Lock()
	epoch, mark, last := s.epoch, s.mark, s.simTime
	first, restarted := epoch.IsZero(), false
	switch {
	case first:
		epoch = s.startLocked().Add(-simTime)
	case simTime < last-simTimeTolerance:
		epoch = epoch.Add(last - simTime)
		restarted = true
	default:
		simTime = max(last, simTime)
	}
	s.mu.Unlock()

	saved := s.markSaved
	if at := epoch.Add(simTime); !at.Before(mark) {
		mark, saved = at.Add(simClockMarkReserve), false
	}
	if !saved {
		if err := writeFileAtomic(s.markPath, []byte(mark.UTC().Format(time.RFC3339Nano))); err != nil {
			return false, err
		}
		s.markSaved = true
	}

	s.mu.Lock()
	s.epoch, s.simTime, s.mark = epoch, simTime, mark
	s.mu.Unlock()
	switch {
	case first:
		s.logger.Infow("capture is running on the clock source's simulated time",
			"sim_time_s", simTime.Seconds(), "timestamp", epoch.Add(simTime))
	case restarted:
		s.logger.Infow("clock source's simulated time went backwards; capture timestamps carry on from where they were",
			"from_sim_time_s", last.Seconds(), "to_sim_time_s", simTime.Seconds())
	}
	return restarted, nil
}

func (s *simClock) allScheduledLocked() bool {
	for t := range s.tickers {
		if t.next == unscheduled {
			return false
		}
	}
	return true
}

// scheduleLocked gives every ticker with no reading time at or after simTime, where the
// source is paused, its first reading time after it. A reading due at simTime itself stays
// due, as the source is still there to be read. A new ticker's first reading is more than
// simTimeTolerance after it: a source that reports itself just short of the time it was asked
// for would otherwise have that instant read twice.
func (s *simClock) scheduleLocked(simTime time.Duration) {
	for t := range s.tickers {
		if t.next == unscheduled || t.next < simTime-simTimeTolerance {
			t.next = t.firstAfter(simTime + simTimeTolerance)
		}
	}
}

// nextDueLocked returns the earliest simulated time a reading is due. Every ticker must be
// scheduled, and there must be one.
func (s *simClock) nextDueLocked() time.Duration {
	due := time.Duration(math.MaxInt64)
	for t := range s.tickers {
		due = min(due, t.next)
	}
	return due
}

// deliverLocked gives every ticker due by pausedAt, the simulated time source is paused at,
// the timestamp of that time. A reading due within simTimeTolerance after pausedAt is due too:
// the source would not move for it, and the instant would be read twice.
func (s *simClock) deliverLocked(pausedAt time.Duration) {
	at := s.epoch.Add(pausedAt)
	for t := range s.tickers {
		if t.next == unscheduled || t.next > pausedAt+simTimeTolerance {
			continue
		}
		t.next = t.firstAfter(pausedAt + simTimeTolerance)
		t.inFlight = true
		s.inFlight++
		// Never blocks: a time is only delivered once the reading for the one before is done.
		t.c <- at
	}
}

// resume lets source run on.
func resume(ctx context.Context, source resource.Resource) error {
	_, err := source.DoCommand(ctx, map[string]interface{}{SimCommandKey: ResumeSimTimeCommand})
	return err
}

// release lets source run on once the readings in flight are done, as they are of the instant
// it is paused at. The resume has its own deadline so readings that outlast theirs cannot use
// it up.
func (s *simClock) release(source resource.Resource) {
	ctx, cancel := context.WithTimeout(context.Background(), simClockReleaseTimeout)
	s.awaitReadings(ctx)
	cancel()

	ctx, cancel = context.WithTimeout(context.Background(), simClockReleaseTimeout)
	defer cancel()
	if err := resume(ctx, source); err != nil {
		s.logger.Warnw("clock source did not take the command to resume; its simulation may stay paused",
			"clock_source", source.Name(), "error", err)
	}
}

// pauseAt sends source the PauseAtSimTimeCommand for target and returns the simulated time it
// answered with and whether it is paused.
func pauseAt(ctx context.Context, source resource.Resource, target time.Duration) (time.Duration, bool, error) {
	resp, err := source.DoCommand(ctx, map[string]interface{}{
		SimCommandKey: PauseAtSimTimeCommand,
		SimTimeKey:    target.Seconds(),
	})
	if err != nil {
		return 0, false, err
	}
	seconds, ok := resp[SimTimeKey].(float64)
	// The bounds also reject NaN, and a time too large for a time.Duration.
	if !ok || !(seconds >= 0 && seconds < float64(math.MaxInt64)/float64(time.Second)) {
		return 0, false, errors.Errorf("answer to %s has no valid %s: %v", PauseAtSimTimeCommand, SimTimeKey, resp[SimTimeKey])
	}
	paused, _ := resp[PausedKey].(bool)
	return time.Duration(math.Round(seconds * float64(time.Second))), paused, nil
}
