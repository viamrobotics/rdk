//go:build !windows && !no_cgo && viam_rdk_cgo_have_cxx20_rt

package viz

import (
	"math"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
)

func TestTrajexTimeTrajectoryReversal(t *testing.T) {
	var waypoints []referenceframe.FrameSystemInputs
	for idx := 0; idx <= 10; idx++ {
		waypoints = append(waypoints, referenceframe.FrameSystemInputs{"arm": {0.1 * float64(idx), 0}})
	}
	for idx := 9; idx >= 0; idx-- {
		waypoints = append(waypoints, referenceframe.FrameSystemInputs{"arm": {0.1 * float64(idx), 0}})
	}

	timed, err := trajexTimeTrajectory(waypoints, DefaultTrajexLimits())
	test.That(t, err, test.ShouldBeNil)

	for idx := 1; idx < len(timed); idx++ {
		test.That(t, timed[idx].Time, test.ShouldBeGreaterThan, timed[idx-1].Time)
		test.That(t, math.Abs(timed[idx].Position["arm"][0]-timed[idx-1].Position["arm"][0]), test.ShouldBeLessThan, 0.05)
	}
	test.That(t, timed[0].Position["arm"][0], test.ShouldAlmostEqual, 0, 1e-6)
	test.That(t, timed[len(timed)-1].Position["arm"][0], test.ShouldAlmostEqual, 0, 1e-6)

	// The arm stops at the reversal and never exceeds the limit.
	var peak, peakSpeed float64
	for _, state := range timed {
		peak = math.Max(peak, state.Position["arm"][0])
		peakSpeed = math.Max(peakSpeed, math.Abs(state.Velocity["arm"][0]))
	}
	test.That(t, peak, test.ShouldAlmostEqual, 1.0, 1e-6)
	test.That(t, peakSpeed, test.ShouldBeLessThanOrEqualTo, DefaultVelocityLimit+1e-6)
}

func TestTrajexPerFrameLimits(t *testing.T) {
	var waypoints []referenceframe.FrameSystemInputs
	for idx := 0; idx <= 10; idx++ {
		waypoints = append(waypoints, referenceframe.FrameSystemInputs{"arm": {0.1 * float64(idx), 0.1 * float64(idx)}})
	}

	limits := DefaultTrajexLimits()
	limits.PerFrame = map[string]JointLimits{"arm": {Velocity: []float64{0.25, 1}}}
	timed, err := trajexTimeTrajectory(waypoints, limits)
	test.That(t, err, test.ShouldBeNil)

	var peakSlow, peakFast float64
	for _, state := range timed {
		peakSlow = math.Max(peakSlow, math.Abs(state.Velocity["arm"][0]))
		peakFast = math.Max(peakFast, math.Abs(state.Velocity["arm"][1]))
	}
	test.That(t, peakSlow, test.ShouldBeLessThanOrEqualTo, 0.25+1e-6)
	test.That(t, peakFast, test.ShouldBeLessThanOrEqualTo, 0.25+1e-6)
}

func TestResolveLimits(t *testing.T) {
	limits := DefaultTrajexLimits()
	limits.PerFrame = map[string]JointLimits{
		"left":    {Velocity: []float64{2, 3}},
		"unknown": {Velocity: []float64{9}},
	}

	velocities, accelerations, err := limits.resolve(frameLayout{{name: "left", dofs: 2}, {name: "right", dofs: 1}})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, velocities, test.ShouldResemble, []float64{2, 3, DefaultVelocityLimit})
	test.That(t, accelerations, test.ShouldResemble, []float64{1, 1, 1})

	limits.PerFrame["left"] = JointLimits{Velocity: []float64{2}}
	_, _, err = limits.resolve(frameLayout{{name: "left", dofs: 2}})
	test.That(t, err, test.ShouldNotBeNil)

	_, _, err = TrajexLimits{PathTolerance: 1}.resolve(frameLayout{{name: "left", dofs: 2}})
	test.That(t, err, test.ShouldNotBeNil)
}
