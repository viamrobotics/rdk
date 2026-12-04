package operation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.viam.com/test"
)

func TestNestedOperatioDoesNotCancelParent(t *testing.T) {
	som := NewSingleOperationManager()
	ctx := context.Background()
	test.That(t, som.NewTimedWaitOp(ctx, time.Millisecond), test.ShouldBeTrue)

	ctx1, close1 := som.New(ctx)
	defer close1()
	_, close2 := som.New(ctx1)
	defer close2()
	test.That(t, ctx1.Err(), test.ShouldBeNil)
}

func TestCallOnDifferentContext(t *testing.T) {
	som := NewSingleOperationManager()
	ctx := context.Background()
	test.That(t, som.NewTimedWaitOp(ctx, time.Millisecond), test.ShouldBeTrue)

	res := int32(0)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		x := som.NewTimedWaitOp(context.Background(), 10*time.Second)
		if x {
			atomic.StoreInt32(&res, 1)
		}
	}()

	for !som.OpRunning() {
		time.Sleep(time.Millisecond)
	}

	test.That(t, som.NewTimedWaitOp(ctx, time.Millisecond), test.ShouldBeTrue)

	wg.Wait()
	test.That(t, res, test.ShouldEqual, 0)
}

func TestWaitForSuccess(t *testing.T) {
	som := NewSingleOperationManager()
	ctx := context.Background()
	count := int64(0)

	err := som.WaitForSuccess(
		ctx,
		time.Millisecond,
		func(ctx context.Context) (bool, error) {
			if atomic.AddInt64(&count, 1) == 5 {
				return true, nil
			}
			return false, nil
		},
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, count, test.ShouldEqual, int64(5))
}

func TestWaitForError(t *testing.T) {
	som := NewSingleOperationManager()
	count := int64(0)

	err := som.WaitForSuccess(
		context.Background(),
		time.Millisecond,
		func(ctx context.Context) (bool, error) {
			if atomic.AddInt64(&count, 1) == 5 {
				return false, errors.New("blah")
			}
			return false, nil
		},
	)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, count, test.ShouldEqual, int64(5))
}

func TestDontCancel(t *testing.T) {
	som := NewSingleOperationManager()
	ctx, done := som.New(context.Background())
	defer done()

	som.CancelRunning(ctx)
	test.That(t, ctx.Err(), test.ShouldBeNil)
}

func TestCancelRace(t *testing.T) {
	// First set up the "worker" context and register an operation on
	// the `SingleOperationManager` instance.
	som := NewSingleOperationManager()
	workerError := make(chan error, 1)
	workerCtx, somCleanupFunc := som.New(context.Background())

	// Spin up a separate go-routine for the worker to listen for cancelation. Canceling an
	// operation blocks until the operation completes. This goroutine is responsible for running
	// `somCleanupFunc` to signal that canceling has completed.
	workerFunc := func() {
		defer somCleanupFunc()

		select {
		case <-workerCtx.Done():
			workerError <- nil
		case <-time.After(5 * time.Second):
			workerError <- errors.New("Failed to be signaled via a cancel")
		}

		close(workerError)
	}
	go workerFunc()

	// Set up a "test" context to cancel the worker.
	testCtx, testCleanupFunc := context.WithTimeout(context.Background(), time.Second)
	defer testCleanupFunc()
	som.CancelRunning(testCtx)
	// If `workerCtx.Done` was observed to be closed, the worker thread will pass a `nil` error back.
	test.That(t, <-workerError, test.ShouldBeNil)
	// When `SingleOperationManager` cancels an operation, the operation's context should be in a
	// "context canceled" error state.
	test.That(t, workerCtx.Err(), test.ShouldNotBeNil)
	test.That(t, workerCtx.Err(), test.ShouldEqual, context.Canceled)
}

func TestStopCalled(t *testing.T) {
	som := NewSingleOperationManager()
	ctx, done := som.New(context.Background())
	defer done()
	mock := &mock{stopCount: 0}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		som.WaitTillNotPowered(ctx, time.Second, mock, mock.stop)
		wg.Done()
	}()

	cancel()
	wg.Wait()
	test.That(t, ctx.Err(), test.ShouldNotBeNil)
	test.That(t, mock.stopCount, test.ShouldEqual, 1)
}

func TestErrorContainsStopAndCancel(t *testing.T) {
	som := NewSingleOperationManager()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mock := &mock{stopCount: 0}
	var wg sync.WaitGroup

	wg.Add(1)
	var errRet error
	go func(errRet *error) {
		*errRet = som.WaitTillNotPowered(ctx, time.Second, mock, mock.stopFail)
		wg.Done()
	}(&errRet)

	cancel()
	wg.Wait()
	test.That(t, errRet.Error(), test.ShouldEqual, "context canceled; Stop failed")
}

type mock struct {
	stopCount int
}

func (m *mock) stop(ctx context.Context, extra map[string]interface{}) error {
	m.stopCount++
	return nil
}

func (m *mock) stopFail(ctx context.Context, extra map[string]interface{}) error {
	return errors.New("Stop failed")
}

func (m *mock) IsPowered(ctx context.Context, extra map[string]interface{}) (bool, float64, error) {
	return true, 1, nil
}

type latestResult struct {
	ctx  context.Context
	done func()
	err  error
}

func waitForState(t *testing.T, som *SingleOperationManager, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		som.mu.Lock()
		ok := cond()
		som.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for operation manager state")
		}
		time.Sleep(100 * time.Microsecond)
	}
}

func startLatest(t *testing.T, som *SingleOperationManager) <-chan latestResult {
	t.Helper()
	som.mu.Lock()
	wantPending := som.latestPending + 1
	som.mu.Unlock()
	resCh := make(chan latestResult, 1)
	go func() {
		ctx, done, err := som.NewLatest(context.Background())
		resCh <- latestResult{ctx, done, err}
	}()
	waitForState(t, som, func() bool { return som.latestPending == wantPending })
	return resCh
}

func TestNewLatestNewestWins(t *testing.T) {
	som := NewSingleOperationManager()
	_, doneA, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)

	bCh := startLatest(t, som)
	cCh := startLatest(t, som)
	doneA()

	b := <-bCh
	c := <-cCh
	test.That(t, b.err, test.ShouldEqual, context.Canceled)
	test.That(t, b.done, test.ShouldBeNil)
	test.That(t, b.ctx, test.ShouldBeNil)
	test.That(t, c.err, test.ShouldBeNil)
	test.That(t, c.ctx.Err(), test.ShouldBeNil)
	test.That(t, som.OpRunning(), test.ShouldBeTrue)

	c.done()
	test.That(t, som.OpRunning(), test.ShouldBeFalse)
}

func TestNewLatestBurst(t *testing.T) {
	som := NewSingleOperationManager()
	_, doneA, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)

	const n = 50
	chans := make([]<-chan latestResult, n)
	for i := range chans {
		chans[i] = startLatest(t, som)
	}
	doneA()

	for i, ch := range chans {
		res := <-ch
		if i == n-1 {
			test.That(t, res.err, test.ShouldBeNil)
			test.That(t, res.ctx.Err(), test.ShouldBeNil)
			res.done()
		} else {
			test.That(t, res.err, test.ShouldEqual, context.Canceled)
			test.That(t, res.done, test.ShouldBeNil)
		}
	}
	test.That(t, som.OpRunning(), test.ShouldBeFalse)
}

func TestNewLatestCancelRunningMakesWaitersStale(t *testing.T) {
	som := NewSingleOperationManager()
	ctxA, doneA, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)

	chans := []<-chan latestResult{startLatest(t, som), startLatest(t, som), startLatest(t, som)}

	som.mu.Lock()
	wantSeq := som.seq + 1
	som.mu.Unlock()
	cancelDone := make(chan struct{})
	go func() {
		som.CancelRunning(context.Background())
		close(cancelDone)
	}()
	waitForState(t, som, func() bool { return som.seq == wantSeq })
	doneA()

	for _, ch := range chans {
		res := <-ch
		test.That(t, res.err, test.ShouldEqual, context.Canceled)
		test.That(t, res.done, test.ShouldBeNil)
	}
	<-cancelDone
	test.That(t, ctxA.Err(), test.ShouldEqual, context.Canceled)
	test.That(t, som.OpRunning(), test.ShouldBeFalse)
}

func TestNewLatestStaleAfterNew(t *testing.T) {
	som := NewSingleOperationManager()
	_, doneA, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)

	chans := []<-chan latestResult{startLatest(t, som), startLatest(t, som)}

	som.mu.Lock()
	wantSeq := som.seq + 1
	som.mu.Unlock()
	newCh := make(chan latestResult, 1)
	go func() {
		ctx, done := som.New(context.Background())
		newCh <- latestResult{ctx, done, nil}
	}()
	waitForState(t, som, func() bool { return som.seq == wantSeq })
	doneA()

	for _, ch := range chans {
		res := <-ch
		test.That(t, res.err, test.ShouldEqual, context.Canceled)
		test.That(t, res.done, test.ShouldBeNil)
	}
	newRes := <-newCh
	test.That(t, newRes.ctx.Err(), test.ShouldBeNil)
	test.That(t, som.OpRunning(), test.ShouldBeTrue)
	newRes.done()
	test.That(t, som.OpRunning(), test.ShouldBeFalse)
}

func TestNewLatestOpRunningHasNoGap(t *testing.T) {
	som := NewSingleOperationManager()
	_, done, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)

	var sawFalse atomic.Bool
	stop := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if !som.OpRunning() {
				sawFalse.Store(true)
			}
		}
	}()

	for range 20 {
		ch := startLatest(t, som)
		done()
		res := <-ch
		test.That(t, res.err, test.ShouldBeNil)
		done = res.done
	}
	close(stop)
	<-samplerDone
	test.That(t, sawFalse.Load(), test.ShouldBeFalse)
	done()
	test.That(t, som.OpRunning(), test.ShouldBeFalse)
}

func TestNewLatestNested(t *testing.T) {
	som := NewSingleOperationManager()
	ctx1, done1, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)
	defer done1()

	ctx2, done2, err := som.NewLatest(ctx1)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ctx2, test.ShouldEqual, ctx1)
	done2()
	test.That(t, ctx1.Err(), test.ShouldBeNil)
	test.That(t, som.OpRunning(), test.ShouldBeTrue)
}

func TestNewLatestDoneCancelsContext(t *testing.T) {
	som := NewSingleOperationManager()
	ctx, done, err := som.NewLatest(context.Background())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ctx.Err(), test.ShouldBeNil)
	done()
	test.That(t, ctx.Err(), test.ShouldEqual, context.Canceled)
	test.That(t, som.OpRunning(), test.ShouldBeFalse)
}
