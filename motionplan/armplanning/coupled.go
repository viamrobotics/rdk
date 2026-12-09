package armplanning

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

// coupledPlanningEnv turns on planning a shared-frames pair over the leader's joints only (prototype).
const coupledPlanningEnv = "RDK_COUPLED_PLANNING"

// coupledExpandStepRad bounds the leader's joint move between expanded states; the follower is solved at
// each one because it doesn't move linearly in joint space.
const coupledExpandStepRad = 0.01

// coupledMaxFollowerStepRad rejects a plan whose follower joints jump between expanded states, e.g. a
// wrist flip near a singularity that keeps the grip but would whip the arm around.
const coupledMaxFollowerStepRad = 0.1

// coupling describes a follower arm whose shared frame is held on a leader arm's.
type coupling struct {
	sfc      motionplan.SharedFramesConstraint
	leader   referenceframe.Frame
	follower referenceframe.Frame
	chain    urChain
	branch   int
	// leaderToFollowerParent maps the leader's flange, in the leader's parent frame, to the follower's
	// flange target in the follower's parent frame: target = toFollowerParent * leaderEnd * gripOffset.
	toFollowerParent spatialmath.Pose
	gripOffset       spatialmath.Pose
	// followerParentInLeaderParent places follower geometry, computed in its parent frame, in the leader's.
	followerParentInLeaderParent spatialmath.Pose
	// attached holds geometries rigidly mounted on the follower's flange, in flange coordinates.
	attached []spatialmath.Geometry
	removed  map[string][]string // removed frame name -> the geometry labels it contributed
	startRef []referenceframe.Input
}

// followerInputs solves the follower's joints that hold its shared frame on the leader's.
func (c *coupling) followerInputs(leaderInputs []referenceframe.Input) ([]referenceframe.Input, error) {
	leaderEnd, err := c.leader.Transform(leaderInputs)
	if err != nil {
		return nil, err
	}
	target := spatialmath.Compose(c.toFollowerParent, spatialmath.Compose(leaderEnd, c.gripOffset))
	q, ok := c.chain.solveBranch(poseToMat4(target), c.branch)
	if !ok {
		return nil, errors.New("coupled follower: grip pose out of reach")
	}
	in, ok := intoLimitsNear(q, c.follower.DoF(), c.startRef)
	if !ok {
		return nil, errors.New("coupled follower: joint limit")
	}
	return in, nil
}

// coupledFrame stands in for the leader arm: its inputs are the leader's joints, and its geometries
// include the follower and everything mounted on it, with the follower solved from the leader.
type coupledFrame struct {
	referenceframe.Frame
	c *coupling
}

func (f *coupledFrame) Hash() int { return f.Frame.Hash() ^ 0x5c0b1ed }

func (f *coupledFrame) Geometries(inputs []referenceframe.Input) (*referenceframe.GeometriesInFrame, error) {
	leaderGeoms, err := f.Frame.Geometries(inputs)
	if err != nil {
		return nil, err
	}
	qf, err := f.c.followerInputs(inputs)
	if err != nil {
		return nil, err
	}
	followerGeoms, err := f.c.follower.Geometries(qf)
	if err != nil {
		return nil, err
	}
	followerEnd, err := f.c.follower.Transform(qf)
	if err != nil {
		return nil, err
	}
	geoms := append([]spatialmath.Geometry{}, leaderGeoms.Geometries()...)
	for _, g := range followerGeoms.Geometries() {
		geoms = append(geoms, g.Transform(f.c.followerParentInLeaderParent))
	}
	mount := spatialmath.Compose(f.c.followerParentInLeaderParent, followerEnd)
	for _, g := range f.c.attached {
		geoms = append(geoms, g.Transform(mount))
	}
	return referenceframe.NewGeometriesInFrame(leaderGeoms.Parent(), geoms), nil
}

func coupledPlanningEnabled() bool { return os.Getenv(coupledPlanningEnv) == "1" }

// newCoupling sets up the reduction for a request with exactly one two-frame shared-frames constraint.
func newCoupling(request *PlanRequest) (*coupling, error) {
	if request.Constraints == nil || len(request.Constraints.SharedFrames) != 1 {
		return nil, nil
	}
	sfc := request.Constraints.SharedFrames[0]
	if len(sfc.Frames) != 2 {
		return nil, fmt.Errorf("coupled planning handles two shared frames, got %d", len(sfc.Frames))
	}
	fs := request.FrameSystem
	leader, err := movingArm(fs, sfc.Frames[0])
	if err != nil {
		return nil, fmt.Errorf("leader: %w", err)
	}
	follower, err := movingArm(fs, sfc.Frames[1])
	if err != nil {
		return nil, fmt.Errorf("follower: %w", err)
	}
	chain, err := fitURChain(follower)
	if err != nil {
		return nil, err
	}
	start := request.StartState.LinearConfiguration()
	worldPose := func(name string) (spatialmath.Pose, error) {
		tf, err := fs.Transform(start, referenceframe.NewZeroPoseInFrame(name), referenceframe.World)
		if err != nil {
			return nil, err
		}
		return tf.(*referenceframe.PoseInFrame).Pose(), nil
	}
	leaderParent, err := fs.Parent(leader)
	if err != nil {
		return nil, err
	}
	followerParent, err := fs.Parent(follower)
	if err != nil {
		return nil, err
	}
	poses := map[string]spatialmath.Pose{}
	for _, name := range []string{leaderParent.Name(), followerParent.Name(), leader.Name(), follower.Name(), sfc.Frames[0], sfc.Frames[1]} {
		if poses[name], err = worldPose(name); err != nil {
			return nil, err
		}
	}
	c := &coupling{
		sfc:      sfc,
		leader:   leader,
		follower: follower,
		chain:    chain,
		toFollowerParent: spatialmath.Compose(
			spatialmath.PoseInverse(poses[followerParent.Name()]), poses[leaderParent.Name()]),
		gripOffset: spatialmath.Compose(
			spatialmath.PoseBetween(poses[leader.Name()], poses[sfc.Frames[0]]),
			spatialmath.PoseBetween(poses[sfc.Frames[1]], poses[follower.Name()])),
		followerParentInLeaderParent: spatialmath.PoseBetween(poses[leaderParent.Name()], poses[followerParent.Name()]),
		removed:                      map[string][]string{},
		startRef:                     start.Get(follower.Name()),
	}

	// Pick the follower branch whose solution is where the follower starts.
	leaderStart := start.Get(leader.Name())
	leaderEnd, err := leader.Transform(leaderStart)
	if err != nil {
		return nil, err
	}
	target := poseToMat4(spatialmath.Compose(c.toFollowerParent, spatialmath.Compose(leaderEnd, c.gripOffset)))
	best := math.Inf(1)
	for b := range 8 {
		q, ok := chain.solveBranch(target, b)
		if !ok {
			continue
		}
		in, ok := intoLimitsNear(q, follower.DoF(), c.startRef)
		if !ok {
			continue
		}
		if d := linfDist(in, c.startRef); d < best {
			best, c.branch = d, b
		}
	}
	if best > 0.05 {
		return nil, fmt.Errorf("follower start is %.3f rad from every IK solution of the leader's grip", best)
	}

	// Fold everything mounted on the follower into the coupled frame, keeping its geometry labels.
	worldGeoms, err := referenceframe.FrameSystemGeometriesLinearInputs(fs, start)
	if err != nil {
		return nil, err
	}
	toFlange := spatialmath.PoseInverse(poses[follower.Name()])
	for _, name := range fs.FrameNames() {
		frame := fs.Frame(name)
		if name == follower.Name() || strings.HasPrefix(name, follower.Name()+":") {
			if gif, ok := worldGeoms[name]; ok {
				for _, g := range gif.Geometries() {
					c.removed[name] = append(c.removed[name], g.Label())
				}
			}
			c.removed[name] = append(c.removed[name], "")
			continue
		}
		chainToWorld, err := fs.TracebackFrame(frame)
		if err != nil {
			return nil, err
		}
		onFollower := false
		for _, f := range chainToWorld[1:] {
			if f.Name() == follower.Name() {
				onFollower = true
			}
		}
		if !onFollower {
			continue
		}
		if len(frame.DoF()) > 0 {
			return nil, fmt.Errorf("%q moves on the follower; coupled planning needs it rigid", name)
		}
		c.removed[name] = append(c.removed[name], "")
		if gif, ok := worldGeoms[name]; ok {
			for _, g := range gif.Geometries() {
				c.attached = append(c.attached, g.Transform(toFlange))
				c.removed[name] = append(c.removed[name], g.Label())
			}
		}
	}
	return c, nil
}

// reducedRequest plans the leader's joints only: the follower and its subtree become geometry of the leader.
func (c *coupling) reducedRequest(request *PlanRequest) (*PlanRequest, error) {
	fs, err := request.FrameSystem.Clone()
	if err != nil {
		return nil, err
	}
	fs.RemoveFrame(fs.Frame(c.follower.Name()))
	if err := fs.ReplaceFrame(&coupledFrame{Frame: c.leader, c: c}); err != nil {
		return nil, err
	}
	keep := func(name string) bool {
		_, gone := c.removed[name]
		return !gone
	}
	trimPoses := func(p referenceframe.FrameSystemPoses) referenceframe.FrameSystemPoses {
		if p == nil {
			return nil
		}
		out := referenceframe.FrameSystemPoses{}
		for k, v := range p {
			if keep(k) {
				out[k] = v
			}
		}
		return out
	}
	trimInputs := func(in referenceframe.FrameSystemInputs) referenceframe.FrameSystemInputs {
		if in == nil {
			return nil
		}
		out := referenceframe.FrameSystemInputs{}
		for k, v := range in {
			if keep(k) {
				out[k] = v
			}
		}
		return out
	}
	goals := make([]*PlanState, 0, len(request.Goals))
	for _, g := range request.Goals {
		goals = append(goals, NewPlanState(trimPoses(g.Poses()), trimInputs(g.Configuration())))
	}
	constraints := *request.Constraints
	constraints.SharedFrames = nil
	constraints.CollisionSpecification = nil
	for _, spec := range request.Constraints.CollisionSpecification {
		var allows []motionplan.CollisionSpecificationAllowedFrameCollisions
		for _, a := range spec.Allows {
			for _, n1 := range c.allowNames(a.Frame1) {
				for _, n2 := range c.allowNames(a.Frame2) {
					allows = append(allows, motionplan.CollisionSpecificationAllowedFrameCollisions{Frame1: n1, Frame2: n2})
				}
			}
		}
		constraints.CollisionSpecification = append(constraints.CollisionSpecification, motionplan.CollisionSpecification{Allows: allows})
	}
	opts := *request.PlannerOptions
	opts.LeaderFollower = false
	opts.LeaderGoalPostures = nil
	return &PlanRequest{
		FrameSystem:           fs,
		Goals:                 goals,
		StartState:            NewPlanState(trimPoses(request.StartState.Poses()), trimInputs(request.StartState.Configuration())),
		ObstaclesInWorldFrame: request.ObstaclesInWorldFrame,
		Constraints:           &constraints,
		PlannerOptions:        &opts,
	}, nil
}

// allowNames maps an allowed-collision name on a removed frame to the geometry labels it contributed.
func (c *coupling) allowNames(name string) []string {
	labels, gone := c.removed[name]
	if !gone {
		return []string{name}
	}
	var out []string
	for _, l := range labels {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// expand turns the leader-only trajectory back into both arms' joints, solving the follower at close
// spacing, and checks the shared frames on every state.
func (c *coupling) expand(
	fs *referenceframe.FrameSystem, start *referenceframe.LinearInputs, reduced motionplan.Trajectory,
) ([]*referenceframe.LinearInputs, float64, float64, error) {
	out := []*referenceframe.LinearInputs{start.Copy()}
	for k := 1; k < len(reduced); k++ {
		from, to := reduced[k-1], reduced[k]
		steps := max(1, int(math.Ceil(linfDist(from[c.leader.Name()], to[c.leader.Name()])/coupledExpandStepRad)))
		for s := 1; s <= steps; s++ {
			frac := float64(s) / float64(steps)
			li := referenceframe.NewLinearInputs()
			for name, a := range to {
				b := from[name]
				v := make([]referenceframe.Input, len(a))
				for j := range a {
					v[j] = b[j] + (a[j]-b[j])*frac
				}
				li.Put(name, v)
			}
			qf, err := c.followerInputs(li.Get(c.leader.Name()))
			if err != nil {
				return nil, 0, 0, fmt.Errorf("expanding step %d: %w", k, err)
			}
			if jump := linfDist(out[len(out)-1].Get(c.follower.Name()), qf); jump > coupledMaxFollowerStepRad {
				return nil, 0, 0, fmt.Errorf("expanding step %d: %s would jump %.3f rad between states", k, c.follower.Name(), jump)
			}
			li.Put(c.follower.Name(), qf)
			out = append(out, li)
		}
	}
	var maxMM, maxDeg float64
	for _, li := range out[1:] {
		a, err := fs.Transform(li, referenceframe.NewZeroPoseInFrame(c.sfc.Frames[0]), referenceframe.World)
		if err != nil {
			return nil, 0, 0, err
		}
		b, err := fs.Transform(li, referenceframe.NewZeroPoseInFrame(c.sfc.Frames[1]), referenceframe.World)
		if err != nil {
			return nil, 0, 0, err
		}
		pa, pb := a.(*referenceframe.PoseInFrame).Pose(), b.(*referenceframe.PoseInFrame).Pose()
		maxMM = math.Max(maxMM, pa.Point().Distance(pb.Point()))
		maxDeg = math.Max(maxDeg, utils.RadToDeg(spatialmath.OrientationBetween(pa.Orientation(), pb.Orientation()).AxisAngles().Theta))
	}
	return out, maxMM, maxDeg, nil
}

// planCoupled plans a coupled pair over the leader's joints and returns the plan for both arms.
func planCoupled(
	ctx context.Context, parentLogger logging.Logger, request *PlanRequest, c *coupling,
) (motionplan.Plan, *PlanMeta, error) {
	logger := parentLogger.Sublogger("coupled")
	logger.Infof("planning %s's joints only; %s follows on branch %d", c.leader.Name(), c.follower.Name(), c.branch)
	reduced, err := c.reducedRequest(request)
	if err != nil {
		return nil, &PlanMeta{}, fmt.Errorf("coupled planning setup: %w", err)
	}
	planStart := time.Now()
	plan, meta, err := PlanMotion(ctx, parentLogger, reduced)
	if plan == nil {
		return nil, meta, err
	}
	planned := time.Since(planStart)
	expanded, gapMM, gapDeg, expandErr := c.expand(request.FrameSystem, request.StartState.LinearConfiguration(), plan.Trajectory())
	if expandErr != nil {
		return nil, meta, expandErr
	}
	full, buildErr := motionplan.NewSimplePlanFromTrajectory(expanded, request.FrameSystem)
	if buildErr != nil {
		return nil, meta, buildErr
	}
	logger.Infof("%d planned states -> %d in %v planning + %v expanding; largest shared-frame gap %.4f mm / %.4f deg",
		len(plan.Trajectory()), len(expanded), planned.Round(time.Millisecond),
		(time.Since(planStart) - planned).Round(time.Millisecond), gapMM, gapDeg)
	return full, meta, err
}
