package viz

import (
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
)

func TestPeriodTimeTrajectory(t *testing.T) {
	fs := referenceframe.NewEmptyFrameSystem("test")
	frame, err := referenceframe.NewTranslationalFrame("slider", r3.Vector{X: 1}, referenceframe.Limit{Min: 0, Max: 100})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.AddFrame(frame, fs.World()), test.ShouldBeNil)

	trajectory := motionplan.Trajectory{
		{"slider": {0}},
		{"slider": {10}},
	}
	timed, err := periodTimeTrajectory(fs, trajectory, 5*time.Millisecond)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(timed), test.ShouldBeGreaterThan, 2)
	test.That(t, timed[0].Time, test.ShouldEqual, 0)
	test.That(t, timed[0].Position["slider"][0], test.ShouldEqual, 0)
	test.That(t, timed[len(timed)-1].Position["slider"][0], test.ShouldEqual, 10)
	for idx := 1; idx < len(timed); idx++ {
		test.That(t, timed[idx].Time-timed[idx-1].Time, test.ShouldAlmostEqual, 0.005, 1e-9)
		test.That(t, timed[idx].Velocity, test.ShouldBeNil)
	}
}

func TestLimitsFromFrameSystem(t *testing.T) {
	fs := referenceframe.NewEmptyFrameSystem("test")
	maxVelocity, maxAcceleration := 0.5, 4.0
	limited, err := referenceframe.NewTranslationalFrame("limited", r3.Vector{X: 1}, referenceframe.Limit{
		Min: 0, Max: 100, MaxVelocity: &maxVelocity, MaxAcceleration: &maxAcceleration,
	})
	test.That(t, err, test.ShouldBeNil)
	unlimited, err := referenceframe.NewTranslationalFrame("unlimited", r3.Vector{Y: 1}, referenceframe.Limit{Min: 0, Max: 100})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fs.AddFrame(limited, fs.World()), test.ShouldBeNil)
	test.That(t, fs.AddFrame(unlimited, fs.World()), test.ShouldBeNil)

	joints := NewJointLimitsFromFrame(limited, 1, 2)
	test.That(t, joints.Velocity, test.ShouldResemble, []float64{0.5})
	test.That(t, joints.Acceleration, test.ShouldResemble, []float64{4})

	joints = NewJointLimitsFromFrame(unlimited, 1, 2)
	test.That(t, joints.Velocity, test.ShouldResemble, []float64{1})
	test.That(t, joints.Acceleration, test.ShouldResemble, []float64{2})

	negative := -1.0
	backwards, err := referenceframe.NewTranslationalFrame("backwards", r3.Vector{Z: 1}, referenceframe.Limit{
		Min: 0, Max: 100, MaxVelocity: &negative, MaxAcceleration: &negative,
	})
	test.That(t, err, test.ShouldBeNil)
	joints = NewJointLimitsFromFrame(backwards, 1, 2)
	test.That(t, joints.Velocity, test.ShouldResemble, []float64{-1})

	partial, err := referenceframe.NewTranslationalFrame("partial", r3.Vector{Z: 1}, referenceframe.Limit{
		Min: 0, Max: 100, MaxVelocity: &maxVelocity,
	})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, func() { NewJointLimitsFromFrame(partial, 1, 2) }, test.ShouldPanic)

	limits := NewTrajexLimitsFromFrameSystem(fs, DefaultVelocityLimit, DefaultAccelerationLimit)
	test.That(t, limits.Velocity, test.ShouldEqual, DefaultVelocityLimit)
	test.That(t, limits.PerFrame, test.ShouldResemble, map[string]JointLimits{
		"limited":   {Velocity: []float64{0.5}, Acceleration: []float64{4}},
		"unlimited": {Velocity: []float64{DefaultVelocityLimit}, Acceleration: []float64{DefaultAccelerationLimit}},
	})
}
