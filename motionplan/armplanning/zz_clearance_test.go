package armplanning

import (
	"encoding/json"
	"math"
	"os"
	"sort"
	"strings"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
)

// How close do planned work configurations come to a static obstacle frame?
func TestZZClearance(t *testing.T) {
	path := os.Getenv("POSTURE_REQ")
	if path == "" {
		t.Skip()
	}
	f, err := os.Open(path)
	test.That(t, err, test.ShouldBeNil)
	defer f.Close()
	req, _, err := RequestFromReader(f)
	test.That(t, err, test.ShouldBeNil)
	raw, err := os.ReadFile(os.Getenv("POSTURE_TRAJ"))
	test.That(t, err, test.ShouldBeNil)
	var traj []struct {
		ID int       `json:"id"`
		St string    `json:"st"`
		Lt string    `json:"lt"`
		L  []float64 `json:"l"`
		R  []float64 `json:"r"`
	}
	test.That(t, json.Unmarshal(raw, &traj), test.ShouldBeNil)
	fs := req.FrameSystem
	start := req.StartState.LinearConfiguration()
	obstacle := os.Getenv("CLEAR_OBSTACLE")
	type rec struct {
		d      float64
		id     int
		st, lt string
		link   string
		gx, gz float64
	}
	var recs []rec
	for _, c := range traj {
		li := start.Copy()
		li.Put("arm-left", c.L)
		li.Put("arm-right", c.R)
		all, err := referenceframe.FrameSystemGeometriesLinearInputs(fs, li)
		test.That(t, err, test.ShouldBeNil)
		obs := all[obstacle].Geometries()[0]
		best, link := math.Inf(1), ""
		for name, gif := range all {
			if !strings.HasPrefix(name, "arm-") {
				continue
			}
			for _, g := range gif.Geometries() {
				d := 100.0
				for _, buf := range []float64{0, 2, 5, 10, 20, 50} {
					if hit, _, err := g.CollidesWith(obs, buf); err == nil && hit {
						d = buf
						break
					}
				}
				if d < best {
					best, link = d, g.Label()
				}
			}
		}
		tf, _ := fs.Transform(li, referenceframe.NewZeroPoseInFrame("compliance_origin"), referenceframe.World)
		p := tf.(*referenceframe.PoseInFrame).Pose().Point()
		recs = append(recs, rec{best, c.ID, c.St, c.Lt, link, p.X, p.Z})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].d < recs[j].d })
	for _, r := range recs[:4] {
		t.Logf("%.1f mm: %s vs %s, plan %d (%s, %s), grip x=%.0f z=%.0f", r.d, r.link, obstacle, r.id, r.lt, r.st, r.gx, r.gz)
	}
	for _, grp := range []string{"Executed", "Planned"} {
		counts := map[float64]int{}
		n := 0
		for _, r := range recs {
			if r.st == grp {
				counts[r.d]++
				n++
			}
		}
		t.Logf("%s work configs (n=%d): smallest buffer at which an arm link touches %s: 0mm=%d 2mm=%d 5mm=%d 10mm=%d 20mm=%d 50mm=%d never(<=50)=%d",
			grp, n, obstacle, counts[0], counts[2], counts[5], counts[10], counts[20], counts[50], counts[100])
	}
}
