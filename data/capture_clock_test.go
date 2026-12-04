package data

import (
	"context"
	"testing"
	"time"

	"go.viam.com/test"
)

func ticked(ch <-chan time.Time) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestSimCaptureClock(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("moves by simulated seconds, not wall time", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		clk.SetSimTime(100)
		test.That(t, clk.Now(), test.ShouldEqual, start)
		clk.SetSimTime(102.5)
		test.That(t, clk.Now(), test.ShouldEqual, start.Add(2500*time.Millisecond))
	})

	t.Run("carries on when the simulator's clock restarts", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		clk.SetSimTime(0)
		clk.SetSimTime(10)
		clk.SetSimTime(0.5)
		test.That(t, clk.Now(), test.ShouldEqual, start.Add(10*time.Second))
		clk.SetSimTime(1.5)
		test.That(t, clk.Now(), test.ShouldEqual, start.Add(11*time.Second))
	})

	t.Run("ticker fires once per period of simulated time", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		ticks, _, stop := clk.Ticker(500 * time.Millisecond)
		defer stop()
		clk.SetSimTime(0)
		clk.SetSimTime(0.4)
		test.That(t, ticked(ticks), test.ShouldBeFalse)
		clk.SetSimTime(0.5)
		test.That(t, ticked(ticks), test.ShouldBeTrue)
		clk.SetSimTime(0.9)
		test.That(t, ticked(ticks), test.ShouldBeFalse)
		clk.SetSimTime(1.0)
		test.That(t, ticked(ticks), test.ShouldBeTrue)
	})

	t.Run("a step over several periods ticks once and stays on the grid", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		ticks, _, stop := clk.Ticker(500 * time.Millisecond)
		defer stop()
		clk.SetSimTime(0)
		clk.SetSimTime(1.7)
		test.That(t, ticked(ticks), test.ShouldBeTrue)
		test.That(t, ticked(ticks), test.ShouldBeFalse)
		clk.SetSimTime(1.9)
		test.That(t, ticked(ticks), test.ShouldBeFalse)
		clk.SetSimTime(2.0)
		test.That(t, ticked(ticks), test.ShouldBeTrue)
	})

	t.Run("a stopped ticker no longer fires", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		ticks, _, stop := clk.Ticker(500 * time.Millisecond)
		clk.SetSimTime(0)
		stop()
		clk.SetSimTime(5)
		test.That(t, ticked(ticks), test.ShouldBeFalse)
	})

	t.Run("AdvanceTo lands exactly on the time the next tick is due", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		ticks, done, stop := clk.Ticker(50 * time.Millisecond)
		defer stop()
		clk.SetSimTime(7.3)
		for i := 1; i <= 3; i++ {
			due, waiting := clk.NextDue()
			test.That(t, waiting, test.ShouldBeTrue)
			test.That(t, due, test.ShouldEqual, start.Add(time.Duration(i)*50*time.Millisecond))
			test.That(t, clk.SimSeconds(due), test.ShouldAlmostEqual, 7.3+float64(i)*0.05, 1e-9)
			clk.AdvanceTo(due)
			test.That(t, <-ticks, test.ShouldEqual, due)
			test.That(t, clk.Now(), test.ShouldEqual, due)
			done()
		}
	})

	t.Run("NextDue reports nothing waiting", func(t *testing.T) {
		_, waiting := NewSimCaptureClock(start).NextDue()
		test.That(t, waiting, test.ShouldBeFalse)
	})

	t.Run("WaitIdle returns only once a delivered tick is done", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		_, done, stop := clk.Ticker(500 * time.Millisecond)
		defer stop()
		test.That(t, clk.WaitIdle(context.Background()), test.ShouldBeNil)
		clk.SetSimTime(0)
		clk.SetSimTime(0.5)

		expired, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		test.That(t, clk.WaitIdle(expired), test.ShouldBeError, context.DeadlineExceeded)
		done()
		test.That(t, clk.WaitIdle(context.Background()), test.ShouldBeNil)
	})

	t.Run("stopping a ticker settles its delivered tick", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		_, _, stop := clk.Ticker(500 * time.Millisecond)
		clk.SetSimTime(0)
		clk.SetSimTime(0.5)
		stop()
		test.That(t, clk.WaitIdle(context.Background()), test.ShouldBeNil)
	})

	t.Run("After fires once its duration has passed", func(t *testing.T) {
		clk := NewSimCaptureClock(start)
		clk.SetSimTime(0)
		after := clk.After(time.Second)
		clk.SetSimTime(0.9)
		test.That(t, ticked(after), test.ShouldBeFalse)
		clk.SetSimTime(1.0)
		test.That(t, ticked(after), test.ShouldBeTrue)
		test.That(t, ticked(clk.After(0)), test.ShouldBeTrue)
	})
}
