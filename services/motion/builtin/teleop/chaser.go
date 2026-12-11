// Package teleop turns a stream of joint targets into a smooth, velocity-, acceleration- and
// jerk-limited trajectory streamed to an arm.
package teleop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
)

const (
	// DefaultGainPerSec is the chase gain used when none is configured.
	DefaultGainPerSec = 15.0
	// MaxGainPerSec is the highest chase gain the arm stream stays stable at.
	MaxGainPerSec = 40.0
)

const (
	chaseBrakeFraction  = 0.9
	chaseAccelRampTime  = 20 * time.Millisecond
	chaseVelSettleSteps = 2.0
	chaseVelHeadroom    = 0.98
	chaseRestVel        = 1e-3
	chaseRestErr        = 1e-4
	chaseDrainTimeout   = 3 * time.Second
	chaseMaxBatch       = 50
	chaseStopArmTimeout = 10 * time.Second
	chaseStep           = 10 * time.Millisecond
	chaseRunway         = 30 * time.Millisecond
)

type jointChaser struct {
	pos, vel, acc []float64
	velMax        []float64
	accMax        []float64

	gain   float64
	target []float64
}

func newJointChaser(start, velMax, accMax []float64, gain float64) *jointChaser {
	n := len(start)
	return &jointChaser{
		pos:    append([]float64(nil), start...),
		vel:    make([]float64, n),
		acc:    make([]float64, n),
		velMax: velMax,
		accMax: accMax,
		gain:   gain,
		target: append([]float64(nil), start...),
	}
}

func (c *jointChaser) setTarget(target []float64) {
	if len(target) != len(c.target) {
		return
	}
	copy(c.target, target)
}

func approachVel(err, gain, brake float64) float64 {
	linear := brake / (gain * gain)
	mag := math.Abs(err)
	var v float64
	if mag > linear {
		v = math.Sqrt(2 * brake * (mag - linear/2))
	} else {
		v = gain * mag
	}
	return math.Copysign(v, err)
}

func (c *jointChaser) step(dt time.Duration) {
	h := dt.Seconds()
	errs := make([]float64, len(c.pos))
	rate := 0.0
	for i := range c.pos {
		brake := chaseBrakeFraction * c.accMax[i]
		jerk := c.accMax[i] / chaseAccelRampTime.Seconds()

		moving := 1.0
		if c.vel[i] < 0 || (c.vel[i] == 0 && c.target[i] < c.pos[i]) {
			moving = -1.0
		}
		swing := math.Max(0, moving*c.acc[i]+brake) / jerk
		coast := c.vel[i]*swing + c.acc[i]*swing*swing/2
		errs[i] = c.target[i] - c.pos[i] - coast
		if errs[i] == 0 {
			continue
		}
		speed := math.Min(math.Abs(approachVel(errs[i], c.gain, brake)), chaseVelHeadroom*c.velMax[i])
		if r := speed / math.Abs(errs[i]); rate == 0 || r < rate {
			rate = r
		}
	}

	for i := range c.pos {
		jerk := c.accMax[i] / chaseAccelRampTime.Seconds()
		want := rate * errs[i]

		dir := 1.0
		if want < c.vel[i] {
			dir = -1.0
		}
		gap := math.Abs(want - c.vel[i])
		prevAlong := dir * c.acc[i]
		room := math.Max(0, gap-prevAlong*h/2)
		rampable := -jerk*h/2 + math.Sqrt(jerk*jerk*h*h/4+2*jerk*room)
		along := math.Min(gap/(chaseVelSettleSteps*h), math.Min(rampable, c.accMax[i]))
		maxStep := jerk * h
		along = math.Max(prevAlong-maxStep, math.Min(prevAlong+maxStep, along))
		acc := dir * math.Max(-c.accMax[i], math.Min(c.accMax[i], along))

		prevAcc := c.acc[i]
		vel := c.vel[i] + (prevAcc+acc)/2*h
		if math.Abs(vel) > c.velMax[i] {
			acc = 2*(math.Copysign(c.velMax[i], vel)-c.vel[i])/h - prevAcc
			acc = math.Max(-c.accMax[i], math.Min(c.accMax[i], acc))
			vel = c.vel[i] + (prevAcc+acc)/2*h
		}
		c.pos[i] += c.vel[i]*h + (2*prevAcc+acc)/6*h*h
		c.vel[i] = vel
		c.acc[i] = acc
	}
}

func (c *jointChaser) atRest() bool {
	for i := range c.pos {
		if math.Abs(c.vel[i]) > chaseRestVel || math.Abs(c.target[i]-c.pos[i]) > chaseRestErr {
			return false
		}
	}
	return true
}

func (c *jointChaser) point(t time.Duration) arm.TrajectoryPoint {
	return arm.TrajectoryPoint{
		Time:      t,
		Positions: append([]referenceframe.Input(nil), c.pos...),
		Constraints: &arm.KinematicConstraints{
			Velocities:    append([]float64(nil), c.vel...),
			Accelerations: append([]float64(nil), c.acc...),
		},
	}
}

// Chaser streams an arm toward the latest joint target while holding each joint to its limits.
type Chaser struct {
	GainPerSec     float64
	VelMax, AccMax []float64
}

// Run opens an arm stream starting at seed and chases each target received on targets until ctx
// is done or targets is closed and the arm settles. The arm is stopped if Run returns an error.
func (tc Chaser) Run(
	ctx context.Context,
	logger logging.Logger,
	a arm.Arm,
	targets <-chan []referenceframe.Input,
	seed []referenceframe.Input,
) (err error) {
	velMax, accMax := tc.VelMax, tc.AccMax
	if len(velMax) != len(seed) || len(accMax) != len(seed) {
		return fmt.Errorf("need one velocity and one acceleration limit per joint: have %d and %d for %d joints",
			len(velMax), len(accMax), len(seed))
	}
	for i := range seed {
		if velMax[i] <= 0 || accMax[i] <= 0 {
			return fmt.Errorf("joint %d has a non-positive velocity or acceleration limit", i)
		}
	}
	rpcCtx, cancelRPC := context.WithCancel(ctx)
	defer cancelRPC()
	batches := make(chan []arm.TrajectoryPoint)
	responses := make(chan arm.Response)
	rpcDone := make(chan struct{})
	var rpcErr error
	go func() {
		rpcErr = a.MoveThroughJointPositionsStreamed(rpcCtx, batches, responses, nil)
		close(responses)
		close(rpcDone)
	}()
	go func() {
		for range responses {
		}
	}()
	defer func() {
		if err != nil {
			cancelRPC()
		}
		close(batches)
		<-rpcDone
		if err == nil && rpcErr != nil {
			err = fmt.Errorf("failed to close arm stream: %w", rpcErr)
		}
		if err == nil {
			return
		}
		stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), chaseStopArmTimeout)
		defer cancelStop()
		if stopErr := a.Stop(stopCtx, nil); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to stop arm, arm not guaranteed to be stopped: %w", stopErr))
		}
	}()

	chaser := newJointChaser(seed, velMax, accMax, tc.GainPerSec)
	ticker := time.NewTicker(chaseStep)
	defer ticker.Stop()

	var (
		armClockZero time.Time
		sentUpTo     time.Duration
		sentAny      bool
		draining     bool
		drainSince   time.Time
	)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-rpcDone:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("arm streaming RPC ended while the stream was open: %w", rpcErr)
		case target, ok := <-targets:
			if !ok {
				targets = nil
				draining = true
				drainSince = time.Now()
				continue
			}
			if len(target) != len(seed) {
				return fmt.Errorf("target has %d joint positions, but the arm has %d joints", len(target), len(seed))
			}
			chaser.setTarget(target)
		case <-ticker.C:
			var armRunway time.Duration
			if sentAny {
				armRunway = sentUpTo - time.Since(armClockZero)
			}
			if armRunway < 0 {
				armClockZero = armClockZero.Add(-armRunway)
				armRunway = 0
			}

			var batch []arm.TrajectoryPoint
			if !sentAny {
				batch = append(batch, chaser.point(0))
			}
			for armRunway < chaseRunway && len(batch) < chaseMaxBatch {
				chaser.step(chaseStep)
				sentUpTo += chaseStep
				armRunway += chaseStep
				batch = append(batch, chaser.point(sentUpTo))
			}
			if len(batch) > 0 {
				select {
				case batches <- batch:
				case <-rpcDone:
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return fmt.Errorf("arm streaming RPC ended before batch could be sent: %w", rpcErr)
				case <-ctx.Done():
					return ctx.Err()
				}
				if !sentAny {
					sentAny = true
					armClockZero = time.Now()
				}
			}

			if draining && (chaser.atRest() || time.Since(drainSince) > chaseDrainTimeout) {
				if !chaser.atRest() {
					logger.CWarnf(ctx, "teleop chaser: arm had not settled %s after the stream was closed", chaseDrainTimeout)
				}
				return nil
			}
		}
	}
}
