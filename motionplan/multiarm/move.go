package multiarm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
)

const (
	defaultWaypointSpacing   = 8 * time.Millisecond
	defaultMaxVelRadPerSec   = 20 * math.Pi / 180
	defaultMaxAccRadPerSec2  = 50 * math.Pi / 180
	defaultMonitorInterval   = 50 * time.Millisecond
	defaultFireSlack         = 10 * time.Second
	defaultStartToleranceRad = 0.01
	stopTimeout              = 5 * time.Second
)

// Arm is the part of arm.Arm a synchronized move uses.
type Arm interface {
	streamer
	JointPositions(ctx context.Context, extra map[string]interface{}) ([]referenceframe.Input, error)
	Stop(ctx context.Context, extra map[string]interface{}) error
}

// Member is one arm taking part in a move.
type Member struct {
	Arm Arm
	// Name is the arm's frame in the frame system and its key in the trajectory.
	Name string
}

// Config tunes a move. Zero values take the defaults above.
type Config struct {
	// WaypointSpacing is the time between points sent to the arms.
	WaypointSpacing time.Duration
	// MaxVelRadPerSec and MaxAccRadPerSec2 limit every joint of every arm.
	MaxVelRadPerSec  float64
	MaxAccRadPerSec2 float64
	// Links are relative poses to hold while moving, such as two grips on one object: every arm is
	// stopped as soon as one strays past its tolerances, which for execution are usually looser
	// than the planner's. With none, nothing is watched.
	Links []motionplan.RelativePoseConstraint
	// MonitorInterval is how often the arms are read to check the links.
	MonitorInterval time.Duration
	// StartLead is how far ahead of the call the shared start is set, so every arm has taken in its
	// trajectory by then. Zero uses 20 ms plus 8 µs per point, enough for a Fairino FR20; raise it
	// for arms that take longer to get ready.
	StartLead time.Duration
	// FireSlack is how long past the last trajectory point to wait before calling an arm wedged.
	// Raise it for simulators slower than realtime.
	FireSlack time.Duration
	// StartToleranceRad is how far, per joint, an arm may be from the trajectory's first
	// configuration; further and the move is refused, since every arm's timeline starts there.
	StartToleranceRad float64
}

func (c Config) withDefaults() Config {
	if c.WaypointSpacing <= 0 {
		c.WaypointSpacing = defaultWaypointSpacing
	}
	if c.MaxVelRadPerSec <= 0 {
		c.MaxVelRadPerSec = defaultMaxVelRadPerSec
	}
	if c.MaxAccRadPerSec2 <= 0 {
		c.MaxAccRadPerSec2 = defaultMaxAccRadPerSec2
	}
	if c.MonitorInterval <= 0 {
		c.MonitorInterval = defaultMonitorInterval
	}
	if c.FireSlack <= 0 {
		c.FireSlack = defaultFireSlack
	}
	if c.StartToleranceRad <= 0 {
		c.StartToleranceRad = defaultStartToleranceRad
	}
	return c
}

// Result describes a finished move.
type Result struct {
	// Duration is the length of the timed path.
	Duration time.Duration
	// WorstDeviationMM and WorstDeviationDeg are the furthest any link strayed from its offset.
	// Both are zero without links.
	WorstDeviationMM  float64
	WorstDeviationDeg float64
}

// Move drives arms through trajectories, back to back, as one motion. All arms' joints are timed
// as one path, so every arm is commanded to each planned configuration at the same moment; all
// arms are started at one shared time; and when cfg has links, all are stopped as soon as one
// drifts. One arm failing cancels and stops the rest.
func Move(
	ctx context.Context,
	logger logging.Logger,
	fs *referenceframe.FrameSystem,
	arms []Member,
	cfg Config,
	trajectories ...motionplan.Trajectory,
) (Result, error) {
	cfg = cfg.withDefaults()
	if len(arms) == 0 {
		return Result{}, errNoOps
	}
	for _, link := range cfg.Links {
		if err := link.Validate(); err != nil {
			return Result{}, err
		}
	}
	var path [][]float64
	var offsets []int
	for _, traj := range trajectories {
		for _, inputs := range traj {
			row, rowOffsets, err := jointRow(inputs, arms)
			if err != nil {
				return Result{}, err
			}
			if offsets == nil {
				offsets = rowOffsets
			}
			path = append(path, row)
		}
	}
	if len(path) == 0 {
		return Result{}, errors.New("multiarm: no trajectory points")
	}
	if err := checkArmsAtStart(ctx, arms, path[0], offsets, cfg.StartToleranceRad); err != nil {
		return Result{}, err
	}

	timed, err := timeSharedPath(path, cfg.MaxVelRadPerSec, cfg.MaxAccRadPerSec2)
	if err != nil {
		return Result{}, fmt.Errorf("timing the path: %w", err)
	}
	times, configs := timed.sample(cfg.WaypointSpacing)
	if len(times) < 2 {
		logger.Info("multiarm: the trajectory needs no motion")
		return Result{}, nil
	}
	result := Result{Duration: times[len(times)-1]}
	perArm := make([][]arm.TrajectoryPoint, len(arms))
	for i := range arms {
		perArm[i] = make([]arm.TrajectoryPoint, len(times))
	}
	for k, t := range times {
		for i := range arms {
			perArm[i][k] = arm.TrajectoryPoint{Time: t, Positions: configs[k][offsets[i]:offsets[i+1]]}
		}
	}

	moveCtx, cancelMove := context.WithCancel(ctx)
	defer cancelMove()
	watchCtx, stopWatching := context.WithCancel(ctx)
	defer stopWatching()

	var monitor *linkMonitor
	var worst deviation
	var watchErr error
	var wg sync.WaitGroup
	if len(cfg.Links) > 0 {
		monitor = &linkMonitor{
			fs:       fs,
			base:     trajectories[0][0],
			arms:     arms,
			links:    cfg.Links,
			interval: cfg.MonitorInterval,
		}
		wg.Go(func() {
			worst, watchErr = monitor.watch(watchCtx, func() {
				cancelMove()
				stopArms(logger, arms)
			})
		})
	}
	logger.Infof("multiarm: moving %d arms through %d points over %v", len(arms), len(times), result.Duration)
	ops := make([]op, len(arms))
	for i, a := range arms {
		ops[i] = op{arm: a.Arm, trajectory: perArm[i]}
	}
	fireErr := fire(moveCtx, ops, cfg.StartLead, cfg.FireSlack)
	stopWatching()
	wg.Wait()
	result.WorstDeviationMM, result.WorstDeviationDeg = worst.mm, worst.deg
	if monitor != nil {
		logger.Infof("multiarm: done, worst link deviation %s%s", worst, monitor.baseTorques())
	}

	if watchErr != nil {
		return result, watchErr
	}
	if fireErr != nil {
		// One arm failing cancels the others' streams; stop them all so none keeps moving.
		stopArms(logger, arms)
		return result, fmt.Errorf("multiarm: %w", fireErr)
	}
	return result, nil
}

// jointRow lays out one configuration as each arm's joints end to end, in arms order, and returns
// where each arm's joints start in it.
func jointRow(inputs referenceframe.FrameSystemInputs, arms []Member) ([]float64, []int, error) {
	var row []float64
	offsets := []int{0}
	for _, a := range arms {
		j := inputs[a.Name]
		if len(j) == 0 {
			return nil, nil, fmt.Errorf("trajectory step has no joints for %q", a.Name)
		}
		row = append(row, j...)
		offsets = append(offsets, len(row))
	}
	return row, offsets, nil
}

// checkArmsAtStart refuses to move when any arm is not where the trajectory begins.
func checkArmsAtStart(ctx context.Context, arms []Member, start []float64, offsets []int, tolerance float64) error {
	for i, a := range arms {
		current, err := a.Arm.JointPositions(ctx, nil)
		if err != nil {
			return fmt.Errorf("read %q joints: %w", a.Name, err)
		}
		want := start[offsets[i]:offsets[i+1]]
		if len(current) != len(want) {
			return fmt.Errorf("%q has %d joints, the trajectory has %d", a.Name, len(current), len(want))
		}
		if d := linf(current, want); d > tolerance {
			return fmt.Errorf("%q is %.4f rad from the trajectory's start (limit %.4f)", a.Name, d, tolerance)
		}
	}
	return nil
}

func stopArms(logger logging.Logger, arms []Member) {
	// Stop with a fresh context: the motion's own context is usually what was cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, len(arms))
	for i, a := range arms {
		wg.Go(func() { errs[i] = a.Arm.Stop(ctx, nil) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		logger.Errorf("multiarm: stopping arms: %v", err)
	}
}
