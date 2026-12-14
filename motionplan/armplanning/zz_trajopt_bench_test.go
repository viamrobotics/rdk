package armplanning

import (
	"context"
	"os"
	"sort"
	"testing"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/test"
)

func TestZZTrajOptBench(t *testing.T) {
	path := os.Getenv("TRAJOPT_REQ")
	if path == "" {
		t.Skip("TRAJOPT_REQ not set")
	}
	f, err := os.Open(path)
	test.That(t, err, test.ShouldBeNil)
	defer f.Close()
	req, _, err := RequestFromReader(f)
	test.That(t, err, test.ShouldBeNil)
	ctx := context.Background()
	logger := logging.NewLogger("bench")
	logger.SetLevel(logging.WARN)
	pm, err := newPlanManager(ctx, logger, req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	start := req.StartState.LinearConfiguration()
	goals, err := req.Goals[len(req.Goals)-1].ComputePoses(ctx, req.FrameSystem)
	test.That(t, err, test.ShouldBeNil)
	psc, err := NewPlanSegmentContext(ctx, pm.pc, start, goals)
	test.That(t, err, test.ShouldBeNil)
	to, err := newTrajOpt(ctx, logger, req, psc)
	test.That(t, err, test.ShouldBeNil)

	type cnt struct {
		label string
		n     int
	}
	var counts []cnt
	total := [2]int{}
	for _, g := range to.geoms {
		counts = append(counts, cnt{g.label, len(g.spheres)})
		total[g.side] += len(g.spheres)
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].n > counts[j].n })
	t.Logf("spheres: leader side %d, follower side %d; biggest: %v", total[0], total[1], counts[:min(8, len(counts))])

	const reps = 50
	time1 := func(name string, fn func()) {
		s := time.Now()
		for range reps {
			fn()
		}
		t.Logf("%-14s %v per call", name, (time.Since(s) / reps).Round(time.Microsecond))
	}
	w := to.worldSpheres(start, [2]bool{true, true})
	time1("worldSpheres", func() { w = to.worldSpheres(start, [2]bool{true, true}) })
	time1("gripCost", func() { to.gripCost(start) })

	time1("selfCost", func() { to.selfCost(w) })

	if to.scan != nil {
		t.Logf("field %dx%dx%d res %.1f", to.scan.nx, to.scan.ny, to.scan.nz, to.scan.res)
	}
	p := w[0].s[0].Center
	time1("field query", func() { to.scan.distance(p) })
	time1("obstacle L", func() { to.obstacleCost(w, 0) })
	time1("obstacle R", func() { to.obstacleCost(w, 1) })
	time1("waypointCost", func() { to.waypointCost(start) })
	time1("36 box dists", func() {
		for _, bx := range to.boxes {
			pointBoxDistance(p, bx)
		}
	})
}
