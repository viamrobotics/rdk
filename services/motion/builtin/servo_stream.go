package builtin

import (
	"context"
	"math"
	"time"

	"github.com/golang/geo/r3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/motion/builtin/servo"
	"go.viam.com/rdk/session"
)

// servoParamsFromConfig turns StreamMove's Init into servoParams, with the same defaults as servo_start.
// extra may carry "solver", "resync_deg" (how far, in degrees, the commanded joints may lead the measured
// ones; raise it for an arm that lags its commands) and "ramp_ms".
func servoParamsFromConfig(name string, cfg motion.StreamMoveConfig, extra map[string]interface{}) (servoParams, error) {
	p := servoParams{arm: name, streamed: true}
	orDef := func(v *float64, i int) float64 {
		if v != nil {
			return *v
		}
		return servoRanges[i].def
	}
	p.maxAngDegs = orDef(cfg.MaxAngularVelDegsPerSec, 0)
	p.timeoutMS = servoRanges[1].def
	if cfg.TimeoutMs != nil {
		p.timeoutMS = float64(*cfg.TimeoutMs)
	}
	var err error
	if p.rampMS, err = num(extra, "ramp_ms", servoRanges[2].def); err != nil {
		return p, err
	}
	p.stepMM, p.stepDeg = orDef(cfg.MaxTargetStepMM, 3), orDef(cfg.MaxTargetStepDeg, 4)
	if cfg.Limits != nil {
		p.opts = *cfg.Limits
	}
	return p, p.parseExtra(extra)
}

func servoStateFrom(s servo.State) motion.StreamMoveState {
	switch s {
	case servo.StateRunning:
		return motion.StreamMoveStateRunning
	case servo.StateConverged:
		return motion.StreamMoveStateConverged
	case servo.StateStalled:
		return motion.StreamMoveStateStalled
	case servo.StateStopped:
		return motion.StreamMoveStateStopped
	case servo.StateStoppedTimeout:
		return motion.StreamMoveStateStoppedTimeout
	case servo.StateFaulted:
		return motion.StreamMoveStateFaulted
	}
	return motion.StreamMoveStateUnspecified
}

func servoLimitFrom(l servo.Limit) motion.StreamMoveLimit {
	switch l {
	case servo.LimitJointPosition:
		return motion.StreamMoveLimitJointPosition
	case servo.LimitJointSpeed:
		return motion.StreamMoveLimitJointSpeed
	case servo.LimitTCPSpeed:
		return motion.StreamMoveLimitTCPSpeed
	case servo.LimitSingularity:
		return motion.StreamMoveLimitSingularity
	case servo.LimitCollision:
		return motion.StreamMoveLimitUnspecified // the api has no collision limit enum yet
	}
	return motion.StreamMoveLimitUnspecified
}

func servoStatusFrom(s servo.Status) motion.StreamMoveStatus {
	out := motion.StreamMoveStatus{State: servoStateFrom(s.State), ErrMM: s.ErrMM, ErrDeg: s.ErrDeg}
	for _, l := range s.LimitedBy {
		out.LimitedBy = append(out.LimitedBy, servoLimitFrom(l))
	}
	return out
}

func servoStartedFrom(st servoStarted, p servoParams) *motion.StreamMoveStarted {
	o := arm.MoveOptions{MaxVelRadsJoints: st.limits.Vel, MaxAccRadsJoints: st.limits.Acc}
	if !math.IsInf(st.limits.MaxLinear, 0) {
		o.MaxTCPSpeedMPerSec = &st.limits.MaxLinear
	}
	return &motion.StreamMoveStarted{
		Limits: o, MaxAngularVelDegsPerSec: p.maxAngDegs, TimeoutMs: uint32(p.timeoutMS), RateHz: st.rateHz,
	}
}

func worldIfEmpty(f string) string {
	if f == "" {
		return "world"
	}
	return f
}

func vecOrZero(v *r3.Vector) r3.Vector {
	if v == nil {
		return r3.Vector{}
	}
	return *v
}

// applyStreamMoveUpdate hands u to the session. Its error is a rejection (or the session having ended).
func applyStreamMoveUpdate(sess *servo.Session, u motion.StreamMoveUpdate) error {
	frame := worldIfEmpty(u.Frame)
	lin, ang := vecOrZero(u.LinearMMPerSec).Mul(1e-3), vecOrZero(u.AngularDegsPerSec).Mul(deg2rad)
	if u.Pose != nil {
		var ff *servo.FeedForward
		if u.LinearMMPerSec != nil || u.AngularDegsPerSec != nil {
			ff = &servo.FeedForward{Lin: lin, Ang: ang, Frame: frame}
		}
		_, err := sess.Target(referenceframe.NewPoseInFrame(frame, u.Pose), nil, ff)
		return err
	}
	_, err := sess.Velocity(lin, ang, frame, nil)
	return err
}

// StreamMove runs one streaming session for the life of the stream; see motion.Service.
func (ms *builtIn) StreamMove(
	ctx context.Context,
	componentName string,
	cfg motion.StreamMoveConfig,
	updates <-chan motion.StreamMoveUpdate,
	responses chan<- motion.StreamMoveResponse,
	extra map[string]interface{},
) error {
	p, err := servoParamsFromConfig(componentName, cfg, extra)
	if err == nil {
		err = p.validate()
	}
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	ms.mu.RLock()
	armRes, known := ms.components[componentName]
	ms.mu.RUnlock()
	if !known {
		return status.Errorf(codes.NotFound, "no component named %q is known to the motion service", componentName)
	}
	st, err := ms.startServo(ctx, p) // an error here means nothing moved
	if err != nil {
		return status.Error(codes.FailedPrecondition, err.Error()) // busy arm, or one that cannot stream
	}
	// The stream's session now drives the arm: if it expires the arm is stopped, and an older session that
	// last moved the arm no longer stops it under this stream. Must precede the first response.
	session.SafetyMonitor(ctx, armRes)
	e := st.entry
	sess := e.session
	send := func(r motion.StreamMoveResponse) bool {
		select {
		case responses <- r:
			return true
		case <-ctx.Done():
			return false
		}
	}
	// finish ramps the session down (unless it is already ending, which keeps its own final state), waits for
	// its cleanup on a context that ignores ctx's cancellation, sends the final Status and picks the return.
	finish := func(cause error) error {
		if !sess.Stopping() {
			sess.BeginStop(servo.StateStopped)
		}
		werr := waitEntry(context.WithoutCancel(ctx), e)
		if werr != nil {
			ms.logger.Warnf("StreamMove on %q: %v", componentName, werr)
		}
		fin := sess.Status().Status
		if cause == nil && fin.State == servo.StateFaulted {
			if cause = sess.Err(); cause == nil {
				cause = status.Error(codes.Internal, "streaming session faulted")
			}
		}
		if cause == nil {
			cause = ctx.Err()
		}
		if ctx.Err() == nil {
			s := servoStatusFrom(fin)
			send(motion.StreamMoveResponse{Status: &s})
		}
		if cause != nil {
			return cause
		}
		return werr
	}

	if !send(motion.StreamMoveResponse{Started: servoStartedFrom(st, p)}) {
		return finish(ctx.Err())
	}
	var n uint64
	last := servoStateFrom(sess.Status().State)
	tick := time.NewTicker(time.Duration(float64(time.Second) / st.rateHz))
	defer tick.Stop()
	for {
		select {
		case u, ok := <-updates:
			if !ok { // the client closed its send side: ramp to a stop
				return finish(nil)
			}
			n++
			if u.Pose == nil && u.LinearMMPerSec == nil && u.AngularDegsPerSec == nil {
				return finish(status.Errorf(codes.InvalidArgument, "update %d: set pose, a velocity, or both", n))
			}
			var rej *string
			if err := applyStreamMoveUpdate(sess, u); err != nil {
				if sess.Stopping() { // the session ended on its own; its final Status follows
					return finish(nil)
				}
				msg := err.Error()
				rej = &msg
			}
			s := servoStatusFrom(sess.Status().Status)
			ack := n
			s.Ack, s.Rejected = &ack, rej
			if !send(motion.StreamMoveResponse{Status: &s}) {
				return finish(ctx.Err())
			}
			last = s.State
		case <-tick.C:
			if cur := sess.Status().Status; servoStateFrom(cur.State) != last && !isTerminal(cur.State) {
				s := servoStatusFrom(cur)
				if !send(motion.StreamMoveResponse{Status: &s}) {
					return finish(ctx.Err())
				}
				last = s.State
			}
		case <-sess.Done():
			return finish(nil)
		case <-ctx.Done():
			return finish(ctx.Err())
		}
	}
}

func isTerminal(s servo.State) bool {
	return s == servo.StateStopped || s == servo.StateStoppedTimeout || s == servo.StateFaulted
}
