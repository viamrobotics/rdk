package armplanning

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

const (
	// leaderStepRad bounds the leader's largest joint move between steps; each step re-solves the
	// followers from where they were, so small steps keep them on one IK branch.
	leaderStepRad = 0.01
	// followerWindowRad bounds how far a follower joint may move in one step.
	followerWindowRad = 0.1
	// leaderExtendRad bounds one extension of the route search's trees.
	leaderExtendRad = 0.25
	// connectFollowerRad: the trees only join where their followers are on the same branch.
	connectFollowerRad = 0.05
	// leaderGoalBias is how often the route search aims at the other tree's roots.
	leaderGoalBias = 0.1
	// searchShare is the part of the remaining plan time the route search may use; cBiRRT gets the rest.
	searchShare = 0.6
	// defaultSearchBudget applies when the plan has no deadline.
	defaultSearchBudget = 20 * time.Second
	shortcutTries       = 60
	// goalPostureTol bounds how far a requested leader goal posture may put the leader's frame from
	// the goal before it is ignored.
	goalPostureTolMM  = 1.0
	goalPostureTolDeg = 0.5
)

// follower is an arm moved so its frame keeps its relative pose to the leader's frame.
type follower struct {
	arm   referenceframe.Frame
	frame string
	// base is the arm's origin in world and tool its frame relative to the arm's end; both are fixed
	// while only the arm's own joints move.
	base, tool spatialmath.Pose
}

// leaderFollower plans the arms of one relative-pose constraint by moving frame A's arm, the leader,
// and re-solving frame B's arm at each small step so its frame keeps its offset from the leader's.
// The leader moves freely, so moves cBiRRT struggles to find under the constraint, such as folding
// both arms over their bases, come out of a search over the leader's joints alone.
type leaderFollower struct {
	pm          *planManager
	psc         *PlanSegmentContext
	logger      logging.Logger
	solver      *ik.NloptIK
	leader      referenceframe.Frame
	leaderFrame string
	// offset is the follower frame's pose in the leader's frame; nil when the frames coincide.
	offset    spatialmath.Pose
	followers []follower
}

// lfNode is a state in the route search; edge holds the tracked states from its parent, ending at it.
type lfNode struct {
	cfg    *referenceframe.LinearInputs
	parent *lfNode
	edge   []*referenceframe.LinearInputs
}

// planLeaderFollower tries, in order: the leader straight to each goal state, then a search over the
// leader's joints, shortcutting what it finds. Goal states are the goal's IK solutions plus any
// requested leader goal postures. Returns nil when it finds no path.
func (pm *planManager) planLeaderFollower(
	ctx context.Context,
	psc *PlanSegmentContext,
	goals []*node,
	logger logging.Logger,
) []*referenceframe.LinearInputs {
	lf, err := pm.newLeaderFollower(psc, logger)
	if err != nil {
		logger.Debugf("not used: %v", err)
		return nil
	}
	ends := lf.goalStates(ctx, goals)
	if len(ends) == 0 {
		logger.Debugf("no usable goal states")
		return nil
	}
	for i, end := range ends {
		path, err := lf.track(ctx, psc.start, end.Get(lf.leader.Name()))
		if err == nil {
			logger.Debugf("straight to goal state %d: %d steps", i, len(path))
			return path
		}
		if ctx.Err() != nil {
			return nil
		}
		logger.Debugf("straight to goal state %d: %v", i, err)
	}
	start := time.Now()
	path := lf.search(ctx, ends)
	if path == nil {
		logger.Debugf("route search found nothing in %v", time.Since(start))
		return nil
	}
	logger.Debugf("route search found %d steps in %v", len(path), time.Since(start))
	path = lf.shortcut(ctx, path)
	logger.Debugf("shortcut to %d steps", len(path))
	return path
}

func (pm *planManager) newLeaderFollower(psc *PlanSegmentContext, logger logging.Logger) (*leaderFollower, error) {
	rps := pm.request.Constraints.RelativePoses
	if len(rps) != 1 {
		return nil, fmt.Errorf("needs exactly one relative-pose constraint, got %d", len(rps))
	}
	rp := rps[0]
	if rp.Offset == nil {
		return nil, errors.New("relative-pose constraint reached the planner unresolved")
	}
	fs := pm.pc.fs
	leader, err := movingArm(fs, rp.FrameA)
	if err != nil {
		return nil, fmt.Errorf("leader: %w", err)
	}
	lf := &leaderFollower{pm: pm, psc: psc, logger: logger, leader: leader, leaderFrame: rp.FrameA}
	if !rp.IsZeroOffset() {
		lf.offset = rp.Offset
	}
	f, err := newFollower(fs, psc.start, rp.FrameB)
	if err != nil {
		return nil, fmt.Errorf("follower %q: %w", rp.FrameB, err)
	}
	if f.arm.Name() == leader.Name() {
		return nil, fmt.Errorf("%q moves with the leader", rp.FrameB)
	}
	lf.followers = append(lf.followers, f)
	if lf.solver, err = ik.CreateNloptSolver(logger, -1, false, true, time.Second); err != nil {
		return nil, err
	}
	return lf, nil
}

// goalStates returns the requested leader goal postures that reach the goal, then the goal's IK
// solutions, cheapest first.
func (lf *leaderFollower) goalStates(ctx context.Context, goals []*node) []*referenceframe.LinearInputs {
	var ends []*referenceframe.LinearInputs
	for i, posture := range lf.pm.request.PlannerOptions.LeaderGoalPostures {
		end, err := lf.postureState(ctx, posture)
		if err != nil {
			lf.logger.Debugf("leader goal posture %d: %v", i, err)
			continue
		}
		ends = append(ends, end)
	}
	goals = slices.Clone(goals)
	slices.SortFunc(goals, func(a, b *node) int { return cmp.Compare(a.cost, b.cost) })
	for _, g := range goals {
		ends = append(ends, g.inputs)
	}
	return ends
}

// postureState puts the leader at posture and solves the followers there.
func (lf *leaderFollower) postureState(ctx context.Context, posture []float64) (*referenceframe.LinearInputs, error) {
	if len(posture) != len(lf.leader.DoF()) {
		return nil, fmt.Errorf("has %d joints, %q has %d", len(posture), lf.leader.Name(), len(lf.leader.DoF()))
	}
	cfg := lf.psc.start.Copy()
	cfg.Put(lf.leader.Name(), posture)
	target, err := lf.leaderPose(cfg)
	if err != nil {
		return nil, err
	}
	if goal, ok := lf.psc.goal[lf.leaderFrame]; ok {
		mm := target.Point().Distance(goal.Pose().Point())
		deg := utils.RadToDeg(motionplan.OrientDist(target.Orientation(), goal.Pose().Orientation()))
		if mm > goalPostureTolMM || deg > goalPostureTolDeg {
			return nil, fmt.Errorf("puts %s %.1fmm / %.2f° from the goal", lf.leaderFrame, mm, deg)
		}
	}
	for _, f := range lf.followers {
		// Try the follower's own start and the leader's posture, which a mirrored arm shares.
		var reasons []string
		solved := false
		for _, seed := range [][]referenceframe.Input{lf.psc.start.Get(f.arm.Name()), posture} {
			joints, err := f.solveWithin(ctx, lf.solver, seed, lf.followerTarget(target), math.Pi)
			if err != nil {
				reasons = append(reasons, err.Error())
				continue
			}
			cfg.Put(f.arm.Name(), joints)
			if err := lf.psc.CheckPath(ctx, cfg, cfg, true, nil); err != nil {
				reasons = append(reasons, fmt.Sprintf("%s: %v", degrees(cfg), err))
				continue
			}
			solved = true
			break
		}
		if !solved {
			return nil, fmt.Errorf("no valid %s joints there: %s", f.arm.Name(), strings.Join(reasons, "; "))
		}
	}
	return cfg, nil
}

func (lf *leaderFollower) leaderPose(cfg *referenceframe.LinearInputs) (spatialmath.Pose, error) {
	pif, err := lf.pm.pc.fs.Transform(cfg, referenceframe.NewZeroPoseInFrame(lf.leaderFrame), referenceframe.World)
	if err != nil {
		return nil, err
	}
	return pif.(*referenceframe.PoseInFrame).Pose(), nil
}

// followerTarget is where the follower's frame belongs when the leader's frame is at leaderPose.
func (lf *leaderFollower) followerTarget(leaderPose spatialmath.Pose) spatialmath.Pose {
	if lf.offset == nil {
		return leaderPose
	}
	return spatialmath.Compose(leaderPose, lf.offset)
}

// track moves the leader straight from from to to, re-solving the followers each step. It returns the
// states after from that passed, so the path ends where it was blocked when err is set.
func (lf *leaderFollower) track(
	ctx context.Context, from *referenceframe.LinearInputs, to []referenceframe.Input,
) ([]*referenceframe.LinearInputs, error) {
	start := from.Get(lf.leader.Name())
	steps := max(1, int(math.Ceil(linfDist(start, to)/leaderStepRad)))
	prev := from
	path := make([]*referenceframe.LinearInputs, 0, steps)
	for k := 1; k <= steps; k++ {
		if err := ctx.Err(); err != nil {
			return path, err
		}
		cfg := prev.Copy()
		frac := float64(k) / float64(steps)
		leader := make([]referenceframe.Input, len(start))
		for j := range start {
			leader[j] = start[j] + (to[j]-start[j])*frac
		}
		cfg.Put(lf.leader.Name(), leader)
		target, err := lf.leaderPose(cfg)
		if err != nil {
			return path, err
		}
		for _, f := range lf.followers {
			// The leader's pose fixes a 6-joint follower's joints locally, so seeding from its last step
			// keeps it on one branch.
			joints, err := f.solveWithin(ctx, lf.solver, prev.Get(f.arm.Name()), lf.followerTarget(target), followerWindowRad)
			if err != nil {
				return path, fmt.Errorf("step %d/%d: %s: %w", k, steps, f.frame, err)
			}
			cfg.Put(f.arm.Name(), joints)
		}
		if err := lf.psc.CheckPath(ctx, prev, cfg, true, nil); err != nil {
			return path, fmt.Errorf("step %d/%d (joints %s): %w", k, steps, degrees(cfg), err)
		}
		path = append(path, cfg)
		prev = cfg
	}
	return path, nil
}

// search grows one tree from the start and one from the goal states over the leader's joints, every
// edge tracked so the followers can keep up, until they meet.
func (lf *leaderFollower) search(ctx context.Context, ends []*referenceframe.LinearInputs) []*referenceframe.LinearInputs {
	budget := defaultSearchBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = time.Duration(float64(time.Until(deadline)) * searchShare)
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	rng := rand.New(rand.NewSource(int64(lf.pm.request.PlannerOptions.RandomSeed))) //nolint:gosec

	startTree := []*lfNode{{cfg: lf.psc.start}}
	goalTree := make([]*lfNode, 0, len(ends))
	for _, end := range ends {
		goalTree = append(goalTree, &lfNode{cfg: end})
	}
	a, b := &startTree, &goalTree
	for ctx.Err() == nil {
		target := lf.sample(rng, *b)
		added, _ := lf.extend(ctx, nearestNode(*a, target, lf.leader.Name()), target)
		if added != nil {
			*a = append(*a, added)
			if meet := lf.connect(ctx, b, added); meet != nil {
				if a == &startTree {
					return joinRoutes(added, meet)
				}
				return joinRoutes(meet, added)
			}
		}
		a, b = b, a
	}
	return nil
}

func (lf *leaderFollower) sample(rng *rand.Rand, other []*lfNode) []referenceframe.Input {
	if rng.Float64() < leaderGoalBias {
		return other[rng.Intn(len(other))].cfg.Get(lf.leader.Name())
	}
	dof := lf.leader.DoF()
	q := make([]referenceframe.Input, len(dof))
	for j, l := range dof {
		q[j] = l.Min + rng.Float64()*(l.Max-l.Min)
	}
	return q
}

// extend tracks from near toward target by at most leaderExtendRad. It returns the farthest state
// reached, nil if none, and whether that is target.
func (lf *leaderFollower) extend(ctx context.Context, near *lfNode, target []referenceframe.Input) (*lfNode, bool) {
	from := near.cfg.Get(lf.leader.Name())
	to := slices.Clone(target)
	if d := linfDist(from, target); d > leaderExtendRad {
		for j := range to {
			to[j] = from[j] + (target[j]-from[j])*leaderExtendRad/d
		}
	}
	path, err := lf.track(ctx, near.cfg, to)
	if len(path) == 0 {
		return nil, false
	}
	return &lfNode{cfg: path[len(path)-1], parent: near, edge: path}, err == nil && slices.Equal(to, target)
}

// connect grows tree toward to until it reaches it with followers on the same branch, returning the
// node that does, or nil when blocked.
func (lf *leaderFollower) connect(ctx context.Context, tree *[]*lfNode, to *lfNode) *lfNode {
	target := to.cfg.Get(lf.leader.Name())
	for ctx.Err() == nil {
		added, reached := lf.extend(ctx, nearestNode(*tree, target, lf.leader.Name()), target)
		if added == nil {
			return nil
		}
		*tree = append(*tree, added)
		if !reached {
			if linfDist(added.cfg.Get(lf.leader.Name()), target) >= linfDist(added.parent.cfg.Get(lf.leader.Name()), target) {
				return nil
			}
			continue
		}
		for _, f := range lf.followers {
			if linfDist(added.cfg.Get(f.arm.Name()), to.cfg.Get(f.arm.Name())) > connectFollowerRad {
				return nil
			}
		}
		if lf.psc.CheckPath(ctx, added.cfg, to.cfg, true, nil) != nil {
			return nil
		}
		return added
	}
	return nil
}

// joinRoutes returns the states from the start tree's root (exclusive) to startSide, then from
// goalSide back to its goal-tree root.
func joinRoutes(startSide, goalSide *lfNode) []*referenceframe.LinearInputs {
	var forward [][]*referenceframe.LinearInputs
	for n := startSide; n.parent != nil; n = n.parent {
		forward = append(forward, n.edge)
	}
	var path []*referenceframe.LinearInputs
	for i := len(forward) - 1; i >= 0; i-- {
		path = append(path, forward[i]...)
	}
	path = append(path, goalSide.cfg)
	for n := goalSide; n.parent != nil; n = n.parent {
		// The edge runs from the parent to n, ending at n; walking back skips n and ends at the parent.
		for i := len(n.edge) - 2; i >= 0; i-- {
			path = append(path, n.edge[i])
		}
		path = append(path, n.parent.cfg)
	}
	return path
}

// shortcut replaces stretches of path with the leader moving straight between their ends, where the
// followers can keep up and arrive where they were.
func (lf *leaderFollower) shortcut(ctx context.Context, path []*referenceframe.LinearInputs) []*referenceframe.LinearInputs {
	rng := rand.New(rand.NewSource(int64(lf.pm.request.PlannerOptions.RandomSeed) + 1)) //nolint:gosec
	for try := 0; try < shortcutTries && ctx.Err() == nil && len(path) > 2; try++ {
		i, j := rng.Intn(len(path)), rng.Intn(len(path))
		if i > j {
			i, j = j, i
		}
		if j-i < 2 {
			continue
		}
		straight, err := lf.track(ctx, path[i], path[j].Get(lf.leader.Name()))
		if err != nil || len(straight) >= j-i {
			continue
		}
		end := straight[len(straight)-1]
		same := true
		for _, f := range lf.followers {
			if linfDist(end.Get(f.arm.Name()), path[j].Get(f.arm.Name())) > connectFollowerRad {
				same = false
			}
		}
		if !same || (j+1 < len(path) && lf.psc.CheckPath(ctx, end, path[j+1], true, nil) != nil) {
			continue
		}
		path = slices.Concat(path[:i+1], straight, path[j+1:])
	}
	return path
}

func nearestNode(tree []*lfNode, q []referenceframe.Input, arm string) *lfNode {
	best, bestDist := tree[0], math.Inf(1)
	for _, n := range tree {
		if d := flatL2Sq(n.cfg.Get(arm), q); d < bestDist {
			best, bestDist = n, d
		}
	}
	return best
}

func linfDist(a, b []referenceframe.Input) float64 {
	d := 0.0
	for j := range a {
		d = math.Max(d, math.Abs(b[j]-a[j]))
	}
	return d
}

// solveWithin finds the follower's joints within window of seed that put its frame on target.
func (f follower) solveWithin(
	ctx context.Context, solver *ik.NloptIK, seed []referenceframe.Input, target spatialmath.Pose, window float64,
) ([]referenceframe.Input, error) {
	cost := func(_ context.Context, joints []float64) float64 {
		end, err := f.arm.Transform(joints)
		if err != nil {
			return math.Inf(1)
		}
		return motionplan.WeightedSquaredNormDistance(spatialmath.Compose(spatialmath.Compose(f.base, end), f.tool), target)
	}
	return solver.SolveOnce(ctx, cost, seed, ik.ComputeAdjustLimits(seed, f.arm.DoF(), window))
}

func newFollower(fs *referenceframe.FrameSystem, at *referenceframe.LinearInputs, frame string) (follower, error) {
	arm, err := movingArm(fs, frame)
	if err != nil {
		return follower{}, err
	}
	parent, err := fs.Parent(arm)
	if err != nil {
		return follower{}, err
	}
	pose := func(name string) (spatialmath.Pose, error) {
		pif, err := fs.Transform(at, referenceframe.NewZeroPoseInFrame(name), referenceframe.World)
		if err != nil {
			return nil, err
		}
		return pif.(*referenceframe.PoseInFrame).Pose(), nil
	}
	base, err := pose(parent.Name())
	if err != nil {
		return follower{}, err
	}
	end, err := pose(arm.Name())
	if err != nil {
		return follower{}, err
	}
	tool, err := pose(frame)
	if err != nil {
		return follower{}, err
	}
	return follower{arm: arm, frame: frame, base: base, tool: spatialmath.PoseBetween(end, tool)}, nil
}

// movingArm returns the only frame with joints between frame and world.
func movingArm(fs *referenceframe.FrameSystem, frame string) (referenceframe.Frame, error) {
	f := fs.Frame(frame)
	if f == nil {
		return nil, fmt.Errorf("frame %q not in the frame system", frame)
	}
	path, err := fs.TracebackFrame(f)
	if err != nil {
		return nil, err
	}
	var arm referenceframe.Frame
	for _, p := range path {
		if len(p.DoF()) == 0 {
			continue
		}
		if arm != nil {
			return nil, fmt.Errorf("%q moves with both %q and %q", frame, arm.Name(), p.Name())
		}
		arm = p
	}
	if arm == nil {
		return nil, errors.New("nothing moves " + frame)
	}
	return arm, nil
}

func degrees(li *referenceframe.LinearInputs) string {
	var b strings.Builder
	for name, in := range li.Items() {
		if len(in) == 0 {
			continue
		}
		deg := make([]float64, len(in))
		for i, r := range in {
			deg[i] = utils.RadToDeg(r)
		}
		fmt.Fprintf(&b, "%s%v ", name, logging.FloatArrayFormat{Fmt: "%0.1f", Data: deg})
	}
	return b.String()
}
