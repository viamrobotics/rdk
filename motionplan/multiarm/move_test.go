package multiarm

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// fakeArm plays a streamed trajectory back in real time, so the monitor sees it move. Like a
// controller, its position follows the clock, not how promptly its goroutine is scheduled.
type fakeArm struct {
	mu        sync.Mutex
	pos       []referenceframe.Input
	playing   []arm.TrajectoryPoint
	start     time.Time
	received  []arm.TrajectoryPoint
	streamErr error
	// driftMM is added to the reported joint once the arm starts moving, to fake a grip slipping.
	driftMM float64
	moving  bool
	stops   atomic.Int32
	extra   map[string]interface{}
}

func newFakeArm(pos float64) *fakeArm {
	return &fakeArm{pos: []referenceframe.Input{pos}}
}

func (f *fakeArm) MoveThroughJointPositionsStreamed(
	ctx context.Context,
	batches <-chan []arm.TrajectoryPoint,
	responses chan<- arm.Response,
	extra map[string]interface{},
) error {
	var traj []arm.TrajectoryPoint
	for batch := range batches {
		traj = append(traj, batch...)
		responses <- arm.Response{}
	}
	f.mu.Lock()
	f.received = append(f.received, traj...)
	f.extra = extra
	f.moving = true
	if f.streamErr != nil {
		f.mu.Unlock()
		return f.streamErr
	}
	// Play on the shared clock, as a driver that honors the start time does.
	f.start = time.Now()
	if us, ok := extra[StartAtExtraKey].(int64); ok {
		f.start = time.UnixMicro(us)
	}
	f.playing = traj
	end := f.start.Add(traj[len(traj)-1].Time)
	f.mu.Unlock()

	select {
	case <-ctx.Done():
		f.hold()
		return ctx.Err()
	case <-time.After(time.Until(end)):
		f.hold()
		return nil
	}
}

// hold stops playback where the trajectory is now.
func (f *fakeArm) hold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos = f.positionLocked()
	f.playing = nil
}

func (f *fakeArm) positionLocked() []referenceframe.Input {
	if f.playing == nil {
		return f.pos
	}
	t := time.Since(f.start)
	traj := f.playing
	if t <= 0 {
		return traj[0].Positions
	}
	for k := 1; k < len(traj); k++ {
		if t <= traj[k].Time {
			frac := float64(t-traj[k-1].Time) / float64(traj[k].Time-traj[k-1].Time)
			return lerp(traj[k-1].Positions, traj[k].Positions, frac)
		}
	}
	return traj[len(traj)-1].Positions
}

func (f *fakeArm) JointPositions(context.Context, map[string]interface{}) ([]referenceframe.Input, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]referenceframe.Input{}, f.positionLocked()...)
	if f.moving {
		out[0] += f.driftMM
	}
	return out, nil
}

func (f *fakeArm) Stop(context.Context, map[string]interface{}) error {
	f.stops.Add(1)
	return nil
}

func (f *fakeArm) trajectory() []arm.TrajectoryPoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.received
}

// testScene is two prismatic "arms" along X from the same origin, each with a grip frame on its
// end, so the grips coincide whenever both arms are at the same position.
func testScene(t *testing.T, a, b *fakeArm) (*referenceframe.FrameSystem, []Member) {
	t.Helper()
	fs := referenceframe.NewEmptyFrameSystem("multiarm")
	for _, name := range []string{"arm", "arm-2"} {
		f, err := referenceframe.NewTranslationalFrame(name, r3.Vector{X: 1}, referenceframe.Limit{Min: -1000, Max: 1000})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, fs.AddFrame(f, fs.World()), test.ShouldBeNil)
		grip, err := referenceframe.NewStaticFrame(name+"_grip", spatialmath.NewZeroPose())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, fs.AddFrame(grip, f), test.ShouldBeNil)
	}
	return fs, []Member{{Arm: a, Name: "arm"}, {Arm: b, Name: "arm-2"}}
}

// testTrajectories moves the arms through positions as a hover, a work move and a retreat; the
// second arm runs gap ahead of the first.
func testTrajectories(gap float64, positions ...float64) []motionplan.Trajectory {
	traj := func(ps ...float64) motionplan.Trajectory {
		var out motionplan.Trajectory
		for _, p := range ps {
			out = append(out, referenceframe.FrameSystemInputs{"arm": {p}, "arm-2": {p + gap}})
		}
		return out
	}
	n := len(positions)
	return []motionplan.Trajectory{traj(positions[:2]...), traj(positions[1 : n-1]...), traj(positions[n-2:]...)}
}

func gripLink(offsetX float64) motionplan.RelativePoseConstraint {
	return motionplan.RelativePoseConstraint{
		FrameA:                   "arm_grip",
		FrameB:                   "arm-2_grip",
		Offset:                   spatialmath.NewPoseFromPoint(r3.Vector{X: offsetX}),
		PositionToleranceMM:      5,
		OrientationToleranceDegs: 0.5,
	}
}

// fastConfig keeps test motions around a second. The fake arms start a few milliseconds apart, as
// real ones do, so the speed has to stay realistic for the grips to stay within the limit.
func fastConfig(links ...motionplan.RelativePoseConstraint) Config {
	return Config{
		WaypointSpacing:  5 * time.Millisecond,
		MaxVelRadPerSec:  200,
		MaxAccRadPerSec2: 2000,
		MonitorInterval:  5 * time.Millisecond,
		Links:            links,
	}
}

func TestMoveDrivesBothArmsOnOneTimeline(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(0)
	fs, arms := testScene(t, a, b)

	before := time.Now().UnixMicro()
	res, err := Move(context.Background(), logger, fs, arms, fastConfig(gripLink(0)), testTrajectories(0, 0, 50, 100, 150, 200)...)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, res.Duration, test.ShouldBeGreaterThan, 0)
	test.That(t, res.WorstDeviationMM, test.ShouldBeLessThan, 5)

	// Both drivers get the same wall-clock start, set far enough ahead to take in the trajectory.
	start := a.extra[StartAtExtraKey]
	test.That(t, start, test.ShouldNotBeNil)
	test.That(t, b.extra[StartAtExtraKey], test.ShouldEqual, start)
	test.That(t, start.(int64), test.ShouldBeGreaterThanOrEqualTo, before+startLead(0).Microseconds())

	pa, pb := a.trajectory(), b.trajectory()
	test.That(t, len(pa), test.ShouldBeGreaterThan, 3)
	test.That(t, len(pa), test.ShouldEqual, len(pb))
	for i := range pa {
		test.That(t, pa[i].Time, test.ShouldEqual, pb[i].Time)
		test.That(t, pa[i].Positions[0], test.ShouldAlmostEqual, pb[i].Positions[0])
	}
	pos, err := a.JointPositions(context.Background(), nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pos[0], test.ShouldAlmostEqual, 200)
	test.That(t, a.stops.Load(), test.ShouldEqual, 0)
}

func TestMoveHoldsALinkAtAnOffset(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(30)
	fs, arms := testScene(t, a, b)

	_, err := Move(context.Background(), logger, fs, arms, fastConfig(gripLink(30)), testTrajectories(30, 0, 50, 100)...)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, a.stops.Load(), test.ShouldEqual, 0)
}

func TestMoveWithoutLinksWatchesNothing(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(0)
	b.driftMM = 20
	fs, arms := testScene(t, a, b)

	res, err := Move(context.Background(), logger, fs, arms, fastConfig(), testTrajectories(0, 0, 50, 100)...)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, res.WorstDeviationMM, test.ShouldEqual, 0)
	test.That(t, b.extra[StartAtExtraKey], test.ShouldNotBeNil)
}

func TestMoveStopsAllArmsWhenALinkDrifts(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(0)
	b.driftMM = 20
	fs, arms := testScene(t, a, b)

	_, err := Move(context.Background(), logger, fs, arms, fastConfig(gripLink(0)), testTrajectories(0, 0, 50, 100, 150, 200)...)
	test.That(t, errors.Is(err, ErrLinkDrifted), test.ShouldBeTrue)
	test.That(t, a.stops.Load(), test.ShouldBeGreaterThan, 0)
	test.That(t, b.stops.Load(), test.ShouldBeGreaterThan, 0)
}

func TestMoveCancelsAllArmsWhenOneFails(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(0)
	a.streamErr = errors.New("protective stop")
	fs, arms := testScene(t, a, b)

	_, err := Move(context.Background(), logger, fs, arms, fastConfig(gripLink(0)), testTrajectories(0, 0, 50, 100, 150, 200)...)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "protective stop")
	test.That(t, b.stops.Load(), test.ShouldBeGreaterThan, 0)
}

func TestMoveRefusesWhenAnArmIsNotAtTheStart(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(30)
	fs, arms := testScene(t, a, b)

	_, err := Move(context.Background(), logger, fs, arms, fastConfig(gripLink(0)), testTrajectories(0, 0, 50, 100, 150, 200)...)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "arm-2")
	test.That(t, len(a.trajectory()), test.ShouldEqual, 0)
	test.That(t, len(b.trajectory()), test.ShouldEqual, 0)
}

func TestMoveRejectsALinkWithoutAnOffset(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(0)
	fs, arms := testScene(t, a, b)
	link := gripLink(0)
	link.Offset = nil

	_, err := Move(context.Background(), logger, fs, arms, fastConfig(link), testTrajectories(0, 0, 50, 100)...)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, len(a.trajectory()), test.ShouldEqual, 0)
}

func TestTimeSharedPathRespectsLimitsAndRestsAtEnds(t *testing.T) {
	path := [][]float64{{0, 0}, {0.2, -0.1}, {0.5, 0.3}, {0.6, 0.3}}
	const maxVel, maxAcc = 1.0, 4.0
	tp, err := timeSharedPath(path, maxVel, maxAcc)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, tp.times[0], test.ShouldEqual, time.Duration(0))
	for i := 1; i < len(tp.times); i++ {
		dt := (tp.times[i] - tp.times[i-1]).Seconds()
		test.That(t, dt, test.ShouldBeGreaterThan, 0)
		// Average speed of every joint over every segment stays under the limit.
		test.That(t, linf(tp.points[i-1], tp.points[i])/dt, test.ShouldBeLessThanOrEqualTo, maxVel*(1+1e-9))
	}
	// Starting and ending at rest makes the first and last segments the slowest of the path.
	first := linf(tp.points[0], tp.points[1]) / tp.times[1].Seconds()
	n := len(tp.points)
	last := linf(tp.points[n-2], tp.points[n-1]) / (tp.times[n-1] - tp.times[n-2]).Seconds()
	test.That(t, first, test.ShouldBeLessThan, 0.2*maxVel)
	test.That(t, last, test.ShouldBeLessThan, 0.2*maxVel)
	// Every original waypoint is on the timed path.
	for _, w := range path {
		found := false
		for _, p := range tp.points {
			if linf(p, w) < 1e-12 {
				found = true
				break
			}
		}
		test.That(t, found, test.ShouldBeTrue)
	}
	// Sampling keeps both ends and is evenly spaced.
	times, configs := tp.sample(10 * time.Millisecond)
	test.That(t, configs[0], test.ShouldResemble, path[0])
	test.That(t, linf(configs[len(configs)-1], path[len(path)-1]), test.ShouldBeLessThan, 1e-12)
	test.That(t, times[1]-times[0], test.ShouldEqual, 10*time.Millisecond)
	test.That(t, math.IsNaN(configs[len(configs)/2][0]), test.ShouldBeFalse)
}

func TestMoveUsesTheConfiguredStartLead(t *testing.T) {
	logger := logging.NewTestLogger(t)
	a, b := newFakeArm(0), newFakeArm(0)
	fs, arms := testScene(t, a, b)
	cfg := fastConfig()
	cfg.StartLead = 300 * time.Millisecond

	before := time.Now().UnixMicro()
	_, err := Move(context.Background(), logger, fs, arms, cfg, testTrajectories(0, 0, 50, 100)...)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, a.extra[StartAtExtraKey].(int64), test.ShouldBeGreaterThanOrEqualTo, before+cfg.StartLead.Microseconds())
}

// worstJointAcc is the largest per-joint acceleration across any point of tp, from the joint
// velocities over the segments on either side of it.
func worstJointAcc(tp timedPath) float64 {
	worst := 0.0
	for k := 1; k+1 < len(tp.points); k++ {
		dtIn := (tp.times[k] - tp.times[k-1]).Seconds()
		dtOut := (tp.times[k+1] - tp.times[k]).Seconds()
		for j := range tp.points[k] {
			vIn := (tp.points[k][j] - tp.points[k-1][j]) / dtIn
			vOut := (tp.points[k+1][j] - tp.points[k][j]) / dtOut
			worst = math.Max(worst, math.Abs(vOut-vIn)/((dtIn+dtOut)/2))
		}
	}
	return worst
}

// A joint that reverses, or a path that turns a corner, has to slow down there. Without a corner
// limit both of these commanded about 80x the acceleration limit at the turn.
func TestTimeSharedPathSlowsIntoCorners(t *testing.T) {
	const maxAcc = 1.0
	for _, path := range [][][]float64{
		{{0}, {0.1}, {0}},
		{{0, 0}, {0.2, 0}, {0.2, 0.2}},
		{{0, 0}, {0.3, 0.1}},
	} {
		tp, err := timeSharedPath(path, 1, maxAcc)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, worstJointAcc(tp), test.ShouldBeLessThanOrEqualTo, maxAcc*1.01)
	}
}
