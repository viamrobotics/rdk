//go:build no_cgo

package ik

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
)

// CreateNloptSolver is not supported on no_cgo builds.
func CreateNloptSolver(
	logger logging.Logger,
	iter int,
	exact, useRelTol bool,
	maxTime time.Duration,
) (*NloptIK, error) {
	return nil, errors.New("nlopt is not supported on this build")
}

// NloptIK mimics the type in the cgo compiled code.
type NloptIK struct{}

// Solve refuses to solve problems without cgo.
func (ik *NloptIK) Solve(ctx context.Context,
	solutionChan chan<- *Solution,
	totalAttempts *atomic.Int32,
	seeds [][]float64,
	limits [][]referenceframe.Limit,
	minFunc CostFunc,
	rseed int,
) (int, []SeedSolveMetaData, error) {
	return 0, nil, errors.New("Cannot solve without cgo")
}

// SolveOnce refuses to solve problems without cgo.
func (ik *NloptIK) SolveOnce(ctx context.Context, minFunc CostFunc,
	seed []float64, limits []referenceframe.Limit,
) ([]float64, error) {
	return nil, errors.New("Cannot solve without cgo")
}

// DoF returns nil. The solver isn't real.
func (ik *NloptIK) DoF() []referenceframe.Limit {
	return []referenceframe.Limit{}
}

// ErrNloptFailure mimics the error in the cgo compiled code.
var ErrNloptFailure = errors.New("nlopt: FAILURE")

// NloptOptimizer mimics the type in the cgo compiled code.
type NloptOptimizer struct{}

// NewNloptOptimizer is not supported on no_cgo builds.
func NewNloptOptimizer(
	logger logging.Logger,
	minFunc CostFunc,
	limits []referenceframe.Limit,
	useRelTol bool,
) (*NloptOptimizer, error) {
	return nil, errors.New("nlopt is not supported on this build")
}

// Optimize refuses to solve problems without cgo.
func (optimizer *NloptOptimizer) Optimize(ctx context.Context, seed []float64) (*Solution, error) {
	return nil, errors.New("Cannot solve without cgo")
}

// Evaluations returns zero. The optimizer isn't real.
func (optimizer *NloptOptimizer) Evaluations() int {
	return 0
}

// Close does nothing. The optimizer isn't real.
func (optimizer *NloptOptimizer) Close() {}
