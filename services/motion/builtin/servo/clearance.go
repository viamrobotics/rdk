package servo

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// ArmState is one DoF frame's entry in the shared joint snapshot.
type ArmState struct {
	Q        []float64     // the frame's inputs; never mutated after publishing
	At       time.Time     // when Q was published
	TBrake   time.Duration // the publisher's committed brake time; 0 without a servo session
	SpeedMPS float64       // bound on how fast its links move, m/s; 0 means unknown
}

// World returns the current frame system and every DoF frame's latest state. It must not do I/O.
type World func() (*referenceframe.FrameSystem, map[string]ArmState)

// ClearanceConfig configures a Clearance.
type ClearanceConfig struct {
	Arm           string  // the arm's frame name
	BufferMM      float64 // base stop margin
	OtherSpeedMPS float64 // assumed link speed of DoF frames whose ArmState.SpeedMPS is 0
	World         World
}

type grouping struct {
	own    map[string]bool            // frames whose chain contains the arm
	owner  map[string]string          // every other frame: its nearest DoF ancestor, "" for static
	fixed  map[string]bool            // geometry labels whose pose does not move with their owner's inputs
	movers map[string]map[string]bool // geometry label -> the owner joints ("owner#i") that move it
}

// neighbourJoints is how many joints apart two of the arm's own links may be and still never be checked
// against each other, like planners' adjacent-link allowances.
const neighbourJoints = 2

// Clearance measures one arm's slack against itself, the other DoF frames and static geometry.
type Clearance struct {
	cfg     ClearanceConfig
	fs      *referenceframe.FrameSystem
	g       grouping
	ignored map[[2]string]bool // own pairs within the buffer at the start joints, kept across rebuilds
}

// NewClearance builds the arm's Clearance, ignoring own pairs already within the buffer at q0.
func NewClearance(cfg ClearanceConfig, q0 []float64) (*Clearance, error) {
	c := &Clearance{cfg: cfg, ignored: map[[2]string]bool{}}
	fs, states := cfg.World()
	if err := c.regroup(fs, states); err != nil {
		return nil, err
	}
	in, err := inputsFor(fs, states)
	if err != nil {
		return nil, err
	}
	in[cfg.Arm] = q0
	geoms, err := referenceframe.FrameSystemGeometriesForFrames(fs, in.ToLinearInputs(), c.g.own)
	if err != nil {
		return nil, err
	}
	all := flatten(geoms)
	for i, a := range all {
		if c.g.fixed[a.Label()] {
			continue
		}
		for j, b := range all {
			if i == j {
				continue
			}
			d, err := a.DistanceFrom(b)
			if err != nil {
				return nil, fmt.Errorf("distance %s–%s: %w", a.Label(), b.Label(), err)
			}
			if d <= cfg.BufferMM || jointsApart(c.g.movers[a.Label()], c.g.movers[b.Label()]) <= neighbourJoints {
				c.ignored[pairKey(a.Label(), b.Label())] = true
			}
		}
	}
	return c, nil
}

// Prepare snapshots the world once for a tick and returns the Check for this tick's candidates.
func (c *Clearance) Prepare(now time.Time) (Check, error) {
	fs, states := c.cfg.World()
	if fs != c.fs {
		if err := c.regroup(fs, states); err != nil {
			return nil, err
		}
	}
	in, err := inputsFor(fs, states)
	if err != nil {
		return nil, err
	}
	geoms, err := referenceframe.FrameSystemGeometriesForFrames(fs, in.ToLinearInputs(), nil)
	if err != nil {
		return nil, err
	}
	type mover struct {
		g     spatialmath.Geometry
		mmPS  float64
		extra time.Duration // the other arm's committed brake plus staleness
	}
	var static []spatialmath.Geometry
	var movers []mover
	for frame, gif := range geoms {
		for _, g := range gif.Geometries() {
			switch {
			case c.g.own[frame] && !c.g.fixed[g.Label()]:
				continue // recomputed per candidate
			case c.g.fixed[g.Label()]:
				static = append(static, g)
			default:
				st := states[c.g.owner[frame]]
				v := st.SpeedMPS
				if v == 0 {
					v = c.cfg.OtherSpeedMPS
				}
				movers = append(movers, mover{g: g, mmPS: 1000 * v, extra: st.TBrake + max(0, now.Sub(st.At))})
			}
		}
	}
	return func(q []float64, tSelf time.Duration) (float64, [2]string, error) {
		in[c.cfg.Arm] = q
		ownGeoms, err := referenceframe.FrameSystemGeometriesForFrames(fs, in.ToLinearInputs(), c.g.own)
		if err != nil {
			return 0, [2]string{}, err
		}
		var mine []spatialmath.Geometry
		for _, g := range flatten(ownGeoms) {
			if !c.g.fixed[g.Label()] {
				mine = append(mine, g)
			}
		}
		best, pair := math.Inf(1), [2]string{}
		consider := func(a, b spatialmath.Geometry, stop float64) error {
			d, err := a.DistanceFrom(b)
			if err != nil {
				return fmt.Errorf("distance %s–%s: %w", a.Label(), b.Label(), err)
			}
			if s := d - stop; s < best {
				best, pair = s, [2]string{a.Label(), b.Label()}
			}
			return nil
		}
		for i, a := range mine {
			for _, b := range mine[i+1:] {
				if !c.ignored[pairKey(a.Label(), b.Label())] {
					if err := consider(a, b, c.cfg.BufferMM); err != nil {
						return 0, [2]string{}, err
					}
				}
			}
			for _, b := range static {
				if !c.ignored[pairKey(a.Label(), b.Label())] {
					if err := consider(a, b, c.cfg.BufferMM); err != nil {
						return 0, [2]string{}, err
					}
				}
			}
			for _, m := range movers {
				if err := consider(a, m.g, c.cfg.BufferMM+m.mmPS*(tSelf+m.extra).Seconds()); err != nil {
					return 0, [2]string{}, err
				}
			}
		}
		return best, pair, nil
	}, nil
}

// regroup classifies fs's frames and geometries for the arm, using states for the perturbation test.
func (c *Clearance) regroup(fs *referenceframe.FrameSystem, states map[string]ArmState) error {
	g := grouping{own: map[string]bool{}, owner: map[string]string{}, fixed: map[string]bool{}}
	owners := map[string]string{} // every frame -> the DoF frame whose inputs move it
	for _, name := range fs.FrameNames() {
		chain, err := fs.TracebackFrame(fs.Frame(name))
		if err != nil {
			return err
		}
		if slices.ContainsFunc(chain, func(f referenceframe.Frame) bool { return f.Name() == c.cfg.Arm }) {
			g.own[name], owners[name] = true, c.cfg.Arm
			continue
		}
		owner := ""
		for _, f := range chain {
			if len(f.DoF()) > 0 {
				owner = f.Name()
				break
			}
		}
		g.owner[name], owners[name] = owner, owner
	}
	in, err := inputsFor(fs, states)
	if err != nil {
		return err
	}
	movers, err := jointMovers(fs, in, owners)
	if err != nil {
		return err
	}
	g.movers = movers
	for label, js := range movers {
		if len(js) == 0 {
			g.fixed[label] = true
		}
	}
	c.fs, c.g = fs, g
	return nil
}

// jointMovers returns, for every geometry label, the owner joints whose nudge moves it ("owner#i"). An empty
// set means the geometry is fixed; geometries with no owner are fixed.
func jointMovers(
	fs *referenceframe.FrameSystem, in referenceframe.FrameSystemInputs, owners map[string]string,
) (map[string]map[string]bool, error) {
	base, err := referenceframe.FrameSystemGeometriesForFrames(fs, in.ToLinearInputs(), nil)
	if err != nil {
		return nil, err
	}
	basePose := map[string]spatialmath.Pose{}
	for _, g := range flatten(base) {
		basePose[g.Label()] = g.Pose()
	}
	byOwner := map[string]map[string]bool{}
	for f, o := range owners {
		if o == "" {
			continue
		}
		if byOwner[o] == nil {
			byOwner[o] = map[string]bool{}
		}
		byOwner[o][f] = true
	}
	movers := map[string]map[string]bool{}
	for label := range basePose {
		movers[label] = map[string]bool{}
	}
	for owner, frames := range byOwner {
		dof := fs.Frame(owner).DoF()
		for i := range dof {
			nudged := maps.Clone(in)
			q := slices.Clone(in[owner])
			d := 1e-3
			if q[i]+d > dof[i].Max { // stay in range
				d = -d
			}
			q[i] += d
			nudged[owner] = q
			geoms, err := referenceframe.FrameSystemGeometriesForFrames(fs, nudged.ToLinearInputs(), frames)
			if err != nil {
				return nil, err
			}
			for _, g := range flatten(geoms) {
				if !spatialmath.PoseAlmostEqual(g.Pose(), basePose[g.Label()]) {
					movers[g.Label()][fmt.Sprintf("%s#%d", owner, i)] = true
				}
			}
		}
	}
	return movers, nil
}

// jointsApart is how many joints move one geometry but not the other: for links of one serial chain, the
// number of joints between them.
func jointsApart(a, b map[string]bool) int {
	n := 0
	for j := range a {
		if !b[j] {
			n++
		}
	}
	for j := range b {
		if !a[j] {
			n++
		}
	}
	return n
}

// inputsFor builds frame-system inputs from the snapshot; every DoF frame must have a state.
func inputsFor(fs *referenceframe.FrameSystem, states map[string]ArmState) (referenceframe.FrameSystemInputs, error) {
	in := referenceframe.FrameSystemInputs{}
	var missing []string
	for _, name := range fs.FrameNames() {
		n := len(fs.Frame(name).DoF())
		if n == 0 {
			continue
		}
		q := states[name].Q
		if len(q) != n {
			missing = append(missing, name)
			continue
		}
		in[name] = q
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("no joint positions for %v", missing)
	}
	return in, nil
}

func flatten(m map[string]*referenceframe.GeometriesInFrame) []spatialmath.Geometry {
	var out []spatialmath.Geometry
	for _, gif := range m {
		out = append(out, gif.Geometries()...)
	}
	return out
}

func pairKey(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

// Check returns the minimum slack (mm; negative inside the margin) of the arm at q, given its own brake
// time tSelf, and the geometry pair that set it. A Check is not safe for concurrent use.
type Check func(q []float64, tSelf time.Duration) (slackMM float64, pair [2]string, err error)
