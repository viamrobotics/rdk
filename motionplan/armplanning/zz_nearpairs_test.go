package armplanning

import (
	"os"
	"sort"
	"strings"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// Which pairs are inside the request's collision buffer at the start without overlapping?
func TestZZNearPairs(t *testing.T) {
	seen := map[string]int{}
	files := strings.Fields(os.Getenv("NEAR_REQS"))
	if len(files) == 0 {
		t.Skip()
	}
	for _, path := range files {
		f, err := os.Open(path)
		test.That(t, err, test.ShouldBeNil)
		req, _, err := RequestFromReader(f)
		f.Close()
		test.That(t, err, test.ShouldBeNil)
		buf := req.PlannerOptions.CollisionBufferMM
		all, err := referenceframe.FrameSystemGeometriesLinearInputs(req.FrameSystem, req.StartState.LinearConfiguration())
		test.That(t, err, test.ShouldBeNil)
		var geoms []spatialmath.Geometry
		for _, gif := range all {
			geoms = append(geoms, gif.Geometries()...)
		}
		if req.ObstaclesInWorldFrame != nil {
			geoms = append(geoms, req.ObstaclesInWorldFrame.Geometries()...)
		}
		for i, a := range geoms {
			for _, b := range geoms[i+1:] {
				near, _, err := a.CollidesWith(b, buf)
				if err != nil {
					near, _, err = b.CollidesWith(a, buf)
				}
				if err != nil || !near {
					continue
				}
				touch, _, err := a.CollidesWith(b, 1e-8)
				if err != nil {
					touch, _, _ = b.CollidesWith(a, 1e-8)
				}
				if touch {
					continue
				}
				la, lb := a.Label(), b.Label()
				if la > lb {
					la, lb = lb, la
				}
				if len(la) > 40 {
					la = "scan"
				}
				if len(lb) > 40 {
					lb = "scan"
				}
				seen[la+"  |  "+lb]++
			}
		}
	}
	var keys []string
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return seen[keys[i]] > seen[keys[j]] })
	t.Logf("%d requests; pairs within the buffer but not overlapping at the start (count of requests):", len(files))
	for _, k := range keys {
		t.Logf("  %3d  %s", seen[k], k)
	}
}
