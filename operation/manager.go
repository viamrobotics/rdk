package operation

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/multierr"
	"go.viam.com/utils"
)

type anOp struct {
	// cancelAndWaitFunc waits until the `SingleOperationManager.currentOp` is empty. This will
	// interrupt any existing operations as necessary.
	cancelAndWaitFunc func()
	// Cancels the context of what's currently running an operation.
	interruptFunc context.CancelFunc
}

// SingleOperationManager ensures only 1 operation is happening at a time.
// An operation can be nested, so if there is already an operation in progress,
// it can have sub-operations.
type SingleOperationManager struct {
	mu            sync.Mutex
	opDoneCond    *sync.Cond
	currentOp     *anOp
	seq           uint64
	latestPending int
}

// NewSingleOperationManager creates a new SingleOperationManager. Use this to appropriately
// initialize the members.
func NewSingleOperationManager() *SingleOperationManager {
	ret := &SingleOperationManager{}
	ret.opDoneCond = sync.NewCond(&ret.mu)
	return ret
}

// CancelRunning cancels a current operation unless it's mine.
// It also supersedes NewLatest callers that are waiting for the slot.
func (sm *SingleOperationManager) CancelRunning(ctx context.Context) {
	if ctx.Value(somCtxKeySingleOp) != nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.seq++
	if sm.currentOp != nil {
		sm.currentOp.cancelAndWaitFunc()
	}
}

// OpRunning returns if there is a current operation or a NewLatest caller waiting to start one.
func (sm *SingleOperationManager) OpRunning() bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.currentOp != nil || sm.latestPending > 0
}

type somCtxKey byte

const somCtxKeySingleOp = somCtxKey(iota)

// New creates a new operation, cancels previous, returns a new context and function to call when done.
// Competing callers are not ordered: a caller still waiting for the slot may interrupt a newer
// operation. Use NewLatest when the most recent caller must win.
func (sm *SingleOperationManager) New(ctx context.Context) (context.Context, func()) {
	// Handle nested ops. Note an operation set on a context by one `SingleOperationManager` can be
	// observed on a different instance of a `SingleOperationManager`.
	if ctx.Value(somCtxKeySingleOp) != nil {
		return ctx, func() {}
	}

	sm.mu.Lock()
	sm.seq++

	// Cancel any existing operation. This blocks until the operation is completed.
	if sm.currentOp != nil {
		sm.currentOp.cancelAndWaitFunc()
	}

	newUserCtx, done := sm.startOpLocked(ctx)
	sm.mu.Unlock()
	return newUserCtx, done
}

// NewLatest is like New, but the most recent caller wins. It cancels the running operation, waits
// for it to finish, and returns a context for the new operation and a function to call when done.
// The done function also cancels the returned context.
//
// Every call to NewLatest, New or CancelRunning supersedes all earlier NewLatest calls. A superseded
// NewLatest caller, whether superseded before or while waiting, returns a nil context, a nil function
// and context.Canceled without taking the slot and without interrupting the current operation. So
// among NewLatest callers the most recent one always ends up with the slot and is never interrupted
// by an older one. A New caller that is still waiting for the slot may still interrupt it, because New
// does not order callers. A Stop implemented with CancelRunning therefore drops every NewLatest call queued
// before it.
//
// Cancelling ctx does not stop the wait for the current operation to finish. If the caller is still
// the most recent once the slot is free, it takes the slot with an already-cancelled context.
//
// If ctx already belongs to an operation, NewLatest returns ctx, a no-op function and nil.
func (sm *SingleOperationManager) NewLatest(ctx context.Context) (context.Context, func(), error) {
	if ctx.Value(somCtxKeySingleOp) != nil {
		return ctx, func() {}, nil
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.seq++
	mySeq := sm.seq
	sm.latestPending++
	defer func() { sm.latestPending-- }()

	for sm.currentOp != nil {
		if sm.seq != mySeq {
			return nil, nil, context.Canceled
		}
		sm.currentOp.interruptFunc()
		sm.opDoneCond.Wait()
	}
	if sm.seq != mySeq {
		return nil, nil, context.Canceled
	}

	newUserCtx, done := sm.startOpLocked(ctx)
	interrupt := sm.currentOp.interruptFunc
	return newUserCtx, func() {
		done()
		interrupt()
	}, nil
}

// startOpLocked installs a new current operation. The caller must hold sm.mu and the slot must be free.
func (sm *SingleOperationManager) startOpLocked(ctx context.Context) (context.Context, func()) {
	theOp := &anOp{}

	ctx = context.WithValue(ctx, somCtxKeySingleOp, theOp)

	var newUserCtx context.Context
	newUserCtx, theOp.interruptFunc = context.WithCancel(ctx)
	theOp.cancelAndWaitFunc = func() {
		// Precondition: Caller must be holding `sm.mu`.
		//
		// If there are two threads competing to win a race, it's not sufficient to return once the
		// condition variable is signaled. We must re-check that a new operation didn't beat us to
		// getting the next operation slot.
		//
		// Ironically, "winning the race" in this scenario just means the "loser" is going to
		// immediately interrupt the winner. NewLatest avoids this for callers that need ordering.
		for sm.currentOp != nil {
			sm.currentOp.interruptFunc()
			sm.opDoneCond.Wait()
		}
	}
	sm.currentOp = theOp

	return newUserCtx, func() {
		sm.mu.Lock()
		sm.opDoneCond.Broadcast()
		sm.currentOp = nil
		sm.mu.Unlock()
	}
}

// NewTimedWaitOp returns true if it finished, false if cancelled.
// If there are other operations pending, this will cancel them.
func (sm *SingleOperationManager) NewTimedWaitOp(ctx context.Context, dur time.Duration) bool {
	ctx, finish := sm.New(ctx)
	defer finish()

	return utils.SelectContextOrWait(ctx, dur)
}

// IsPoweredInterface is a utility so can wait on IsPowered easily. It returns whether it is
// powered, the power percent (between 0 and 1, or between -1 and 1 for motors that support
// negative power), and any error that occurred while obtaining these.
type IsPoweredInterface interface {
	IsPowered(ctx context.Context, extra map[string]interface{}) (bool, float64, error)
}

// WaitTillNotPowered waits until IsPowered returns false.
func (sm *SingleOperationManager) WaitTillNotPowered(ctx context.Context, pollTime time.Duration, powered IsPoweredInterface,
	stop func(context.Context, map[string]interface{}) error,
) (err error) {
	// Defers a function that will stop and clean up if the context errors
	defer func(ctx context.Context) {
		if errors.Is(ctx.Err(), context.Canceled) {
			err = multierr.Combine(ctx.Err(), stop(ctx, map[string]interface{}{}))
		} else {
			err = ctx.Err()
		}
	}(ctx)
	return sm.WaitForSuccess(
		ctx,
		pollTime,
		func(ctx context.Context) (res bool, err error) {
			res, _, err = powered.IsPowered(ctx, nil)
			return !res, err
		},
	)
}

// WaitForSuccess will call testFunc every pollTime until it returns true or an error.
func (sm *SingleOperationManager) WaitForSuccess(
	ctx context.Context,
	pollTime time.Duration,
	testFunc func(ctx context.Context) (bool, error),
) error {
	ctx, finish := sm.New(ctx)
	defer finish()

	for {
		res, err := testFunc(ctx)
		if err != nil {
			return err
		}
		if res {
			return nil
		}

		if !utils.SelectContextOrWait(ctx, pollTime) {
			return ctx.Err()
		}
	}
}
