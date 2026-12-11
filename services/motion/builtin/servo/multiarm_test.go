package servo

import (
	"context"
	"math"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// sharedWorld is a concurrency-safe World whose states the loops publish into.
type sharedWorld struct {
	mu     sync.Mutex
	fs     *referenceframe.FrameSystem
	states map[string]ArmState
}

func (w *sharedWorld) get() (*referenceframe.FrameSystem, map[string]ArmState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cp := make(map[string]ArmState, len(w.states))
	for k, v := range w.states {
		cp[k] = v
	}
	return w.fs, cp
}

func (w *sharedWorld) publisher(name string, clk *fakeClock, speed float64) func([]float64, time.Duration) {
	return func(q []float64, t time.Duration) {
		w.mu.Lock()
		w.states[name] = ArmState{Q: q, At: clk.Now(), TBrake: t, SpeedMPS: speed}
		w.mu.Unlock()
	}
}

// armLoop is a loop on frame name of w.fs with a perfect arm, guarded by a Clearance.
func armLoop(t *testing.T, w *sharedWorld, name string, clk *fakeClock, rate, buffer float64) (*Loop, *fakeStreamer) {
	t.Helper()
	model := w.fs.Frame(name).(referenceframe.Model)
	lim := testLimits(t, model)
	lim.TightenLinear(0.25)
	out := newFakeStreamer()
	c, err := NewClearance(ClearanceConfig{Arm: name, BufferMM: buffer, OtherSpeedMPS: 0.25, World: w.get}, ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	read := func(context.Context) ([]float64, error) {
		if p := out.points(); len(p) > 0 {
			return p[len(p)-1].Positions, nil
		}
		return ur5eHome, nil
	}
	l, err := NewLoop(model, ur5eHome, read, newDLSSolver(), lim, out, clk.Now, LoopConfig{
		RateHz: rate, Timeout: 10 * time.Second, Ramp: 200 * time.Millisecond, T0: clk.Now(),
		Clearance: c.Prepare, SlowZoneMM: 60, Publish: w.publisher(name, clk, lim.MaxLinear),
	})
	test.That(t, err, test.ShouldBeNil)
	return l, out
}

// trueMinDist is the plain distance between the two arms' moving geometry at their current states.
func trueMinDist(t *testing.T, w *sharedWorld) float64 {
	t.Helper()
	fs, states := w.get()
	in, err := inputsFor(fs, states)
	test.That(t, err, test.ShouldBeNil)
	geoms, err := referenceframe.FrameSystemGeometriesForFrames(fs, in.ToLinearInputs(), map[string]bool{"left": true, "right": true})
	test.That(t, err, test.ShouldBeNil)
	best := math.Inf(1)
	for _, a := range geoms["left"].Geometries() {
		for _, b := range geoms["right"].Geometries() {
			d, err := a.DistanceFrom(b)
			test.That(t, err, test.ShouldBeNil)
			best = math.Min(best, d)
		}
	}
	return best
}

func TestTwoLoopRace(t *testing.T) {
	const buffer = 10.0
	clk := &fakeClock{t: time.Unix(1000, 0)}
	const gap = 1500.0 // the arms start 280 mm apart
	w := &sharedWorld{fs: twoArmFS(t, gap, nil), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: clk.Now()}, "right": {Q: ur5eHome, At: clk.Now()},
	}}
	left, _ := armLoop(t, w, "left", clk, 50, buffer)
	right, _ := armLoop(t, w, "right", clk, 30, buffer)
	held := map[*Loop]bool{}
	m := w.fs.Frame("left").(referenceframe.Model)
	home, err := m.Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	mid := spatialmath.NewPose(r3.Vector{X: -gap / 2, Z: 300}, home.Orientation()) // in each arm's own base frame: the midpoint
	rng := rand.New(rand.NewSource(1))
	next := map[*Loop]time.Time{left: clk.Now(), right: clk.Now()}
	period := map[*Loop]time.Duration{left: 20 * time.Millisecond, right: 33 * time.Millisecond}
	minDist := math.Inf(1)
	crossArm := false
	for step := 0; step < 4000; step++ { // 4 s at 1 ms
		clk.Advance(time.Millisecond)
		for _, l := range []*Loop{left, right} {
			if clk.Now().Before(next[l]) {
				continue
			}
			test.That(t, l.SetTarget(mid, [6]float64{}), test.ShouldBeTrue)
			test.That(t, l.Tick(context.Background()), test.ShouldBeNil)
			next[l] = clk.Now().Add(period[l] + time.Duration(rng.Intn(7)-3)*time.Millisecond)
			minDist = math.Min(minDist, trueMinDist(t, w))
			if st := l.Status(); slices.Contains(st.LimitedBy, LimitCollision) {
				held[l] = true
				p := st.ClosestPair
				crossArm = crossArm || (strings.HasPrefix(p[0], "left:") && strings.HasPrefix(p[1], "right:")) ||
					(strings.HasPrefix(p[0], "right:") && strings.HasPrefix(p[1], "left:"))
			}
		}
	}
	test.That(t, held[left] && held[right], test.ShouldBeTrue) // the arms really met
	test.That(t, crossArm, test.ShouldBeTrue)
	test.That(t, minDist, test.ShouldBeGreaterThanOrEqualTo, buffer)
	test.That(t, left.Status().State, test.ShouldNotEqual, StateFaulted)
	test.That(t, right.Status().State, test.ShouldNotEqual, StateFaulted)
}

func TestSelfCollisionHolds(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	w := &sharedWorld{fs: twoArmFS(t, 5000, nil), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: clk.Now()}, "right": {Q: ur5eHome, At: clk.Now()},
	}}
	l, out := armLoop(t, w, "left", clk, 50, 10)
	home, err := w.fs.Frame("left").(referenceframe.Model).Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	fold := spatialmath.NewPose(r3.Vector{X: -80, Z: 60}, home.Orientation()) // into its own base
	sawHold := false
	for i := 0; i < 200; i++ {
		clk.Advance(testDT)
		test.That(t, l.SetTarget(fold, [6]float64{}), test.ShouldBeTrue)
		test.That(t, l.Tick(context.Background()), test.ShouldBeNil)
		sawHold = sawHold || slices.Contains(l.Status().LimitedBy, LimitCollision)
	}
	test.That(t, sawHold, test.ShouldBeTrue)
	chain := []string{"base_link", "shoulder_link", "upper_arm_link", "forearm_link", "wrist_1_link", "wrist_2_link", "ee_link"}
	idx := func(label string) int {
		for i, n := range chain {
			if strings.HasSuffix(label, n) {
				return i
			}
		}
		return -1
	}
	for _, pt := range out.points() {
		in, err := inputsFor(w.fs, map[string]ArmState{"left": {Q: pt.Positions}, "right": {Q: ur5eHome}})
		test.That(t, err, test.ShouldBeNil)
		geoms, err := referenceframe.FrameSystemGeometriesForFrames(w.fs, in.ToLinearInputs(), map[string]bool{"left": true})
		test.That(t, err, test.ShouldBeNil)
		gs := geoms["left"].Geometries()
		for i, a := range gs {
			for _, b := range gs[i+1:] {
				ia, ib := idx(a.Label()), idx(b.Label())
				test.That(t, ia >= 0 && ib >= 0, test.ShouldBeTrue) // an unknown label would silently skip the oracle
				if math.Abs(float64(ia-ib)) <= 2 {
					continue
				}
				d, err := a.DistanceFrom(b)
				test.That(t, err, test.ShouldBeNil)
				test.That(t, d, test.ShouldBeGreaterThanOrEqualTo, 10.0-1)
			}
		}
	}
}

func TestEscapeFromInsideMargin(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	m := loadModel(t, "ur5e")
	x := tcpXMM(t, m, ur5eHome)
	wall, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{X: x - 110}), r3.Vector{X: 20, Y: 2000, Z: 2000}, "wall")
	test.That(t, err, test.ShouldBeNil)
	w := &sharedWorld{fs: twoArmFS(t, 5000, wall), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: clk.Now()}, "right": {Q: ur5eHome, At: clk.Now()},
	}}
	probe, err := NewClearance(ClearanceConfig{Arm: "left", BufferMM: 0, World: w.get}, ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	check, err := probe.Prepare(clk.Now())
	test.That(t, err, test.ShouldBeNil)
	d0, pair, err := check(ur5eHome, 0)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pair[1], test.ShouldEqual, "wall")
	buffer := d0 + 20 // start 20 mm inside the margin

	l, out := armLoop(t, w, "left", clk, 50, buffer)
	home, err := m.Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	in := spatialmath.NewPose(home.Point().Add(r3.Vector{X: -100}), home.Orientation())
	for i := 0; i < 50; i++ {
		clk.Advance(testDT)
		test.That(t, l.SetTarget(in, [6]float64{}), test.ShouldBeTrue)
		test.That(t, l.Tick(context.Background()), test.ShouldBeNil)
	}
	for _, pt := range out.points() {
		test.That(t, tcpXMM(t, m, pt.Positions), test.ShouldBeGreaterThan, x-1) // never deeper
	}
	away := spatialmath.NewPose(home.Point().Add(r3.Vector{X: 100}), home.Orientation())
	for i := 0; i < 50; i++ {
		clk.Advance(testDT)
		test.That(t, l.SetTarget(away, [6]float64{}), test.ShouldBeTrue)
		test.That(t, l.Tick(context.Background()), test.ShouldBeNil)
	}
	test.That(t, tcpXMM(t, m, l.Status().QCmd), test.ShouldBeGreaterThan, x+20)
}

func BenchmarkClearanceTwoUR5e(b *testing.B) {
	now := time.Unix(1000, 0)
	wall, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{Z: -10}), r3.Vector{X: 2000, Y: 2000, Z: 20}, "table")
	if err != nil {
		b.Fatal(err)
	}
	w := &staticWorld{fs: twoArmFS(b, 1500, wall), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: now}, "right": {Q: ur5eHome, At: now},
	}}
	c := newClearance(b, w, "left", 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ { // one tick's worth: Prepare + s0, s1, tail end
		check, err := c.Prepare(now)
		if err != nil {
			b.Fatal(err)
		}
		for j := 0; j < 3; j++ {
			if _, _, err := check(ur5eHome, 100*time.Millisecond); err != nil {
				b.Fatal(err)
			}
		}
	}
}
