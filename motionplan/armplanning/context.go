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
	fs  *referenceframe.FrameSystem
	lis *referenceframe.LinearInputsSchema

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

// PlanSegmentContext wraps variables related to a single call to `planSingleGoal`. There may be
// many PlanSegmentContext for a single PlanContext.
type PlanSegmentContext struct {
	pc *PlanContext

	start       *referenceframe.LinearInputs
	goalInWorld referenceframe.FrameSystemPoses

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
}

// NewPlanSegmentContext returns a new PlanSegmentContext for moving from start to goal. Goals may
// be in any frame; we determine goal in world at start, so a goal in a frame that moves with the
// plan, like `PoseInFrame("gripper", {X: 100})`, is not a moving target.
func NewPlanSegmentContext(ctx context.Context, pc *PlanContext, start *referenceframe.LinearInputs,
	goal referenceframe.FrameSystemPoses,
) (*PlanSegmentContext, error) {
	goalInWorld, err := translateGoalsToWorldPosition(pc.fs, start, goal)
	if err != nil {
		return nil, err
	}
	return newPlanSegmentContext(ctx, pc, start, goal, goalInWorld)
}

// newPlanSegmentContext plans toward goalInWorld. goal is the same goal in the frames the caller
// gave; those frames decide which joints may move.
func newPlanSegmentContext(ctx context.Context, pc *PlanContext, start *referenceframe.LinearInputs,
	framedGoal, goalInWorld referenceframe.FrameSystemPoses,
) (*PlanSegmentContext, error) {
	_, span := trace.StartSpan(ctx, "NewPlanSegmentContext")
	defer span.End()
	psc := &PlanSegmentContext{
		pc:          pc,
		start:       start,
		goalInWorld: goalInWorld,
	}

	var err error
	psc.startPoses, err = start.ComputePoses(pc.fs)
	if err != nil {
		return nil, err
	}

	psc.motionChains, err = motionChainsFromPlanState(pc.fs, framedGoal)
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
		goalInWorld,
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
			FS:                 psc.pc.fs,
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

// topoProjectionMetric returns a metric scoring how far a configuration strays
// from the request's orientation-constraint band, relative poses and shared-frames
// rigidity, used to gradient-descend configurations back onto the constraint
// manifold. Returns nil when the request carries none of them.
func (psc *PlanSegmentContext) topoProjectionMetric() motionplan.StateFSMetric {
	var oriCs []motionplan.OrientationConstraint
	var relPoses []motionplan.RelativePoseConstraint
	var sharedFrames []motionplan.SharedFramesConstraint
	if psc.pc.request.Constraints != nil {
		oriCs = psc.pc.request.Constraints.OrientationConstraint
		relPoses = psc.pc.request.Constraints.RelativePoseConstraint
		sharedFrames = psc.pc.request.Constraints.SharedFrames
	}
	if len(oriCs) == 0 && len(relPoses) == 0 && len(sharedFrames) == 0 {
		return nil
	}
	// Precompute per-frame evaluators - the endpoint orientation conversions
	// are fixed for the plan and this metric runs once per IK gradient sample.
	evals := map[string][]*motionplan.OrientationConstraintEval{}
	for f, g := range psc.goalInWorld {
		s := psc.startPoses[f]
		if g.Parent() != referenceframe.World || s.Parent() != referenceframe.World {
			panic(fmt.Errorf("mismatch frame %v %v", g.Parent(), s.Parent()))
		}
		for _, c := range oriCs {
			evals[f] = append(evals[f],
				motionplan.NewOrientationConstraintEval(c, s.Pose().Orientation(), g.Pose().Orientation()))
		}
	}
	// Precompute shared-frames tolerances (squared mm, radians) so nlopt's
	// inner loop doesn't redo the deg→rad or squaring per sample.
	type sfcSpec struct {
		frames   []string
		posSqTol float64
		oriTol   float64
	}
	var sfcSpecs []sfcSpec
	const degToRad = math.Pi / 180.0
	for _, sfc := range sharedFrames {
		posTol := sfc.PositionToleranceMM
		if posTol <= 0 {
			posTol = motionplan.DefaultSharedFramesPositionToleranceMM
		}
		oriTolRad := sfc.OrientationToleranceDegs * degToRad
		if oriTolRad <= 0 {
			oriTolRad = motionplan.DefaultSharedFramesOrientationToleranceDegs * degToRad
		}
		sfcSpecs = append(sfcSpecs, sfcSpec{
			frames:   append([]string{}, sfc.Frames...),
			posSqTol: posTol * posTol,
			oriTol:   oriTolRad,
		})
	}

	return func(state *motionplan.StateFS) float64 {
		score := 0.0
		for f := range psc.goalInWorld {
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
		// Only the excess over tolerance, so samples already within it aren't pulled further.
		for _, rp := range relPoses {
			poseA, err := state.FS.TransformToDQ(state.Configuration, rp.FrameA, referenceframe.World)
			if err != nil {
				panic(err)
			}
			poseB, err := state.FS.TransformToDQ(state.Configuration, rp.FrameB, referenceframe.World)
			if err != nil {
				panic(err)
			}
			distMM, angleDegs := spatialmath.RelativePoseDeviation(&poseA, &poseB, rp.Offset)
			// dist^2 - tol^2 rather than (dist - tol)^2: the squared excess planned slower and less often in testing.
			// Could revisit once this path sees more use.
			if distMM > rp.PositionToleranceMM {
				score += distMM*distMM - rp.PositionToleranceMM*rp.PositionToleranceMM
			}
			if angleDegs > rp.OrientationToleranceDegs {
				delta := angleDegs - rp.OrientationToleranceDegs
				score += delta * delta
			}
		}
		// Shared-frames: score only the excess over tolerance (squared) so the
		// gradient pulls off-manifold samples toward the manifold without
		// fighting valid samples that already satisfy rigidity.
		for _, spec := range sfcSpecs {
			refDQ, err := state.FS.TransformToDQ(state.Configuration, spec.frames[0], referenceframe.World)
			if err != nil {
				panic(err)
			}
			refPt := refDQ.Point()
			refOri := refDQ.Orientation()
			for _, name := range spec.frames[1:] {
				dq, err := state.FS.TransformToDQ(state.Configuration, name, referenceframe.World)
				if err != nil {
					panic(err)
				}
				posSq := dq.Point().Sub(refPt).Norm2()
				if posSq > spec.posSqTol {
					score += posSq - spec.posSqTol
				}
				theta := math.Abs(spatialmath.OrientationBetween(refOri, dq.Orientation()).AxisAngles().Theta)
				if theta > spec.oriTol {
					delta := theta - spec.oriTol
					score += delta * delta
				}
			}
		}
		return score
	}
}

// projectOntoConstraints gradient-descends cfg back onto the orientation and
// relative-pose constraint manifold using the given solver and metric (from
// topoProjectionMetric). Returns the projected configuration, or nil when the
// descent fails.
func (psc *PlanSegmentContext) projectOntoConstraints(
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
		psc.pc.LinearizeFSMetric(metric),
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
