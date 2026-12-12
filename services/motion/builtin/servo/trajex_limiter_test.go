//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package servo

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	trajex "github.com/viam-modules/trajex/go"
	totgstream "github.com/viam-modules/trajex/go/totg/streaming"
	"go.viam.com/test"
)

func TestTrajexLimiterAtRest(t *testing.T) {
	m := loadModel(t, "ur5e")
	l := testLimits(t, m)
	q := benchAnchor(m, "ur5e")
	tl := newTrajexLimiterL(t, l, q, 0.1, time.Duration(benchDt*float64(time.Second)))
	defer tl.Close()
	last := make([]float64, len(q))
	for k := 0; k < 10; k++ {
		step, _ := tl.Step(q, make([]float64, len(q)), last)
		for _, s := range step {
			test.That(t, s, test.ShouldEqual, 0)
		}
	}
}

func TestTrajexLimiterRespectsCaps(t *testing.T) {
	m := loadModel(t, "ur5e")
	l := testLimits(t, m)
	q := benchAnchor(m, "ur5e")
	tl := newTrajexLimiterL(t, l, q, 0.2, time.Duration(benchDt*float64(time.Second)))
	defer tl.Close()
	dq := make([]float64, len(q))
	dq[0] = 0.5 // far past one tick at the cap: trajex must limit it
	last := make([]float64, len(q))
	var peak float64
	for k := 0; k < 200; k++ {
		step, _ := tl.Step(q, dq, last)
		for i := range step {
			test.That(t, math.Abs(step[i])/benchDt, test.ShouldBeLessThanOrEqualTo, 1.001*l.Vel[i])
			test.That(t, math.Abs(step[i]-last[i])/(benchDt*benchDt), test.ShouldBeLessThanOrEqualTo, 1.001*l.Acc[i])
			q[i] += step[i]
		}
		peak = math.Max(peak, math.Abs(step[0])/benchDt)
		last = step
	}
	test.That(t, peak, test.ShouldBeGreaterThan, 0.5*l.Vel[0]) // with 200 ms lookahead it gets well up to speed
}

// Move, come to rest on an exhausted session, then move again: the first Extend after exhaustion goes
// through staging, and SampleNext on an exhausted session returns zero-length tensors.
func TestTrajexLimiterExhaustAndResume(t *testing.T) {
	m := loadModel(t, "ur5e")
	l := testLimits(t, m)
	q := benchAnchor(m, "ur5e")
	tl := newTrajexLimiterL(t, l, q, 0.1, time.Duration(benchDt*float64(time.Second)))
	defer tl.Close()
	last := make([]float64, len(q))
	run := func(dq []float64, ticks int) []float64 {
		for k := 0; k < ticks; k++ {
			step, _ := tl.Step(q, dq, last)
			for i := range q {
				q[i] += step[i]
			}
			last = step
		}
		return last
	}
	move := make([]float64, len(q))
	move[0] = 0.01
	run(move, 20)
	final := run(make([]float64, len(q)), 100)
	for _, s := range final {
		test.That(t, s, test.ShouldEqual, 0)
	}
	q0 := q[0]
	run(move, 50)
	test.That(t, q[0], test.ShouldBeGreaterThan, q0) // it moves again after exhaustion
}

// trajexLimiter limits the solver's steps by streaming them through a trajex session, as an alternative to
// Limits.Apply for the comparison bench. Each tick extends the path with q + dq·max(1, lookahead/dt),
// clamped to the position limits, and keeps horizon of samples emitted (committed) ahead of the arm.
type trajexLimiter struct {
	t         testing.TB
	l         Limits
	sess      *totgstream.Session
	lookahead float64
	keep      int         // samples kept emitted ahead: ceil(horizon/dt), at least 1
	last      []float64   // last stored waypoint, reused bit-exactly as the next batch's seam
	prevLast  []float64   // the waypoint before last, to detect a path turning back on itself
	queue     [][]float64 // emitted positions not yet handed out, one per tick
	Reversals int
	rebaseAt  time.Duration
	Extends   []time.Duration
	Kinds     map[totgstream.ExtendKind]int
	Rebases   int
	Errors    int // Extends trajex rejected (e.g. infeasible acceleration bounds); the target is dropped
}

func newTrajexLimiterL(t testing.TB, l Limits, q0 []float64, lookahead float64, horizon time.Duration) *trajexLimiter {
	t.Helper()
	opts, err := trajex.NewTensorMap()
	test.That(t, err, test.ShouldBeNil)
	defer opts.Close()
	shape := []uint64{uint64(len(q0))}
	test.That(t, opts.InsertFloat64s(totgstream.KeyVelocityLimitsRadsPerSec, shape, l.Vel), test.ShouldBeNil)
	test.That(t, opts.InsertFloat64s(totgstream.KeyAccelerationLimitsRadsPerSec2, shape, l.Acc), test.ShouldBeNil)
	test.That(t, opts.InsertScalarFloat64(totgstream.KeyPathToleranceDeltaRads, 0.5*math.Pi/180), test.ShouldBeNil)
	test.That(t, opts.InsertScalarFloat64(totgstream.KeyTrajectorySamplingFreqHz, 1/benchDt), test.ShouldBeNil)
	sess, err := totgstream.New(opts)
	test.That(t, err, test.ShouldBeNil)
	keep := max(1, int(math.Ceil(horizon.Seconds()/benchDt)))
	return &trajexLimiter{
		t: t, l: l, sess: sess, lookahead: lookahead, keep: keep, last: slices.Clone(q0),
		rebaseAt: 5 * time.Millisecond, Kinds: map[totgstream.ExtendKind]int{},
	}
}

// newTrajex returns a newLimiter for one (lookahead, horizon) setting.
func newTrajex(lookahead float64, horizon time.Duration) newLimiter {
	return func(t testing.TB, l Limits, q0 []float64) limiter {
		return newTrajexLimiterL(t, l, q0, lookahead, horizon)
	}
}

func (tl *trajexLimiter) Name() string {
	return fmt.Sprintf("trajex_L%.0fms_H%dt", tl.lookahead*1000, tl.keep)
}

func (tl *trajexLimiter) Close() { tl.sess.Close() }

func (tl *trajexLimiter) Step(q, dq, _ []float64) ([]float64, Limited) {
	ctx := context.Background()
	scale := math.Max(1, tl.lookahead/benchDt)
	next := make([]float64, len(q))
	for i := range q {
		next[i] = math.Min(math.Max(q[i]+dq[i]*scale, tl.l.Lo[i]), tl.l.Hi[i])
	}
	// A near-zero solver step means settle: let trajex finish to tl.last and come to rest, as Apply does with a
	// zero step. Extending with the lagging q here would turn the path back on itself on every settle.
	moving := slices.ContainsFunc(dq, func(d float64) bool { return math.Abs(d*scale) > 1e-4 })
	if moving && !withinEps(next, tl.last, 1e-4) {
		batch, err := trajex.NewTensorMap()
		test.That(tl.t, err, test.ShouldBeNil)
		flat := append(slices.Clone(tl.last), next...)
		test.That(tl.t, batch.InsertFloat64s(totgstream.KeyWaypointsRads, []uint64{2, uint64(len(q))}, flat), test.ShouldBeNil)
		start := time.Now()
		res, err := tl.sess.Extend(ctx, batch)
		el := time.Since(start)
		batch.Close()
		if err != nil {
			// Drop the target like trajexSession.addJointPositionsToSession does; tl.last is unchanged.
			tl.Errors++
			goto sample
		}
		tl.Extends = append(tl.Extends, el)
		tl.Kinds[res.Kind]++
		if el > tl.rebaseAt {
			tl.sess.StartStaging()
			tl.Rebases++
		}
		if tl.prevLast != nil {
			var dot float64
			for i := range next {
				dot += (next[i] - tl.last[i]) * (tl.last[i] - tl.prevLast[i])
			}
			if dot < 0 {
				tl.Reversals++
			}
		}
		tl.prevLast, tl.last = tl.last, next
	}
sample:
	// HasActiveTrajectory stays true after the first Extend, so it can't detect exhaustion; an exhausted
	// session's SampleNext returns zero-length tensors, which positionsFromOutput maps to nil.
	if tl.sess.HasActiveTrajectory() && len(tl.queue) < tl.keep {
		out, err := trajex.NewTensorMap()
		test.That(tl.t, err, test.ShouldBeNil)
		test.That(tl.t, tl.sess.SampleNext(ctx, tl.keep-len(tl.queue), out), test.ShouldBeNil)
		tl.queue = append(tl.queue, positionsFromOutput(tl.t, out)...)
		out.Close()
	}
	step := make([]float64, len(q))
	if len(tl.queue) == 0 {
		return step, 0
	}
	p := tl.queue[0]
	tl.queue = tl.queue[1:]
	var by Limited
	for i := range q {
		step[i] = p[i] - q[i]
		if math.Abs(step[i]-dq[i]) > 1e-9 {
			by = LimitedJointSpeed
		}
	}
	return step, by
}

func withinEps(a, b []float64, eps float64) bool {
	for i := range a {
		if math.Abs(a[i]-b[i]) > eps {
			return false
		}
	}
	return true
}

// positionsFromOutput reads the sampled configurations (rank-2, row-major [n, dof]); nil for an exhausted
// session, which answers with zero-length tensors.
func positionsFromOutput(t testing.TB, out *trajex.TensorMap) [][]float64 {
	t.Helper()
	tShape, _, ok, err := out.ViewFloat64s(totgstream.KeySampleTimesSec)
	test.That(t, err, test.ShouldBeNil)
	if !ok || len(tShape) == 0 || tShape[0] == 0 {
		return nil
	}
	cShape, data, ok, err := out.ViewFloat64s(totgstream.KeyConfigurationsRads)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, len(cShape), test.ShouldEqual, 2)
	n, dof := int(cShape[0]), int(cShape[1])
	ps := make([][]float64, n)
	for i := range ps {
		ps[i] = slices.Clone(data[i*dof : (i+1)*dof])
	}
	return ps
}

// ExtendStats implements extendStats.
func (tl *trajexLimiter) ExtendStats() (p50, p99, maxD time.Duration, pivots, staged, rebases, reversals, errs int) {
	k := tl.Kinds
	return pctile(tl.Extends, 0.5), pctile(tl.Extends, 0.99), pctile(tl.Extends, 1),
		k[totgstream.ExtendPivot],
		k[totgstream.ExtendStagedBranchSampled] + k[totgstream.ExtendStagedUnsamplable] + k[totgstream.ExtendStagedAgain],
		tl.Rebases, tl.Reversals, tl.Errors
}

func TestLimiterComparison(t *testing.T) {
	if testing.Short() || os.Getenv("SERVO_LIMITER_BENCH") == "" {
		t.Skip("benchmark: set SERVO_LIMITER_BENCH=1")
	}
	tick := time.Duration(benchDt * float64(time.Second))
	limiters := []newLimiter{newApply}
	for _, L := range []float64{benchDt, 0.05, 0.1, 0.2} {
		limiters = append(limiters, newTrajex(L, tick))
	}
	limiters = append(limiters, newTrajex(0.2, 100*time.Millisecond)) // the TempStream-style runway, for contrast
	keep := map[string]bool{"circle_50": true, "teleop_ab4": true, "policy_aligned": true, "reversal": true}
	var results []benchResult
	for _, model := range []string{"so101", "ur5e"} {
		for _, path := range append(loadPaths(t), adversarialPaths(t, model)...) {
			if !keep[path.Name] {
				continue
			}
			for _, nl := range limiters {
				runtime.GC()
				r := runPath(t, model, path, newDLSSolver(), nl)
				t.Logf("%-5s %-15s %-20s rms=%6.2f max=%7.2f react=%6.1fms vviol=%d aviol=%d extP99=%v rev=%d staged=%d rebases=%d errs=%d",
					r.Model, r.Path, r.Limiter, r.RMSmm, r.MaxMM, r.ReactionMs, r.VelViolations, r.AccViolations,
					r.ExtendP99, r.PathReversals, r.Staged, r.Rebases, r.ExtendErrors)
				results = append(results, r)
			}
		}
	}
	if out := os.Getenv("SERVO_BENCH_OUT"); out != "" {
		b, err := json.MarshalIndent(results, "", "  ")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, os.WriteFile(out, b, 0o644), test.ShouldBeNil)
	}
}

func TestTrajexLongSession(t *testing.T) {
	if os.Getenv("SERVO_LIMITER_BENCH") == "" {
		t.Skip("benchmark: set SERVO_LIMITER_BENCH=1")
	}
	var circle benchPath
	for _, p := range loadPaths(t) {
		if p.Name == "circle_50" {
			circle = p
		}
	}
	long := benchPath{Name: "circle_50_x10"}
	span := circle.T[len(circle.T)-1] - circle.T[0] + benchDt
	for r := 0; r < 10; r++ {
		for i := range circle.T {
			long.T = append(long.T, circle.T[i]-circle.T[0]+float64(r)*span)
			long.XYZ = append(long.XYZ, circle.XYZ[i])
		}
	}
	for _, model := range []string{"so101", "ur5e"} {
		var tl *trajexLimiter
		nl := func(t testing.TB, l Limits, q0 []float64) limiter {
			// Task 4's best setting by the decision rule: nothing passed, so the lowest worst-case RMS ratio, L=50 ms, H=1 tick.
			tl = newTrajexLimiterL(t, l, q0, 0.05, time.Duration(benchDt*float64(time.Second)))
			return tl
		}
		r := runPath(t, model, long, newDLSSolver(), nl)
		n := len(tl.Extends)
		first, lastTenth := slices.Clone(tl.Extends[:n/10]), slices.Clone(tl.Extends[n-n/10:])
		t.Logf("%s extends=%d p99 first10%%=%v last10%%=%v rebases=%d errs=%d rms=%.2f",
			model, n, pctile(first, 0.99), pctile(lastTenth, 0.99), tl.Rebases, tl.Errors, r.RMSmm)
	}
}
