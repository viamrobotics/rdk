package armplanning

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// Does a failed forward work line plan if it starts in the posture a backward line used at the same spot?
func TestZZPosture(t *testing.T) {
	path := os.Getenv("POSTURE_REQ")
	if path == "" {
		t.Skip()
	}
	f, err := os.Open(path)
	test.That(t, err, test.ShouldBeNil)
	defer f.Close()
	req, _, err := RequestFromReader(f)
	test.That(t, err, test.ShouldBeNil)
	ctx := context.Background()
	logger := logging.NewLogger("posture")
	logger.SetLevel(logging.WARN)
	raw, err := os.ReadFile(os.Getenv("POSTURE_TRAJ"))
	test.That(t, err, test.ShouldBeNil)
	var traj []struct {
		ID int       `json:"id"`
		L  []float64 `json:"l"`
	}
	var traj2 []struct {
		R []float64 `json:"r"`
	}
	test.That(t, json.Unmarshal(raw, &traj), test.ShouldBeNil)
	test.That(t, json.Unmarshal(raw, &traj2), test.ShouldBeNil)

	fs := req.FrameSystem
	start := req.StartState.LinearConfiguration()
	goals, err := req.Goals[0].ComputePoses(ctx, fs)
	test.That(t, err, test.ShouldBeNil)
	var frame string
	var goal spatialmath.Pose
	for k, v := range goals {
		if frame == "" || k < frame {
			frame, goal = k, v.Pose()
		}
	}
	deg := func(v []float64) []int {
		o := make([]int, len(v))
		for i, x := range v {
			o[i] = int(math.Round(x * 180 / math.Pi))
		}
		return o
	}
	pose := func(li *referenceframe.LinearInputs) spatialmath.Pose {
		tf, err := fs.Transform(li, referenceframe.NewZeroPoseInFrame(frame), referenceframe.World)
		test.That(t, err, test.ShouldBeNil)
		return tf.(*referenceframe.PoseInFrame).Pose()
	}
	sp := pose(start)
	t.Logf("request: %d goals; goal frame %s; start grip (%.0f, %.0f, %.0f), first goal (%.0f, %.0f, %.0f)",
		len(req.Goals), frame, sp.Point().X, sp.Point().Y, sp.Point().Z, goal.Point().X, goal.Point().Y, goal.Point().Z)
	t.Logf("request start posture: arm-left %v arm-right %v", deg(start.Get("arm-left")), deg(start.Get("arm-right")))

	pm, err := newPlanManager(ctx, logger, req, &PlanMeta{})
	test.That(t, err, test.ShouldBeNil)
	psc, err := NewPlanSegmentContext(ctx, pm.pc, start, goals)
	test.That(t, err, test.ShouldBeNil)
	check := func(li *referenceframe.LinearInputs) error {
		_, err := psc.Checker.CheckStateFSConstraints(ctx, &motionplan.StateFS{FS: fs, Configuration: li})
		return err
	}
	t.Logf("request start state check: %v", check(start))
	best, bestD, bestID := -1, math.Inf(1), 0
	shown := 0
	for i, c := range traj {
		li := start.Copy()
		li.Put("arm-left", c.L)
		li.Put("arm-right", traj2[i].R)
		p := pose(li)
		d := p.Point().Distance(goal.Point())
		if d < 6 && shown < 6 {
			shown++
			t.Logf("plan %d config with grip %.1f mm from the first goal: arm-left %v arm-right %v; joint dist from request start %.2f rad; check: %v",
				c.ID, d, deg(c.L), deg(traj2[i].R), linfDist(c.L, start.Get("arm-left")), check(li))
		}
		if d < bestD {
			best, bestD, bestID = i, d, c.ID
		}
	}
	alt := start.Copy()
	alt.Put("arm-left", traj[best].L)
	alt.Put("arm-right", traj2[best].R)
	_ = bestID
	run := func(label string, from *referenceframe.LinearInputs) {
		r := *req
		r.StartState = NewPlanState(nil, from.ToFrameSystemInputs())
		plan, _, err := PlanMotion(ctx, logger, &r)
		n := 0
		if plan != nil {
			n = len(plan.Trajectory())
			last := plan.Trajectory()[n-1]
			li := start.Copy()
			li.Put("arm-left", last["arm-left"])
			li.Put("arm-right", last["arm-right"])
			e := pose(li)
			t.Logf("%s: %d trajectory steps, ends at grip (%.0f, %.0f, %.0f); err: %v", label, n, e.Point().X, e.Point().Y, e.Point().Z, err)
			return
		}
		t.Logf("%s: no plan; err: %v", label, err)
	}
	run("request posture", start)
	run("other posture", alt)
}
