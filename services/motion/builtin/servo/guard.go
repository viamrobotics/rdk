package servo

import (
	"errors"
	"math"
	"slices"
	"time"
)

// brakeEnd is where the arm rests if it sends step from qCmd and then brakes: the sent joints q1, the brake
// tail's end, and the brake time. ok is false when the brake tail is degenerate.
func (l *Loop) brakeEnd(step []float64) (q1, end []float64, t time.Duration, ok bool) {
	q1 = make([]float64, len(step))
	for i := range step {
		q1[i] = l.qCmd[i] + step[i]
	}
	tail := l.limits.BrakeTail(q1, step, l.dt)
	if tail == nil && slices.ContainsFunc(step, func(v float64) bool { return v != 0 }) {
		return q1, q1, 0, false
	}
	end = slices.Clone(q1)
	for _, s := range tail {
		for i := range s {
			end[i] += s[i]
		}
	}
	return q1, end, time.Duration(float64(len(tail)) * l.dt * float64(time.Second)), true
}

// slackEpsMM keeps FK and distance round-off from reading a motion-independent pair as approaching.
const slackEpsMM = 1e-6

// slack is check with a NaN result turned into an error: NaN compares false against every bound and would
// silently disable the guard. +Inf (no geometry) passes.
func slack(check Check, q []float64, t time.Duration) (float64, [2]string, error) {
	sl, p, err := check(q, t)
	if err == nil && math.IsNaN(sl) {
		err = errors.New("NaN slack")
	}
	return sl, p, err
}

// guardResult is the step the guard lets through and what it measured.
type guardResult struct {
	step  []float64
	by    Limited
	g     float64       // share of the solver's step let through: 1 clear, (0, 1) slowing, 0 braking
	tSent time.Duration // brake time of the step sent
	slack float64       // mm, of the state sent
	pair  [2]string
}

// guard applies the slow-then-stop rule to the limited step: a step that loses clearance inside the
// slow zone is scaled down, and a step whose brake tail would end inside the margin (or, already inside,
// deeper than now) is replaced by braking. Every state sent this way can still brake clear.
func (l *Loop) guard(now time.Time, dq, step []float64, by Limited) (guardResult, error) {
	check, err := l.cfg.Clearance(now)
	if err == nil && check == nil {
		err = errors.New("nil check")
	}
	brake := func(cause error) (guardResult, error) {
		s, b := l.limits.Apply(l.qCmd, make([]float64, len(dq)), l.lastStep, l.dt)
		q1, _, t, _ := l.brakeEnd(s)
		r := guardResult{step: s, by: b, tSent: t, slack: math.NaN()}
		if cause == nil {
			if sl, p, err := check(q1, t); err == nil {
				r.slack, r.pair = sl, p
			}
		}
		return r, cause
	}
	if err != nil {
		return brake(err)
	}
	g := 1.0
	q1, end, t, ok := l.brakeEnd(step)
	s0, _, err := slack(check, l.qCmd, t)
	if err != nil {
		return brake(err)
	}
	s1, pair, err := slack(check, q1, t)
	if err != nil {
		return brake(err)
	}
	if s1 < s0-slackEpsMM && s1 < l.cfg.SlowZoneMM {
		g = math.Max(0, s1/l.cfg.SlowZoneMM)
		scaled := make([]float64, len(dq))
		for i := range dq {
			scaled[i] = dq[i] * g
		}
		step, by = l.limits.Apply(l.qCmd, scaled, l.lastStep, l.dt)
		q1, end, t, ok = l.brakeEnd(step)
		if s0, _, err = slack(check, l.qCmd, t); err != nil {
			return brake(err)
		}
		if s1, pair, err = slack(check, q1, t); err != nil {
			return brake(err)
		}
	}
	if !ok {
		return brake(nil)
	}
	se, _, err := slack(check, end, t)
	if err != nil {
		return brake(err)
	}
	if se < math.Min(0, s0)-slackEpsMM {
		return brake(nil)
	}
	return guardResult{step: step, by: by, g: g, tSent: t, slack: s1, pair: pair}, nil
}
