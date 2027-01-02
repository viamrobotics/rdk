package armplanning

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/golang/geo/r3"
	"github.com/shirou/gopsutil/v3/mem"
	"go.uber.org/multierr"
	"go.viam.com/utils/trace"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

type tooFarError struct {
	max, want float64
}

func (tfe *tooFarError) Error() string {
	return fmt.Sprintf("asked for a pose too far max: %0.2f, asked for: %0.2f", tfe.max, tfe.want)
}

func (tfe *tooFarError) Is(target error) bool {
	_, ok := target.(*tooFarError)
	return ok
}

var (
	okForSmartCache          = true
	okForSmartCacheBadReason = ""
)

func init() {
	vm, err := mem.VirtualMemory()
	if err != nil {
		panic(err)
	}

	memGB := vm.Total / (1024 * 1024 * 1024)

	if strconv.IntSize < 64 {
		okForSmartCache = false
		okForSmartCacheBadReason = "32-bit system"
	} else if memGB < 2 {
		okForSmartCache = false
		okForSmartCacheBadReason = fmt.Sprintf("not enough ram %v", memGB)
	}
}

// IsTooSmallForCache returns true if we're on a 32-bit system.
func IsTooSmallForCache() bool {
	return !okForSmartCache
}

// kinematicSamples is a list of forward kinematics samples stored column-wise. Sample i reached the
// end effector position points[i] with joint values inputs[i*dof:(i+1)*dof]. Keeping the joint values
// in one array, instead of one allocation per sample, is what keeps millions of samples cheap to hold
// and for the garbage collector to skip over: neither array contains a pointer.
type kinematicSamples struct {
	dof    int
	points []r3.Vector
	inputs []referenceframe.Input
}

// newKinematicSamples returns an empty list for a frame with dof degrees of freedom, with room for
// capacity entries.
func newKinematicSamples(dof, capacity int) kinematicSamples {
	return kinematicSamples{
		dof:    dof,
		points: make([]r3.Vector, 0, capacity),
		inputs: make([]referenceframe.Input, 0, capacity*dof),
	}
}

func (ce *kinematicSamples) add(pt r3.Vector, inputs []referenceframe.Input) {
	ce.points = append(ce.points, pt)
	ce.inputs = append(ce.inputs, inputs...)
}

// inputsAt returns the joint values of entry idx, as a view into the list that must not be modified.
func (ce *kinematicSamples) inputsAt(idx int) []referenceframe.Input {
	return ce.inputs[idx*ce.dof : (idx+1)*ce.dof : (idx+1)*ce.dof]
}

type goalCacheBox struct {
	center  r3.Vector
	samples kinematicSamples
}

func newCacheForFrame(f referenceframe.Frame, logger logging.Logger) (*cacheForFrame, error) {
	ccf := &cacheForFrame{}

	if IsTooSmallForCache() {
		logger.Warnf("%s", "not building cache because "+okForSmartCacheBadReason)
		return ccf, nil
	}

	start := time.Now()

	ccf.dof = len(f.DoF())
	perSize := totalCacheSizeEstimate(ccf.dof) / defaultNumThreads
	for range defaultNumThreads {
		ccf.perThreadEntryBuildCache = append(ccf.perThreadEntryBuildCache, newKinematicSamples(ccf.dof, perSize+1))
	}

	var mainErr error
	var errLock sync.Mutex

	var wg sync.WaitGroup

	for threadIdx := range defaultNumThreads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			values := make([]float64, len(f.DoF()))
			err := ccf.buildCacheHelper(f, values, 0, threadIdx)
			if err != nil {
				errLock.Lock()
				mainErr = multierr.Combine(mainErr, err)
				errLock.Unlock()
			}
		}()
	}

	wg.Wait()

	if mainErr != nil {
		return nil, mainErr
	}

	total := 0
	for _, threadSamples := range ccf.perThreadEntryBuildCache {
		total += len(threadSamples.points)
	}

	logger.Infof("time to do raw building: %v of %d entries (guess %v)", time.Since(start), total, perSize*defaultNumThreads)

	start = time.Now()
	ccf.buildInverseCache()
	logger.Infof("time to buildInverseCache: %v", time.Since(start))

	return ccf, nil
}

type cacheForFrame struct {
	dof                      int
	perThreadEntryBuildCache []kinematicSamples
	totalSize                int

	maxNorm                    float64
	minCartesian, maxCartesian r3.Vector

	// boxes are the non-empty cells of a boxGridDim^3 grid over the cartesian extent of the entries.
	boxes []goalCacheBox
}

// boxGridDim is how many cells the boxes divide each cartesian axis into. The first and last cell are
// the entries exactly at the minimum and maximum.
const boxGridDim = 101

func (cff *cacheForFrame) boxKeyCompute(value, min, max float64) int { //nolint: revive
	x := (value - min) / (max - min)

	// A flat axis (max == min) gives NaN, which converts to an arbitrary int.
	cell := int(x * (boxGridDim - 1))
	if cell < 0 {
		return 0
	}
	if cell > boxGridDim-1 {
		return boxGridDim - 1
	}

	return cell
}

// boxCell returns which cell of the boxGridDim^3 grid a point is in, as a number from 0 to
// boxGridDim^3-1.
func (cff *cacheForFrame) boxCell(point r3.Vector) int {
	x := cff.boxKeyCompute(point.X, cff.minCartesian.X, cff.maxCartesian.X)
	y := cff.boxKeyCompute(point.Y, cff.minCartesian.Y, cff.maxCartesian.Y)
	z := cff.boxKeyCompute(point.Z, cff.minCartesian.Z, cff.maxCartesian.Z)
	return (x*boxGridDim+y)*boxGridDim + z
}

var (
	armJogRatios   = []float64{120, 48, 16}
	defaultDivisor = 10.0
	minArmDoF      = 6
)

// jogDivisorFor returns how many steps the cache divides a joint's range into. Frames with at least
// minArmDoF degrees of freedom are assumed to be arms: only the first joints are swept and the rest
// are held at the midpoint of their range, which is a divisor of 0.
func jogDivisorFor(dof, joint int) float64 {
	if dof < minArmDoF {
		return defaultDivisor
	}
	if joint < len(armJogRatios) {
		return armJogRatios[joint]
	}
	return 0
}

func totalCacheSizeEstimate(dof int) int {
	l := 1.0
	for joint := range dof {
		l *= 1 + jogDivisorFor(dof, joint)
	}
	return int(l)
}

func (cff *cacheForFrame) buildCacheHelper(f referenceframe.Frame, values []float64, joint, t int) error {
	limits := f.DoF()

	if joint > len(limits) {
		panic(fmt.Errorf("joint: %d > len(limits): %d", joint, len(limits)))
	}

	if joint == len(limits) {
		return cff.addToCache(f, values, t)
	}

	//nolint: revive
	min, max, r := limits[joint].GoodLimits()
	values[joint] = min

	jogDivisor := jogDivisorFor(len(limits), joint)
	jog := (r / jogDivisor) * .9999
	if jogDivisor == 0 {
		jog = r
		values[joint] = (min + max) / 2
	}
	if jog == 0 {
		// min == max -- set a value such that the for-loop terminates.
		jog = 1
	}

	x := 0
	for values[joint] <= max {
		if joint > 0 || t < 0 || x%defaultNumThreads == t {
			err := cff.buildCacheHelper(f, values, joint+1, t)
			if err != nil {
				return err
			}
		}

		values[joint] += jog
		x++
	}
	return nil
}

func (cff *cacheForFrame) addToCache(frame referenceframe.Frame, inputsNotMine []float64, t int) error {
	p, err := frame.Transform(inputsNotMine)
	if err != nil {
		return err
	}

	cff.perThreadEntryBuildCache[t].add(p.Point(), inputsNotMine)

	return nil
}

func (cff *cacheForFrame) buildInverseCache() {
	cff.boxes = nil
	cff.totalSize = 0

	for _, threadSamples := range cff.perThreadEntryBuildCache {
		for _, point := range threadSamples.points {
			cff.minCartesian.X = min(cff.minCartesian.X, point.X)
			cff.minCartesian.Y = min(cff.minCartesian.Y, point.Y)
			cff.minCartesian.Z = min(cff.minCartesian.Z, point.Z)

			cff.maxCartesian.X = max(cff.maxCartesian.X, point.X)
			cff.maxCartesian.Y = max(cff.maxCartesian.Y, point.Y)
			cff.maxCartesian.Z = max(cff.maxCartesian.Z, point.Z)

			cff.totalSize++
		}
	}

	cff.maxNorm = 0.0

	// Count how many entries land in each box first, so each box's arrays are allocated once at
	// their final size. There are hundreds of thousands of cells, this optimization has merit.
	boxIdxOfCell := make([]int32, boxGridDim*boxGridDim*boxGridDim) // box index + 1, 0 for no box yet
	var counts []int
	boxOf := make([][]int32, len(cff.perThreadEntryBuildCache))
	for threadIdx, threadSamples := range cff.perThreadEntryBuildCache {
		boxOf[threadIdx] = make([]int32, len(threadSamples.points))
		for idx, pt := range threadSamples.points {
			cell := cff.boxCell(pt)
			boxIdx := boxIdxOfCell[cell] - 1
			if boxIdx < 0 {
				cff.boxes = append(cff.boxes, goalCacheBox{})
				counts = append(counts, 0)
				boxIdx = int32(len(cff.boxes) - 1)
				boxIdxOfCell[cell] = boxIdx + 1
			}
			boxOf[threadIdx][idx] = boxIdx
			counts[boxIdx]++

			cff.boxes[boxIdx].center = cff.boxes[boxIdx].center.Add(pt)

			cff.maxNorm = max(cff.maxNorm, pt.Norm())
		}
	}

	cff.boxes = slices.Clip(cff.boxes)
	for boxIdx := range cff.boxes {
		box := &cff.boxes[boxIdx]
		box.samples = newKinematicSamples(cff.dof, counts[boxIdx])
		box.center = box.center.Mul(1.0 / float64(counts[boxIdx]))
	}

	for threadIdx, threadSamples := range cff.perThreadEntryBuildCache {
		for idx, pt := range threadSamples.points {
			cff.boxes[boxOf[threadIdx][idx]].samples.add(pt, threadSamples.inputsAt(idx))
		}
	}

	cff.perThreadEntryBuildCache = nil
}

func (cff *cacheForFrame) findBoxes(goalPose spatialmath.Pose) []*goalCacheBox {
	type e struct {
		b *goalCacheBox
		d float64
	}

	goalPoint := goalPose.Point()

	best := []e{}
	bestScore := cff.minCartesian.Distance(cff.maxCartesian) / 20

	for boxIdx := range cff.boxes {
		box := &cff.boxes[boxIdx]
		d := goalPoint.Distance(box.center)
		if d > bestScore*10 {
			continue
		}
		bestScore = min(d, bestScore)
		best = append(best, e{box, d})
	}

	sort.Slice(best, func(a, b int) bool {
		return best[a].d < best[b].d
	})

	boxes := []*goalCacheBox{}

	for i := 0; i < 100 && i < len(best); i++ {
		boxes = append(boxes, best[i].b)
	}

	return boxes
}

type smartSeedCache struct {
	fs *referenceframe.FrameSystem

	rawCache map[string]*cacheForFrame
}

func (ssc *smartSeedCache) findMovingInfo(inputs *referenceframe.LinearInputs,
	goalFrame string, goalPIF *referenceframe.PoseInFrame,
) (string, spatialmath.Pose, error) {
	var err error
	frame := ssc.fs.Frame(goalFrame)
	if frame == nil {
		return "", nil, fmt.Errorf("no frame for %v", goalFrame)
	}
	for {
		if len(frame.DoF()) > 0 {
			break
		}
		if frame == ssc.fs.World() {
			return "", nil, fmt.Errorf("hit world, and no moving parts when looking to move %s", goalFrame)
		}
		frame, err = ssc.fs.Parent(frame)
		if err != nil {
			return "", nil, err
		}
	}

	{
		p, err := ssc.fs.Parent(frame)
		if err != nil {
			return "", nil, err
		}
		for p != ssc.fs.World() {
			if len(p.DoF()) > 0 {
				return "", nil, fmt.Errorf("frame %s has a parent %s which moves, can't use smart seeds",
					frame.Name(), p.Name())
			}
			p, err = ssc.fs.Parent(p)
			if err != nil {
				return "", nil, err
			}
		}
	}

	// there are 3 frames at play here
	// 1) the frame the goal is specified in
	// 2) the frame of the thing we want to move
	// 3) the frame of the actuating component

	f2w1DQ, err := ssc.fs.GetFrameToWorldTransform(inputs, ssc.fs.Frame(goalPIF.Parent()))
	if err != nil {
		return "", nil, err
	}
	f2w2DQ, err := ssc.fs.GetFrameToWorldTransform(inputs, ssc.fs.Frame(goalFrame))
	if err != nil {
		return "", nil, err
	}
	f2w3DQ, err := ssc.fs.GetFrameToWorldTransform(inputs, ssc.fs.Frame(frame.Name()))
	if err != nil {
		return "", nil, err
	}

	goalInWorld := spatialmath.Compose(goalPIF.Pose(), &spatialmath.DualQuaternion{f2w1DQ})
	offset := spatialmath.PoseBetween(
		&spatialmath.DualQuaternion{f2w2DQ},
		&spatialmath.DualQuaternion{f2w3DQ},
	)

	newPose := spatialmath.Compose(goalInWorld, offset)

	// The smart seed cache stores FK results from frame.Transform(), which are in the frame's
	// parent coordinate system. Transform newPose from world coordinates to that system so the
	// norm check and distance comparisons in findSeedsForFrame are correct.
	parentFrame, err := ssc.fs.Parent(frame)
	if err != nil {
		return "", nil, err
	}
	if parentFrame != ssc.fs.World() {
		parentWorldDQ, err := ssc.fs.GetFrameToWorldTransform(inputs, parentFrame)
		if err != nil {
			return "", nil, err
		}
		newPose = spatialmath.PoseBetween(&spatialmath.DualQuaternion{parentWorldDQ}, newPose)
	}

	return frame.Name(), newPose, nil
}

func (ssc *smartSeedCache) findSeed(ctx context.Context,
	goal referenceframe.FrameSystemPoses,
	start *referenceframe.LinearInputs,
	logger logging.Logger,
) (*referenceframe.LinearInputs, error) {
	ss, _, err := ssc.findSeeds(ctx, goal, start, 1, logger)
	if err != nil {
		return nil, err
	}
	if len(ss) == 0 {
		return start, nil
	}
	return ss[0], nil
}

func (ssc *smartSeedCache) findSeeds(ctx context.Context,
	goal referenceframe.FrameSystemPoses,
	start *referenceframe.LinearInputs,
	maxSeeds int,
	logger logging.Logger,
) ([]*referenceframe.LinearInputs, []float64, error) {
	_, span := trace.StartSpan(ctx, "smartSeedCache::findSeeds")
	defer span.End()

	if IsTooSmallForCache() {
		return nil, nil, nil
	}

	if len(goal) > 1 {
		return nil, nil, fmt.Errorf("smartSeedCache findSeed only works with 1 goal for now")
	}

	logger.CDebugf(ctx, "findSeeds goal: %v", goal)

	goalFrame := ""
	var goalPIF *referenceframe.PoseInFrame

	for k, v := range goal {
		goalFrame = k
		goalPIF = v
	}

	movingFrame, movingPose, err := ssc.findMovingInfo(start, goalFrame, goalPIF)
	if err != nil {
		return nil, nil, err
	}

	logger.CDebugf(ctx, "goalPIF: %v movingFrame: %v movingPose: %v", goalPIF, movingFrame, movingPose)
	seeds, divisors, err := ssc.findSeedsForFrame(movingFrame, start.Get(movingFrame), movingPose, maxSeeds, logger)
	if err != nil {
		return nil, nil, err
	}

	fullSeeds := []*referenceframe.LinearInputs{}
	for _, s := range seeds {
		i := referenceframe.NewLinearInputs()
		for k, v := range start.Items() {
			i.Put(k, v)
		}
		i.Put(movingFrame, s)
		fullSeeds = append(fullSeeds, i)
	}

	fullDivisors := start.CopyWithZeros()
	fullDivisors.Put(movingFrame, divisors)

	return fullSeeds, fullDivisors.GetLinearizedInputs(), nil
}

// selectMostVariableEntries selects n entries from the given slice with maximum variability in joint positions
func selectMostVariableEntries(entries []entry, n int) []entry {
	if len(entries) <= n {
		return entries
	}

	selected := make([]entry, 0, n)
	remaining := make([]entry, len(entries))
	copy(remaining, entries)

	// Start with the first entry (best by distance/cost)
	selected = append(selected, remaining[0])
	remaining = remaining[1:]

	// For each subsequent selection, pick the entry that maximizes total variability
	for len(selected) < n && len(remaining) > 0 {
		bestIdx := 0
		bestVariability := -1.0

		for i, candidate := range remaining {
			// Calculate minimum distance to any already selected entry
			minDist := math.MaxFloat64
			for _, sel := range selected {
				dist := myCost(candidate.inputs, sel.inputs)
				if dist < minDist {
					minDist = dist
				}
			}
			// Select the candidate with the maximum minimum distance (most diverse)
			if minDist > bestVariability {
				bestVariability = minDist
				bestIdx = i
			}
		}

		selected = append(selected, remaining[bestIdx])
		// Remove selected entry from remaining
		remaining = append(remaining[:bestIdx], remaining[bestIdx+1:]...)
	}

	return selected
}

type entry struct {
	// inputs is a view into the cache's joint values, and must not be modified.
	inputs   []referenceframe.Input
	distance float64
	cost     float64
}

func myDistance(start, end r3.Vector) float64 {
	return end.Distance(start)
}

func myCost(start, end []float64) float64 {
	cost := 0.0
	m := 1.0
	for i, s := range start {
		d := math.Abs(end[i] - s)
		cost += (d * m)
		if len(start) == 6 {
			m *= .5
		}
	}
	return cost
}

func (ssc *smartSeedCache) findSeedsForFrame(
	frameName string,
	start []referenceframe.Input,
	goalPose spatialmath.Pose,
	maxSeeds int,
	logger logging.Logger,
) ([][]referenceframe.Input, []float64, error) {
	frame := ssc.fs.Frame(frameName)
	if frame == nil {
		return nil, nil, fmt.Errorf("no frame %s", frameName)
	}

	goalPoint := goalPose.Point()
	n := goalPoint.Norm()
	logger.Infof("findSeedsForFrame: %s goalPose: %v start: %v norm: %0.2f maxNorm: %0.2f",
		frameName, goalPose, logging.FloatArrayFormat{"", start}, n, ssc.rawCache[frameName].maxNorm)

	if n > ssc.rawCache[frameName].maxNorm {
		return nil, nil, &tooFarError{ssc.rawCache[frameName].maxNorm, n}
	}

	startPose, err := frame.Transform(start)
	if err != nil {
		return nil, nil, err
	}

	startDistance := myDistance(startPose.Point(), goalPoint)

	best := []entry{}

	boxes := ssc.rawCache[frameName].findBoxes(goalPose)

	logger.Debugf("startDistance: %v num boxes: %d", startDistance, len(boxes))

	for _, box := range boxes {
		for idx, pt := range box.samples.points {
			distance := myDistance(goalPoint, pt)
			if distance > startDistance {
				// we're further than we started, so don't bother
				continue
			}

			inputs := box.samples.inputsAt(idx)
			cost := myCost(start, inputs)
			best = append(best, entry{inputs, distance, cost})
		}
	}

	if len(best) == 0 {
		return nil, nil, nil
	}

	// sort by distance then cut

	sort.Slice(best, func(i, j int) bool {
		return best[i].distance < best[j].distance
	})

	cutIdx := 0
	cutDistance := max(1, 2*best[0].distance)
	for cutIdx < len(best) {
		if best[cutIdx].distance > cutDistance {
			break
		}
		cutIdx++
	}

	logger.Debugf("\t len(best): %d cutIdx: %d best distance: %0.2f cutDistance: %0.2f", len(best), cutIdx, best[0].distance, cutDistance)

	best = best[0:cutIdx]

	// sort by cst then cut
	sort.Slice(best, func(i, j int) bool {
		return best[i].cost < best[j].cost
	})

	cutIdx = 0
	costCut := max(3, 5*best[0].cost)
	for cutIdx < len(best) {
		if best[cutIdx].cost > costCut {
			break
		}
		cutIdx++
	}

	logger.Debugf("\t len(best): %d cutIdx: %d best cost: %0.2f costCut: %0.2f", len(best), cutIdx, best[0].cost, costCut)

	best = best[0:cutIdx]

	if maxSeeds <= 0 {
		maxSeeds = len(best)
	}

	if maxSeeds < len(best) {
		// now randomize a bit to get a good set to work with
		best = selectMostVariableEntries(best, maxSeeds)
	}

	var divisors []float64
	if len(frame.DoF()) >= minArmDoF {
		for j := range frame.DoF() {
			r := jogDivisorFor(len(frame.DoF()), j)
			if j >= 2 {
				divisors = append(divisors, 1)
			} else if r == 0 {
				divisors = append(divisors, 1)
			} else {
				// Window must span at least one cache bucket on each side of
				// the seed (spacing ≈ r/jogRatio). 2/(r+1) only covered ~2
				// buckets total, leaving targets that happened to fall 2-3
				// buckets from the nearest seed unreachable; 3/(r+1) gives a
				// safer ±1.5-bucket envelope. Verified by TestSmartSeedPallette2.
				divisors = append(divisors, min(1, 3/(r+1)))
			}
		}
	} else {
		for range len(frame.DoF()) {
			divisors = append(divisors, 1/(1+defaultDivisor))
		}
	}

	ret := [][]referenceframe.Input{}
	for i := 0; i < len(best) && i < maxSeeds; i++ {
		e := best[i]
		logger.Debugf("dist: %02.f cost: %0.2f %v", e.distance, e.cost, logging.FloatArrayFormat{"%0.2f", e.inputs})

		similar := false
		for _, other := range ret {
			if similiarInputs(e.inputs, other, divisors, frame.DoF()) {
				logger.Debugf("\t skipping %v", logging.FloatArrayFormat{"%0.2f", other})
				similar = true
				break
			}
		}
		if similar {
			continue
		}
		ret = append(ret, slices.Clone(e.inputs))
	}

	return ret, divisors, nil
}

func similiarInputs(a, b []referenceframe.Input, divisors []float64, limits []referenceframe.Limit) bool {
	for i, l := range limits {
		_, _, r := l.GoodLimits()
		d := math.Abs((a[i] - b[i]) / r)
		if d > divisors[i] {
			return false
		}
	}
	return true
}

var (
	sscCache         = map[int]*cacheForFrame{}
	sscCacheLock     sync.Mutex
	cacheBuildLogger = logging.NewLogger("smart-seed-cache-build")
)

// ClearSeedCache discards all cached smart-seed data. Call this between planning
// requests that may use different frame systems to avoid stale cache entries.
func ClearSeedCache() {
	sscCacheLock.Lock()
	sscCache = map[int]*cacheForFrame{}
	sscCacheLock.Unlock()
}

func (ssc *smartSeedCache) buildCacheForFrame(frameName string, logger logging.Logger) error {
	var err error

	f := ssc.fs.Frame(frameName)
	if f == nil {
		return fmt.Errorf("no frame: %s", f)
	}

	if len(f.DoF()) == 0 {
		return nil
	}

	hash := f.Hash()

	sscCacheLock.Lock()
	ccf, ok := sscCache[hash]
	sscCacheLock.Unlock()

	if !ok {
		start := time.Now()
		ccf, err = newCacheForFrame(f, logger)
		if err != nil {
			return err
		}

		cacheBuildLogger.Infof("time to build: %v for: %v size: %d", time.Since(start), frameName, ccf.totalSize)

		sscCacheLock.Lock()
		sscCache[hash] = ccf
		sscCacheLock.Unlock()
	}

	ssc.rawCache[frameName] = ccf

	return nil
}

func (ssc *smartSeedCache) buildCache(logger logging.Logger) error {
	logger.Infof("buildCache # of frames: %d", len(ssc.fs.FrameNames()))

	ssc.rawCache = map[string]*cacheForFrame{}

	for _, frameName := range ssc.fs.FrameNames() {
		err := ssc.buildCacheForFrame(frameName, logger)
		if err != nil {
			return fmt.Errorf("cannot build cache for frame: %s %w", frameName, err)
		}
	}

	return nil
}

func smartSeed(fs *referenceframe.FrameSystem, logger logging.Logger) (*smartSeedCache, error) {
	if fs == nil {
		return nil, fmt.Errorf("cannot build smart seed cache with nil FrameSystem")
	}
	c := &smartSeedCache{
		fs: fs,
	}

	err := c.buildCache(logger)
	if err != nil {
		return nil, err
	}

	return c, nil
}

// PrepSmartSeed preps the cache for a FrameSystem.
func PrepSmartSeed(fs *referenceframe.FrameSystem, logger logging.Logger) error {
	_, err := smartSeed(fs, logger)
	return err
}
