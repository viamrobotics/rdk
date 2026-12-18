//go:build !windows && !no_cgo

package ik

import (
	"context"
	"fmt"

	"github.com/go-nlopt/nlopt"
	"github.com/pkg/errors"
	"go.uber.org/multierr"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
)

// ErrNloptFailure is returned by NloptProblem.Optimize when nlopt reports its generic FAILURE
// code. That happens now and then in randomized nonlinear problems and says nothing about the
// problem itself, so callers will usually want to try another seed instead of giving up.
var ErrNloptFailure = errors.New("nlopt: FAILURE")

const nloptFailureMessage = "nlopt: FAILURE"

// NloptProblem is a cost function to minimize over one set of limits, set up for nlopt. It is built
// once and then asked for an answer from any number of seeds with Optimize, one gradient descent
// per call. It owns the cgo-backed solver, so Close must be called when done with it.
//
// Unlike NloptIK, it has no goroutines, channels, time budget or restart loop: the caller decides
// which seed to try next and when to stop. An NloptProblem is not safe for concurrent use; use
// one per goroutine.
type NloptProblem struct {
	opt     *nlopt.NLopt
	minFunc CostFunc
	logger  logging.Logger

	lowerBound, upperBound []float64
	jump                   []float64

	// ctx is only valid while an Optimize call is running. The objective function nlopt calls back
	// into is fixed when the solver is built, so it reads the current call's context from here.
	ctx         context.Context //nolint: containedctx
	evaluations int
	closed      bool
}

// NewNloptProblem builds an nlopt solver that minimizes minFunc within limits. A descent ends when
// it reaches the goal threshold, or when the cost or the joint values stop changing, in absolute or
// relative terms, by more than that threshold. Every Optimize call runs at most nloptStepsPerIter
// objective evaluations.
func NewNloptProblem(
	logger logging.Logger,
	minFunc CostFunc,
	limits []referenceframe.Limit,
) (*NloptProblem, error) {
	problem := &NloptProblem{minFunc: minFunc, logger: logger}

	problem.lowerBound, problem.upperBound = limitsToArrays(limits)
	if len(problem.lowerBound) == 0 || len(problem.upperBound) == 0 {
		return nil, errBadBounds
	}

	problem.jump = make([]float64, len(limits))
	for idx := range problem.jump {
		problem.jump[idx] = defaultJump
	}

	var err error
	problem.opt, err = nlopt.NewNLopt(NloptAlg, uint(len(problem.lowerBound)))
	if err != nil {
		return nil, errors.Wrap(err, "nlopt creation error")
	}

	err = multierr.Combine(
		problem.opt.SetFtolAbs(defaultGoalThreshold),
		problem.opt.SetLowerBounds(problem.lowerBound),
		problem.opt.SetStopVal(defaultGoalThreshold),
		problem.opt.SetUpperBounds(problem.upperBound),
		problem.opt.SetXtolAbs1(defaultGoalThreshold),
		problem.opt.SetMinObjective(problem.objective),
		problem.opt.SetMaxEval(nloptStepsPerIter),
		problem.opt.SetFtolRel(defaultGoalThreshold),
		problem.opt.SetXtolRel(defaultGoalThreshold),
	)
	if err != nil {
		problem.opt.Destroy()
		return nil, err
	}

	return problem, nil
}

// Optimize runs one gradient descent from seed and returns where it landed. Seeds outside the
// limits are clamped to them first, and seed itself is never modified. The returned solution is
// marked Exact when its cost is under the goal threshold; a descent that stalls above it still
// returns its best point, and it is up to the caller to decide whether that is worth keeping.
//
// ErrNloptFailure is returned when nlopt reports its generic failure. Any other error is
// unexpected.
func (problem *NloptProblem) Optimize(ctx context.Context, seed []float64) (*Solution, error) {
	if problem.closed {
		return nil, errors.New("nlopt problem is closed")
	}

	if len(seed) != len(problem.lowerBound) {
		return nil, fmt.Errorf("seed has %d values but the problem has %d limits", len(seed), len(problem.lowerBound))
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	clamped := make([]float64, len(seed))
	for idx, seedVal := range seed {
		clamped[idx] = min(max(seedVal, problem.lowerBound[idx]), problem.upperBound[idx])
	}

	problem.ctx = ctx
	defer func() { problem.ctx = nil }()

	configuration, cost, err := problem.opt.Optimize(clamped)
	if err != nil {
		if err.Error() == nloptFailureMessage {
			return nil, ErrNloptFailure
		}

		return nil, err
	}

	return &Solution{Configuration: configuration, Score: cost, Exact: cost < defaultGoalThreshold}, nil
}

// Evaluations is how many times the cost function has been evaluated at a point nlopt asked
// about, summed over every Optimize call so far. The finite-difference probes used to compute
// gradients are not counted. It is a machine-independent measure of how much work was spent.
func (problem *NloptProblem) Evaluations() int {
	return problem.evaluations
}

// Close frees the underlying nlopt solver. It is safe to call more than once.
func (problem *NloptProblem) Close() {
	if problem.closed {
		return
	}

	problem.closed = true
	problem.opt.Destroy()
}

// objective is the function nlopt minimizes. The gradient is a forward finite difference that
// steps back from the upper bound rather than past it. checkVals and gradient are nlopt's memory
// and are mutated in place, with checkVals restored before returning.
func (problem *NloptProblem) objective(checkVals, gradient []float64) float64 {
	problem.evaluations++

	dist := problem.minFunc(problem.ctx, checkVals)
	for idx := range gradient {
		jumpVal := problem.jump[idx]
		orig := checkVals[idx]
		checkVals[idx] += jumpVal
		upperBound := problem.upperBound[idx]
		for checkVals[idx] >= upperBound {
			checkVals[idx] -= 10 * jumpVal
		}

		probeDist := problem.minFunc(problem.ctx, checkVals)
		gradient[idx] = (probeDist - dist) / (checkVals[idx] - orig)
		checkVals[idx] = orig
	}

	return dist
}
