package multiarm

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
)

type statusArm struct {
	*fakeArm
	responses []map[string]interface{}
	err       error
}

func (a *statusArm) DoCommand(context.Context, map[string]interface{}) (map[string]interface{}, error) {
	if a.err != nil {
		return nil, a.err
	}
	resp := a.responses[0]
	a.responses = a.responses[1:]
	return resp, nil
}

func status(at time.Time, mm, nm float64) map[string]interface{} {
	return map[string]interface{}{
		"received_at":    at.Format(time.RFC3339Nano),
		"jt_cur_pos_deg": []interface{}{mm * 180 / math.Pi},
		"jt_cur_tor_nm":  []interface{}{nm},
	}
}

func testMonitor(t *testing.T, a, b Arm) *linkMonitor {
	t.Helper()
	fs, arms := testScene(t, newFakeArm(0), newFakeArm(0))
	arms[0].Arm, arms[1].Arm = a, b
	link := gripLink(0)
	link.PositionToleranceMM, link.OrientationToleranceDegs = 5, 1
	return &linkMonitor{fs: fs, base: referenceframe.FrameSystemInputs{}, arms: arms, links: []motionplan.RelativePoseConstraint{link}}
}

func TestLinkMonitorComparesArmsAtTheSameInstant(t *testing.T) {
	t0 := time.Now()
	// Both arms move together at 1 mm/ms, but the second arm's latest frame is 10 ms older.
	a := &statusArm{fakeArm: newFakeArm(0), responses: []map[string]interface{}{
		status(t0, 0, -7), status(t0.Add(50*time.Millisecond), 50, 12),
	}}
	b := &statusArm{fakeArm: newFakeArm(0), responses: []map[string]interface{}{
		status(t0, 0, 3), status(t0.Add(40*time.Millisecond), 40, -4),
	}}
	m := testMonitor(t, a, b)

	for range 2 {
		d, err := m.measure(context.Background())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, d.mm, test.ShouldBeLessThan, 1e-6)
	}
	test.That(t, m.baseTorques(), test.ShouldEqual, ", worst base-joint torque arm 12 Nm / arm-2 4 Nm")
}

func TestLinkMonitorFallsBackToJointPositions(t *testing.T) {
	a := &statusArm{fakeArm: newFakeArm(5), err: errors.New("unsupported command")}
	m := testMonitor(t, a, newFakeArm(8))

	d, err := m.measure(context.Background())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, d.mm, test.ShouldAlmostEqual, 3)
	test.That(t, m.noStatus[0], test.ShouldBeTrue)
	test.That(t, m.baseTorques(), test.ShouldEqual, "")
}

func TestLinkMonitorReportsALinkPastItsTolerance(t *testing.T) {
	m := testMonitor(t, newFakeArm(0), newFakeArm(9))

	d, err := m.measure(context.Background())
	test.That(t, errors.Is(err, ErrLinkDrifted), test.ShouldBeTrue)
	test.That(t, d.mm, test.ShouldAlmostEqual, 9)
}
