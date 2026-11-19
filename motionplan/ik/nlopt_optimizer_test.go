//go:build !windows && !no_cgo

package ik

import (
	"context"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
)

func quadraticBowl(target []float64) CostFunc {
	return func(_ context.Context, inputs []float64) float64 {
		total := 0.0
		for idx, val := range inputs {
			diff := val - target[idx]
			total += diff * diff
		}

		return total
	}
}

func symmetricLimits(count int, bound float64) []referenceframe.Limit {
	limits := make([]referenceframe.Limit, count)
	for idx := range limits {
		limits[idx] = referenceframe.Limit{Min: -bound, Max: bound}
	}

	return limits
}

func TestNloptOptimizerReusedAcrossSeeds(t *testing.T) {
	target := []float64{1, -2, 0.5}
	optimizer, err := NewNloptOptimizer(logging.NewTestLogger(t), quadraticBowl(target), symmetricLimits(3, 5), true)
	test.That(t, err, test.ShouldBeNil)

	defer optimizer.Close()

	evaluationsBefore := optimizer.Evaluations()
	for _, seed := range [][]float64{{0, 0, 0}, {4, 4, 4}, {-3, 2, -4}} {
		solution, err := optimizer.Optimize(context.Background(), seed)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, solution.Exact, test.ShouldBeTrue)
		test.That(t, solution.Score, test.ShouldBeLessThan, defaultGoalThreshold)

		for idx := range target {
			test.That(t, solution.Configuration[idx], test.ShouldAlmostEqual, target[idx], 1e-2)
		}
	}
	test.That(t, optimizer.Evaluations(), test.ShouldBeGreaterThan, evaluationsBefore)
}

func TestNloptOptimizerLeavesSeedAlone(t *testing.T) {
	optimizer, err := NewNloptOptimizer(logging.NewTestLogger(t), quadraticBowl([]float64{1, 1}), symmetricLimits(2, 5), false)
	test.That(t, err, test.ShouldBeNil)

	defer optimizer.Close()

	seed := []float64{3, -3}
	_, err = optimizer.Optimize(context.Background(), seed)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, seed, test.ShouldResemble, []float64{3, -3})
}

func TestNloptOptimizerClampsSeedAndSolution(t *testing.T) {
	// The target sits beyond the upper limit, so the best reachable point is on the limit.
	limits := symmetricLimits(2, 1)
	optimizer, err := NewNloptOptimizer(logging.NewTestLogger(t), quadraticBowl([]float64{3, 0}), limits, false)
	test.That(t, err, test.ShouldBeNil)

	defer optimizer.Close()

	solution, err := optimizer.Optimize(context.Background(), []float64{50, -50})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, solution.Exact, test.ShouldBeFalse)
	test.That(t, solution.Configuration[0], test.ShouldAlmostEqual, 1, 1e-6)
	test.That(t, solution.Configuration[1], test.ShouldAlmostEqual, 0, 1e-3)
}

func TestNloptOptimizerErrors(t *testing.T) {
	logger := logging.NewTestLogger(t)

	_, err := NewNloptOptimizer(logger, quadraticBowl(nil), nil, false)
	test.That(t, err, test.ShouldBeError, errBadBounds)

	called := false
	optimizer, err := NewNloptOptimizer(logger, func(context.Context, []float64) float64 {
		called = true
		return 0
	}, symmetricLimits(2, 1), false)
	test.That(t, err, test.ShouldBeNil)

	_, err = optimizer.Optimize(context.Background(), []float64{0})
	test.That(t, err, test.ShouldNotBeNil)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = optimizer.Optimize(canceledCtx, []float64{0, 0})
	test.That(t, err, test.ShouldBeError, context.Canceled)
	test.That(t, called, test.ShouldBeFalse)

	optimizer.Close()
	optimizer.Close()
	_, err = optimizer.Optimize(context.Background(), []float64{0, 0})
	test.That(t, err, test.ShouldNotBeNil)
}
