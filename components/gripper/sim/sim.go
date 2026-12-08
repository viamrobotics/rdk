// Package sim implements a simulated gripper that stands in for a real gripper model: its
// kinematics, collision geometry and 3D models are the real gripper's, so the fingers drawn in a 3D
// scene open and close with it. With simulate-time the fingers travel over time the way the real
// ones do; without it every move completes as soon as it is commanded.
package sim

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/utils"

	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/components/gripper/kinematics"
	models3d "go.viam.com/rdk/components/gripper/sim/3d_models"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
)

// Model is the name used to refer to the simulated gripper model.
var Model = resource.DefaultModelFamily.WithModel("simulated")

const defaultFullStroke = time.Second

// Config is used for converting config attributes.
type Config struct {
	// GripperModel names the real gripper to stand in for; see kinematics.Models.
	GripperModel string `json:"gripper-model,omitempty"`
	// ModelFilePath is a kinematics file to use instead of a named gripper model. It carries no 3D
	// models unless the file does.
	ModelFilePath string `json:"model-path,omitempty"`

	// FullStrokeSeconds is how long the fingers take to travel from fully closed to fully open when
	// SimulateTime is on. Shorter moves take proportionally less. Zero selects one second.
	FullStrokeSeconds float64 `json:"full-stroke-seconds,omitempty"`

	// SimulateTime makes moves take real time, advanced by a background goroutine.
	SimulateTime bool `json:"simulate-time,omitempty"`
}

// Validate ensures all parts of the config are valid.
func (conf *Config) Validate(path string) ([]string, []string, error) {
	if conf.FullStrokeSeconds < 0 {
		return nil, nil, resource.NewConfigValidationError(path, errors.New("full-stroke-seconds cannot be negative"))
	}
	if _, err := buildModel("", conf); err != nil {
		return nil, nil, resource.NewConfigValidationError(path, err)
	}
	return nil, nil, nil
}

func init() {
	resource.RegisterComponent(gripper.API, Model, resource.Registration[gripper.Gripper, *Config]{
		Constructor: NewGripper,
	})
}

func buildModel(name string, conf *Config) (referenceframe.Model, error) {
	var model referenceframe.Model
	var err error
	switch {
	case conf.GripperModel != "" && conf.ModelFilePath != "":
		return nil, errors.New("can only populate either gripper-model or model-path - not both")
	case conf.GripperModel != "":
		model, err = kinematics.ModelFromName(conf.GripperModel, name)
		if err == nil {
			err = models3d.AttachVisuals(model, conf.GripperModel)
		}
	case conf.ModelFilePath != "":
		model, err = referenceframe.KinematicModelFromFile(conf.ModelFilePath, name)
	default:
		return nil, fmt.Errorf("a simulated gripper needs a gripper-model (one of %v) or a model-path", kinematics.Models())
	}
	if err != nil {
		return nil, err
	}
	if len(model.DoF()) == 0 {
		return nil, errors.New("a simulated gripper's model needs at least one joint to open and close")
	}
	return model, nil
}

// move is one commanded change of the gripper's inputs, interpolated linearly over its duration.
type move struct {
	from, to []float64
	start    time.Time
	duration time.Duration

	done    bool
	stopped bool
}

func (m *move) isMoving() bool {
	return m != nil && !m.done && !m.stopped
}

type simulatedGripper struct {
	resource.Named
	resource.AlwaysRebuild

	model      referenceframe.Model
	fullStroke time.Duration
	// instant completes every move as soon as it is commanded, which is what a gripper without
	// simulated time does.
	instant bool

	mu sync.Mutex
	// inputs are the joint positions, in the model's units, of the joints the model is driven by.
	inputs []float64
	// lastUpdated is the simulation clock: the time inputs were last brought up to date.
	lastUpdated time.Time
	current     *move

	closeCtx       context.Context
	cancel         func()
	timeSimulation *utils.StoppableWorkers

	logger logging.Logger
}

// NewGripper is the registered constructor for the simulated gripper.
func NewGripper(
	ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
) (gripper.Gripper, error) {
	newConf, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return nil, err
	}
	model, err := buildModel(conf.Name, newConf)
	if err != nil {
		return nil, err
	}
	fullStroke := defaultFullStroke
	if newConf.FullStrokeSeconds > 0 {
		fullStroke = time.Duration(newConf.FullStrokeSeconds * float64(time.Second))
	}
	g := newGripper(conf.ResourceName().AsNamed(), model, fullStroke, !newConf.SimulateTime, logger)
	if newConf.SimulateTime {
		g.lastUpdated = time.Now()
		g.timeSimulation = utils.NewStoppableWorkerWithTicker(10*time.Millisecond, func(context.Context) {
			g.updateForTime(time.Now())
		})
	}
	return g, nil
}

// newGripper builds a gripper that starts fully open. Its clock only advances through
// updateForTime, which tests call directly.
func newGripper(
	named resource.Named, model referenceframe.Model, fullStroke time.Duration, instant bool, logger logging.Logger,
) *simulatedGripper {
	closeCtx, cancel := context.WithCancel(context.Background())
	return &simulatedGripper{
		Named:      named,
		model:      model,
		fullStroke: fullStroke,
		instant:    instant,
		inputs:     targetForPercentOpen(model, 1),
		closeCtx:   closeCtx,
		cancel:     cancel,
		logger:     logger,
	}
}

// targetForPercentOpen moves every joint to the same fraction of its range, from its minimum
// (closed) to its maximum (open).
func targetForPercentOpen(model referenceframe.Model, percentOpen float64) []float64 {
	dof := model.DoF()
	target := make([]float64, len(dof))
	for i, limit := range dof {
		target[i] = limit.Min + percentOpen*(limit.Max-limit.Min)
	}
	return target
}

// updateForTime brings the inputs up to now along the move in flight.
func (g *simulatedGripper) updateForTime(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.lastUpdated = now
	m := g.current
	if !m.isMoving() {
		return
	}
	frac := now.Sub(m.start).Seconds() / m.duration.Seconds()
	if frac >= 1 {
		copy(g.inputs, m.to)
		m.done = true
		return
	}
	frac = math.Max(frac, 0)
	for i := range g.inputs {
		g.inputs[i] = m.from[i] + frac*(m.to[i]-m.from[i])
	}
}

// strokeTime is how long a move takes: the joint with the farthest to go, as a fraction of its
// range, sets the pace. Must be called with mu held.
func (g *simulatedGripper) strokeTime(target []float64) time.Duration {
	longest := 0.0
	for i, limit := range g.model.DoF() {
		if span := limit.Max - limit.Min; span > 0 {
			longest = math.Max(longest, math.Abs(target[i]-g.inputs[i])/span)
		}
	}
	return time.Duration(longest * float64(g.fullStroke))
}

// moveTo starts a move to target and blocks until it completes. A move still in flight is
// superseded, and its caller told it was stopped.
func (g *simulatedGripper) moveTo(ctx context.Context, target []float64) error {
	g.mu.Lock()
	if g.current.isMoving() {
		g.current.stopped = true
	}
	m := &move{from: slices.Clone(g.inputs), to: target, start: g.lastUpdated, duration: g.strokeTime(target)}
	g.current = m
	if g.instant || m.duration == 0 {
		copy(g.inputs, target)
		m.done = true
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.closeCtx.Done():
			return g.closeCtx.Err()
		default:
		}
		g.mu.Lock()
		done, stopped := m.done, m.stopped
		g.mu.Unlock()
		if done {
			return nil
		}
		if stopped {
			return errors.New("stopped before reaching target")
		}
		time.Sleep(time.Millisecond)
	}
}

// Open moves the fingers fully open.
func (g *simulatedGripper) Open(ctx context.Context, extra map[string]interface{}) error {
	return g.moveTo(ctx, targetForPercentOpen(g.model, 1))
}

// Grab closes the fingers fully. There is nothing in a simulation to hold, so it never reports
// grabbing something.
func (g *simulatedGripper) Grab(ctx context.Context, extra map[string]interface{}) (bool, error) {
	return false, g.moveTo(ctx, targetForPercentOpen(g.model, 0))
}

// SetPercentOpen moves every joint to the same fraction of its range, from 0.0 (closed) to 1.0
// (open).
func (g *simulatedGripper) SetPercentOpen(ctx context.Context, percentOpen float64, extra map[string]interface{}) error {
	if math.IsNaN(percentOpen) || percentOpen < 0 || percentOpen > 1 {
		return fmt.Errorf("percent_open must be between 0.0 and 1.0, got %v", percentOpen)
	}
	return g.moveTo(ctx, targetForPercentOpen(g.model, percentOpen))
}

// PercentOpen reads the opening from the first joint's position within its range.
func (g *simulatedGripper) PercentOpen(ctx context.Context, extra map[string]interface{}) (float64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	limit := g.model.DoF()[0]
	if limit.Max == limit.Min {
		return 0, nil
	}
	return math.Max(0, math.Min(1, (g.inputs[0]-limit.Min)/(limit.Max-limit.Min))), nil
}

// GoToInputs moves through each step of joint positions in turn.
func (g *simulatedGripper) GoToInputs(ctx context.Context, inputSteps ...[]referenceframe.Input) error {
	dof := g.model.DoF()
	for _, step := range inputSteps {
		if len(step) != len(dof) {
			return fmt.Errorf("simulated gripper takes %d inputs, got %d", len(dof), len(step))
		}
		for i, limit := range dof {
			if step[i] < limit.Min || step[i] > limit.Max {
				return fmt.Errorf("input %d is %v, outside its range [%v, %v]", i, step[i], limit.Min, limit.Max)
			}
		}
	}
	for _, step := range inputSteps {
		if err := g.moveTo(ctx, slices.Clone(step)); err != nil {
			return err
		}
	}
	return nil
}

// CurrentInputs returns the current joint positions.
func (g *simulatedGripper) CurrentInputs(ctx context.Context) ([]referenceframe.Input, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.inputs), nil
}

// Kinematics returns the gripper's kinematic model.
func (g *simulatedGripper) Kinematics(ctx context.Context) (referenceframe.Model, error) {
	return g.model, nil
}

// Geometries returns the gripper's collision geometry at its current joint positions.
func (g *simulatedGripper) Geometries(ctx context.Context, extra map[string]interface{}) ([]spatialmath.Geometry, error) {
	inputs, err := g.CurrentInputs(ctx)
	if err != nil {
		return nil, err
	}
	gif, err := g.model.Geometries(inputs)
	if err != nil {
		return nil, err
	}
	return gif.Geometries(), nil
}

// Get3DModels returns the visual meshes the gripper's model carries, keyed by link, which is empty
// for a model that ships none.
func (g *simulatedGripper) Get3DModels(ctx context.Context, extra map[string]interface{}) (map[string]*commonpb.Mesh, error) {
	models := referenceframe.VisualMeshes(g.model)
	if models == nil {
		models = map[string]*commonpb.Mesh{}
	}
	return models, nil
}

// IsHoldingSomething always reports nothing held: there is nothing in a simulation to hold.
func (g *simulatedGripper) IsHoldingSomething(ctx context.Context, extra map[string]interface{}) (gripper.HoldingStatus, error) {
	return gripper.HoldingStatus{}, nil
}

// Properties reports that the simulated gripper supports SetPercentOpen and PercentOpen.
func (g *simulatedGripper) Properties(ctx context.Context, extra map[string]interface{}) (gripper.Properties, error) {
	return gripper.Properties{PercentOpenSupported: true}, nil
}

// IsMoving reports whether a move is in flight.
func (g *simulatedGripper) IsMoving(ctx context.Context) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.current.isMoving(), nil
}

// Stop halts the fingers where they are.
func (g *simulatedGripper) Stop(ctx context.Context, extra map[string]interface{}) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current.isMoving() {
		g.current.stopped = true
	}
	return nil
}

// Close stops the clock and fails any move still waiting.
func (g *simulatedGripper) Close(ctx context.Context) error {
	g.cancel()
	if g.timeSimulation != nil {
		g.timeSimulation.Stop()
	}
	return nil
}
