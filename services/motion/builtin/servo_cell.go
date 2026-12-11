package builtin

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/services/motion/builtin/servo"
)

const (
	servoCellReadTimeout = 200 * time.Millisecond
	servoCellFSTimeout   = time.Second
)

// servoCell is the joint snapshot every servo session's clearance check reads: the latest inputs of each
// frame with DoF, published by its servo loop or read by the poller.
type servoCell struct {
	mu     sync.Mutex
	states map[string]servo.ArmState
	fs     *referenceframe.FrameSystem
	gen    uint64
	live   int
	cancel context.CancelFunc
	done   chan struct{}
	// closed is set by stopCell; cellJoin starts nothing afterwards.
	closed bool
	// pending is a fetched frame system whose swap was refused (a DoF frame not yet read), kept so later
	// refreshes reuse it instead of refetching; pendingGen is the registry generation it was fetched at.
	pending    *referenceframe.FrameSystem
	pendingGen uint64
	warned     bool // a refused swap has been logged since the last swap
	// pollerExited counts poller goroutines that have returned.
	pollerExited atomic.Int32
}

func (c *servoCell) publish(name string, st servo.ArmState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.states == nil {
		c.states = map[string]servo.ArmState{}
	}
	c.states[name] = st
}

// world is a servo.World: no I/O.
func (c *servoCell) world() (*referenceframe.FrameSystem, map[string]servo.ArmState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fs, maps.Clone(c.states)
}

// refreshCell rebuilds the cell's frame system when the registry generation has moved, then reads every DoF
// frame that has no servo session. It returns the frames it could not read.
func (ms *builtIn) refreshCell(ctx context.Context) (map[string]error, error) {
	c := &ms.cell
	gen := ms.reg.generation()
	var fs *referenceframe.FrameSystem
	c.mu.Lock()
	stale := c.fs == nil || c.gen != gen
	switch {
	case !stale:
		fs = c.fs
	case c.pending != nil && c.pendingGen == gen:
		fs = c.pending
	}
	c.mu.Unlock()
	if fs == nil {
		fctx, cancel := context.WithTimeout(ctx, servoCellFSTimeout)
		ms.mu.RLock()
		nfs, err := ms.getFrameSystem(fctx, nil)
		ms.mu.RUnlock()
		cancel()
		if err != nil {
			return nil, err
		}
		fs = nfs
	}
	failed := ms.readIdleFrames(ctx, fs)
	if stale { // swap only once every DoF frame has its joints, so running checks never see a frame without state
		c.mu.Lock()
		complete := true
		for _, name := range fs.FrameNames() {
			if dof := len(fs.Frame(name).DoF()); dof > 0 && len(c.states[name].Q) != dof {
				complete = false
			}
		}
		warn := false
		if complete || c.fs == nil {
			c.fs, c.gen, c.pending, c.warned = fs, gen, nil, false
		} else {
			c.pending, c.pendingGen = fs, gen
			warn, c.warned = !c.warned, true
		}
		c.mu.Unlock()
		if warn {
			ms.logger.Warnf("servo cell: frame system swap refused, unreadable frames: %v", failed)
		}
	}
	return failed, nil
}

// readIdleFrames reads and publishes every DoF frame of fs that no published servo session drives. A claimed
// arm whose start is still in flight is read too, so a concurrent start finds its state.
func (ms *builtIn) readIdleFrames(ctx context.Context, fs *referenceframe.FrameSystem) map[string]error {
	c := &ms.cell
	failed := map[string]error{}
	for _, name := range fs.FrameNames() {
		if len(fs.Frame(name).DoF()) == 0 {
			continue
		}
		if e, ok := ms.reg.getServo(name); ok && e.session != nil {
			continue
		}
		ms.mu.RLock()
		r, ok := ms.components[name]
		ms.mu.RUnlock()
		ie, isIE := r.(framesystem.InputEnabled)
		if !ok || !isIE {
			failed[name] = errors.New("not an input-enabled component known to the motion service")
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, servoCellReadTimeout)
		q, err := ie.CurrentInputs(rctx)
		cancel()
		if err != nil {
			failed[name] = err
			continue
		}
		c.publish(name, servo.ArmState{Q: q, At: time.Now()})
	}
	return failed
}

// cellJoin counts a servo session in, starting the poller with the first.
func (ms *builtIn) cellJoin() {
	c := &ms.cell
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.live++
	if c.live > 1 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel, c.done = cancel, make(chan struct{})
	go ms.pollCell(ctx, c.done)
}

// cellLeave counts a session out; with the last it stops the poller and returns a channel closed when the
// poller has exited (closed at once otherwise).
func (ms *builtIn) cellLeave() <-chan struct{} {
	c := &ms.cell
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live = max(0, c.live-1)
	if c.live > 0 || c.cancel == nil { // still in use, or already stopped by Close
		done := make(chan struct{})
		close(done)
		return done
	}
	c.cancel()
	c.cancel = nil
	return c.done
}

// stopCell stops the poller, if running, and waits for it: Close calls it so no poller outlives the service.
func (ms *builtIn) stopCell() {
	c := &ms.cell
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.live, c.cancel, c.closed = 0, nil, true
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil { // an exiting poller may already be cancelled by the last cellLeave; a closed channel receives again
		<-done
	}
}

func (ms *builtIn) pollCell(ctx context.Context, done chan struct{}) {
	defer close(done)
	defer ms.cell.pollerExited.Add(1) // runs before close(done), so a waiter sees the count
	t := time.NewTicker(time.Second / servoMaxRateHz)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if failed, err := ms.refreshCell(ctx); err != nil || len(failed) > 0 {
			ms.logger.Debugf("servo cell refresh: %v %v", err, failed)
		}
	}
}
