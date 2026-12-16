package armplanning

import (
	"context"
	"math"
	"math/rand"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
)

func TestProjectOntoRelativePoses(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	req := readTwoArmRequest(t)
	pc, err := NewPlanContext(ctx, logger, req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	goal, err := req.Goals[0].ComputePoses(ctx, req.FrameSystem)
	test.That(t, err, test.ShouldBeNil)
	start := req.StartState.LinearConfiguration()
	psc, err := NewPlanSegmentContext(ctx, pc, start, goal)
	test.That(t, err, test.ShouldBeNil)
	rps := req.Constraints.RelativePoseConstraint

	rng := rand.New(rand.NewSource(1))
	base := start.GetLinearizedInputs()
	offLink, projected := 0, 0
	for range 200 {
		x := make([]float64, len(base))
		for j := range x {
			x[j] = base[j] + (rng.Float64()*2-1)*0.05
		}
		cfg, err := pc.lis.FloatsToInputs(x)
		test.That(t, err, test.ShouldBeNil)
		if rps[0].CheckAt(pc.fs, cfg) == nil {
			continue
		}
		offLink++
		out := psc.projectOntoRelativePoses(cfg, rps)
		if out == nil {
			continue
		}
		projected++
		test.That(t, rps[0].CheckAt(pc.fs, out), test.ShouldBeNil)
		moved := 0.0
		for j, v := range out.GetLinearizedInputs() {
			moved += (v - x[j]) * (v - x[j])
		}
		test.That(t, math.Sqrt(moved), test.ShouldBeLessThan, 0.5)
	}
	test.That(t, offLink, test.ShouldBeGreaterThan, 150)
	test.That(t, float64(projected)/float64(offLink), test.ShouldBeGreaterThan, 0.98)
}
