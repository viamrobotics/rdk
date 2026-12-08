// Package sim implements the gripper API and simulates opening and closing over time, the same way
// the simulated arm simulates moving to joint positions. It offers an API to do so in a completely
// deterministic manner for testing.
package sim

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"go.viam.com/utils"

	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/components/internal/simtrajectory"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
)

// operation represents an in-flight planned trajectory, as on the simulated arm.
//
// Logical states / invariants:
// 1. Default constructed -- no operation in flight (sampleTimes == nil)
// 2. Operation started -> sampleTimes != nil, done == false, stopped == false
// 3. Operation succeeded -> done == true
// 4. Operation stopped -> stopped == true; sampleTimes cleared
type operation struct {
	// sampleConfigs is row-major [n_samples, n_dof]; sampleTimes is [n_samples] in seconds
	// from t=0. Both nil iff no operation is in flight.
	sampleTimes   []float64
	sampleConfigs []float64
	nDof          int

	// trajStart anchors sampleTimes[0]==0 to the simulation clock (sg.lastUpdated).
	trajStart time.Time

	done    bool
	stopped bool
}

func (op operation) isMoving() bool {
	return op.sampleTimes != nil && !op.done && !op.stopped
}

type simulatedGripper struct {
	resource.Named

	// logical properties
	model referenceframe.Model

	// speed is the per-joint velocity limit in the joints' own units per second: millimeters for
	// a prismatic joint, radians for a revolute one.
	speed float64
	// acceleration is the per-joint acceleration limit in the joints' own units per second squared.
	acceleration float64
	// pathTolerance is the corner-blend tolerance passed to the trajectory planner.
	pathTolerance float64

	// lifetime management
	resource.AlwaysRebuild
	ctx    context.Context
	cancel func()

	// operational properties
	mu sync.Mutex
	// `currInputs` is always atomically updated along with `lastUpdated`.
	currInputs []float64
	// `lastUpdated` can be assumed to be initialized to the zero value when not simulating time.
	lastUpdated time.Time
	operation   operation

	// timeSimulation manages a background goroutine that updates time and the gripper's position
	// (via `updateForTime`) every few milliseconds. It is off by default. Time simulation can be
	// turned on with the `Config.SimulateTime` option.
	//
	// When off, the owner of the `simulatedGripper` must explicitly call `updateForTime` for the
	// gripper to "move".
	timeSimulation *utils.StoppableWorkers

	logger logging.Logger

	gen simtrajectory.Generator
}

// Config is used for converting config attributes.
type Config struct {
	// Model names a gripper whose kinematics ship with RDK; see kinematics.Models.
	Model         string `json:"gripper-model,omitempty"`
	ModelFilePath string `json:"model-path,omitempty"`

	// Speed is how quickly the gripper's joints move, in the joints' own units per second:
	// millimeters for a prismatic joint, radians for a revolute one. Zero selects the speed that
	// takes the joint with the widest range across it in one second.
	Speed float64 `json:"speed,omitempty"`

	// Acceleration is the per-joint acceleration limit in the joints' own units per second
	// squared. Zero or negative selects the default of Speed*10, giving roughly 0.1 s to reach
	// cruise velocity.
	Acceleration float64 `json:"acceleration,omitempty"`

	// PathTolerance is the corner-blend tolerance passed to the trajectory planner, for moves
	// through more than one set of inputs. Zero (the default) means the trajectory passes exactly
	// through every interior waypoint.
	PathTolerance float64 `json:"path-tolerance,omitempty"`

	// SimulateTime controls whether the `simulatedGripper` will spin up and manage a background
	// goroutine for continually updating time to a real-world value.
	SimulateTime bool `json:"simulate-time,omitempty"`
}

func init() {
	resource.RegisterComponent(gripper.API, Model, resource.Registration[gripper.Gripper, *Config]{
		Constructor: NewGripper,
	})
}

// Model is the name used to refer to the simulated gripper model.
var Model = resource.DefaultModelFamily.WithModel("simulated")

// Validate ensures all parts of the config are valid.
func (conf *Config) Validate(path string) ([]string, []string, error) {
	_, err := buildModel("", conf)
	return nil, nil, err
}

// NewGripper is the `func init` registered constructor intended to be consumed/invoked by the
// resource graph.
func NewGripper(ctx context.Context, deps resource.Dependencies, resConf resource.Config, logger logging.Logger,
) (gripper.Gripper, error) {
	gripperConf, err := resource.NativeConfig[*Config](resConf)
	if err != nil {
		return nil, err
	}

	model, err := buildModel(resConf.Name, gripperConf)
	if err != nil {
		return nil, err
	}

	speed := gripperConf.Speed
	if speed <= 0 {
		speed = defaultSpeed(model)
	}

	// Default acceleration reaches cruise in ~0.1 s.
	acceleration := speed * 10.0
	if gripperConf.Acceleration > 0.0 {
		acceleration = gripperConf.Acceleration
	}

	return newGripper(
		resConf.ResourceName().AsNamed(), model,
		speed, acceleration, gripperConf.PathTolerance, gripperConf.SimulateTime,
		logger,
	), nil
}

// defaultSpeed crosses the widest joint range in one second, so a full open or close takes about a
// second whatever the model's units.
func defaultSpeed(model referenceframe.Model) float64 {
	var widest float64
	for _, limit := range model.DoF() {
		widest = math.Max(widest, limit.Max-limit.Min)
	}
	if widest <= 0 || math.IsInf(widest, 0) {
		return 1
	}
	return widest
}

func newGripper(
	namedGripper resource.Named, model referenceframe.Model,
	speed, acceleration, pathTolerance float64,
	simulateTime bool,
	logger logging.Logger,
) *simulatedGripper {
	ctx, cancel := context.WithCancel(context.Background())
	ret := &simulatedGripper{
		Named:  namedGripper,
		logger: logger,

		model:         model,
		speed:         speed,
		acceleration:  acceleration,
		pathTolerance: pathTolerance,

		ctx:    ctx,
		cancel: cancel,

		// A gripper starts fully open.
		currInputs: targetForPercentOpen(model, 1),
	}

	if simulateTime {
		// When simulating time, avoid ever letting the zero value be visible. Lest the first
		// movement be unpredictable.
		ret.lastUpdated = time.Now()
		ret.timeSimulation = utils.NewStoppableWorkerWithTicker(10*time.Millisecond, func(_ context.Context) {
			ret.updateForTime(time.Now())
		})
	}

	ret.gen = simtrajectory.NewGenerator(logger)

	return ret
}

// targetForPercentOpen returns the inputs that open every joint the given fraction of the way
// from its minimum, closed, to its maximum, open.
func targetForPercentOpen(model referenceframe.Model, percentOpen float64) []float64 {
	dof := model.DoF()
	target := make([]float64, len(dof))
	for i, limit := range dof {
		target[i] = limit.Min + percentOpen*(limit.Max-limit.Min)
	}
	return target
}

// Simulated grippers only update their position when `updateForTime` is called. This can be used
// by tests for deterministic passage of time. Or can be called by a background goroutine to follow
// a realtime clock.
//
// But direct `gripper.Gripper` API calls will _not_ update the position under the hood.
func (sg *simulatedGripper) updateForTime(now time.Time) {
	sg.mu.Lock()
	defer sg.mu.Unlock()

	sg.lastUpdated = now
	if !sg.operation.isMoving() {
		return
	}

	op := &sg.operation
	last := len(op.sampleTimes) - 1
	if last < 0 {
		op.done = true
		return
	}

	t := now.Sub(op.trajStart).Seconds()

	// Declare done when within one sample period of the trajectory end, as the simulated arm does.
	if last == 0 || t >= op.sampleTimes[last-1] {
		copy(sg.currInputs, op.sampleConfigs[last*op.nDof:(last+1)*op.nDof])
		op.done = true
		return
	}

	// Samples are uniformly spaced (sampleTimes[k] == k*dt).
	dt := op.sampleTimes[last] / float64(last)
	k := max(int(t/dt), 0)
	alpha := max((t-op.sampleTimes[k])/dt, 0)
	for j := 0; j < op.nDof; j++ {
		a := op.sampleConfigs[k*op.nDof+j]
		b := op.sampleConfigs[(k+1)*op.nDof+j]
		sg.currInputs[j] = a + alpha*(b-a)
	}
}

// moveThrough moves the gripper's joints through each set of inputs in turn, returning once the
// last is reached.
func (sg *simulatedGripper) moveThrough(ctx context.Context, positions [][]float64) error {
	if len(positions) == 0 {
		return nil
	}

	dof := sg.model.DoF()
	for _, wp := range positions {
		if len(wp) != len(dof) {
			return referenceframe.NewIncorrectDoFError(len(wp), len(dof))
		}
		for i, limit := range dof {
			if math.IsNaN(wp[i]) || wp[i] < limit.Min || wp[i] > limit.Max {
				return fmt.Errorf("input %d of %v is outside its range [%v, %v]", i, wp[i], limit.Min, limit.Max)
			}
		}
	}

	sg.mu.Lock()
	if sg.operation.isMoving() {
		sg.mu.Unlock()
		return errors.New("gripper is already moving")
	}

	waypoints := make([][]float64, 0, len(positions)+1)
	waypoints = append(waypoints, sg.currInputs)
	waypoints = append(waypoints, positions...)
	waypoints = simtrajectory.DedupWaypoints(waypoints, simtrajectory.DefaultDedupTolerance)
	if len(waypoints) < 2 {
		sg.mu.Unlock()
		return nil
	}

	traj, err := sg.gen.Plan(ctx, waypoints, sg.speed, sg.acceleration, sg.pathTolerance)
	if err != nil {
		sg.mu.Unlock()
		return err
	}

	sg.operation = operation{
		sampleTimes:   traj.SampleTimes,
		sampleConfigs: traj.SampleConfigs,
		nDof:          traj.NDof,
		trajStart:     sg.lastUpdated,
	}
	sg.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sg.ctx.Done():
			return sg.ctx.Err()
		default:
			sg.mu.Lock()
			done, stopped := sg.operation.done, sg.operation.stopped
			sg.mu.Unlock()

			if done && stopped {
				panic("cannot be both done and stopped")
			}
			if done {
				return nil
			}
			if stopped {
				return errors.New("stopped before reaching target")
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// Open moves every joint to its fully open end.
func (sg *simulatedGripper) Open(ctx context.Context, extra map[string]interface{}) error {
	return sg.moveThrough(ctx, [][]float64{targetForPercentOpen(sg.model, 1)})
}

// Grab closes the gripper fully. Nothing is simulated between the fingers, so it never reports
// having grabbed anything.
func (sg *simulatedGripper) Grab(ctx context.Context, extra map[string]interface{}) (bool, error) {
	return false, sg.moveThrough(ctx, [][]float64{targetForPercentOpen(sg.model, 0)})
}

// SetPercentOpen moves every joint the given fraction of the way from closed to open.
func (sg *simulatedGripper) SetPercentOpen(ctx context.Context, percentOpen float64, extra map[string]interface{}) error {
	if math.IsNaN(percentOpen) || percentOpen < 0 || percentOpen > 1 {
		return fmt.Errorf("percent_open must be between 0.0 and 1.0, got %v", percentOpen)
	}
	return sg.moveThrough(ctx, [][]float64{targetForPercentOpen(sg.model, percentOpen)})
}

// PercentOpen reports how far open the gripper's first joint is.
func (sg *simulatedGripper) PercentOpen(ctx context.Context, extra map[string]interface{}) (float64, error) {
	sg.mu.Lock()
	defer sg.mu.Unlock()
	limit := sg.model.DoF()[0]
	if limit.Max == limit.Min {
		return 1, nil
	}
	return (sg.currInputs[0] - limit.Min) / (limit.Max - limit.Min), nil
}

func (sg *simulatedGripper) CurrentInputs(ctx context.Context) ([]referenceframe.Input, error) {
	sg.mu.Lock()
	defer sg.mu.Unlock()

	ret := make([]referenceframe.Input, len(sg.currInputs))
	copy(ret, sg.currInputs)

	return ret, nil
}

func (sg *simulatedGripper) GoToInputs(ctx context.Context, inputSteps ...[]referenceframe.Input) error {
	return sg.moveThrough(ctx, inputSteps)
}

// IsHoldingSomething always reports nothing held, since nothing is simulated between the fingers.
func (sg *simulatedGripper) IsHoldingSomething(ctx context.Context, extra map[string]interface{}) (gripper.HoldingStatus, error) {
	return gripper.HoldingStatus{}, nil
}

// Properties returns which optional features the simulated gripper supports.
func (sg *simulatedGripper) Properties(ctx context.Context, extra map[string]interface{}) (gripper.Properties, error) {
	return gripper.Properties{PercentOpenSupported: true}, nil
}

func (sg *simulatedGripper) IsMoving(ctx context.Context) (bool, error) {
	sg.mu.Lock()
	defer sg.mu.Unlock()

	return sg.operation.isMoving(), nil
}

func (sg *simulatedGripper) Stop(ctx context.Context, extra map[string]interface{}) error {
	sg.mu.Lock()
	defer sg.mu.Unlock()

	// Only set `stopped` if we are moving. Otherwise the information that distinguishes whether
	// the gripper stopped moving because it reached the goal, or because it was stopped is lost.
	if !sg.operation.isMoving() {
		return nil
	}

	sg.operation.stopped = true
	sg.operation.sampleTimes = nil
	sg.operation.sampleConfigs = nil

	return nil
}

func (sg *simulatedGripper) Close(ctx context.Context) error {
	sg.cancel()
	if sg.timeSimulation != nil {
		sg.timeSimulation.Stop()
	}

	return nil
}
