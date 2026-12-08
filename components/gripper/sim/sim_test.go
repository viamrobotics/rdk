package sim

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.viam.com/test"

	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/components/gripper/kinematics"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

func newConfig(conf *Config) resource.Config {
	return resource.Config{
		Name:                "g",
		API:                 gripper.API,
		Model:               Model,
		ConvertedAttributes: conf,
	}
}

// newManualGripper builds a gripper whose clock only moves when the test calls updateForTime.
func newManualGripper(t *testing.T, gripperModel string) (*simulatedGripper, time.Time) {
	t.Helper()
	model, err := buildModel("g", &Config{GripperModel: gripperModel})
	test.That(t, err, test.ShouldBeNil)
	g := newGripper(gripper.Named("g").AsNamed(), model, time.Second, false, logging.NewTestLogger(t))
	t.Cleanup(func() { test.That(t, g.Close(context.Background()), test.ShouldBeNil) })
	start := time.Unix(1000, 0)
	g.updateForTime(start)
	return g, start
}

func percentOpen(t *testing.T, g gripper.Gripper) float64 {
	t.Helper()
	p, err := g.PercentOpen(context.Background(), nil)
	test.That(t, err, test.ShouldBeNil)
	return p
}

// waitUntilMoving waits for a move started in another goroutine to be in flight.
func waitUntilMoving(t *testing.T, g *simulatedGripper) {
	t.Helper()
	for range 1000 {
		if moving, _ := g.IsMoving(context.Background()); moving {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("gripper never started moving")
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		conf Config
		err  string
	}{
		{"a gripper model", Config{GripperModel: kinematics.Robotiq2F85}, ""},
		{"a model file", Config{ModelFilePath: utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json")}, ""},
		{"neither", Config{}, "needs a gripper-model"},
		{"both", Config{GripperModel: kinematics.Lite6Gripper, ModelFilePath: "x.json"}, "not both"},
		{"an unknown gripper model", Config{GripperModel: "claw"}, `unsupported gripper-model "claw"`},
		{"a negative stroke time", Config{GripperModel: kinematics.Lite6Gripper, FullStrokeSeconds: -1}, "cannot be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := tc.conf.Validate("path")
			if tc.err == "" {
				test.That(t, err, test.ShouldBeNil)
				return
			}
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, tc.err)
		})
	}
}

func TestInstantMoves(t *testing.T) {
	ctx := context.Background()
	for _, gripperModel := range kinematics.Models() {
		t.Run(gripperModel, func(t *testing.T) {
			g, err := NewGripper(ctx, nil, newConfig(&Config{GripperModel: gripperModel}), logging.NewTestLogger(t))
			test.That(t, err, test.ShouldBeNil)
			defer func() { test.That(t, g.Close(ctx), test.ShouldBeNil) }()

			models, err := g.(resource.Modeled3D).Get3DModels(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			geometries, err := g.Geometries(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, models, test.ShouldHaveLength, len(geometries))

			// it starts open
			test.That(t, percentOpen(t, g), test.ShouldEqual, 1)

			grabbed, err := g.Grab(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, grabbed, test.ShouldBeFalse)
			test.That(t, percentOpen(t, g), test.ShouldEqual, 0)
			closed, err := g.Geometries(ctx, nil)
			test.That(t, err, test.ShouldBeNil)

			test.That(t, g.SetPercentOpen(ctx, 0.25, nil), test.ShouldBeNil)
			test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.25)

			test.That(t, g.Open(ctx, nil), test.ShouldBeNil)
			test.That(t, percentOpen(t, g), test.ShouldEqual, 1)

			// the fingers' geometry follows the opening, which is what moves their 3D models
			open, err := g.Geometries(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			moved := 0
			for i := range open {
				if !spatialmath.PoseAlmostEqual(open[i].Pose(), closed[i].Pose()) {
					moved++
				}
			}
			test.That(t, moved, test.ShouldBeGreaterThanOrEqualTo, 2)

			moving, err := g.IsMoving(ctx)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, moving, test.ShouldBeFalse)

			for _, bad := range []float64{-0.1, 1.1} {
				test.That(t, g.SetPercentOpen(ctx, bad, nil), test.ShouldNotBeNil)
			}
		})
	}
}

func TestGoToInputs(t *testing.T) {
	ctx := context.Background()
	g, err := NewGripper(ctx, nil, newConfig(&Config{GripperModel: kinematics.Lite6Gripper}), logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, g.Close(ctx), test.ShouldBeNil) }()

	test.That(t, g.GoToInputs(ctx, []referenceframe.Input{2}, []referenceframe.Input{4.45}), test.ShouldBeNil)
	inputs, err := g.CurrentInputs(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, inputs, test.ShouldResemble, []referenceframe.Input{4.45})
	test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.5)

	err = g.GoToInputs(ctx, []referenceframe.Input{1, 2})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "takes 1 inputs")

	// a bad step anywhere fails the whole call before anything moves
	err = g.GoToInputs(ctx, []referenceframe.Input{1}, []referenceframe.Input{9})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "outside its range")
	test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.5)
}

func TestTimedMoves(t *testing.T) {
	ctx := context.Background()

	t.Run("a move travels over time at the stroke rate", func(t *testing.T) {
		g, start := newManualGripper(t, kinematics.Robotiq2F85)
		done := make(chan error, 1)
		go func() { _, err := g.Grab(ctx, nil); done <- err }()
		waitUntilMoving(t, g)

		g.updateForTime(start.Add(250 * time.Millisecond))
		test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.75)
		moving, err := g.IsMoving(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, moving, test.ShouldBeTrue)

		g.updateForTime(start.Add(time.Second))
		test.That(t, <-done, test.ShouldBeNil)
		test.That(t, percentOpen(t, g), test.ShouldEqual, 0)
		moving, err = g.IsMoving(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, moving, test.ShouldBeFalse)

		// half the stroke takes half the time
		now := start.Add(time.Second)
		go func() { done <- g.SetPercentOpen(ctx, 0.5, nil) }()
		waitUntilMoving(t, g)
		g.updateForTime(now.Add(500 * time.Millisecond))
		test.That(t, <-done, test.ShouldBeNil)
		test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.5)
	})

	t.Run("stop holds the fingers where they are", func(t *testing.T) {
		g, start := newManualGripper(t, kinematics.Lite6Gripper)
		done := make(chan error, 1)
		go func() { _, err := g.Grab(ctx, nil); done <- err }()
		waitUntilMoving(t, g)
		g.updateForTime(start.Add(400 * time.Millisecond))
		test.That(t, g.Stop(ctx, nil), test.ShouldBeNil)
		err := <-done
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "stopped")

		g.updateForTime(start.Add(time.Second))
		test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.6)
	})

	t.Run("a new command supersedes the one in flight", func(t *testing.T) {
		g, start := newManualGripper(t, kinematics.Lite6Gripper)
		first := make(chan error, 1)
		go func() { _, err := g.Grab(ctx, nil); first <- err }()
		waitUntilMoving(t, g)
		g.updateForTime(start.Add(500 * time.Millisecond))

		second := make(chan error, 1)
		go func() { second <- g.Open(ctx, nil) }()
		err := <-first
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "stopped")
		waitUntilMoving(t, g)

		// back from half open takes half the stroke
		g.updateForTime(start.Add(time.Second))
		test.That(t, <-second, test.ShouldBeNil)
		test.That(t, percentOpen(t, g), test.ShouldEqual, 1)
	})

	t.Run("a canceled caller stops waiting", func(t *testing.T) {
		g, _ := newManualGripper(t, kinematics.Lite6Gripper)
		cancelCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := g.Grab(cancelCtx, nil); done <- err }()
		waitUntilMoving(t, g)
		cancel()
		test.That(t, errors.Is(<-done, context.Canceled), test.ShouldBeTrue)
	})

	t.Run("closing fails a move still waiting", func(t *testing.T) {
		model, err := buildModel("g", &Config{GripperModel: kinematics.Lite6Gripper})
		test.That(t, err, test.ShouldBeNil)
		g := newGripper(gripper.Named("g").AsNamed(), model, time.Second, false, logging.NewTestLogger(t))
		done := make(chan error, 1)
		go func() { _, err := g.Grab(ctx, nil); done <- err }()
		waitUntilMoving(t, g)
		test.That(t, g.Close(ctx), test.ShouldBeNil)
		test.That(t, <-done, test.ShouldNotBeNil)
	})

	t.Run("simulate-time moves in real time", func(t *testing.T) {
		conf := &Config{GripperModel: kinematics.Lite6Gripper, SimulateTime: true, FullStrokeSeconds: 0.05}
		g, err := NewGripper(ctx, nil, newConfig(conf), logging.NewTestLogger(t))
		test.That(t, err, test.ShouldBeNil)
		defer func() { test.That(t, g.Close(ctx), test.ShouldBeNil) }()
		_, err = g.Grab(ctx, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, percentOpen(t, g), test.ShouldEqual, 0)
	})
}
