package armplanning

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/test"
)

func TestZZTrajOpt(t *testing.T) {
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
	logger := logging.NewLogger("trajopt")
	logger.SetLevel(logging.WARN)

	t0 := time.Now()
	pm, err := newPlanManager(ctx, logger, req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	start := req.StartState.LinearConfiguration()
	goals, err := req.Goals[len(req.Goals)-1].ComputePoses(ctx, req.FrameSystem)
	test.That(t, err, test.ShouldBeNil)
	psc, err := NewPlanSegmentContext(ctx, pm.pc, start, goals)
	test.That(t, err, test.ShouldBeNil)
	sols, err := getSolutions(ctx, psc, logger)
	if err != nil {
		t.Logf("goal IK: %v", err)
		return
	}
	rounds := 1
	if v := os.Getenv("TRAJOPT_GOAL_ROUNDS"); v != "" {
		rounds, _ = strconv.Atoi(v)
	}
	for r := 1; r < rounds; r++ {
		more, err := getSolutions(ctx, psc, logger)
		if err != nil {
			continue
		}
		for _, m := range more {
			dup := false
			for _, have := range sols {
				if linfDist(m.inputs.Get("arm-left"), have.inputs.Get("arm-left")) < 0.05 && linfDist(m.inputs.Get("arm-right"), have.inputs.Get("arm-right")) < 0.05 {
					dup = true
					break
				}
			}
			if !dup {
				sols = append(sols, m)
			}
		}
	}
	sort.Slice(sols, func(i, j int) bool { return sols[i].cost < sols[j].cost })
	t.Logf("setup + goal IK: %d valid goal configurations in %v", len(sols), time.Since(t0).Round(time.Millisecond))
	for k, sol := range sols {
		d := 0.0
		for _, name := range []string{"arm-left", "arm-right"} {
			d = math.Max(d, linfDist(start.Get(name), sol.inputs.Get(name)))
		}
		l, r := sol.inputs.Get("arm-left"), sol.inputs.Get("arm-right")
		dg := func(v []referenceframe.Input) []int {
			o := make([]int, len(v))
			for i, x := range v {
				o[i] = int(math.Round(x * 180 / math.Pi))
			}
			return o
		}
		t.Logf("  goal config %d: cost %.2f, max joint move %.2f rad, arm-left %v arm-right %v", k+1, sol.cost, d, dg(l), dg(r))
	}

	to, err := newTrajOpt(ctx, logger, req, psc)
	test.That(t, err, test.ShouldBeNil)
	nb := 0
	for _, g := range to.geoms {
		if g.box != nil {
			nb++
		}
	}
	t.Logf("obstacles: %d boxes, scan field %v; margin %.0f mm; %d robot pairs watched; %d robot box geometries",
		len(to.boxes), to.scan != nil, to.margin, len(to.pairs), nb)

	report := func(label string, init []*referenceframe.LinearInputs, tStart time.Time) bool {
		var err error
		c0, parts0 := 0.0, [3]float64{}
		for _, li := range init[1 : len(init)-1] {
			c, p := to.waypointCost(li)
			c0 += c
			for k := range p {
				parts0[k] += p[k]
			}
		}
		worst := map[string]float64{}
		for _, li := range init[1 : len(init)-1] {
			for k, v := range to.obstacleBreakdown(li) {
				worst[k] += v
			}
		}
		t.Logf("%s: init obstacle cost by geometry: %v", label, topN(worst, 6))
		tRaw := time.Now()
		if dense, err := to.finish(ctx, init); err == nil {
			describePath(t, to, dense)
			t.Logf("%s: VALID as initialized, no optimization: %d states, checked in %v; %v since setup began",
				label, len(dense), time.Since(tRaw).Round(time.Millisecond), time.Since(t0).Round(time.Millisecond))
			return true
		} else {
			t.Logf("%s: as initialized, rejected in %v: %v", label, time.Since(tRaw).Round(time.Millisecond), err)
		}
		maxEval := 150
		if v := os.Getenv("TRAJOPT_MAXEVAL"); v != "" {
			maxEval, _ = strconv.Atoi(v)
		}
		to.evals.Store(0)
		tOpt := time.Now()
		pathOpt, fOpt := init, 0.0
		if maxEval > 0 {
			pathOpt, fOpt, err = to.optimizePath(ctx, init, maxEval)
		}
		if err != nil {
			t.Logf("%s: optimize: %v", label, err)
			return false
		}
		optTime := time.Since(tOpt)
		cF, partsF := 0.0, [3]float64{}
		for _, li := range pathOpt[1 : len(pathOpt)-1] {
			c, p := to.waypointCost(li)
			cF += c
			for k := range p {
				partsF[k] += p[k]
			}
		}
		tFin := time.Now()
		dense, ferr := to.finish(ctx, pathOpt)
		t.Logf("%s (%d waypoints): init cost %.0f [grip %.0f, obstacles %.0f, self %.0f] -> %.0f [grip %.0f, obstacles %.0f, self %.0f] in %v (%d waypoint evals)",
			label, len(init)-1, c0, parts0[0], parts0[1], parts0[2], cF, partsF[0], partsF[1], partsF[2], optTime.Round(time.Millisecond), to.evals.Load())
		_ = fOpt
		if ferr != nil {
			t.Logf("%s: REJECTED by the planner's checks (%v): %v", label, time.Since(tFin).Round(time.Millisecond), ferr)
			return false
		}
		describePath(t, to, dense)
		t.Logf("%s: VALID, %d states, checked in %v; %v since this attempt started, %v since setup began",
			label, len(dense), time.Since(tFin).Round(time.Millisecond), time.Since(tStart).Round(time.Millisecond), time.Since(t0).Round(time.Millisecond))
		return true
	}

	if os.Getenv("TRAJOPT_INIT") != "joint" {
		tl := time.Now()
		goalPose := goals[to.sfc.Frames[0]].Pose()
		from, err := req.FrameSystem.Transform(start, referenceframe.NewZeroPoseInFrame(to.sfc.Frames[0]), referenceframe.World)
		test.That(t, err, test.ShouldBeNil)
		d := from.(*referenceframe.PoseInFrame).Pose().Point().Distance(goalPose.Point())
		n := max(8, min(24, int(math.Ceil(d/60))))
		line, err := to.taskSpaceLine(ctx, start, goalPose, n)
		if err != nil {
			t.Logf("task-space line init: %v", err)
		} else if report("task-space line", line, tl) {
			return
		}
	}

	// Each arm's IK solutions reach the same grip pose, so any pairing of them holds the grip; only collisions
	// can rule a pairing out. Cross them and rank by joint distance from the start.
	type goalCfg struct {
		inputs *referenceframe.LinearInputs
		dist   float64
	}
	var goalsX []goalCfg
	seen := map[string]bool{}
	pool := []*referenceframe.LinearInputs{}
	for _, sol := range sols {
		pool = append(pool, sol.inputs)
	}
	if os.Getenv("TRAJOPT_BRANCHES") == "1" {
		bg, err := to.branchGoals(start, goals)
		test.That(t, err, test.ShouldBeNil)
		pool = bg
	}
	if os.Getenv("TRAJOPT_CROSS") != "0" {
		for _, ai := range pool {
			for _, bi := range pool {
				a, b := struct{ inputs *referenceframe.LinearInputs }{ai}, struct{ inputs *referenceframe.LinearInputs }{bi}
				li := a.inputs.Copy()
				li.Put(to.follower.Name(), b.inputs.Get(to.follower.Name()))
				key := fmt.Sprint(li.Get(to.leader.Name()), li.Get(to.follower.Name()))
				if seen[key] {
					continue
				}
				seen[key] = true
				if err := psc.CheckPath(ctx, li, li, true, nil); err != nil {
					continue
				}
				d := 0.0
				for _, name := range to.arms {
					d = math.Max(d, linfDist(start.Get(name), li.Get(name)))
				}
				goalsX = append(goalsX, goalCfg{li, d})
			}
		}
	} else {
		for _, sol := range sols {
			d := 0.0
			for _, name := range to.arms {
				d = math.Max(d, linfDist(start.Get(name), sol.inputs.Get(name)))
			}
			goalsX = append(goalsX, goalCfg{sol.inputs, d})
		}
	}
	sort.SliceStable(goalsX, func(i, j int) bool { return goalsX[i].dist < goalsX[j].dist })
	t.Logf("%d valid goal pairings after crossing per-arm solutions; nearest max joint move %.2f rad", len(goalsX), goalsX[0].dist)
	tried := 0
	for _, goal := range goalsX {
		if tried == 2 {
			break
		}
		tried++
		dist := 0.0
		for _, name := range to.arms {
			dist = math.Max(dist, linfDist(start.Get(name), goal.inputs.Get(name)))
		}
		n := max(8, min(24, int(math.Ceil(dist/0.15))))
		init := []*referenceframe.LinearInputs{start.Copy()}
		for i := 1; i < n; i++ {
			li := start.Copy()
			for _, name := range to.arms {
				a, b := start.Get(name), goal.inputs.Get(name)
				v := make([]float64, len(a))
				for j := range a {
					v[j] = a[j] + (b[j]-a[j])*float64(i)/float64(n)
				}
				li.Put(name, v)
			}
			init = append(init, li)
		}
		init = append(init, goal.inputs.Copy())
		if report(fmt.Sprintf("goal %d joint line (max joint move %.2f rad)", tried, dist), init, time.Now()) {
			return
		}
	}
	t.Logf("no valid path from %d goal configurations; total %v", tried, time.Since(t0).Round(time.Millisecond))
}

func topN(m map[string]float64, n int) string {
	type kv struct {
		k string
		v float64
	}
	var all []kv
	for k, v := range m {
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v })
	out := ""
	for i, e := range all {
		if i == n {
			break
		}
		out += fmt.Sprintf("%s=%.0f ", e.k, e.v)
	}
	return out
}

func describePath(t *testing.T, to *trajOpt, path []*referenceframe.LinearInputs) {
	deg := func(v []referenceframe.Input) []int {
		out := make([]int, len(v))
		for i, x := range v {
			out[i] = int(math.Round(x * 180 / math.Pi))
		}
		return out
	}
	for _, name := range to.arms {
		maxStep, travel := 0.0, make([]float64, len(path[0].Get(name)))
		for k := 1; k < len(path); k++ {
			a, b := path[k-1].Get(name), path[k].Get(name)
			for j := range a {
				d := math.Abs(b[j] - a[j])
				maxStep = math.Max(maxStep, d)
				travel[j] += d
			}
		}
		t.Logf("  %s: %v -> %v deg; biggest step %.1f deg; travel per joint %v deg",
			name, deg(path[0].Get(name)), deg(path[len(path)-1].Get(name)), maxStep*180/math.Pi, deg(travel))
	}
	if p := os.Getenv("TRAJOPT_OUT"); p != "" {
		var rows [][]float64
		for _, li := range path {
			var row []float64
			for _, name := range to.arms {
				row = append(row, li.Get(name)...)
			}
			rows = append(rows, row)
		}
		b, _ := json.Marshal(map[string]any{"arms": to.arms, "path": rows})
		_ = os.WriteFile(p, b, 0o644)
	}
}
