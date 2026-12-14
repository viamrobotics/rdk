package armplanning

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-nlopt/nlopt"
	"github.com/golang/geo/r3"
	"gonum.org/v1/gonum/num/quat"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/pointcloud"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// Prototype: plan a shared-frames pair by optimizing both arms' joints over a whole path, instead of
// searching. The optimizer's output is never trusted: it is densified, the follower is snapped onto the
// leader's grip, and every segment is checked with the planner's own CheckPath.

// pointGrid answers "how far is the nearest scan point, up to a cutoff" from hashed cells; the optimizer
// only needs distances inside its clearance margin, and the planner re-checks everything exactly.
type pointGrid struct {
	cell  float64
	cells map[[3]int32][]r3.Vector
	n     int
}

func newPointGrid(pts []r3.Vector, voxel, cell float64) *pointGrid {
	seen := map[[3]int32]bool{}
	g := &pointGrid{cell: cell, cells: map[[3]int32][]r3.Vector{}}
	for _, p := range pts {
		v := [3]int32{int32(math.Floor(p.X / voxel)), int32(math.Floor(p.Y / voxel)), int32(math.Floor(p.Z / voxel))}
		if seen[v] {
			continue
		}
		seen[v] = true
		k := g.key(p)
		g.cells[k] = append(g.cells[k], p)
		g.n++
	}
	return g
}

func (g *pointGrid) key(p r3.Vector) [3]int32 {
	return [3]int32{int32(math.Floor(p.X / g.cell)), int32(math.Floor(p.Y / g.cell)), int32(math.Floor(p.Z / g.cell))}
}

func (g *pointGrid) distance(p r3.Vector, cutoff float64) float64 {
	k := g.key(p)
	r := int32(math.Ceil(cutoff / g.cell))
	best := cutoff * cutoff
	for dx := -r; dx <= r; dx++ {
		for dy := -r; dy <= r; dy++ {
			for dz := -r; dz <= r; dz++ {
				for _, q := range g.cells[[3]int32{k[0] + dx, k[1] + dy, k[2] + dz}] {
					d := q.Sub(p)
					if d2 := d.X*d.X + d.Y*d.Y + d.Z*d.Z; d2 < best {
						best = d2
					}
				}
			}
		}
	}
	return math.Sqrt(best)
}

// distField is a Euclidean distance field over the scan (Felzenszwalb's separable transform), queried by
// trilinear interpolation so finite differences see a slope. Beyond the grid, distance is at least pad.
type distField struct {
	origin     r3.Vector
	res, pad   float64
	nx, ny, nz int
	d          []float32
}

func newDistField(pts []r3.Vector, res, pad float64) *distField {
	lo, hi := pts[0], pts[0]
	for _, p := range pts {
		lo = r3.Vector{X: math.Min(lo.X, p.X), Y: math.Min(lo.Y, p.Y), Z: math.Min(lo.Z, p.Z)}
		hi = r3.Vector{X: math.Max(hi.X, p.X), Y: math.Max(hi.Y, p.Y), Z: math.Max(hi.Z, p.Z)}
	}
	padV := r3.Vector{X: pad, Y: pad, Z: pad}
	lo, hi = lo.Sub(padV), hi.Add(padV)
	for (hi.X-lo.X)*(hi.Y-lo.Y)*(hi.Z-lo.Z)/(res*res*res) > 4e7 {
		res *= 1.25
	}
	f := &distField{origin: lo, res: res, pad: pad}
	f.nx, f.ny, f.nz = int((hi.X-lo.X)/res)+1, int((hi.Y-lo.Y)/res)+1, int((hi.Z-lo.Z)/res)+1
	const inf = 1e12
	g := make([]float64, f.nx*f.ny*f.nz)
	for i := range g {
		g[i] = inf
	}
	for _, p := range pts {
		i, j, k := int((p.X-lo.X)/res+0.5), int((p.Y-lo.Y)/res+0.5), int((p.Z-lo.Z)/res+0.5)
		g[f.idx(min(i, f.nx-1), min(j, f.ny-1), min(k, f.nz-1))] = 0
	}
	n := max(f.nx, f.ny, f.nz)
	line, out, z := make([]float64, n), make([]float64, n), make([]float64, n+1)
	v := make([]int, n)
	pass := func(count int, at func(q int) int) {
		for q := range count {
			line[q] = g[at(q)]
		}
		edt1d(line[:count], out[:count], v, z)
		for q := range count {
			g[at(q)] = out[q]
		}
	}
	for j := range f.ny {
		for k := range f.nz {
			pass(f.nx, func(q int) int { return f.idx(q, j, k) })
		}
	}
	for i := range f.nx {
		for k := range f.nz {
			pass(f.ny, func(q int) int { return f.idx(i, q, k) })
		}
	}
	for i := range f.nx {
		for j := range f.ny {
			pass(f.nz, func(q int) int { return f.idx(i, j, q) })
		}
	}
	f.d = make([]float32, len(g))
	for i, x := range g {
		f.d[i] = float32(math.Min(math.Sqrt(x)*res, pad))
	}
	return f
}

func (f *distField) idx(i, j, k int) int { return (i*f.ny+j)*f.nz + k }

// edt1d is the 1-D squared distance transform of sampled function f (Felzenszwalb & Huttenlocher).
func edt1d(f, d []float64, v []int, z []float64) {
	n := len(f)
	k := 0
	v[0], z[0], z[1] = 0, math.Inf(-1), math.Inf(1)
	for q := 1; q < n; q++ {
		s := ((f[q] + float64(q*q)) - (f[v[k]] + float64(v[k]*v[k]))) / float64(2*q-2*v[k])
		for s <= z[k] {
			k--
			s = ((f[q] + float64(q*q)) - (f[v[k]] + float64(v[k]*v[k]))) / float64(2*q-2*v[k])
		}
		k++
		v[k], z[k], z[k+1] = q, s, math.Inf(1)
	}
	k = 0
	for q := range n {
		for z[k+1] < float64(q) {
			k++
		}
		d[q] = float64((q-v[k])*(q-v[k])) + f[v[k]]
	}
}

func (f *distField) distance(p r3.Vector) float64 {
	x, y, z := (p.X-f.origin.X)/f.res, (p.Y-f.origin.Y)/f.res, (p.Z-f.origin.Z)/f.res
	if x < 0 || y < 0 || z < 0 || x >= float64(f.nx-1) || y >= float64(f.ny-1) || z >= float64(f.nz-1) {
		return f.pad
	}
	i, j, k := int(x), int(y), int(z)
	fx, fy, fz := x-float64(i), y-float64(j), z-float64(k)
	at := func(a, b, c int) float64 { return float64(f.d[f.idx(i+a, j+b, k+c)]) }
	c00 := at(0, 0, 0)*(1-fx) + at(1, 0, 0)*fx
	c10 := at(0, 1, 0)*(1-fx) + at(1, 1, 0)*fx
	c01 := at(0, 0, 1)*(1-fx) + at(1, 0, 1)*fx
	c11 := at(0, 1, 1)*(1-fx) + at(1, 1, 1)*fx
	return (c00*(1-fy)+c10*fy)*(1-fz) + (c01*(1-fy)+c11*fy)*fz
}

type obstacleBox struct {
	inv    spatialmath.Pose // world -> box frame
	half   r3.Vector
	id     string
	center r3.Vector
	radius float64 // bounding sphere
	q      quat.Number
	tr     r3.Vector
}

// localGeom is one moving geometry's sphere cover in its parent frame's coordinates; geometries attach
// at their frame's parent, so a config only needs the parent's world pose to place them.
type localGeom struct {
	label   string
	side    int // 0 leader side, 1 follower side
	parent  string
	spheres []spatialmath.SphereBound
	center  r3.Vector // enclosing sphere, local
	radius  float64
	exScan  bool
	exBox   []bool
	box     *obstacleBox     // set when the geometry is a box: distances to it are exact on its side
	boxInv  spatialmath.Pose // parent frame -> box frame
	mScan   float64          // hinge margin vs the scan; negative means "no closer than at the start"
	mBox    []float64
}

type selfPair struct {
	i, j   int
	margin float64
}

type trajOpt struct {
	logger   logging.Logger
	psc      *PlanSegmentContext
	fs       *referenceframe.FrameSystem
	sfc      motionplan.SharedFramesConstraint
	leader   referenceframe.Frame
	follower referenceframe.Frame
	arms     []string // frames whose joints are optimized, in order
	geoms    []localGeom
	scan     *distField
	boxes    []obstacleBox
	margin   float64
	// exemptions computed at the start, as the planner does
	exemptObs  map[string]map[string]bool // robot label -> obstacle id
	exemptSelf map[[2]int]bool            // leader geom index, follower geom index
	pairs      []selfPair
	evals      atomic.Int64
	pts        []r3.Vector
	start      *referenceframe.LinearInputs
	prepOnce   sync.Once
	startRobot []spatialmath.Geometry
}

func pointBoxDistance(p r3.Vector, b obstacleBox) float64 {
	q := spatialmath.TransformPoint(b.q, b.tr, p)
	dx := math.Max(math.Abs(q.X)-b.half.X, 0)
	dy := math.Max(math.Abs(q.Y)-b.half.Y, 0)
	dz := math.Max(math.Abs(q.Z)-b.half.Z, 0)
	out := math.Sqrt(dx*dx + dy*dy + dz*dz)
	if out > 0 {
		return out
	}
	return -math.Min(b.half.X-math.Abs(q.X), math.Min(b.half.Y-math.Abs(q.Y), b.half.Z-math.Abs(q.Z)))
}

func newTrajOpt(ctx context.Context, logger logging.Logger, req *PlanRequest, psc *PlanSegmentContext) (*trajOpt, error) {
	if req.Constraints == nil || len(req.Constraints.SharedFrames) != 1 {
		return nil, errors.New("trajopt needs one shared-frames constraint")
	}
	sfc := req.Constraints.SharedFrames[0]
	fs := req.FrameSystem
	leader, err := movingArm(fs, sfc.Frames[0])
	if err != nil {
		return nil, err
	}
	follower, err := movingArm(fs, sfc.Frames[1])
	if err != nil {
		return nil, err
	}
	t := &trajOpt{
		logger: logger, psc: psc, fs: fs, sfc: sfc, leader: leader, follower: follower,
		arms:       []string{leader.Name(), follower.Name()},
		margin:     req.PlannerOptions.CollisionBufferMM + 10,
		exemptObs:  map[string]map[string]bool{},
		exemptSelf: map[[2]int]bool{},
	}
	side := map[string]int{}
	for _, name := range fs.FrameNames() {
		chain, err := fs.TracebackFrame(fs.Frame(name))
		if err != nil {
			return nil, err
		}
		for _, f := range chain {
			if f.Name() == leader.Name() {
				side[name] = 0
			} else if f.Name() == follower.Name() {
				side[name] = 1
			}
		}
	}

	start := req.StartState.LinearConfiguration()
	all, err := referenceframe.FrameSystemGeometriesLinearInputs(fs, start)
	if err != nil {
		return nil, err
	}
	ftw := fs.NewFrameToWorld(start)
	defer ftw.Release()
	var staticGeoms []spatialmath.Geometry
	var startRobot []spatialmath.Geometry
	for name, gif := range all {
		sd, moving := side[name]
		if !moving {
			staticGeoms = append(staticGeoms, gif.Geometries()...)
			continue
		}
		parent, err := fs.Parent(fs.Frame(name))
		if err != nil {
			return nil, err
		}
		q, tr, err := ftw.PoseQT(parent.Name())
		if err != nil {
			return nil, err
		}
		inv := spatialmath.PoseInverse(spatialmath.NewPose(tr, &spatialmath.Quaternion{Real: q.Real, Imag: q.Imag, Jmag: q.Jmag, Kmag: q.Kmag}))
		for _, g := range gif.Geometries() {
			cover := spatialmath.SphereCover(g)
			if len(cover) == 0 {
				continue
			}
			lg := localGeom{label: g.Label(), side: sd, parent: parent.Name()}
			for _, sb := range cover {
				lg.spheres = append(lg.spheres, spatialmath.SphereBound{
					Center: spatialmath.Compose(inv, spatialmath.NewPoseFromPoint(sb.Center)).Point(), R: sb.R,
				})
			}
			lg.center, lg.radius = enclosing(lg.spheres)
			if box := g.ToProtobuf().GetBox(); box != nil {
				d := box.GetDimsMm()
				half := r3.Vector{X: d.X / 2, Y: d.Y / 2, Z: d.Z / 2}
				lg.box = &obstacleBox{half: half, radius: half.Norm()}
				lg.boxInv = spatialmath.PoseInverse(spatialmath.Compose(inv, g.Pose()))
			}
			t.geoms = append(t.geoms, lg)
			startRobot = append(startRobot, g)
		}
	}
	if req.ObstaclesInWorldFrame != nil {
		staticGeoms = append(staticGeoms, req.ObstaclesInWorldFrame.Geometries()...)
	}
	var pts []r3.Vector
	for i, g := range staticGeoms {
		if oct, ok := g.(*pointcloud.BasicOctree); ok {
			oct.Iterate(0, 0, func(p r3.Vector, _ pointcloud.Data) bool {
				pts = append(pts, p)
				return true
			})
			for gi, rg := range startRobot {
				if hit, _, err := rg.CollidesWith(g, 0); err == nil && hit {
					t.exempt(t.geoms[gi].label, "scan")
				}
			}
			continue
		}
		id := fmt.Sprintf("%s#%d", g.Label(), i)
		if box := g.ToProtobuf().GetBox(); box != nil {
			d := box.GetDimsMm()
			half := r3.Vector{X: d.X / 2, Y: d.Y / 2, Z: d.Z / 2}
			inv := spatialmath.PoseInverse(g.Pose())
			t.boxes = append(t.boxes, obstacleBox{
				inv: inv, half: half, id: id, center: g.Pose().Point(), radius: half.Norm(),
				q: inv.Orientation().Quaternion(), tr: inv.Point(),
			})
		} else {
			for _, s := range spatialmath.SphereCover(g) {
				pts = append(pts, s.Center)
			}
		}
		for gi, rg := range startRobot {
			if hit, _, err := rg.CollidesWith(g, 0); err == nil && hit {
				t.exempt(t.geoms[gi].label, id)
			}
		}
	}
	for i := range t.geoms {
		ex := t.exemptObs[t.geoms[i].label]
		t.geoms[i].exScan = ex["scan"]
		t.geoms[i].exBox = make([]bool, len(t.boxes))
		for b, bx := range t.boxes {
			t.geoms[i].exBox[b] = ex[bx.id]
		}
	}
	t.pts, t.start, t.startRobot = pts, start, startRobot
	return t, nil
}

func enclosing(spheres []spatialmath.SphereBound) (r3.Vector, float64) {
	var c r3.Vector
	for _, s := range spheres {
		c = c.Add(s.Center)
	}
	c = c.Mul(1 / float64(len(spheres)))
	r := 0.0
	for _, s := range spheres {
		r = math.Max(r, c.Distance(s.Center)+s.R)
	}
	return c, r
}

func (t *trajOpt) exempt(robotLabel, obstacleID string) {
	if t.exemptObs[robotLabel] == nil {
		t.exemptObs[robotLabel] = map[string]bool{}
	}
	t.exemptObs[robotLabel][obstacleID] = true
}

func coverDistance(a, b []spatialmath.SphereBound) float64 {
	best := math.Inf(1)
	for _, s := range a {
		for _, u := range b {
			best = math.Min(best, s.Center.Distance(u.Center)-s.R-u.R)
		}
	}
	return best
}

// worldSpheres places the sphere covers of the geometries on the requested sides; others are nil.
// placed is one robot geometry at a configuration.
type placed struct {
	s   []spatialmath.SphereBound
	enc spatialmath.SphereBound
	box obstacleBox // world -> box frame, for box geometries
}

func (t *trajOpt) worldSpheres(li *referenceframe.LinearInputs, sides [2]bool) []placed {
	ftw := t.fs.NewFrameToWorld(li)
	defer ftw.Release()
	out := make([]placed, len(t.geoms))
	for i, g := range t.geoms {
		if !sides[g.side] {
			continue
		}
		q, tr, err := ftw.PoseQT(g.parent)
		if err != nil {
			continue
		}
		ws := make([]spatialmath.SphereBound, len(g.spheres))
		for k, s := range g.spheres {
			ws[k] = spatialmath.SphereBound{Center: spatialmath.TransformPoint(q, tr, s.Center), R: s.R}
		}
		out[i] = placed{s: ws, enc: spatialmath.SphereBound{Center: spatialmath.TransformPoint(q, tr, g.center), R: g.radius}}
		if g.box != nil {
			parent := spatialmath.NewPose(tr, &spatialmath.Quaternion{Real: q.Real, Imag: q.Imag, Jmag: q.Jmag, Kmag: q.Kmag})
			wi := spatialmath.Compose(g.boxInv, spatialmath.PoseInverse(parent))
			out[i].box = obstacleBox{half: g.box.half, radius: g.box.radius, center: out[i].enc.Center, q: wi.Orientation().Quaternion(), tr: wi.Point()}
			out[i].box.center = spatialmath.Compose(parent, spatialmath.PoseInverse(g.boxInv)).Point()
		}
	}
	return out
}

// worldDistance is the distance to the nearest obstacle, or cutoff when nothing is that close.
func (t *trajOpt) worldDistance(p r3.Vector, g *localGeom, cutoff float64) float64 {
	d := cutoff
	if t.scan != nil && !g.exScan {
		d = math.Min(cutoff, t.scan.distance(p))
	}
	for b := range t.boxes {
		bx := &t.boxes[b]
		if g.exBox[b] || p.Distance(bx.center)-bx.radius > d {
			continue
		}
		d = math.Min(d, pointBoxDistance(p, *bx))
	}
	return d
}

func (t *trajOpt) obstacleCost(w []placed, side int) float64 {
	c := 0.0
	var active []int
	for i := range t.geoms {
		g := &t.geoms[i]
		if g.side != side || w[i].s == nil {
			continue
		}
		enc := w[i].enc
		useScan := t.scan != nil && !g.exScan && t.scan.distance(enc.Center)-enc.R < g.mScan
		active = active[:0]
		for b := range t.boxes {
			if !g.exBox[b] && enc.Center.Distance(t.boxes[b].center)-t.boxes[b].radius-enc.R < g.mBox[b] {
				active = append(active, b)
			}
		}
		if !useScan && len(active) == 0 {
			continue
		}
		for _, sp := range w[i].s {
			if useScan {
				if h := g.mScan - (t.scan.distance(sp.Center) - sp.R); h > 0 {
					c += h * h
				}
			}
			for _, b := range active {
				bx := &t.boxes[b]
				if sp.Center.Distance(bx.center)-bx.radius-sp.R >= g.mBox[b] {
					continue
				}
				if h := g.mBox[b] - (pointBoxDistance(sp.Center, *bx) - sp.R); h > 0 {
					c += h * h
				}
			}
		}
	}
	return c
}

// pairDistance is the smallest clearance between two placed geometries, exact on a box's side.
func pairDistance(a, b placed, aBox, bBox bool, margin float64, hinge func(d float64)) {
	if bBox && !aBox {
		a, b, aBox, bBox = b, a, bBox, aBox
	}
	if aBox {
		for _, y := range b.s {
			if y.Center.Distance(a.box.center)-a.box.radius-y.R >= margin {
				continue
			}
			hinge(pointBoxDistance(y.Center, a.box) - y.R)
		}
		return
	}
	for _, x := range a.s {
		for _, y := range b.s {
			hinge(x.Center.Distance(y.Center) - x.R - y.R)
		}
	}
}

func (t *trajOpt) selfCost(w []placed) float64 {
	c := 0.0
	for _, p := range t.pairs {
		if w[p.i].s == nil || w[p.j].s == nil {
			continue
		}
		if w[p.i].enc.Center.Distance(w[p.j].enc.Center)-w[p.i].enc.R-w[p.j].enc.R >= p.margin {
			continue
		}
		pairDistance(w[p.i], w[p.j], t.geoms[p.i].box != nil, t.geoms[p.j].box != nil, p.margin, func(d float64) {
			if h := p.margin - d; h > 0 {
				c += h * h
			}
		})
	}
	return c
}

func (t *trajOpt) gripCost(li *referenceframe.LinearInputs) float64 {
	ftw := t.fs.NewFrameToWorld(li)
	defer ftw.Release()
	qa, pa, errA := ftw.PoseQT(t.sfc.Frames[0])
	qb, pb, errB := ftw.PoseQT(t.sfc.Frames[1])
	if errA != nil || errB != nil {
		return math.Inf(1)
	}
	gapMM := pa.Distance(pb)
	dot := math.Abs(qa.Real*qb.Real + qa.Imag*qb.Imag + qa.Jmag*qb.Jmag + qa.Kmag*qb.Kmag)
	gapDeg := 2 * math.Acos(math.Min(1, dot)) * 180 / math.Pi
	return 10 * (gapMM*gapMM + 100*gapDeg*gapDeg)
}

// waypointCost is the coupling, obstacle and arm-vs-arm cost at one configuration.
func (t *trajOpt) waypointCost(li *referenceframe.LinearInputs) (float64, [3]float64) {
	t.prepareCost()
	t.evals.Add(1)
	w := t.worldSpheres(li, [2]bool{true, true})
	parts := [3]float64{t.gripCost(li), t.obstacleCost(w, 0) + t.obstacleCost(w, 1), t.selfCost(w)}
	return parts[0] + parts[1] + parts[2], parts
}

// optimize improves the joint path between fixed start and goal configurations.
func (t *trajOpt) optimize(ctx context.Context, start, goal *referenceframe.LinearInputs, n int, maxEval int) ([]*referenceframe.LinearInputs, float64, error) {
	init := []*referenceframe.LinearInputs{start.Copy()}
	for i := 1; i < n; i++ {
		li := start.Copy()
		for _, name := range t.arms {
			a, b := start.Get(name), goal.Get(name)
			v := make([]referenceframe.Input, len(a))
			for j := range a {
				v[j] = a[j] + (b[j]-a[j])*float64(i)/float64(n)
			}
			li.Put(name, v)
		}
		init = append(init, li)
	}
	return t.optimizePath(ctx, append(init, goal.Copy()), maxEval)
}

// optimizePath improves init's interior waypoints; init[0] and init[len-1] stay fixed.
func (t *trajOpt) optimizePath(ctx context.Context, init []*referenceframe.LinearInputs, maxEval int) ([]*referenceframe.LinearInputs, float64, error) {
	t.prepareCost()
	start, goal, n := init[0], init[len(init)-1], len(init)-1
	dof := 0
	leaderDoF := len(t.leader.DoF())
	var lo, hi []float64
	for _, name := range t.arms {
		for _, l := range t.fs.Frame(name).DoF() {
			dof++
			lo, hi = append(lo, l.Min), append(hi, l.Max)
		}
	}
	vec := func(li *referenceframe.LinearInputs) []float64 {
		var v []float64
		for _, name := range t.arms {
			v = append(v, li.Get(name)...)
		}
		return v
	}
	s0, sN := vec(start), vec(goal)
	toLI := func(v []float64) *referenceframe.LinearInputs {
		li := start.Copy()
		off := 0
		for _, name := range t.arms {
			k := len(t.fs.Frame(name).DoF())
			li.Put(name, append([]referenceframe.Input{}, v[off:off+k]...))
			off += k
		}
		return li
	}
	m := n - 1 // interior waypoints
	x := make([]float64, 0, m*dof)
	var xlo, xhi []float64
	for i := 1; i < n; i++ {
		x = append(x, vec(init[i])...)
		xlo, xhi = append(xlo, lo...), append(xhi, hi...)
	}
	for k := range x {
		x[k] = math.Min(math.Max(x[k], xlo[k]), xhi[k])
	}
	const wSmooth = 1e4
	const step = 1e-4
	wp := func(x []float64, i int) []float64 { // waypoint i in 0..n
		switch {
		case i == 0:
			return s0
		case i == n:
			return sN
		default:
			return x[(i-1)*dof : i*dof]
		}
	}
	objective := func(x, grad []float64) float64 {
		if ctx.Err() != nil {
			return math.Inf(1)
		}
		total := 0.0
		for i := 0; i < n; i++ {
			a, b := wp(x, i), wp(x, i+1)
			for j := range dof {
				d := b[j] - a[j]
				total += wSmooth * d * d
			}
		}
		if grad != nil {
			for k := range grad {
				grad[k] = 0
			}
			for i := 1; i < n; i++ {
				prev, cur, next := wp(x, i-1), wp(x, i), wp(x, i+1)
				for j := range dof {
					grad[(i-1)*dof+j] += wSmooth * 2 * ((cur[j] - prev[j]) - (next[j] - cur[j]))
				}
			}
		}
		costs := make([]float64, n)
		var wg sync.WaitGroup
		for i := 1; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				costs[i] = t.waypointWithGrad(x, grad, i, dof, leaderDoF, toLI)
			}()
		}
		wg.Wait()
		for _, c := range costs {
			total += c
		}
		return total
	}
	_ = step
	opt, err := nlopt.NewNLopt(nlopt.LD_LBFGS, uint(len(x)))
	if err != nil {
		return nil, 0, err
	}

	defer opt.Destroy()
	if err := opt.SetLowerBounds(xlo); err != nil {
		return nil, 0, err
	}
	if err := opt.SetUpperBounds(xhi); err != nil {
		return nil, 0, err
	}
	if err := opt.SetMinObjective(objective); err != nil {
		return nil, 0, err
	}
	if err := opt.SetMaxEval(maxEval); err != nil {
		return nil, 0, err
	}
	if err := opt.SetFtolRel(1e-6); err != nil {
		return nil, 0, err
	}
	xOpt, fOpt, err := opt.Optimize(x)
	if err != nil && xOpt == nil {
		return nil, 0, err
	}
	path := []*referenceframe.LinearInputs{start.Copy()}
	for i := 1; i < n; i++ {
		path = append(path, toLI(xOpt[(i-1)*dof:i*dof]))
	}
	path = append(path, goal.Copy())
	return path, fOpt, nil
}

// finish densifies the path, snaps the follower onto the leader's grip, and checks every segment, halving
// a segment where the planner finds the grip opened between two snapped states.
func (t *trajOpt) finish(ctx context.Context, path []*referenceframe.LinearInputs) ([]*referenceframe.LinearInputs, error) {
	f, err := newFollower(t.fs, path[0], t.sfc.Frames[1])
	if err != nil {
		return nil, err
	}
	// Exact first: a partial solution leaves the grip near the edge of its tolerance. Near a singularity
	// there may be no exact one in the window, and the partial one is what CheckPath then judges.
	solver, err := ik.CreateNloptSolver(t.logger, -1, true, true, time.Second)
	if err != nil {
		return nil, err
	}
	partial, err := ik.CreateNloptSolver(t.logger, -1, false, true, time.Second)
	if err != nil {
		return nil, err
	}
	lerp := func(from, to *referenceframe.LinearInputs, frac float64) *referenceframe.LinearInputs {
		cfg := from.Copy()
		for _, name := range t.arms {
			a, b := from.Get(name), to.Get(name)
			v := make([]referenceframe.Input, len(a))
			for j := range a {
				v[j] = a[j] + (b[j]-a[j])*frac
			}
			cfg.Put(name, v)
		}
		return cfg
	}
	var out []*referenceframe.LinearInputs
	snap := func(cfg *referenceframe.LinearInputs) error {
		target, err := t.fs.Transform(cfg, referenceframe.NewZeroPoseInFrame(t.sfc.Frames[0]), referenceframe.World)
		if err != nil {
			return err
		}
		// Seed from the optimizer's follower first, so the optimizer decides the posture; then from the last
		// accepted state.
		seeds := [][]referenceframe.Input{cfg.Get(t.follower.Name())}
		if len(out) > 0 {
			seeds = append(seeds, out[len(out)-1].Get(t.follower.Name()))
		}
		for _, seed := range seeds {
			joints, err := f.solveWithin(ctx, solver, seed, target.(*referenceframe.PoseInFrame).Pose(), followerWindowRad)
			if err == nil {
				cfg.Put(t.follower.Name(), joints)
				return nil
			}
		}
		// Crossing a singularity the exact solution can sit further from the seed than the usual window.
		if joints, err := f.solveWithin(ctx, solver, seeds[len(seeds)-1], target.(*referenceframe.PoseInFrame).Pose(), 0.35); err == nil {
			cfg.Put(t.follower.Name(), joints)
			return nil
		}
		joints, err := f.solveWithin(ctx, partial, seeds[0], target.(*referenceframe.PoseInFrame).Pose(), followerWindowRad)
		if err != nil {
			return fmt.Errorf("snapping %s: %w", t.follower.Name(), err)
		}
		cfg.Put(t.follower.Name(), joints)
		return nil
	}
	out = []*referenceframe.LinearInputs{path[0]}
	var push func(prev, next *referenceframe.LinearInputs, depth int) error
	push = func(prev, next *referenceframe.LinearInputs, depth int) error {
		jump := linfDist(prev.Get(t.follower.Name()), next.Get(t.follower.Name())) > followerWindowRad
		err := t.psc.CheckPath(ctx, prev, next, true, nil)
		if err == nil && (!jump || depth >= 8) {
			out = append(out, next)
			return nil
		}
		if err != nil && (depth >= 10 || !strings.Contains(err.Error(), "shared frames")) {
			return err
		}
		mid := lerp(prev, next, 0.5)
		if err := snap(mid); err != nil {
			return err
		}
		if err := push(prev, mid, depth+1); err != nil {
			return err
		}
		return push(mid, next, depth+1)
	}
	for k := 1; k < len(path); k++ {
		from, to := path[k-1], path[k]
		steps := max(1, int(math.Ceil(linfDist(from.Get(t.leader.Name()), to.Get(t.leader.Name()))/leaderStepRad)))
		for s := 1; s <= steps; s++ {
			cfg := lerp(from, to, float64(s)/float64(steps))
			if err := snap(cfg); err != nil {
				return nil, fmt.Errorf("segment %d step %d: %w", k, s, err)
			}
			if err := push(out[len(out)-1], cfg, 0); err != nil {
				return nil, fmt.Errorf("segment %d step %d: %w", k, s, err)
			}
		}
	}
	return out, nil
}

// taskSpaceLine starts from the straight bar line: the leader's grip moves straight from its start pose to
// goal, both arms solved by local IK from the previous waypoint. It fails where the line leaves reach.
func (t *trajOpt) taskSpaceLine(ctx context.Context, start *referenceframe.LinearInputs, goal spatialmath.Pose, n int) ([]*referenceframe.LinearInputs, error) {
	lead, err := newFollower(t.fs, start, t.sfc.Frames[0])
	if err != nil {
		return nil, err
	}
	fol, err := newFollower(t.fs, start, t.sfc.Frames[1])
	if err != nil {
		return nil, err
	}
	// Waypoints on the way only need to be near the line; the last one must reach the goal.
	partial, err := ik.CreateNloptSolver(t.logger, -1, false, true, time.Second)
	if err != nil {
		return nil, err
	}
	exact, err := ik.CreateNloptSolver(t.logger, -1, true, true, time.Second)
	if err != nil {
		return nil, err
	}
	from, err := t.fs.Transform(start, referenceframe.NewZeroPoseInFrame(t.sfc.Frames[0]), referenceframe.World)
	if err != nil {
		return nil, err
	}
	p0 := from.(*referenceframe.PoseInFrame).Pose()
	path := []*referenceframe.LinearInputs{start.Copy()}
	for i := 1; i <= n; i++ {
		target := spatialmath.Interpolate(p0, goal, float64(i)/float64(n))
		prev := path[len(path)-1]
		cfg := prev.Copy()
		for _, arm := range []struct {
			f    follower
			name string
		}{{lead, t.leader.Name()}, {fol, t.follower.Name()}} {
			q, err := arm.f.solveWithin(ctx, partial, prev.Get(arm.name), target, 0.6)
			if err != nil {
				return nil, fmt.Errorf("line waypoint %d: %s: %w", i, arm.name, err)
			}
			if i == n {
				if q, err = arm.f.solveWithin(ctx, exact, q, target, 0.1); err != nil {
					return nil, fmt.Errorf("line end: %s: %w", arm.name, err)
				}
			}
			cfg.Put(arm.name, q)
		}
		path = append(path, cfg)
	}
	return path, nil
}

// obstacleBreakdown is the obstacle hinge cost per robot geometry, for diagnosis.
func (t *trajOpt) obstacleBreakdown(li *referenceframe.LinearInputs) map[string]float64 {
	t.prepareCost()
	w := t.worldSpheres(li, [2]bool{true, true})
	out := map[string]float64{}
	for i, g := range t.geoms {
		only := make([]placed, len(w))
		only[i] = w[i]
		out[g.label] += t.obstacleCost(only, g.side)
	}
	for _, p := range t.pairs {
		only := make([]placed, len(w))
		only[p.i], only[p.j] = w[p.i], w[p.j]
		saved := t.pairs
		t.pairs = []selfPair{p}
		if c := t.selfCost(only); c > 0 {
			out[t.geoms[p.i].label+"|"+t.geoms[p.j].label] += c
		}
		t.pairs = saved
	}
	return out
}

// waypointWithGrad is waypoint i's cost; with grad it also fills that waypoint's finite-difference gradient,
// moving only the perturbed arm's spheres.
func (t *trajOpt) waypointWithGrad(x, grad []float64, i, dof, leaderDoF int, toLI func([]float64) *referenceframe.LinearInputs) float64 {
	const step = 1e-4
	q := append([]float64{}, x[(i-1)*dof:i*dof]...)
	li := toLI(q)
	t.evals.Add(1)
	w := t.worldSpheres(li, [2]bool{true, true})
	obs := [2]float64{t.obstacleCost(w, 0), t.obstacleCost(w, 1)}
	c0 := t.gripCost(li) + obs[0] + obs[1] + t.selfCost(w)
	if grad == nil {
		return c0
	}
	for j := range dof {
		sd := 0
		if j >= leaderDoF {
			sd = 1
		}
		q[j] += step
		lj := toLI(q)
		q[j] -= step
		moved := t.worldSpheres(lj, [2]bool{sd == 0, sd == 1})
		for k, g := range t.geoms {
			if g.side != sd {
				moved[k] = w[k]
			}
		}
		c1 := t.gripCost(lj) + t.obstacleCost(moved, sd) + obs[1-sd] + t.selfCost(moved)
		grad[(i-1)*dof+j] += (c1 - c0) / step
	}
	return c0
}

// nearestPostures solves each arm's goal by local IK from that arm's start joints, which finds the posture
// nearest the start whatever the multi-arm goal IK happened to return.
func (t *trajOpt) nearestPostures(ctx context.Context, start *referenceframe.LinearInputs, goals referenceframe.FrameSystemPoses) (*referenceframe.LinearInputs, error) {
	solver, err := ik.CreateNloptSolver(t.logger, -1, true, true, time.Second)
	if err != nil {
		return nil, err
	}
	out := start.Copy()
	for k, arm := range []referenceframe.Frame{t.leader, t.follower} {
		f, err := newFollower(t.fs, start, t.sfc.Frames[k])
		if err != nil {
			return nil, err
		}
		goal, ok := goals[t.sfc.Frames[k]]
		if !ok {
			goal, ok = goals[t.sfc.Frames[0]]
		}
		if !ok {
			return nil, fmt.Errorf("no goal for %s", t.sfc.Frames[k])
		}
		pose := goal.Pose()
		if goal.Parent() != referenceframe.World {
			pif, err := t.fs.Transform(start, goal, referenceframe.World)
			if err != nil {
				return nil, err
			}
			pose = pif.(*referenceframe.PoseInFrame).Pose()
		}
		joints, err := f.solveWithin(ctx, solver, start.Get(arm.Name()), pose, math.Pi)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", arm.Name(), err)
		}
		out.Put(arm.Name(), joints)
	}
	return out, nil
}

var errTrajOptNotApplicable = errors.New("trajopt applies to one shared-frames constraint, no linear constraint, one goal")

func trajOptEnabled() bool { return os.Getenv("RDK_TRAJOPT") == "1" }

// planTrajOpt plans a shared-frames move without search: the straight bar line first, then joint lines to
// the nearest goal configurations, each checked as is and optimized only if rejected. Every returned path
// passed the planner's own CheckPath.
func planTrajOpt(ctx context.Context, logger logging.Logger, request *PlanRequest) (motionplan.Plan, error) {
	c := request.Constraints
	if c == nil || len(c.SharedFrames) != 1 || len(c.LinearConstraint) > 0 || len(request.Goals) != 1 {
		return nil, errTrajOptNotApplicable
	}
	t0 := time.Now()
	pm, err := newPlanManager(ctx, logger, request, &PlanMeta{})
	if err != nil {
		return nil, err
	}
	start := request.StartState.LinearConfiguration()
	goals, err := request.Goals[0].ComputePoses(ctx, request.FrameSystem)
	if err != nil {
		return nil, err
	}
	psc, err := NewPlanSegmentContext(ctx, pm.pc, start, goals)
	if err != nil {
		return nil, err
	}
	t, err := newTrajOpt(ctx, logger, request, psc)
	if err != nil {
		return nil, err
	}
	solve := func(label string, init []*referenceframe.LinearInputs) motionplan.Plan {
		dense, err := t.finish(ctx, init)
		if err != nil {
			opt, _, optErr := t.optimizePath(ctx, init, 150)
			if optErr != nil {
				logger.Infof("trajopt %s: optimize: %v", label, optErr)
				return nil
			}
			if dense, err = t.finish(ctx, opt); err != nil {
				logger.Infof("trajopt %s: %v", label, err)
				return nil
			}
		}
		plan, err := motionplan.NewSimplePlanFromTrajectory(dense, request.FrameSystem)
		if err != nil {
			return nil
		}
		logger.Infof("trajopt: %s, %d states in %v", label, len(dense), time.Since(t0).Round(time.Millisecond))
		return plan
	}

	if goalPose, ok := goals[t.sfc.Frames[0]]; ok {
		from, err := t.fs.Transform(start, referenceframe.NewZeroPoseInFrame(t.sfc.Frames[0]), referenceframe.World)
		if err == nil {
			d := from.(*referenceframe.PoseInFrame).Pose().Point().Distance(goalPose.Pose().Point())
			if line, err := t.taskSpaceLine(ctx, start, goalPose.Pose(), max(8, min(24, int(math.Ceil(d/60))))); err == nil {
				if plan := solve("straight bar line", line); plan != nil {
					return plan, nil
				}
			}
		}
	}

	// Each arm's goal IK solutions reach the same grip pose, so any pairing of them holds the grip. The
	// multi-arm goal IK is time-bounded and returns different postures each round; one round often misses
	// the nearest posture, and planning toward a far one costs more than two more rounds.
	type goalCfg struct {
		inputs *referenceframe.LinearInputs
		dist   float64
	}
	var pool []*referenceframe.LinearInputs
	rounds := 3
	if os.Getenv("RDK_TRAJOPT_BRANCHES") != "0" {
		if bg, err := t.branchGoals(start, goals); err == nil && len(bg) > 0 {
			pool, rounds = bg, 1
		} else if err != nil {
			logger.Infof("trajopt: closed-form goal branches unavailable: %v", err)
		}
	}
	for round := range rounds {
		sols, err := getSolutions(ctx, psc, logger)
		if err != nil {
			if round == 0 {
				return nil, &trajOptGoalErr{err}
			}
			continue
		}
		for _, s := range sols {
			pool = append(pool, s.inputs)
		}
	}
	var cands []goalCfg
	seen := map[string]bool{}
	for _, a := range pool {
		for _, b := range pool {
			li := a.Copy()
			li.Put(t.follower.Name(), b.Get(t.follower.Name()))
			k := fmt.Sprintf("%.2f %.2f", li.Get(t.leader.Name()), li.Get(t.follower.Name()))
			if seen[k] {
				continue
			}
			seen[k] = true
			if psc.CheckPath(ctx, li, li, true, nil) != nil {
				continue
			}
			d := 0.0
			for _, name := range t.arms {
				d = math.Max(d, linfDist(start.Get(name), li.Get(name)))
			}
			cands = append(cands, goalCfg{li, d})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].dist < cands[j].dist })
	if len(cands) > 0 {
		logger.Infof("trajopt: %d goal pairings from %d goal configurations; nearest %.2f rad", len(cands), len(pool), cands[0].dist)
	}
	for k, g := range cands[:min(2, len(cands))] {
		n := max(8, min(40, int(math.Ceil(g.dist/jointLineStepRad()))))
		init := []*referenceframe.LinearInputs{start.Copy()}
		for i := 1; i < n; i++ {
			li := start.Copy()
			for _, name := range t.arms {
				a, b := start.Get(name), g.inputs.Get(name)
				v := make([]referenceframe.Input, len(a))
				for j := range a {
					v[j] = a[j] + (b[j]-a[j])*float64(i)/float64(n)
				}
				li.Put(name, v)
			}
			init = append(init, li)
		}
		if plan := solve(fmt.Sprintf("joint line to goal configuration %d (%.2f rad)", k+1, g.dist), append(init, g.inputs.Copy())); plan != nil {
			return plan, nil
		}
	}
	return nil, fmt.Errorf("trajopt: no valid path after %v", time.Since(t0).Round(time.Millisecond))
}

// prepareCost builds what only the optimizer needs: the scan's distance field and the clearance margins.
// Checking an initial path as is needs neither.
func (t *trajOpt) prepareCost() {
	t.prepOnce.Do(func() {
		if len(t.pts) > 0 {
			t.scan = cachedDistField(t.pts)
		}
		// Sphere covers bulge past the real geometry, so each pair's margin is capped by its cover distance at
		// the start: a pair whose covers already overlap only may not get deeper. Pairs whose real geometry
		// collides at the start are exempt, as in the planner.
		w := t.worldSpheres(t.start, [2]bool{true, true})
		capMargin := func(d float64) float64 { return math.Min(t.margin, d-2) }
		for i := range t.geoms {
			g := &t.geoms[i]
			dScan, dBox := math.Inf(1), make([]float64, len(t.boxes))
			for b := range dBox {
				dBox[b] = math.Inf(1)
			}
			for _, sp := range w[i].s {
				if t.scan != nil {
					dScan = math.Min(dScan, t.scan.distance(sp.Center)-sp.R)
				}
				for b, bx := range t.boxes {
					dBox[b] = math.Min(dBox[b], pointBoxDistance(sp.Center, bx)-sp.R)
				}
			}
			g.mScan = capMargin(dScan)
			g.mBox = make([]float64, len(t.boxes))
			for b := range t.boxes {
				g.mBox[b] = capMargin(dBox[b])
			}
		}
		for i := range t.geoms {
			for j := i + 1; j < len(t.geoms); j++ {
				a, b := t.geoms[i], t.geoms[j]
				if a.side == b.side && a.parent == b.parent {
					continue
				}
				if hit, _, err := t.startRobot[i].CollidesWith(t.startRobot[j], 0); err == nil && hit {
					continue
				}
				d0 := math.Inf(1)
				pairDistance(w[i], w[j], a.box != nil, b.box != nil, math.Inf(1), func(d float64) { d0 = math.Min(d0, d) })
				t.pairs = append(t.pairs, selfPair{i: i, j: j, margin: capMargin(d0)})
			}
		}

	})
}

var (
	distFieldMu    sync.Mutex
	distFieldCache = map[string]*distField{}
)

// cachedDistField reuses the field across requests over the same scan, which a pass plans many moves in.
func cachedDistField(pts []r3.Vector) *distField {
	key := fmt.Sprintf("%d %v %v %v", len(pts), pts[0], pts[len(pts)/2], pts[len(pts)-1])
	distFieldMu.Lock()
	defer distFieldMu.Unlock()
	if f, ok := distFieldCache[key]; ok {
		return f
	}
	f := newDistField(pts, 10, 250)
	distFieldCache[key] = f
	return f
}

// trajOptGoalErr is a goal IK failure; search would run the same goal IK, so it isn't retried.
type trajOptGoalErr struct{ err error }

func (e *trajOptGoalErr) Error() string { return e.err.Error() }
func (e *trajOptGoalErr) Unwrap() error { return e.err }

// branchGoals enumerates every closed-form IK branch of each arm at the goal (UR-layout arms only) and
// pairs them, so goal selection doesn't depend on what a time-bounded numeric IK happened to return.
func (t *trajOpt) branchGoals(start *referenceframe.LinearInputs, goals referenceframe.FrameSystemPoses) ([]*referenceframe.LinearInputs, error) {
	perArm := make([][][]referenceframe.Input, 2)
	for k, arm := range []referenceframe.Frame{t.leader, t.follower} {
		chain, err := fitURChain(arm)
		if err != nil {
			return nil, err
		}
		world := func(name string) (spatialmath.Pose, error) {
			tf, err := t.fs.Transform(start, referenceframe.NewZeroPoseInFrame(name), referenceframe.World)
			if err != nil {
				return nil, err
			}
			return tf.(*referenceframe.PoseInFrame).Pose(), nil
		}
		parent, err := t.fs.Parent(arm)
		if err != nil {
			return nil, err
		}
		parentWorld, err := world(parent.Name())
		if err != nil {
			return nil, err
		}
		endWorld, err := world(arm.Name())
		if err != nil {
			return nil, err
		}
		gripWorld, err := world(t.sfc.Frames[k])
		if err != nil {
			return nil, err
		}
		goal, ok := goals[t.sfc.Frames[k]]
		if !ok {
			goal = goals[t.sfc.Frames[0]]
		}
		if goal == nil {
			return nil, fmt.Errorf("no goal for %s", t.sfc.Frames[k])
		}
		target := spatialmath.Compose(spatialmath.PoseInverse(parentWorld),
			spatialmath.Compose(goal.Pose(), spatialmath.PoseInverse(spatialmath.PoseBetween(endWorld, gripWorld))))
		for b := range 8 {
			q, ok := chain.solveBranch(poseToMat4(target), b)
			if !ok {
				continue
			}
			if in, ok := intoLimitsNear(q, arm.DoF(), start.Get(arm.Name())); ok {
				perArm[k] = append(perArm[k], in)
			}
		}
	}
	var out []*referenceframe.LinearInputs
	for _, ql := range perArm[0] {
		for _, qf := range perArm[1] {
			li := start.Copy()
			li.Put(t.leader.Name(), ql)
			li.Put(t.follower.Name(), qf)
			out = append(out, li)
		}
	}
	return out, nil
}

func jointLineStepRad() float64 {
	if v, err := strconv.ParseFloat(os.Getenv("RDK_TRAJOPT_STEP"), 64); err == nil && v > 0 {
		return v
	}
	return 0.08 // coarser waypoints can't shape a crossing near a singularity within a 0.3° grip tolerance
}
