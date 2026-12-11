package servo

import (
	"math"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// twoArmFS mounts UR5e "left" at the origin and "right" at x = −gap mm, turned to face it (at ur5eHome a UR5e
// reaches toward its own −X), plus an optional static box "wall".
func twoArmFS(t testing.TB, gap float64, wall spatialmath.Geometry) *referenceframe.FrameSystem {
	t.Helper()
	fs := referenceframe.NewEmptyFrameSystem("test")
	left := loadModelNamed(t, "left")
	right := loadModelNamed(t, "right")
	lo, err := referenceframe.NewStaticFrame("left_origin", spatialmath.NewZeroPose())
	test.That(t, err, test.ShouldBeNil)
	ro, err := referenceframe.NewStaticFrame("right_origin",
		spatialmath.NewPose(r3.Vector{X: -gap}, &spatialmath.OrientationVectorDegrees{OZ: 1, Theta: 180}))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.AddFrame(lo, fs.World()), test.ShouldBeNil)
	test.That(t, fs.AddFrame(left, lo), test.ShouldBeNil)
	test.That(t, fs.AddFrame(ro, fs.World()), test.ShouldBeNil)
	test.That(t, fs.AddFrame(right, ro), test.ShouldBeNil)
	if wall != nil {
		w, err := referenceframe.NewStaticFrameWithGeometry("wall", spatialmath.NewZeroPose(), wall)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, fs.AddFrame(w, fs.World()), test.ShouldBeNil)
	}
	return fs
}

// staticWorld is a World over a fixed frame system and a mutable state map.
type staticWorld struct {
	fs     *referenceframe.FrameSystem
	states map[string]ArmState
}

func (w *staticWorld) get() (*referenceframe.FrameSystem, map[string]ArmState) { return w.fs, w.states }

func newClearance(t testing.TB, w *staticWorld, arm string, buffer float64) *Clearance {
	t.Helper()
	c, err := NewClearance(ClearanceConfig{Arm: arm, BufferMM: buffer, OtherSpeedMPS: 0.25, World: w.get}, w.states[arm].Q)
	test.That(t, err, test.ShouldBeNil)
	return c
}

func TestClearanceTwoArmsFarApart(t *testing.T) {
	now := time.Unix(1000, 0)
	w := &staticWorld{fs: twoArmFS(t, 3000, nil), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: now}, "right": {Q: ur5eHome, At: now},
	}}
	c := newClearance(t, w, "left", 10)
	check, err := c.Prepare(now)
	test.That(t, err, test.ShouldBeNil)
	s, pair, err := check(ur5eHome, 0)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, s, test.ShouldBeGreaterThan, 0)
	test.That(t, math.IsInf(s, 0), test.ShouldBeFalse)
	test.That(t, pair[0], test.ShouldStartWith, "left:")
}

func TestClearanceOtherArmInflation(t *testing.T) {
	now := time.Unix(1000, 0)
	w := &staticWorld{fs: twoArmFS(t, 1300, nil), states: map[string]ArmState{ // closest arm pair 107 mm: below every checked self pair
		"left": {Q: ur5eHome, At: now}, "right": {Q: ur5eHome, At: now, SpeedMPS: 0.5, TBrake: 100 * time.Millisecond},
	}}
	c := newClearance(t, w, "left", 10)
	check, err := c.Prepare(now)
	test.That(t, err, test.ShouldBeNil)
	s0, p0, err := check(ur5eHome, 0)
	test.That(t, err, test.ShouldBeNil)
	s1, p1, err := check(ur5eHome, 200*time.Millisecond)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, p0[1], test.ShouldStartWith, "right:")
	test.That(t, p1[1], test.ShouldStartWith, "right:")
	test.That(t, s0-s1, test.ShouldAlmostEqual, 1000*0.5*0.2, 1e-6) // 0.5 m/s × 0.2 s more horizon
}

func TestClearanceFixedLinksAndIgnoredPairs(t *testing.T) {
	now := time.Unix(1000, 0)
	w := &staticWorld{fs: twoArmFS(t, 3000, nil), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: now}, "right": {Q: ur5eHome, At: now},
	}}
	c := newClearance(t, w, "left", 10)
	for _, l := range []string{"base_link", "shoulder_link", "forearm_link", "wrist_1_link", "wrist_2_link", "ee_link"} {
		_, ok := c.g.movers["left:"+l]
		test.That(t, ok, test.ShouldBeTrue)
	}
	test.That(t, c.g.fixed["left:wrist_1_link"], test.ShouldBeFalse) // wrist links move with the arm
	test.That(t, c.g.fixed["left:wrist_2_link"], test.ShouldBeFalse)
	baseFixed := false
	for label := range c.g.fixed {
		if label == "left:base_link" || label == "left:base" {
			baseFixed = true
		}
	}
	test.That(t, baseFixed, test.ShouldBeTrue)
	test.That(t, c.ignored[pairKey("left:forearm_link", "left:wrist_2_link")], test.ShouldBeTrue) // 2 joints apart
	test.That(t, c.ignored[pairKey("left:base_link", "left:shoulder_link")], test.ShouldBeTrue)   // adjacent
	test.That(t, c.ignored[pairKey("left:base_link", "left:ee_link")], test.ShouldBeFalse)        // a real fold, 6 apart
	for pair := range c.ignored {
		test.That(t, pair[0], test.ShouldStartWith, "left:")
		test.That(t, pair[1], test.ShouldStartWith, "left:")
	}
}

func TestClearanceWall(t *testing.T) {
	now := time.Unix(1000, 0)
	m := loadModel(t, "ur5e")
	x := tcpXMM(t, m, ur5eHome)
	wall, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{X: x - 110}), r3.Vector{X: 20, Y: 2000, Z: 2000}, "wall")
	test.That(t, err, test.ShouldBeNil)
	w := &staticWorld{fs: twoArmFS(t, 5000, wall), states: map[string]ArmState{
		"left": {Q: ur5eHome, At: now}, "right": {Q: ur5eHome, At: now},
	}}
	c := newClearance(t, w, "left", 10)
	check, err := c.Prepare(now)
	test.That(t, err, test.ShouldBeNil)
	s, pair, err := check(ur5eHome, 0)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pair[1], test.ShouldEqual, "wall")
	test.That(t, s, test.ShouldBeLessThan, 100-10+1) // the TCP geometry is at most 100 mm from the wall's face
}

func TestClearanceMissingStateErrors(t *testing.T) {
	now := time.Unix(1000, 0)
	w := &staticWorld{fs: twoArmFS(t, 3000, nil), states: map[string]ArmState{"left": {Q: ur5eHome, At: now}}}
	_, err := NewClearance(ClearanceConfig{Arm: "left", BufferMM: 10, World: w.get}, ur5eHome)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "right")
}

func TestClearanceFutureStateDoesNotShrinkMargin(t *testing.T) {
	now := time.Unix(1000, 0)
	slack := func(at time.Time) float64 {
		w := &staticWorld{fs: twoArmFS(t, 1300, nil), states: map[string]ArmState{
			"left": {Q: ur5eHome, At: now}, "right": {Q: ur5eHome, At: at, SpeedMPS: 0.5, TBrake: 100 * time.Millisecond},
		}}
		check, err := newClearance(t, w, "left", 10).Prepare(now)
		test.That(t, err, test.ShouldBeNil)
		s, _, err := check(ur5eHome, 0)
		test.That(t, err, test.ShouldBeNil)
		return s
	}
	test.That(t, slack(now.Add(50*time.Millisecond)), test.ShouldAlmostEqual, slack(now), 1e-6)
}
