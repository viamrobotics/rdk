package data

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
)

// CaptureClock is what a collector ticks and timestamps from. It lets data capture follow a
// clock other than the wall clock, such as a simulator's.
type CaptureClock interface {
	Now() time.Time
	// After delivers the clock's time once d has passed on it.
	After(d time.Duration) <-chan time.Time
	// Ticker delivers the clock's time every d that passes on it until stop is called. Like
	// time.Ticker, it drops ticks for a slow receiver. The receiver calls done after acting
	// on each tick: a clock whose source is held still for a reading moves on only then.
	Ticker(d time.Duration) (ticks <-chan time.Time, done, stop func())
}

// clock.Clock cannot be the collector's interface: its Ticker is a concrete type that only
// a real ticker or the library's own mock can back.
type wallCaptureClock struct{ clock.Clock }

func (w wallCaptureClock) Ticker(d time.Duration) (<-chan time.Time, func(), func()) {
	t := w.Clock.Ticker(d)
	return t.C, func() {}, t.Stop
}

// SimCaptureClock is a CaptureClock that moves only when told a simulator's time. It starts
// at a wall-clock time and advances by the simulated seconds that pass. Its time never goes
// backwards: when the simulator's clock restarts (a world reset, a module restart) it carries
// on from where it was.
type SimCaptureClock struct {
	mu  sync.Mutex
	now time.Time
	// now was anchor when the simulator read anchorSim.
	anchor    time.Time
	anchorSim float64
	lastSim   float64
	started   bool
	waiters   map[*simClockWaiter]struct{}
	// unhandled counts ticks delivered to tickers and not yet reported done.
	unhandled int
	// handled is signaled whenever unhandled drops.
	handled chan struct{}
}

type simClockWaiter struct {
	ch   chan time.Time
	next time.Time
	// period is zero for After.
	period    time.Duration
	unhandled int
}

// NewSimCaptureClock returns a SimCaptureClock reading start until SetSimTime moves it.
func NewSimCaptureClock(start time.Time) *SimCaptureClock {
	return &SimCaptureClock{now: start, waiters: map[*simClockWaiter]struct{}{}, handled: make(chan struct{}, 1)}
}

// Now returns the clock's time.
func (c *SimCaptureClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After delivers the clock's time once d has passed on it.
func (c *SimCaptureClock) After(d time.Duration) <-chan time.Time {
	return c.wait(d, 0).ch
}

// Ticker delivers the clock's time every d that passes on it until stop is called.
func (c *SimCaptureClock) Ticker(d time.Duration) (<-chan time.Time, func(), func()) {
	w := c.wait(d, d)
	done := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if w.unhandled > 0 {
			c.settle(w, 1)
		}
	}
	stop := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.waiters, w)
		c.settle(w, w.unhandled)
	}
	return w.ch, done, stop
}

// settle records that n of w's delivered ticks need no more waiting for. c.mu must be held.
func (c *SimCaptureClock) settle(w *simClockWaiter, n int) {
	w.unhandled -= n
	c.unhandled -= n
	select {
	case c.handled <- struct{}{}:
	default:
	}
}

func (c *SimCaptureClock) wait(d, period time.Duration) *simClockWaiter {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := &simClockWaiter{ch: make(chan time.Time, 1), next: c.now.Add(d), period: period}
	if period == 0 && d <= 0 {
		w.ch <- c.now
		return w
	}
	c.waiters[w] = struct{}{}
	return w
}

// NextDue returns the earliest time anything waiting on the clock comes due, and false when
// nothing is waiting.
func (c *SimCaptureClock) NextDue() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var due time.Time
	for w := range c.waiters {
		if due.IsZero() || w.next.Before(due) {
			due = w.next
		}
	}
	return due, !due.IsZero()
}

// SimSeconds returns the simulator time at which the clock reads t. It is meaningful only
// after the first SetSimTime.
func (c *SimCaptureClock) SimSeconds(t time.Time) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.anchorSim + t.Sub(c.anchor).Seconds()
}

// WaitIdle returns once every tick delivered to a ticker has been reported done.
func (c *SimCaptureClock) WaitIdle(ctx context.Context) error {
	for {
		c.mu.Lock()
		idle := c.unhandled == 0
		c.mu.Unlock()
		if idle {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.handled:
		}
	}
}

// SetSimTime moves the clock to the simulator's time, in seconds on the simulator's own
// clock, and fires whatever came due.
func (c *SimCaptureClock) SetSimTime(simSeconds float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started || simSeconds < c.lastSim {
		c.anchor, c.anchorSim, c.started = c.now, simSeconds, true
	}
	c.lastSim = simSeconds
	c.now = c.anchor.Add(time.Duration(math.Round((simSeconds - c.anchorSim) * float64(time.Second))))
	c.fire()
}

// AdvanceTo moves the clock to exactly t and fires whatever came due. It is for a simulator
// known to be at SimSeconds(t): converting its seconds back could miss t by a rounding.
func (c *SimCaptureClock) AdvanceTo(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.After(c.now) {
		return
	}
	c.now = t
	c.lastSim = c.anchorSim + t.Sub(c.anchor).Seconds()
	c.fire()
}

// fire delivers the clock's time to every waiter that has come due. c.mu must be held.
func (c *SimCaptureClock) fire() {
	for w := range c.waiters {
		if w.next.After(c.now) {
			continue
		}
		select {
		case w.ch <- c.now:
			if w.period != 0 {
				w.unhandled++
				c.unhandled++
			}
		default:
		}
		if w.period == 0 {
			delete(c.waiters, w)
			continue
		}
		// One tick per move: the ticks a large step jumped over are skipped, not replayed
		// as a burst against the same simulator state.
		skipped := c.now.Sub(w.next) / w.period
		w.next = w.next.Add((skipped + 1) * w.period)
	}
}
