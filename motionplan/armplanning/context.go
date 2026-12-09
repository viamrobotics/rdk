package armplanning

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"strings"

	"go.viam.com/utils/trace"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// PlanContext wraps a bunch of variables related to performing a single `PlanMotion` API call.
type PlanContext struct {
	fs *referenceframe.FrameSystem

	movableFrames []string

	// ConfigurationDistanceFunc computes the cost between a start and end position. For arms, this
	// is typically measured in terms of joint angle movement.
	ConfigurationDistanceFunc motionplan.SegmentFSMetric
	planOpts                  *PlannerOptions
	request                   *PlanRequest

	randseed *rand.Rand

	planMeta *PlanMeta
	logger   logging.Logger

	// collisionCache is the per-plan temporal-coherence cache for collision
	// checking. Threaded down through every ConstraintChecker built for this
	// plan and into the mesh BVH layer via the CollisionWitnessCache interface.
	// One cache per plan; lives for the plan's lifetime so witnesses + edge
	// memoization accumulate.
	collisionCache *motionplan.CollisionCache

	// BatchRequest stuff
	lis  *referenceframe.LinearInputsSchema
	req  *BatchRequest
	pscs []*PlanSegmentContext
}

// NewPlanContext creates a new PlanContext.
func NewPlanContext(ctx context.Context, logger logging.Logger, request *PlanRequest, meta *PlanMeta) (*PlanContext, error) {
	_, span := trace.StartSpan(ctx, "NewPlanContext")
	defer span.End()
	meta.CollectSolutionDiagnostics = request.PlannerOptions.CollectSolutionDiagnostics
	pc := &PlanContext{
		fs:                        request.FrameSystem,
		ConfigurationDistanceFunc: motionplan.GetConfigurationDistanceFunc(request.PlannerOptions.ConfigurationDistanceMetric),
		planOpts:                  request.PlannerOptions,
		request:                   request,
		randseed:                  rand.New(rand.NewSource(int64(request.PlannerOptions.RandomSeed))), //nolint:gosec
		planMeta:                  meta,
		logger:                    logger,
		collisionCache:            motionplan.NewCollisionCache(),
	}

	var err error
	pc.lis, err = request.StartState.LinearConfiguration().GetSchema(pc.fs)
	if err != nil {
		return nil, err
	}

	for _, fn := range pc.fs.FrameNames() {
		if frameCanMove(pc.fs, pc.fs.Frame(fn)) {
			pc.movableFrames = append(pc.movableFrames, fn)
		}
	}

	return pc, nil
}

// frameCanMove reports whether a frame's world pose depends on the
// configuration: the frame itself or any ancestor has DoF. A static frame
// attached below a joint (e.g. a held object hanging off a gripper) moves with
// it, and a collision involving it is recoverable by moving that joint - it
// must not be misclassified as a fatal static-geometry collision.
func frameCanMove(fs *referenceframe.FrameSystem, f referenceframe.Frame) bool {
	for f != nil {
		if len(f.DoF()) > 0 {
			return true
		}
		parent, err := fs.Parent(f)
		if err != nil {
			return false
		}
		f = parent
	}
	return false
}

// GetLinearInputsSchema gets the LinearInputsSchema.
func (pc *PlanContext) GetLinearInputsSchema() *referenceframe.LinearInputsSchema {
	return pc.lis
}

// LinearizeFSMetric wraps the input minimizing cost function such that the caller (IK callback) can
// pass in an array of float64. Internally that array gets turned into a LinearInputs that maps the
// actual inputs to the specific frames (typically arm joints).
func (pc *PlanContext) LinearizeFSMetric(metric motionplan.StateFSMetric) ik.CostFunc {
	return func(ctx context.Context, linearizedInputs []float64) float64 {
		conf, err := pc.lis.FloatsToInputs(linearizedInputs)
		if err != nil {
			return math.Inf(1)
		}

		return metric(&motionplan.StateFS{
			Configuration: conf,
			FS:            pc.fs,
		})
	}
}

// LinearizeFSMetric wraps the input minimizing cost function such that the caller (IK callback) can
// pass in an array of float64. Internally that array gets turned into a LinearInputs that maps the
// actual inputs to the specific frames (typically arm joints).
func (psc *PlanSegmentContext) LinearizeFSMetric(metric motionplan.StateFSMetric) ik.CostFunc {
	return func(ctx context.Context, linearizedInputs []float64) float64 {
		conf, err := psc.pc.lis.FloatsToInputs(linearizedInputs)
		if err != nil {
			return math.Inf(1)
		}

		return metric(&motionplan.StateFS{
			Configuration: conf,
			FS:            psc.FS(),
		})
	}
}

// PlanSegmentContext wraps variables related to a single call to `planSingleGoal`. There may be
// many PlanSegmentContext for a single PlanContext.
type PlanSegmentContext struct {
	pc *PlanContext

	start             *referenceframe.LinearInputs
	origGoal          referenceframe.FrameSystemPoses // goals are defined in frames willy nilly
	goal              referenceframe.FrameSystemPoses // all in world
	fs                *referenceframe.FrameSystem
	collisionBufferMM *float64

	// Used to reject solutions that come from IK at the `process` stage.
	rejectedSolutions []referenceframe.FrameSystemInputs

	startPoses referenceframe.FrameSystemPoses

	motionChains *motionChains
	Checker      *motionplan.ConstraintChecker

	// staticGeomHash fingerprints the world poses and shapes of the static
	// (non-moving) robot geometry this segment plans against - the same split
	// the constraint checker collision-checks the moving chain against. The
	// roadmap folds it into its scene key: environment geometry that lives in
	// the frame system (a door whose fixed transform is updated between plans,
	// a tracked fixture) is invisible to inputs alone.
	staticGeomHash uint64

	// Must not use `OptGoal.GoalState`. Use `PlanSegmentContext.goal`. Linear constraints set
	// `goal` appropriately, but the GoalState is the original end goal from the request.
	OptGoal *IndividualGoal
}

func (psc *PlanSegmentContext) FS() *referenceframe.FrameSystem {
	if psc.fs != nil {
		return psc.fs
	}

	return psc.pc.fs
}

func (psc *PlanSegmentContext) GetCollisionBufferMM() float64 {
	if psc.collisionBufferMM != nil {
		return *psc.collisionBufferMM
	}

	return psc.pc.planOpts.CollisionBufferMM
}

func (psc *PlanSegmentContext) Constraints() *motionplan.Constraints {
	if psc.OptGoal != nil {
		return psc.OptGoal.Constraints
	}

	return psc.pc.request.Constraints
}

func NewPlanSegmentContextOptimized(ctx context.Context, pc *PlanContext, start *referenceframe.LinearInputs,
	goal referenceframe.FrameSystemPoses, batchGoal *IndividualGoal,
) (*PlanSegmentContext, error) {
	_, span := trace.StartSpan(ctx, "NewPlanSegmentContext")
	defer span.End()
	psc := &PlanSegmentContext{
		pc:       pc,
		start:    start,
		origGoal: goal,
		fs:       batchGoal.FrameSystem,
		OptGoal:  batchGoal,
	}

	var err error
	// Translate user-stated goals into the world reference frame. Consider the case where one
	// desires to move the gripper forward 100mm:
	//
	// `Move("gripper", PoseInFrame("gripper", {X: 100}))`.
	//
	// We must evaluate the goal position before moving, otherwise we'll be trying to hit a forever
	// moving target.
	psc.goal, err = translateGoalsToWorldPosition(psc.FS(), psc.start, psc.origGoal)
	if err != nil {
		return nil, err
	}

	psc.startPoses, err = start.ComputePoses(psc.FS())
	if err != nil {
		return nil, err
	}

	psc.motionChains, err = motionChainsFromPlanState(psc.FS(), goal)
	if err != nil {
		return nil, err
	}

	// TODO: this is duplicated work as it's also done in motionplan.NewConstraintChecker
	frameSystemGeometries, err := referenceframe.FrameSystemGeometries(psc.FS(), start.ToFrameSystemInputs())
	if err != nil {
		return nil, err
	}

	movingRobotGeometries, staticRobotGeometries, movingFrameNames := psc.motionChains.geometries(psc.FS(), frameSystemGeometries)
	psc.staticGeomHash = spatialmath.GeometrySetHash(staticRobotGeometries)

	psc.Checker, err = motionplan.NewConstraintChecker(
		batchGoal.CollisionBufferMM,
		batchGoal.Constraints,
		psc.startPoses,
		goal,
		psc.FS(),
		movingRobotGeometries, staticRobotGeometries,
		movingFrameNames,
		start,
		batchGoal.ObstaclesInWorldFrame,
		pc.logger.Sublogger("constraint"),
		pc.collisionCache,
	)
	if err != nil {
		return nil, err
	}

	if pc.planOpts.CableConstraint {
		err = psc.Checker.AddCableConstraint(psc.FS(), start, motionplan.CableConstraint{
			MaxTwistDegs:  pc.planOpts.MaxCableTwistDegs,
			ReferenceDegs: pc.planOpts.CableTwistReferenceDegs,
			Frames:        pc.planOpts.CableConstraintFrames,
		})
		if err != nil {
			return nil, err
		}
	}

	return psc, nil
}

// NewPlanSegmentContext returns a new PlanSegmentContext.
func NewPlanSegmentContext(ctx context.Context, pc *PlanContext, start *referenceframe.LinearInputs,
	goal referenceframe.FrameSystemPoses,
) (*PlanSegmentContext, error) {
	_, span := trace.StartSpan(ctx, "NewPlanSegmentContext")
	defer span.End()
	psc := &PlanSegmentContext{
		pc:       pc,
		start:    start,
		origGoal: goal,
	}

	var err error
	// Translate user-stated goals into the world reference frame. Consider the case where one
	// desires to move the gripper forward 100mm:
	//
	// `Move("gripper", PoseInFrame("gripper", {X: 100}))`.
	//
	// We must evaluate the goal position before moving, otherwise we'll be trying to hit a forever
	// moving target.
	psc.goal, err = translateGoalsToWorldPosition(pc.fs, psc.start, psc.origGoal)
	if err != nil {
		return nil, err
	}

	psc.startPoses, err = start.ComputePoses(pc.fs)
	if err != nil {
		return nil, err
	}

	psc.motionChains, err = motionChainsFromPlanState(pc.fs, goal)
	if err != nil {
		return nil, err
	}

	// TODO: this is duplicated work as it's also done in motionplan.NewConstraintChecker
	frameSystemGeometries, err := referenceframe.FrameSystemGeometries(pc.fs, start.ToFrameSystemInputs())
	if err != nil {
		return nil, err
	}

	movingRobotGeometries, staticRobotGeometries, movingFrameNames := psc.motionChains.geometries(pc.fs, frameSystemGeometries)
	psc.staticGeomHash = spatialmath.GeometrySetHash(staticRobotGeometries)

	psc.Checker, err = motionplan.NewConstraintChecker(
		pc.planOpts.CollisionBufferMM,
		pc.request.Constraints,
		psc.startPoses,
		goal,
		pc.fs,
		movingRobotGeometries, staticRobotGeometries,
		movingFrameNames,
		start,
		pc.request.ObstaclesInWorldFrame,
		pc.logger.Sublogger("constraint"),
		pc.collisionCache,
	)
	if err != nil {
		return nil, err
	}

	if pc.planOpts.CableConstraint {
		err = psc.Checker.AddCableConstraint(pc.fs, start, motionplan.CableConstraint{
			MaxTwistDegs:  pc.planOpts.MaxCableTwistDegs,
			ReferenceDegs: pc.planOpts.CableTwistReferenceDegs,
			Frames:        pc.planOpts.CableConstraintFrames,
		})
		if err != nil {
			return nil, err
		}
	}

	return psc, nil
}

// CheckPath returns an error if the interpolation between `start` and `end` violate a constraint
// (e.g: we calculcate there will be a collision). If there is an error and `outPath` is non-nil,
// `outPath` will be populated with more detailed information.
func (psc *PlanSegmentContext) CheckPath(
	ctx context.Context, start, end *referenceframe.LinearInputs, checkFinal bool, outPath *PathFeedback,
) error {
	// Edge-result memoization: RRT-Connect rewire and path smoothing re-check
	// the same (start, end) edges constantly. Skip the full interpolated sweep
	// when the cache has already verified this edge collision-free under the
	// same checkFinal setting. Negative results aren't cached — they depend on
	// the failure step, which depends on resolution and buffer.
	cache := psc.pc.collisionCache
	hashA := hashLinearInputs(start)
	hashB := hashLinearInputs(end)
	if cache != nil && hashA != 0 && hashB != 0 {
		if isClear, ok := cache.LookupEdgeResult(hashA, hashB); ok && isClear {
			return nil
		}
	}

	validSegment, err := psc.Checker.CheckStateConstraintsAcrossSegmentFS(
		ctx,
		&motionplan.SegmentFS{
			StartConfiguration: start,
			EndConfiguration:   end,
			FS:                 psc.FS(),
		},
		psc.pc.planOpts.Resolution,
		checkFinal,
	)
	if err == nil && cache != nil && hashA != 0 && hashB != 0 {
		cache.StoreEdgeResult(hashA, hashB, true)
	}

	if err != nil && outPath != nil {
		fb := PathFeedback{
			IsObstacleCollision: strings.Contains(err.Error(), motionplan.ObstacleConstraintDescription) ||
				strings.Contains(err.Error(), motionplan.RobotCollisionConstraintDescription),
		}

		// validSegment is nil when the very first state of the segment fails.
		if validSegment != nil {
			fb.LastGoodInputs = validSegment.EndConfiguration
		}
		*outPath = fb
	}
	return err
}

// topoProjectionMetric returns a metric scoring how far a configuration's
// orientations stray beyond the request's orientation-constraint band, used to
// gradient-descend configurations back onto the constraint manifold. Returns
// nil when the request carries no orientation constraints.
func (psc *PlanSegmentContext) topoProjectionMetric() motionplan.StateFSMetric {
	if psc.pc.request.Constraints == nil || len(psc.pc.request.Constraints.OrientationConstraint) == 0 {
		return nil
	}
	// Precompute per-frame evaluators - the endpoint orientation conversions
	// are fixed for the plan and this metric runs once per IK gradient sample.
	evals := map[string][]*motionplan.OrientationConstraintEval{}
	for f, g := range psc.goal {
		s := psc.startPoses[f]
		if g.Parent() != referenceframe.World || s.Parent() != referenceframe.World {
			panic(fmt.Errorf("mismatch frame %v %v", g.Parent(), s.Parent()))
		}
		for _, c := range psc.pc.request.Constraints.OrientationConstraint {
			evals[f] = append(evals[f],
				motionplan.NewOrientationConstraintEval(c, s.Pose().Orientation(), g.Pose().Orientation()))
		}
	}

	return func(state *motionplan.StateFS) float64 {
		score := 0.0
		for f := range psc.goal {
			// Per-frame FK: this metric runs inside nlopt's gradient loop
			// (thousands of evaluations per projection), and computing poses
			// for every frame in the system was the dominant cost of the
			// whole search.
			dq, err := state.FS.TransformToDQ(state.Configuration, f, referenceframe.World)
			if err != nil {
				panic(err)
			}
			o := dq.Orientation()
			for _, e := range evals[f] {
				score += e.Score(o)
			}
		}
		return score
	}
}

// projectToOrientationBand gradient-descends cfg back onto the orientation
// constraint manifold using the given solver and metric (from
// topoProjectionMetric). Returns the projected configuration, or nil when the
// descent fails.
func (psc *PlanSegmentContext) projectToOrientationBand(
	ctx context.Context,
	solver *ik.NloptIK,
	metric motionplan.StateFSMetric,
	cfg *referenceframe.LinearInputs,
) *referenceframe.LinearInputs {
	linearSeed := cfg.GetLinearizedInputs()
	// SolveOnce, not DoSolve: this runs on nearly every constrained-extend
	// step, and DoSolve's goroutine-per-call was a measurable fraction of
	// whole-plan CPU in scheduler wakeups.
	solution, err := solver.SolveOnce(ctx,
		psc.LinearizeFSMetric(metric),
		linearSeed, ik.ComputeAdjustLimits(linearSeed, psc.pc.lis.GetLimits(), .05))
	if err != nil {
		return nil
	}
	out, err := psc.pc.lis.FloatsToInputs(solution)
	if err != nil {
		return nil
	}
	return out
}

// hashLinearInputs computes a deterministic FNV-1a hash over the float values
// in a LinearInputs, used as a cache key for edge memoization. Returns 0 for
// nil inputs (cache layer treats 0 as "no key").
func hashLinearInputs(li *referenceframe.LinearInputs) uint64 {
	if li == nil {
		return 0
	}
	floats := li.GetLinearizedInputs()
	if len(floats) == 0 {
		return 0
	}
	h := fnv.New64a()
	var buf [8]byte
	for _, f := range floats {
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
		_, _ = h.Write(buf[:])
	}
	return h.Sum64()
}

func translateGoalsToWorldPosition(
	fs *referenceframe.FrameSystem,
	start *referenceframe.LinearInputs,
	goal referenceframe.FrameSystemPoses,
) (referenceframe.FrameSystemPoses, error) {
	alteredGoals := referenceframe.FrameSystemPoses{}
	for f, pif := range goal {
		tf, err := fs.Transform(start, pif, referenceframe.World)
		if err != nil {
			return nil, err
		}

		alteredGoals[f] = tf.(*referenceframe.PoseInFrame)
	}
	return alteredGoals, nil
}

func (pc *PlanContext) isFatalCollision(err error) bool {
	s := err.Error()
	if strings.Contains(s, "obstacle constraint: violation") {
		hasMovingFrame := false
		for _, f := range pc.movableFrames {
			if strings.Contains(s, f) {
				hasMovingFrame = true
				break
			}
		}
		return !hasMovingFrame
	}
	return false
}
