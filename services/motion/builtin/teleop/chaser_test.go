package teleop

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/testutils/inject"
)

const chaserTestStep = 10 * time.Millisecond

func newTestChaser(start float64) *jointChaser {
	return newJointChaser([]float64{start}, []float64{1.5}, []float64{8}, DefaultGainPerSec)
}

func splineAccel(p0, v0, a0, p1, v1, a1, h, t float64) float64 {
	c3 := (20*(p1-p0) - (8*v1+12*v0)*h - (3*a0-a1)*h*h) / (2 * h * h * h)
	c4 := (30*(p0-p1) + (14*v1+16*v0)*h + (3*a0-2*a1)*h*h) / (2 * h * h * h * h)
	c5 := (12*(p1-p0) - 6*(v1+v0)*h - (a0-a1)*h*h) / (2 * h * h * h * h * h)
	return a0 + 6*c3*t + 12*c4*t*t + 20*c5*t*t*t
}

func stepWithinLimits(t *testing.T, c *jointChaser) {
	t.Helper()
	h := chaserTestStep.Seconds()
	prevPos := append([]float64(nil), c.pos...)
	prevVel := append([]float64(nil), c.vel...)
	prevAcc := append([]float64(nil), c.acc...)
	c.step(chaserTestStep)
	for j := range c.pos {
		maxAccStep := c.accMax[j]*h/chaseAccelRampTime.Seconds() + 1e-9
		test.That(t, math.Abs(c.vel[j]), test.ShouldBeLessThanOrEqualTo, c.velMax[j]+1e-9)
		test.That(t, math.Abs(c.acc[j]), test.ShouldBeLessThanOrEqualTo, c.accMax[j]+1e-9)
		test.That(t, math.Abs(c.acc[j]-prevAcc[j]), test.ShouldBeLessThanOrEqualTo, maxAccStep)
		for _, frac := range []float64{0.1, 0.25, 0.5, 0.75, 0.9} {
			mid := splineAccel(prevPos[j], prevVel[j], prevAcc[j], c.pos[j], c.vel[j], c.acc[j], h, frac*h)
			test.That(t, math.Abs(mid), test.ShouldBeLessThanOrEqualTo, c.accMax[j]*1.001)
		}
	}
}

func checkLimits(t *testing.T, c *jointChaser, n int, each func(i int)) []float64 {
	t.Helper()
	positions := make([]float64, 0, n)
	for i := range n {
		if each != nil {
			each(i)
		}
		stepWithinLimits(t, c)
		positions = append(positions, c.pos[0])
	}
	return positions
}

func checkJointsInStep(t *testing.T, c *jointChaser, target []float64, tol float64) {
	t.Helper()
	start := append([]float64(nil), c.pos...)
	c.setTarget(target)
	worst := 0.0
	for range 400 {
		stepWithinLimits(t, c)
		lo, hi := math.Inf(1), math.Inf(-1)
		for j := range c.pos {
			frac := (c.pos[j] - start[j]) / (target[j] - start[j])
			lo, hi = math.Min(lo, frac), math.Max(hi, frac)
		}
		worst = math.Max(worst, hi-lo)
	}
	t.Logf("largest spread in fraction of the move done across joints: %.4f", worst)
	test.That(t, worst, test.ShouldBeLessThan, tol)
	test.That(t, c.atRest(), test.ShouldBeTrue)
}

func TestJointChaserCappedJointHoldsOthersInStep(t *testing.T) {
	c := newJointChaser([]float64{0, 0}, []float64{1.2, 3}, []float64{8, 8}, DefaultGainPerSec)
	checkJointsInStep(t, c, []float64{1.0, -0.3}, 0.06)
}

func TestJointChaserBrakingCurveHoldsJointsInStep(t *testing.T) {
	const deg = math.Pi / 180
	n := 5
	velMax, accMax := make([]float64, n), make([]float64, n)
	for j := range n {
		velMax[j], accMax[j] = 300*deg, 950*deg
	}
	c := newJointChaser(make([]float64, n), velMax, accMax, DefaultGainPerSec)
	checkJointsInStep(t, c, []float64{0.5 * deg, -2 * deg, 3.5 * deg, -6 * deg, 10 * deg}, 0.32)
}

func TestJointChaserLimitingJointUnchanged(t *testing.T) {
	alone := newJointChaser([]float64{0.2}, []float64{1.2}, []float64{8}, DefaultGainPerSec)
	grouped := newJointChaser([]float64{0.2, 0, -0.5}, []float64{1.2, 3, 2}, []float64{8, 8, 10}, DefaultGainPerSec)
	alone.setTarget([]float64{1.4})
	grouped.setTarget([]float64{1.4, 0.4, -0.2})
	aloneSettled, groupedSettled := -1, -1
	for i := range 400 {
		alone.step(chaserTestStep)
		stepWithinLimits(t, grouped)
		test.That(t, grouped.pos[0], test.ShouldAlmostEqual, alone.pos[0], 1e-9)
		if aloneSettled < 0 && alone.atRest() {
			aloneSettled = i
		}
		if groupedSettled < 0 && grouped.atRest() {
			groupedSettled = i
		}
	}
	test.That(t, aloneSettled, test.ShouldBeGreaterThan, 0)
	test.That(t, groupedSettled, test.ShouldEqual, aloneSettled)
}

func TestJointChaserStepToTarget(t *testing.T) {
	c := newTestChaser(0)
	c.setTarget([]float64{1.0})
	positions := checkLimits(t, c, 400, nil)
	peak := 0.0
	for _, p := range positions {
		peak = math.Max(peak, p)
	}
	test.That(t, peak, test.ShouldBeLessThan, 1.0+0.005)
	test.That(t, c.pos[0], test.ShouldAlmostEqual, 1.0, 1e-3)
	test.That(t, c.atRest(), test.ShouldBeTrue)
}

func TestJointChaserFollowsMovingTarget(t *testing.T) {
	c := newTestChaser(0)
	const targetVel = 0.5
	target := 0.0
	var lateVels []float64
	checkLimits(t, c, 300, func(i int) {
		target += targetVel * chaserTestStep.Seconds()
		c.setTarget([]float64{target})
		if i >= 150 {
			lateVels = append(lateVels, c.vel[0])
		}
	})
	for _, v := range lateVels {
		test.That(t, v, test.ShouldAlmostEqual, targetVel, 0.02)
	}
	lag := (target - c.pos[0]) / targetVel
	t.Logf("steady-state lag behind a moving target: %.0f ms", lag*1000)
	test.That(t, lag, test.ShouldBeGreaterThan, 0.8/DefaultGainPerSec)
	test.That(t, lag, test.ShouldBeLessThan, 1.7/DefaultGainPerSec)
}

func TestJointChaserTargetStops(t *testing.T) {
	c := newTestChaser(0)
	target := 0.0
	checkLimits(t, c, 150, func(_ int) {
		target += 1.0 * chaserTestStep.Seconds()
		c.setTarget([]float64{target})
	})
	positions := checkLimits(t, c, 300, nil)
	peak := 0.0
	for _, p := range positions {
		peak = math.Max(peak, p)
	}
	test.That(t, peak-target, test.ShouldBeLessThan, 0.002)
	test.That(t, c.atRest(), test.ShouldBeTrue)
	test.That(t, c.pos[0], test.ShouldAlmostEqual, target, 1e-3)
}

func TestJointChaserShortJerkyMoves(t *testing.T) {
	c := newTestChaser(0)
	target := 0.0
	hi, lo := 0.0, 0.0
	for range 6 {
		for _, move := range []float64{0.08, -0.08} {
			checkLimits(t, c, 4, func(_ int) {
				target += move / 4
				c.setTarget([]float64{target})
			})
			for _, p := range checkLimits(t, c, 30, nil) {
				hi, lo = math.Max(hi, p), math.Min(lo, p)
			}
		}
	}
	t.Logf("overshoot past a 0.08 rad dart: %.4f rad forward, %.4f rad back", hi-0.08, -lo)
	test.That(t, hi, test.ShouldBeLessThan, 0.08+0.002)
	test.That(t, lo, test.ShouldBeGreaterThan, -0.002)
}

func TestJointChaserOvershootAtMaxGain(t *testing.T) {
	const deg = math.Pi / 180
	for _, accMax := range []float64{342 * deg, 950 * deg} {
		c := newJointChaser([]float64{0}, []float64{110 * deg}, []float64{accMax}, MaxGainPerSec)
		target := 0.0
		for range 4 {
			target += 5 * deg / 4
			c.setTarget([]float64{target})
			c.step(chaserTestStep)
		}
		peak := 0.0
		for range 60 {
			c.step(chaserTestStep)
			peak = math.Max(peak, c.pos[0])
		}
		test.That(t, peak-target, test.ShouldBeLessThan, 0.5*deg)

		c = newJointChaser([]float64{0}, []float64{110 * deg}, []float64{accMax}, MaxGainPerSec)
		target = 0.0
		for range 200 {
			target += 60 * deg * chaserTestStep.Seconds()
			c.setTarget([]float64{target})
			c.step(chaserTestStep)
		}
		peak = 0.0
		for range 200 {
			c.step(chaserTestStep)
			peak = math.Max(peak, c.pos[0])
		}
		test.That(t, peak-target, test.ShouldBeLessThan, 0.6*deg)
	}
}

func TestJointChaserSettlesAtEveryAllowedGain(t *testing.T) {
	for _, gain := range []float64{5, DefaultGainPerSec, 30, MaxGainPerSec} {
		for _, accMax := range []float64{2, 8, 17} {
			c := newJointChaser([]float64{0}, []float64{2.4}, []float64{accMax}, gain)
			target := 0.0
			flips := 0
			prevVel := 0.0
			for i := range 700 {
				if i%2 == 0 && i < 300 {
					target += 0.0012
				}
				c.setTarget([]float64{target})
				c.step(chaserTestStep)
				if i > 400 {
					if c.vel[0]*prevVel < 0 {
						flips++
					}
					test.That(t, math.Abs(c.vel[0]), test.ShouldBeLessThan, 1e-3)
				}
				prevVel = c.vel[0]
			}
			test.That(t, flips, test.ShouldBeLessThanOrEqualTo, 2)
			test.That(t, c.pos[0], test.ShouldAlmostEqual, target, 1e-4)
		}
	}
}

func TestJointChaserReversal(t *testing.T) {
	c := newTestChaser(0)
	checkLimits(t, c, 600, func(i int) {
		c.setTarget([]float64{0.6 * math.Sin(float64(i)*chaserTestStep.Seconds()*3)})
	})
}

type recordingStreamArm struct {
	*inject.Arm
	mu     sync.Mutex
	points []arm.TrajectoryPoint
	stops  int
}

func newRecordingStreamArm() *recordingStreamArm {
	r := &recordingStreamArm{Arm: inject.NewArm("test-arm")}
	r.StopFunc = func(context.Context, map[string]interface{}) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.stops++
		return nil
	}
	r.MoveThroughJointPositionsStreamedFunc = func(
		ctx context.Context, batches <-chan []arm.TrajectoryPoint, _ chan<- arm.Response, _ map[string]interface{},
	) error {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case batch, ok := <-batches:
				if !ok {
					return nil
				}
				r.mu.Lock()
				r.points = append(r.points, batch...)
				r.mu.Unlock()
			}
		}
	}
	return r
}

func (r *recordingStreamArm) snapshot() ([]arm.TrajectoryPoint, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]arm.TrajectoryPoint(nil), r.points...), r.stops
}

func chaseForTest(velMax, accMax float64) Chaser {
	return Chaser{
		GainPerSec: DefaultGainPerSec,
		VelMax:     []float64{velMax, velMax},
		AccMax:     []float64{accMax, accMax},
	}
}

func TestChaserRun(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a := newRecordingStreamArm()
	const velMax, accMax = 1.5, 8.0
	tc := chaseForTest(velMax, accMax)

	targets := make(chan []referenceframe.Input, 4)
	seed := []referenceframe.Input{0.1, -0.2}
	goal := []referenceframe.Input{0.4, -0.5}
	done := make(chan error, 1)
	go func() {
		done <- tc.Run(context.Background(), logger, a, targets, seed)
	}()

	time.Sleep(100 * time.Millisecond)
	held, _ := a.snapshot()
	test.That(t, len(held), test.ShouldBeGreaterThan, 5)

	targets <- goal
	time.Sleep(600 * time.Millisecond)
	close(targets)
	select {
	case err := <-done:
		test.That(t, err, test.ShouldBeNil)
	case <-time.After(10 * time.Second):
		t.Fatal("chaser did not finish after its targets were closed")
	}

	points, stops := a.snapshot()
	test.That(t, stops, test.ShouldEqual, 0)
	test.That(t, points[0].Time, test.ShouldEqual, time.Duration(0))
	test.That(t, points[0].Positions, test.ShouldResemble, seed)
	test.That(t, points[0].Constraints.Velocities, test.ShouldResemble, []float64{0, 0})
	for i := 1; i < len(points); i++ {
		test.That(t, points[i].Time-points[i-1].Time, test.ShouldEqual, chaseStep)
		for j := range seed {
			test.That(t, math.Abs(points[i].Constraints.Velocities[j]), test.ShouldBeLessThanOrEqualTo, velMax+1e-9)
			test.That(t, math.Abs(points[i].Constraints.Accelerations[j]), test.ShouldBeLessThanOrEqualTo, accMax+1e-9)
		}
	}
	last := points[len(points)-1]
	for j := range goal {
		test.That(t, last.Positions[j], test.ShouldAlmostEqual, goal[j], 1e-3)
		test.That(t, last.Constraints.Velocities[j], test.ShouldAlmostEqual, 0, 2e-3)
	}
}

func TestChaserRunStopsArmOnCancelAndError(t *testing.T) {
	logger := logging.NewTestLogger(t)
	tc := chaseForTest(1.5, 8)
	seed := []referenceframe.Input{0, 0}

	a := newRecordingStreamArm()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tc.Run(ctx, logger, a, make(chan []referenceframe.Input), seed)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	test.That(t, <-done, test.ShouldBeError, context.Canceled)
	_, stops := a.snapshot()
	test.That(t, stops, test.ShouldEqual, 1)

	failing := newRecordingStreamArm()
	failing.MoveThroughJointPositionsStreamedFunc = func(
		context.Context, <-chan []arm.TrajectoryPoint, chan<- arm.Response, map[string]interface{},
	) error {
		return errors.New("arm fault")
	}
	err := tc.Run(context.Background(), logger, failing, make(chan []referenceframe.Input), seed)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "arm fault")
	_, stops = failing.snapshot()
	test.That(t, stops, test.ShouldEqual, 1)

	bad := chaseForTest(1.5, 8)
	bad.VelMax = []float64{1.5}
	err = bad.Run(context.Background(), logger, newRecordingStreamArm(), make(chan []referenceframe.Input), seed)
	test.That(t, err, test.ShouldNotBeNil)
}

func TestChaserRunAfterArmRunsOut(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a := newRecordingStreamArm()
	const stall = 200 * time.Millisecond
	a.MoveThroughJointPositionsStreamedFunc = func(
		ctx context.Context, batches <-chan []arm.TrajectoryPoint, _ chan<- arm.Response, _ map[string]interface{},
	) error {
		received := 0
		for batch := range batches {
			a.mu.Lock()
			a.points = append(a.points, batch...)
			a.mu.Unlock()
			received++
			if received == 5 {
				time.Sleep(stall)
			}
		}
		return ctx.Err()
	}
	tc := chaseForTest(1.5, 8)
	seed := []referenceframe.Input{0, 0}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- tc.Run(ctx, logger, a, make(chan []referenceframe.Input), seed)
	}()
	time.Sleep(600 * time.Millisecond)
	points, _ := a.snapshot()
	elapsed := time.Since(start)
	cancel()
	<-done

	sent := points[len(points)-1].Time
	test.That(t, sent, test.ShouldBeGreaterThan, 100*time.Millisecond)
	test.That(t, sent, test.ShouldBeLessThan, elapsed-stall/2)
}
