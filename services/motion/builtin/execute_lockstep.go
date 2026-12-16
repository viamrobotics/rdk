package builtin

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/robot/framesystem"
)

const (
	// lockstepMaxStep is the largest change, in any one input (rad or mm), that a component makes in
	// one lockstep sub-step.
	lockstepMaxStep = 0.05
	// lockstepMaxSubsteps caps how many sub-steps one segment is split into.
	lockstepMaxSubsteps = 100
)

// executeStep moves the components of one batch of trajectory steps. The planner checks a
// multi-component trajectory for collisions as if every component moved along it together, so when
// more than one component moves, they move in lockstep: each segment is split into small sub-steps,
// every component is sent to its next sub-step at once, and the next sub-step starts when all of them
// are there. Moving them one after another instead can put the robot in states the planner never
// checked (an arm reaching out before the body it hangs from has moved). A batch that moves one
// component is sent to it whole, as before. Moves that executeStreamed can run never get here. last
// holds the inputs each component was last sent to and is updated.
func (ms *builtIn) executeStep(
	ctx context.Context,
	step map[string][][]referenceframe.Input,
	last map[string][]referenceframe.Input,
) error {
	names := make([]string, 0, len(step))
	for name, inputs := range step {
		if len(inputs) > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	ies := map[string]framesystem.InputEnabled{}
	var moving []string
	for _, name := range names {
		res, ok := ms.components[name]
		if !ok {
			return fmt.Errorf("plan had step for resource %s but it was not found in the motion", name)
		}
		ie, ok := res.(framesystem.InputEnabled)
		if !ok {
			return fmt.Errorf("plan had step for resource %s but it is not input-enabled", name)
		}
		ies[name] = ie
		if movesFrom(last[name], step[name]) {
			moving = append(moving, name)
		}
	}

	if len(moving) < 2 || !sameLengths(step, moving) {
		for _, name := range names {
			inputs := step[name]
			if err := ies[name].GoToInputs(ctx, inputs...); err != nil {
				stopActuator(ctx, ies[name])
				return fmt.Errorf("error moving component %s to inputs %v: %w", name, inputs, err)
			}
			last[name] = inputs[len(inputs)-1]
		}
		return nil
	}

	for k := range step[moving[0]] {
		from := map[string][]referenceframe.Input{}
		n := 1
		for _, name := range moving {
			to := step[name][k]
			from[name] = last[name]
			if len(from[name]) != len(to) {
				from[name] = to
				continue
			}
			n = max(n, int(math.Ceil(referenceframe.InputsLinfDistance(from[name], to)/lockstepMaxStep)))
		}
		n = min(n, lockstepMaxSubsteps)
		for i := 1; i <= n; i++ {
			targets := map[string][]referenceframe.Input{}
			for _, name := range moving {
				targets[name] = interpolateInputs(from[name], step[name][k], float64(i)/float64(n))
			}
			if err := ms.moveTogether(ctx, ies, moving, targets); err != nil {
				return err
			}
		}
		for _, name := range moving {
			last[name] = step[name][k]
		}
	}
	return nil
}

// moveTogether sends every named component to its target at once and waits for all of them. If any
// fails, the rest are cancelled and every one of them is stopped.
func (ms *builtIn) moveTogether(
	ctx context.Context,
	ies map[string]framesystem.InputEnabled,
	names []string,
	targets map[string][]referenceframe.Input,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ies[name].GoToInputs(ctx, targets[name]); err != nil {
				errs[i] = fmt.Errorf("error moving component %s to inputs %v: %w", name, targets[name], err)
				cancel()
			}
		}()
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			for _, name := range names {
				stopActuator(ctx, ies[name])
			}
			return err
		}
	}
	return ctx.Err()
}

// stopActuator stops ie if it can be stopped, ignoring errors.
func stopActuator(ctx context.Context, ie framesystem.InputEnabled) {
	if actuator, ok := ie.(inputEnabledActuator); ok {
		//nolint:errcheck
		_ = actuator.Stop(context.WithoutCancel(ctx), nil)
	}
}

// movesFrom reports whether any input of any of waypoints is more than defaultExecuteEpsilon away
// from its value in from. Smaller differences, such as a goal rounded differently from the component's measured
// inputs, are not motion: treating them as motion makes a component that should hold still move in
// lockstep with one that travels.
func movesFrom(from []referenceframe.Input, waypoints [][]referenceframe.Input) bool {
	for _, wp := range waypoints {
		if len(wp) != len(from) || referenceframe.InputsLinfDistance(from, wp) > defaultExecuteEpsilon {
			return true
		}
	}
	return false
}

// sameLengths reports whether the named components have the same number of waypoints in step.
func sameLengths(step map[string][][]referenceframe.Input, names []string) bool {
	for _, name := range names[1:] {
		if len(step[name]) != len(step[names[0]]) {
			return false
		}
	}
	return true
}

// interpolateInputs returns from + (to-from)*t.
func interpolateInputs(from, to []referenceframe.Input, t float64) []referenceframe.Input {
	if t >= 1 {
		return to
	}
	out := make([]referenceframe.Input, len(to))
	for i := range to {
		out[i] = from[i] + (to[i]-from[i])*t
	}
	return out
}
