package sim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// branchingGripperURDF is a parallel gripper whose fingers branch off one base, which a model-path
// URDF can only describe once the importer keeps each branch's origin.
var branchingGripperURDF = utils.ResolveFile("referenceframe/testfiles/test_branching_gripper.urdf")

func newConfig(conf *Config) resource.Config {
	return resource.Config{
		Name:                "g",
		API:                 gripper.API,
		Model:               Model,
		ConvertedAttributes: conf,
	}
}

// newManualGripper builds a gripper whose clock only moves when the test calls updateForTime.
func newManualGripper(t *testing.T, conf *Config) (*simulatedGripper, time.Time) {
	t.Helper()
	g, err := NewGripper(context.Background(), nil, newConfig(conf), logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, g.Close(context.Background()), test.ShouldBeNil) })
	sg := g.(*simulatedGripper)
	start := time.Unix(1000, 0)
	sg.updateForTime(start)
	return sg, start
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
		{"a gripper model", Config{Model: kinematics.Robotiq2F85}, ""},
		{"a model file", Config{ModelFilePath: utils.ResolveFile("referenceframe/testfiles/test_mimic_gripper.json")}, ""},
		{"a branching urdf", Config{ModelFilePath: branchingGripperURDF}, ""},
		{"neither", Config{}, "a model must be defined"},
		{"both", Config{Model: kinematics.Lite6Gripper, ModelFilePath: "x.json"}, "not both"},
		{"an unknown gripper model", Config{Model: "claw"}, `unsupported gripper-model "claw"`},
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

func TestValidateNeedsAJoint(t *testing.T) {
	modelPath := filepath.Join(t.TempDir(), "rigid.json")
	rigid := `{"name": "rigid", "kinematic_param_type": "SVA", "links": [{"id": "base", "parent": "world"}]}`
	test.That(t, os.WriteFile(modelPath, []byte(rigid), 0o600), test.ShouldBeNil)
	_, _, err := (&Config{ModelFilePath: modelPath}).Validate("path")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "at least one joint")
}

func TestMoves(t *testing.T) {
	ctx := context.Background()
	for _, conf := range []*Config{
		{Model: kinematics.Lite6Gripper},
		{Model: kinematics.Robotiq2F85},
		{ModelFilePath: branchingGripperURDF},
	} {
		t.Run(conf.Model+filepath.Base(conf.ModelFilePath), func(t *testing.T) {
			g, start := newManualGripper(t, conf)

			// the shipped models carry no meshes, so there are no 3D models to serve
			models, err := g.Get3DModels(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, models, test.ShouldBeEmpty)

			// it starts open
			test.That(t, percentOpen(t, g), test.ShouldEqual, 1)
			open, err := g.Geometries(ctx, nil)
			test.That(t, err, test.ShouldBeNil)

			done := make(chan error, 1)
			go func() {
				grabbed, err := g.Grab(ctx, nil)
				test.That(t, grabbed, test.ShouldBeFalse)
				done <- err
			}()
			waitUntilMoving(t, g)

			// partway through, the fingers are between open and closed and still moving
			g.updateForTime(start.Add(500 * time.Millisecond))
			partway := percentOpen(t, g)
			test.That(t, partway, test.ShouldBeBetween, 0, 1)
			moving, err := g.IsMoving(ctx)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, moving, test.ShouldBeTrue)

			// like the simulated arm, a gripper refuses a new move while one is in flight
			err = g.Open(ctx, nil)
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, "already moving")

			g.updateForTime(start.Add(10 * time.Second))
			test.That(t, <-done, test.ShouldBeNil)
			test.That(t, percentOpen(t, g), test.ShouldEqual, 0)
			moving, err = g.IsMoving(ctx)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, moving, test.ShouldBeFalse)

			// the fingers' geometry follows the opening
			closed, err := g.Geometries(ctx, nil)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, closed, test.ShouldHaveLength, len(open))
			moved := 0
			for i := range open {
				if !spatialmath.PoseAlmostEqual(open[i].Pose(), closed[i].Pose()) {
					moved++
				}
			}
			test.That(t, moved, test.ShouldBeGreaterThanOrEqualTo, 2)

			go func() { done <- g.SetPercentOpen(ctx, 0.25, nil) }()
			waitUntilMoving(t, g)
			g.updateForTime(start.Add(20 * time.Second))
			test.That(t, <-done, test.ShouldBeNil)
			test.That(t, percentOpen(t, g), test.ShouldAlmostEqual, 0.25)

			for _, bad := range []float64{-0.1, 1.1} {
				test.That(t, g.SetPercentOpen(ctx, bad, nil), test.ShouldNotBeNil)
			}
		})
	}
}

func TestGoToInputs(t *testing.T) {
	ctx := context.Background()
	g, start := newManualGripper(t, &Config{Model: kinematics.Lite6Gripper})

	err := g.GoToInputs(ctx, []referenceframe.Input{1, 2})
	test.That(t, err, test.ShouldNotBeNil)

	// a bad step anywhere fails the whole call before anything moves
	err = g.GoToInputs(ctx, []referenceframe.Input{1}, []referenceframe.Input{9})
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "outside its range")
	moving, err := g.IsMoving(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, moving, test.ShouldBeFalse)

	// already where it is asked to go, so there is nothing to wait for
	test.That(t, g.GoToInputs(ctx, []referenceframe.Input{8.9}), test.ShouldBeNil)

	done := make(chan error, 1)
	go func() { done <- g.GoToInputs(ctx, []referenceframe.Input{2}, []referenceframe.Input{4.45}) }()
	waitUntilMoving(t, g)
	g.updateForTime(start.Add(10 * time.Second))
	test.That(t, <-done, test.ShouldBeNil)
	inputs, err := g.CurrentInputs(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, inputs, test.ShouldHaveLength, 1)
	test.That(t, inputs[0], test.ShouldAlmostEqual, 4.45)
}

func TestStopAndCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("stop holds the fingers where they are", func(t *testing.T) {
		g, start := newManualGripper(t, &Config{Model: kinematics.Lite6Gripper})
		done := make(chan error, 1)
		go func() { _, err := g.Grab(ctx, nil); done <- err }()
		waitUntilMoving(t, g)
		g.updateForTime(start.Add(400 * time.Millisecond))
		held := percentOpen(t, g)
		test.That(t, held, test.ShouldBeBetween, 0, 1)

		test.That(t, g.Stop(ctx, nil), test.ShouldBeNil)
		err := <-done
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "stopped before reaching target")

		g.updateForTime(start.Add(10 * time.Second))
		test.That(t, percentOpen(t, g), test.ShouldEqual, held)
	})

	t.Run("a canceled caller stops waiting", func(t *testing.T) {
		g, _ := newManualGripper(t, &Config{Model: kinematics.Lite6Gripper})
		cancelCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := g.Grab(cancelCtx, nil); done <- err }()
		waitUntilMoving(t, g)
		cancel()
		test.That(t, errors.Is(<-done, context.Canceled), test.ShouldBeTrue)
	})

	t.Run("closing fails a move still waiting", func(t *testing.T) {
		g, err := NewGripper(ctx, nil, newConfig(&Config{Model: kinematics.Lite6Gripper}), logging.NewTestLogger(t))
		test.That(t, err, test.ShouldBeNil)
		done := make(chan error, 1)
		go func() { _, err := g.Grab(ctx, nil); done <- err }()
		waitUntilMoving(t, g.(*simulatedGripper))
		test.That(t, g.Close(ctx), test.ShouldBeNil)
		test.That(t, errors.Is(<-done, context.Canceled), test.ShouldBeTrue)
	})
}

func TestSimulateTime(t *testing.T) {
	ctx := context.Background()
	conf := &Config{Model: kinematics.Lite6Gripper, SimulateTime: true, Speed: 100}
	g, err := NewGripper(ctx, nil, newConfig(conf), logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, g.Close(ctx), test.ShouldBeNil) }()
	_, err = g.Grab(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, percentOpen(t, g), test.ShouldEqual, 0)
}

func TestDefaultSpeed(t *testing.T) {
	for _, gripperModel := range kinematics.Models() {
		model, err := kinematics.ModelFromName(gripperModel, "g")
		test.That(t, err, test.ShouldBeNil)
		limit := model.DoF()[0]
		test.That(t, defaultSpeed(model), test.ShouldAlmostEqual, limit.Max-limit.Min)
	}
}
