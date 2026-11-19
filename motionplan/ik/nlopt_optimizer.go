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

// ErrNloptFailure is returned by NloptOptimizer.Optimize when nlopt reports its generic FAILURE
// code. That happens now and then in randomized nonlinear problems and says nothing about the
// problem itself, so callers will usually want to try another seed instead of giving up.
var ErrNloptFailure = errors.New("nlopt: FAILURE")

const nloptFailureMessage = "nlopt: FAILURE"

// NloptOptimizer is a configured nlopt solver for one cost function over one set of limits. It is
// built once and then asked to descend from any number of seeds with Optimize, one descent per
// call. It owns the cgo-backed solver, so Close must be called when done with it.
//
// Unlike NloptIK, it has no goroutines, channels, time budget or restart loop: the caller decides
// which seed to try next and when to stop. An NloptOptimizer is not safe for concurrent use; use
// one per goroutine.
type NloptOptimizer struct {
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

// NewNloptOptimizer builds an nlopt solver that minimizes minFunc within limits. useRelTol has the
// same meaning as for CreateNloptSolver. Every Optimize call runs at most nloptStepsPerIter
// objective evaluations.
func NewNloptOptimizer(
	logger logging.Logger,
	minFunc CostFunc,
	limits []referenceframe.Limit,
	useRelTol bool,
) (*NloptOptimizer, error) {
	optimizer := &NloptOptimizer{minFunc: minFunc, logger: logger}

	optimizer.lowerBound, optimizer.upperBound = limitsToArrays(limits)
	if len(optimizer.lowerBound) == 0 || len(optimizer.upperBound) == 0 {
		return nil, errBadBounds
	}

	optimizer.jump = make([]float64, len(limits))
	for idx := range optimizer.jump {
		optimizer.jump[idx] = defaultJump
	}

	var err error
	optimizer.opt, err = nlopt.NewNLopt(NloptAlg, uint(len(optimizer.lowerBound)))
	if err != nil {
		return nil, errors.Wrap(err, "nlopt creation error")
	}

	err = multierr.Combine(
		optimizer.opt.SetFtolAbs(defaultGoalThreshold),
		optimizer.opt.SetLowerBounds(optimizer.lowerBound),
		optimizer.opt.SetStopVal(defaultGoalThreshold),
		optimizer.opt.SetUpperBounds(optimizer.upperBound),
		optimizer.opt.SetXtolAbs1(defaultGoalThreshold),
		optimizer.opt.SetMinObjective(optimizer.objective),
		optimizer.opt.SetMaxEval(nloptStepsPerIter),
	)
	if err == nil && useRelTol {
		err = multierr.Combine(
			optimizer.opt.SetFtolRel(defaultGoalThreshold),
			optimizer.opt.SetXtolRel(defaultGoalThreshold),
		)
	}
	if err != nil {
		optimizer.opt.Destroy()
		return nil, err
	}

	return optimizer, nil
}

// Optimize runs one gradient descent from seed and returns where it landed. Seeds outside the
// limits are clamped to them first, and seed itself is never modified. The returned solution is
// marked Exact when its cost is under the goal threshold; a descent that stalls above it still
// returns its best point, and it is up to the caller to decide whether that is worth keeping.
//
// ErrNloptFailure is returned when nlopt reports its generic failure. Any other error is
// unexpected.
func (optimizer *NloptOptimizer) Optimize(ctx context.Context, seed []float64) (*Solution, error) {
	if optimizer.closed {
		return nil, errors.New("nlopt optimizer is closed")
	}

	if len(seed) != len(optimizer.lowerBound) {
		return nil, fmt.Errorf("seed has %d values but the optimizer has %d limits", len(seed), len(optimizer.lowerBound))
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	clamped := make([]float64, len(seed))
	for idx, seedVal := range seed {
		clamped[idx] = min(max(seedVal, optimizer.lowerBound[idx]), optimizer.upperBound[idx])
	}

	optimizer.ctx = ctx
	defer func() { optimizer.ctx = nil }()

	configuration, cost, err := optimizer.opt.Optimize(clamped)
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
func (optimizer *NloptOptimizer) Evaluations() int {
	return optimizer.evaluations
}

// Close frees the underlying nlopt solver. It is safe to call more than once.
func (optimizer *NloptOptimizer) Close() {
	if optimizer.closed {
		return
	}

	optimizer.closed = true
	optimizer.opt.Destroy()
}

// objective is the function nlopt minimizes. The gradient is a forward finite difference that
// steps back from the upper bound rather than past it. checkVals and gradient are nlopt's memory
// and are mutated in place, with checkVals restored before returning.
func (optimizer *NloptOptimizer) objective(checkVals, gradient []float64) float64 {
	optimizer.evaluations++

	dist := optimizer.minFunc(optimizer.ctx, checkVals)
	for idx := range gradient {
		jumpVal := optimizer.jump[idx]
		orig := checkVals[idx]
		checkVals[idx] += jumpVal
		upperBound := optimizer.upperBound[idx]
		for checkVals[idx] >= upperBound {
			checkVals[idx] -= 10 * jumpVal
		}

		probeDist := optimizer.minFunc(optimizer.ctx, checkVals)
		gradient[idx] = (probeDist - dist) / (checkVals[idx] - orig)
		checkVals[idx] = orig
	}

	return dist
}
