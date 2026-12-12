package servo

import (
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// planeClearance is a fake Clearance: the slack is the distance from the TCP to a wall x = wallMM.
func planeClearance(m referenceframe.Model, wallMM float64, fail func() bool) func(time.Time) (Check, error) {
	return func(time.Time) (Check, error) {
		return func(q []float64, _ time.Duration) (float64, [2]string, error) {
			if fail != nil && fail() {
				return 0, [2]string{}, errors.New("boom")
			}
			p, _, err := FK(m, q)
			return p.X*mmPerM - wallMM, [2]string{"tcp", "wall"}, err // the wall is on the arm's −X side
		}, nil
	}
}

func tcpXMM(t *testing.T, m referenceframe.Model, q []float64) float64 {
	t.Helper()
	p, _ := mustFK(t, m, q)
	return p.X * mmPerM
}

func TestGuardHoldsAtWall(t *testing.T) {
	m := loadModel(t, "ur5e")
	wall := tcpXMM(t, m, ur5eHome) - 50
	var published [][]float64
	r := newRig(t, rigOpts{cfg: func(c *LoopConfig) {
		c.Clearance = planeClearance(m, wall, nil)
		c.SlowZoneMM = 60
		c.Publish = func(q []float64, _ time.Duration) { published = append(published, q) }
	}})
	p0, err := m.Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	through := spatialmath.NewPose(p0.Point().Add(r3.Vector{X: -200}), p0.Orientation())
	test.That(t, r.l.SetTarget(through, [6]float64{}), test.ShouldBeTrue)

	for i := 0; i < 150; i++ { // 3 s, past the 1 s stall window
		test.That(t, r.tick(), test.ShouldBeNil)
		test.That(t, r.l.SetTarget(through, [6]float64{}), test.ShouldBeTrue) // keep the dead-man fed
	}
	for _, pt := range r.out.points() {
		test.That(t, tcpXMM(t, m, pt.Positions)-wall, test.ShouldBeGreaterThan, -1.0)
	}
	st := r.l.Status()
	test.That(t, slices.Contains(st.LimitedBy, LimitCollision), test.ShouldBeTrue)
	test.That(t, st.State, test.ShouldNotEqual, StateStalled)
	test.That(t, st.ClosestPair, test.ShouldResemble, [2]string{"tcp", "wall"})
	test.That(t, len(published), test.ShouldEqual, len(r.out.points()))
	test.That(t, published[len(published)-1], test.ShouldResemble, r.out.points()[len(r.out.points())-1].Positions)

	back := spatialmath.NewPose(p0.Point().Add(r3.Vector{X: 100}), p0.Orientation())
	before := tcpXMM(t, m, st.QCmd)
	for i := 0; i < 25; i++ {
		test.That(t, r.l.SetTarget(back, [6]float64{}), test.ShouldBeTrue)
		test.That(t, r.tick(), test.ShouldBeNil)
	}
	test.That(t, tcpXMM(t, m, r.l.Status().QCmd), test.ShouldBeGreaterThan, before+10)
}

func TestGuardClearanceErrorFaults(t *testing.T) {
	m := loadModel(t, "ur5e")
	r := newRig(t, rigOpts{cfg: func(c *LoopConfig) {
		c.Clearance = planeClearance(m, 1e6, func() bool { return true })
		c.SlowZoneMM = 60
	}})
	var err error
	for i := 0; i < maxSolverFail && err == nil; i++ {
		err = r.tick()
	}
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, r.l.Status().State, test.ShouldEqual, StateFaulted)
	test.That(t, r.l.Err().Error(), test.ShouldContainSubstring, "clearance")
}

func TestGuardNilKeepsBehavior(t *testing.T) {
	r := newRig(t, rigOpts{})
	r.ticks(t, 5)
	st := r.l.Status()
	test.That(t, slices.Contains(st.LimitedBy, LimitCollision), test.ShouldBeFalse)
	test.That(t, st.ClosestPair, test.ShouldResemble, [2]string{})
}

func TestGuardBrakesFromSpeed(t *testing.T) {
	m := loadModel(t, "ur5e")
	wall := tcpXMM(t, m, ur5eHome) - 100
	r := newRig(t, rigOpts{cfg: func(c *LoopConfig) {
		c.Clearance = planeClearance(m, wall, nil)
		c.SlowZoneMM = 1
	}})
	p0, err := m.Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	through := spatialmath.NewPose(p0.Point().Add(r3.Vector{X: -500}), p0.Orientation())
	limited, minSlack := false, math.Inf(1)
	for i := 0; i < 150; i++ {
		test.That(t, r.l.SetTarget(through, [6]float64{}), test.ShouldBeTrue)
		test.That(t, r.tick(), test.ShouldBeNil)
		limited = limited || slices.Contains(r.l.Status().LimitedBy, LimitCollision)
		minSlack = math.Min(minSlack, tcpXMM(t, m, r.l.Status().QCmd)-wall)
	}
	for _, pt := range r.out.points() {
		test.That(t, tcpXMM(t, m, pt.Positions)-wall, test.ShouldBeGreaterThan, -1.0)
	}
	test.That(t, limited, test.ShouldBeTrue)
}

func TestGuardEscapeFromInside(t *testing.T) {
	m := loadModel(t, "ur5e")
	wall := tcpXMM(t, m, ur5eHome) + 20
	setup := func() (*rig, spatialmath.Pose) {
		r := newRig(t, rigOpts{cfg: func(c *LoopConfig) {
			c.Clearance = planeClearance(m, wall, nil)
			c.SlowZoneMM = 60
		}})
		p0, err := m.Transform(ur5eHome)
		test.That(t, err, test.ShouldBeNil)
		return r, p0
	}
	r, p0 := setup()
	deeper := spatialmath.NewPose(p0.Point().Add(r3.Vector{X: -100}), p0.Orientation())
	for i := 0; i < 50; i++ {
		test.That(t, r.l.SetTarget(deeper, [6]float64{}), test.ShouldBeTrue)
		test.That(t, r.tick(), test.ShouldBeNil)
	}
	for _, pt := range r.out.points() {
		test.That(t, tcpXMM(t, m, pt.Positions)-wall, test.ShouldBeGreaterThan, -20.5)
	}

	r, p0 = setup()
	out := spatialmath.NewPose(p0.Point().Add(r3.Vector{X: 100}), p0.Orientation())
	for i := 0; i < 50; i++ {
		test.That(t, r.l.SetTarget(out, [6]float64{}), test.ShouldBeTrue)
		test.That(t, r.tick(), test.ShouldBeNil)
	}
	test.That(t, tcpXMM(t, m, r.l.Status().QCmd)-wall, test.ShouldBeGreaterThan, 0.0)
}

func TestGuardSlowsBeforeWall(t *testing.T) {
	m := loadModel(t, "ur5e")
	wall := tcpXMM(t, m, ur5eHome) - 40
	guarded := newRig(t, rigOpts{cfg: func(c *LoopConfig) {
		c.Clearance = planeClearance(m, wall, nil)
		c.SlowZoneMM = 60
	}})
	free := newRig(t, rigOpts{})
	p0, err := m.Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	through := spatialmath.NewPose(p0.Point().Add(r3.Vector{X: -200}), p0.Orientation())
	lastStep := func(r *rig) float64 {
		pts := r.out.points()
		prev := ur5eHome
		if len(pts) > 1 {
			prev = pts[len(pts)-2].Positions
		}
		n := 0.0
		for i, v := range pts[len(pts)-1].Positions {
			n += (v - prev[i]) * (v - prev[i])
		}
		return math.Sqrt(n)
	}
	slowed := false
	for i := 0; i < 100; i++ {
		for _, r := range []*rig{guarded, free} {
			test.That(t, r.l.SetTarget(through, [6]float64{}), test.ShouldBeTrue)
			test.That(t, r.tick(), test.ShouldBeNil)
		}
		sl := guarded.l.Status().ClearanceMM
		gs, fs := lastStep(guarded), lastStep(free)
		// g = slack/zone: at 8-15 mm of 60 the slow rule alone cuts the step to under 40% (the brake ramp alone leaves 50-80%)
		if sl > 8 && sl < 15 && gs > 0 && gs < 0.4*fs {
			slowed = true
		}
	}
	test.That(t, slowed, test.ShouldBeTrue)
}

func TestGuardFlatSlackInsideMarginMoves(t *testing.T) {
	m := loadModel(t, "ur5e")
	n := 0.0
	r := newRig(t, rigOpts{cfg: func(c *LoopConfig) {
		c.SlowZoneMM = 60
		c.Clearance = func(time.Time) (Check, error) {
			return func([]float64, time.Duration) (float64, [2]string, error) {
				n++
				return -5 - 1e-9*n, [2]string{"link", "table"}, nil // inside the margin, motion-independent, noise reads deeper each call
			}, nil
		}
	}})
	p0, err := m.Transform(ur5eHome)
	test.That(t, err, test.ShouldBeNil)
	side := spatialmath.NewPose(p0.Point().Add(r3.Vector{Y: 50}), p0.Orientation())
	for i := 0; i < 100; i++ {
		test.That(t, r.l.SetTarget(side, [6]float64{}), test.ShouldBeTrue)
		test.That(t, r.tick(), test.ShouldBeNil)
	}
	p1, _, err := FK(m, r.l.Status().QCmd)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, p1.Y*mmPerM-p0.Point().Y, test.ShouldBeGreaterThan, 10.0)
}
