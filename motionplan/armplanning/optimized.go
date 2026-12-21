package armplanning

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"slices"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
)

var ikTiming time.Duration
var evalFinalTiming time.Duration
var evalEdgesTiming time.Duration
var evalNudgeTiming time.Duration
var verifyingTiming time.Duration
var bestPathTiming time.Duration

type UnitOfWork func(context.Context)

// generateRandomPositions generates a random set of positions within the limits of this solver.
func generateRandomPositionsPackedLimits(randSeed *rand.Rand, bounds []referenceframe.Limit) []float64 {
	pos := make([]float64, len(bounds))
	for idx, bound := range bounds {
		lb := bound.Min
		ub := bound.Max

		if lb == math.Inf(-1) {
			lb = -999
		}
		if ub == math.Inf(1) {
			ub = 999
		}

		jRange := math.Abs(ub - lb)
		// Note that rand is unseeded and so will produce the same sequence of floats every time
		// However, since this will presumably happen at different positions to different joints, this shouldn't matter
		pos[idx] = randSeed.Float64()*jRange + lb
	}
	return pos
}

func roundFloat(val float64, precision uint) float64 {
	ratio := math.Pow(10, float64(precision))
	return math.Round(val*ratio) / ratio
}

func hashLinearInputsRounded(floats []float64) uint64 {
	for idx, val := range floats {
		floats[idx] = roundFloat(val, 3)
	}

	hasher := fnv.New64a()
	var buf [8]byte
	for _, f := range floats {
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
		_, _ = hasher.Write(buf[:])
	}
	return hasher.Sum64()
}

// Edge is incrementally updated.
type Edge struct {
	Node     *GraphNode
	CameFrom *GraphNode

	Segment motionplan.SegmentFS
	Cost    *float64

	Psc *PlanSegmentContext
	// true iff the path to the final configuration is valid. Only evaluted after
	// `GraphNode.CheckFinal` is true.
	CheckPath    *bool
	CheckPathErr error
	Nudge        *[]*referenceframe.LinearInputs
	Smoothed     []referenceframe.FrameSystemInputs
	CBIRRT       [][]referenceframe.Input
}

func (edge *Edge) ToJointPositions() []referenceframe.FrameSystemInputs {
	if edge.CameFrom == nil {
		panic("fuuuh")
	}

	// If the path is valid (or not yet checked), we return a straight-line in jointspace path.
	if edge.CheckPath == nil || *edge.CheckPath || edge.Nudge == nil {
		return []referenceframe.FrameSystemInputs{edge.Node.ConfigLI.ToFrameSystemInputs()}
	}

	// If the SLJS (straight-line in joint-space) path is not valid, see if we've nudged.
	if edge.Nudge != nil {
		if len(*edge.Nudge) == 0 {
			// fmt.Println("Linear:", edge.Node.Layer.Request.Constraints.LinearConstraint != nil,
			//  	"Orientation:", edge.Node.Layer.Request.Constraints.OrientationConstraint != nil)
			return []referenceframe.FrameSystemInputs{edge.Node.ConfigLI.ToFrameSystemInputs()}
		}

		psc, err := NewPlanSegmentContext(
			context.Background(), edge.Node.Layer.Pc, edge.CameFrom.ConfigLI, edge.Node.Layer.GoalPoses)
		if err != nil {
			panic("boo")
		}

		if edge.Smoothed != nil {
			return edge.Smoothed
		}

		steps, _, err := smoothPath(context.Background(), psc, *edge.Nudge)
		if err != nil {
			panic(err)
		}
		//fmt.Println("Nudge. Smoothed size:", len(steps))

		edge.Smoothed = make([]referenceframe.FrameSystemInputs, len(steps))
		for idx, step := range steps {
			edge.Smoothed[idx] = step.ToFrameSystemInputs()
		}
		return edge.Smoothed
	}

	if edge.Node.Layer.Request.Constraints.LinearConstraint == nil &&
		edge.Node.Layer.Request.Constraints.OrientationConstraint == nil {
		fmt.Println("Bad case:", edge.CameFrom.Layer.Id)
		panic(edge.CheckPathErr.Error())
	}

	return []referenceframe.FrameSystemInputs{edge.Node.ConfigLI.ToFrameSystemInputs()}
}

func (edge *Edge) String() string {
	checkPathVal := "nil"
	if edge.CheckPath != nil {
		checkPathVal = fmt.Sprintf("%v", *edge.CheckPath)
	}

	nudgeVal := ""
	if edge.Nudge == nil {
		nudgeVal = "nil"
	} else {
		nudgeVal = fmt.Sprintf("%v", len(*edge.Nudge))
	}

	return fmt.Sprintf("Layer: %v -> %v CheckPath: %v CheckPathErr: %v Nudge: %v",
		edge.CameFrom.Layer.Id, edge.Node.Layer.Id,
		checkPathVal, edge.CheckPathErr, nudgeVal)
}

type GraphNode struct {
	// Config represents a solution to the request at `GraphNode.Layer.Request`
	ConfigLI     *referenceframe.LinearInputs
	CheckFinal   *bool
	Hash         uint64
	BestCost     float64
	BestCameFrom *GraphNode

	// An edge between this node and each node in the prior layer. The edge stores information such
	// as the cost as well as checkPath results.
	BackEdge map[uint64]*Edge
	Layer    *Layer
	stateFS  motionplan.StateFS
}

func (gn *GraphNode) GetHash() uint64 {
	return hashLinearInputsRounded(gn.ConfigLI.GetLinearizedInputs())
}

func (gn *GraphNode) Path() (motionplan.Trajectory, []*Edge) {
	if gn == nil {
		return nil, nil
	}

	pathPrefix, edgePrefix := gn.BestCameFrom.Path()
	if gn.Layer.prev != nil && gn.BestCameFrom == nil {
		fmt.Println("First?", gn.ConfigLI)
		fmt.Println("BestCost:", gn.BestCost, "BestCameFrom:", gn.BestCameFrom)
		fmt.Println("Prev layer?", gn.Layer.prev)
	}

	if gn.Layer.prev == nil {
		// The first layer/start state adds its config to the path. But there's no edge to add.
		return append(pathPrefix, gn.ConfigLI.ToFrameSystemInputs()), edgePrefix
	}

	if gn.BackEdge == nil || gn.BestCameFrom == nil {
		fmt.Println("Nil backedge. LayerID:", gn.Layer.Id, "BestCameFrom:", gn.BestCameFrom)
	}
	backEdge := gn.BackEdge[gn.BestCameFrom.Hash]
	if backEdge.CheckPath != nil && *backEdge.CheckPath == false && backEdge.Nudge != nil && len(*backEdge.Nudge) == 0 {
		panic("best came from has invalid backedge")
	}

	edgePrefix = append(edgePrefix, backEdge)
	return append(pathPrefix, backEdge.ToJointPositions()...), edgePrefix
}

func (gn *GraphNode) PathString(lis *referenceframe.LinearInputsSchema) []string {
	if gn == nil {
		return nil
	}

	return append(gn.BestCameFrom.PathString(lis),
		fmt.Sprintf("Cost: %v Inputs: %v", gn.BestCost, gn.ConfigLI.ToFrameSystemInputs()))
}

func LinearizeFSMetric(lis *referenceframe.LinearInputsSchema, fs *referenceframe.FrameSystem, metric motionplan.StateFSMetric) ik.CostFunc {
	return func(ctx context.Context, linearizedInputs []float64) float64 {
		conf, err := lis.FloatsToInputs(linearizedInputs)
		if err != nil {
			return math.Inf(1)
		}

		return metric(&motionplan.StateFS{
			Configuration: conf,
			FS:            fs,
		})
	}
}

// Layers map 1-1 with goal poses. There may be multiple configurations that satisfy that pose. This
// structure keeps track of those solutions and can be useful in determining if more effort is
// likely to yield more answers.
type Layer struct {
	Id int
	// A Request may span multiple consecutive Layers. This is when a request has a linear
	// constraint.
	Request *PlanRequest
	Pc      *PlanContext

	// The goal pose of this layer. When the input `Request` has multiple goals, or there's linear
	// constraint, this will just be one of the goals towards satisfying the input `Request`.
	GoalPoses referenceframe.FrameSystemPoses

	// Solutions contains nodes/configurations that all result in the `Goal` state.
	Solutions []*GraphNode
	// solMap is used to deduplicate solutions that are similar. It is a map keyed by a hash of
	// truncated floats of the value `GraphNode.Config`.
	solMap map[uint64]*GraphNode

	// Used to generate more `Solutions`.
	IK struct {
		Solver         *ik.NloptProblem
		Solves         int
		UniqueFamilies int
		// pointer to prior layer
		// seed cache?
		SeedCacheSearches   int
		BestCostSearches    int
		RandomStartSearches int // just get rid of random searches?
	}

	// We keep a double-linked list such that we can just pass around `Layer` objects rather than
	// indexes into the graph's slice of layers.
	prev, next *Layer

	logger logging.Logger
}

func (layer *Layer) HasCosts() bool {
	if layer.prev == nil {
		// We are the start layer. Our cost is 0.
		return true
	}

	if len(layer.Solutions) == 0 {
		// If we have no nodes, there cannot be a path through us.
		return false
	}

	// If one node has a cost, all nodes do. We don't use backpointers here as they are trickier. In
	// that the edge may be impossible to traverse (fails a constraint). Which is represented by a
	// large, pseudo-infinite cost. But may be a nil back-pointer.
	return layer.Solutions[0].BestCost > 0.0
}

func (layer *Layer) BestCost() (float64, []float64) {
	if layer.prev == nil {
		// We are the start layer. Our cost is 0.
		return 0.0, layer.Solutions[0].ConfigLI.GetLinearizedInputs()
	}

	if len(layer.Solutions) == 0 || layer.Solutions[0].BestCost < 0.0 {
		// If any node/solution does not have a cost, none of them have a cost.
		return -1.0, nil
	}

	bestCost := -1.0
	var bestConfig []float64
	for _, sol := range layer.Solutions {
		if bestCost < 0.0 || sol.BestCost < bestCost {
			bestCost = sol.BestCost
			bestConfig = sol.ConfigLI.GetLinearizedInputs()
		}
	}

	return bestCost, bestConfig
}

func NewLayer(
	layerId int,
	pc *PlanContext,
	actualGoalPose referenceframe.FrameSystemPoses,
	minFunc ik.CostFunc,
	logger logging.Logger,
) *Layer {
	ret := &Layer{
		Id:        layerId,
		Pc:        pc,
		GoalPoses: actualGoalPose,
		solMap:    make(map[uint64]*GraphNode),
		logger:    logger,
	}
	ret.Request = ret.Pc.request

	var err error
	ret.IK.Solver, err = ik.NewNloptProblem(logger, minFunc, pc.lis.GetLimits())
	if err != nil {
		panic(err)
	}

	return ret
}

// Close frees the nlopt solvers of every node in the layer.
func (layer *Layer) Close() {
	if layer != nil && layer.IK.Solver != nil {
		layer.IK.Solver.Close()
	}
}

// GetGraphNode returns the node for solution, creating it if the layer has not seen it. Only on
// creation are logger, minFunc and limits used, to build the node's IK optimizer.
//
// The bool is whether the node already existed.
func (layer *Layer) GetGraphNode(solution []float64) (*GraphNode, bool) {
	if layer == nil {
		panic("wtf")
	}

	key := hashLinearInputsRounded(solution)
	if node, exists := layer.solMap[key]; exists {
		return node, true
	}

	li := layer.Pc.lis.MustFloatsToInputs(solution)
	ret := &GraphNode{
		ConfigLI: li,
		Hash:     key,
		// We don't pass in the *GraphNode this solution came from. Because that's the natural
		// API. Just leave as a sentinel value which the updating code will understanding.
		BestCost: -1,
		BackEdge: make(map[uint64]*Edge),
		Layer:    layer,
		stateFS: motionplan.StateFS{
			Configuration: li,
			FS:            layer.Request.FrameSystem,
		},
	}
	layer.solMap[key] = ret
	layer.Solutions = append(layer.Solutions, ret)

	var prevNodes []*GraphNode
	if layer.prev != nil {
		prevNodes = layer.prev.Solutions
	}

	for _, prevNode := range prevNodes {
		// fmt.Println("Layer:", layer.Id, "Prev:", layer.prev != nil, "PC:", layer.prev.Pc != nil)
		ret.BackEdge[prevNode.Hash] = &Edge{
			Node:     ret,
			CameFrom: prevNode,
			Segment: motionplan.SegmentFS{
				StartConfiguration: prevNode.ConfigLI,
				EndConfiguration:   layer.Pc.lis.MustFloatsToInputs(solution),
				FS:                 layer.Request.FrameSystem,
			},
		}
	}

	var nextNodes []*GraphNode
	if layer.next != nil {
		nextNodes = layer.next.Solutions
	}

	for _, nextNode := range nextNodes {
		nextNode.BackEdge[ret.Hash] = &Edge{
			Node:     nextNode,
			CameFrom: ret,
			Segment: motionplan.SegmentFS{
				StartConfiguration: ret.ConfigLI,
				EndConfiguration:   nextNode.ConfigLI,
				FS:                 layer.next.Request.FrameSystem,
			},
		}
	}

	return ret, false
}

type GraphIK struct {
	rng                *rand.Rand
	TotalSolves        int
	SinceLastSuccess   int
	SinceScoreImproved int
}

type WeightedBipartiteGraph struct {
	Layers []*Layer
	// pc     *PlanContext

	IK GraphIK
}

type myNumeric interface{ ~int | ~float64 }

func myMin[T myNumeric](left, right T) T {
	if left < 0 || right < left {
		return right
	}

	return left
}

func myMax[T myNumeric](left, right T) T {
	if left < 0 || right > left {
		return right
	}

	return left
}

func (graph *WeightedBipartiteGraph) PrintState() {
	return

	type bound struct {
		left, right int
	}

	// create a compressed form of which layers have costs. Instead of writing `[0, 1, 2, 8]`. Just write `[0-2, 8]
	var layersWithCosts []bound
	// layer 0 has a cost. set runningCost to true and start at layer 1.
	runningCost := 0
	for idx := 1; idx < len(graph.Layers); idx++ {
		layer := graph.Layers[idx]
		if runningCost > -1 && !layer.HasCosts() {
			layersWithCosts = append(layersWithCosts, bound{runningCost, idx - 1})
			runningCost = -1
			continue
		}

		if runningCost == -1 && layer.HasCosts() {
			runningCost = idx
		}
	}

	if runningCost > -1 {
		layersWithCosts = append(layersWithCosts, bound{runningCost, len(graph.Layers) - 1})
	}

	if len(layersWithCosts) == 1 &&
		layersWithCosts[0].left == 0 && layersWithCosts[0].right == len(graph.Layers)-1 {
		if graph.IK.SinceLastSuccess > 0 {
			// Less spam. Can just success rate by the jump in total IKs.
			return
		}

		// We have a path. Give some metrics.
		bestCost := -1.0
		for _, candidateEndConfig := range graph.LastLayer().Solutions {
			if bestCost < 0.0 || candidateEndConfig.BestCost < bestCost {
				bestCost = candidateEndConfig.BestCost
			}
		}
		// fmt.Println("Cost:", bestCost)

		minSols, maxSols, minIks, maxIks, totIks := -1, -1, -1, -1, 0.0
		for _, layer := range graph.Layers[1:] {
			minSols = myMin(minSols, len(layer.Solutions))
			maxSols = myMax(maxSols, len(layer.Solutions))
			minIks = myMin(minIks, layer.IK.Solves)
			maxIks = myMin(maxIks, layer.IK.Solves)
			totIks += float64(layer.IK.Solves)
		}

		// fmt.Printf("SinceScoreImproved: %v MinSols: %v MaxSols: %v MinIks: %v MaxIks: %v TotIks: %v AvgIks: %v\n",
		//  	graph.IK.SinceScoreImproved, minSols, maxSols, minIks, maxIks, totIks, totIks/float64(len(graph.Layers)-1))
	} else {
		// Still looking for a path.
		for idx, run := range layersWithCosts {
			if idx == 0 {
				fmt.Print("[")
			}
			if run.left == run.right {
				fmt.Print(run.left)
			} else {
				fmt.Printf("%d-%d", run.left, run.right)
			}
			if idx+1 < len(layersWithCosts) {
				fmt.Print(", ")
			}
		}
		fmt.Printf("]/%v\n", len(graph.Layers))
	}
}

// BestPotentialPathPossiblyUnverified can return an unverified solution. But will not return a
// solution to be verified as invalid.
func (graph *WeightedBipartiteGraph) BestPotentialPathPossiblyUnverified() (motionplan.Trajectory, []*Edge) {
	start := time.Now()
	defer func() {
		bestPathTiming += time.Since(start)
	}()

	var ret *GraphNode
	for _, candidateEndState := range graph.LastLayer().Solutions {
		// If this node is disconnected or the end configuration is invalid, move onto the next
		// candidate.
		if candidateEndState.BestCost < 0 ||
			(candidateEndState.CheckFinal != nil && *candidateEndState.CheckFinal == false) {
			continue
		}

		if ret == nil || candidateEndState.BestCost < ret.BestCost {
			ret = candidateEndState
		}
	}
	if ret == nil {
		return nil, nil
	}

	return ret.Path()
}

func (graph *WeightedBipartiteGraph) PathString() []string {
	var ret *GraphNode
	for _, candidateEndState := range graph.LastLayer().Solutions {
		if candidateEndState.BestCost < 0 {
			continue
		}

		// fmt.Println("Ret nil?", ret == nil, "Candidate cost?", candidateEndState.BestCost)
		if ret == nil || candidateEndState.BestCost < ret.BestCost {
			ret = candidateEndState
		}
	}
	if ret == nil {
		//fmt.Println("Returning nil")
		return nil
	}

	return ret.PathString(ret.Layer.Pc.lis)
}

// Close frees the nlopt solvers of every layer.
func (graph *WeightedBipartiteGraph) Close() {
	for idx := range graph.Layers {
		graph.Layers[idx].Close()
	}
}

func expandIKFamilyRec(inputs []float64, limits []referenceframe.Limit, revolutes []bool, acc *[][]float64, inpIdx int) {
	if inpIdx == len(inputs) {
		answer := make([]float64, len(inputs))
		copy(answer, inputs)
		*acc = append(*acc, answer)
		return
	}

	// Add solutions where this input stays the same.
	expandIKFamilyRec(inputs, limits, revolutes, acc, inpIdx+1)
	if !revolutes[inpIdx] {
		// If this input is not revolute, this input is fixed. From the prior recursive call, there
		// are no new answers to add.
		return
	}

	// This input is revolute, compute all combinations where this input gets all possible 2pi
	// revolutions.
	origVal := inputs[inpIdx]
	limit := limits[inpIdx]
	// A 4pi range (-2pi -> 2pi) requires `twoPiStepsAway` to go up to 2. As a starting position
	// of -2pi should expand into 0 and 2pi.
	for incVal := origVal + (2 * math.Pi); incVal <= limit.Max; incVal += (2 * math.Pi) {
		inputs[inpIdx] = incVal
		expandIKFamilyRec(inputs, limits, revolutes, acc, inpIdx+1)
	}

	for decVal := origVal - (2.0 * math.Pi); decVal >= limit.Min; decVal -= (2 * math.Pi) {
		inputs[inpIdx] = decVal
		expandIKFamilyRec(inputs, limits, revolutes, acc, inpIdx+1)
	}

	inputs[inpIdx] = origVal
}

func expandIKFamily(inputsBorrowed []float64, lis *referenceframe.LinearInputsSchema) [][]float64 {
	revolutes := lis.GetRevolute()
	limits := lis.GetLimits()

	inputs := make([]float64, len(inputsBorrowed))
	copy(inputs, inputsBorrowed)

	ret := [][]float64{}
	expandIKFamilyRec(inputs, limits, revolutes, &ret, 0)

	return ret
}

func evaluateIkOptions(graph *WeightedBipartiteGraph) UnitOfWork {
	type candidate struct {
		Layer       *Layer
		SolutionCnt int
	}

	var candidates []candidate
	// The 0-index first layer is a fixed start state. There's no IK to perform.
	for _, layer := range graph.Layers[1:] {
		if layer.IK.UniqueFamilies >= 2 || layer.IK.Solves >= 5 {
			continue
		}

		candidates = append(candidates, candidate{layer, len(layer.Solutions)})
	}
	if len(candidates) == 0 {
		return nil
	}

	// least solutions -> most solutions
	slices.SortFunc(candidates, func(left, right candidate) int {
		if cmp := cmp.Compare(left.SolutionCnt, right.SolutionCnt); cmp != 0 {
			return cmp
		}

		return cmp.Compare(left.Layer.Id, right.Layer.Id)
	})
	layer := candidates[0].Layer

	return func(ctx context.Context) {
		graph.IK.TotalSolves++
		var ikSeed []float64
		if layer.IK.BestCostSearches < 2 || graph.IK.TotalSolves%5 == 0 {
			_, ikSeed = layer.prev.BestCost()
		}
		if ikSeed != nil {
			layer.IK.BestCostSearches++
		} else {
			layer.logger.SetLevel(logging.ERROR)
			ssc, err := smartSeed(layer.Request.FrameSystem, layer.logger)
			if err == nil {
				zeroStart := referenceframe.NewLinearInputs()
				zeroStart.Put("arm", []float64{0, 0, 0, 0, 0, 0})
				altSeeds, _, _ :=
					ssc.findSeeds(
						ctx,
						layer.GoalPoses,
						zeroStart,
						10,
						layer.logger,
					)
				if len(altSeeds) > 0 {
					ikSeed = altSeeds[graph.IK.rng.Intn(len(altSeeds))].
						GetLinearizedInputs()
					layer.IK.SeedCacheSearches++
				}
			}
			// layer.logger.SetLevel(logging.INFO)
		}

		if ikSeed == nil {
			ikSeed = generateRandomPositionsPackedLimits(
				graph.IK.rng, layer.Pc.lis.GetLimits())
			layer.IK.RandomStartSearches++
		}

		currBestScore, _ := graph.LastLayer().BestCost()
		layer.IK.Solves++
		sol, err := layer.IK.Solver.Optimize(ctx, ikSeed)
		if err != nil || !sol.Exact {
			graph.IK.SinceLastSuccess++
			graph.IK.SinceScoreImproved++
			return
		}
		graph.IK.SinceLastSuccess = 0

		expandedSolutions := expandIKFamily(sol.Configuration, layer.Pc.lis)
		// fmt.Println("Expanded:", sol.Configuration, "->")
		// pretty.Println(expandedSolutions)
		for _, config := range expandedSolutions {
			node, existed := layer.GetGraphNode(config)
			if existed {
				// We always expand the entire IK family. If one exists, all exist.
				graph.IK.SinceScoreImproved++
				return
			}

			graph.UpdateCostsForward(layer, node)
		}

		// If we didn't early-return, this was a unique family.
		layer.IK.UniqueFamilies++
		if newBest, _ := graph.LastLayer().BestCost(); newBest < currBestScore {
			fmt.Println("Improved:", newBest, "Prior:", currBestScore)
			graph.IK.SinceScoreImproved = 0
		} else {
			graph.IK.SinceScoreImproved++
		}
	}
}

func (graph *WeightedBipartiteGraph) LastLayer() *Layer {
	return graph.Layers[len(graph.Layers)-1]
}

func (graph *WeightedBipartiteGraph) InvalidateNode(node *GraphNode) {
	invalidatedSet := map[*GraphNode]struct{}{
		node: struct{}{},
	}

	for layer := node.Layer.next; layer != nil; layer = layer.next {
		for _, nextNode := range layer.Solutions {
			if _, exists := invalidatedSet[nextNode.BestCameFrom]; !exists {
				continue
			}

			nextNode.BestCost = -1
			nextNode.BestCameFrom = nil
			invalidatedSet[nextNode] = struct{}{}
		}
	}

	for alteredNode := range invalidatedSet {
		if alteredNode == node {
			continue
		}

		graph.UpdateCostsForward(alteredNode.Layer, alteredNode)
	}
}

// When `newSolution` is introduced to `dirtyLayer`, update the running costs of the graph. Nodes
// will only have a cost if they are connected to the start layer/node.
func (graph *WeightedBipartiteGraph) UpdateCostsForward(dirtyLayer *Layer, newSolution *GraphNode) {
	prevLayer := dirtyLayer.prev
	if !prevLayer.HasCosts() {
		// We are not connected to the root. Nothing to do.
		return
	}

	// First update costs from prior layer to this layer.
	for _, priorNode := range prevLayer.Solutions {
		edge := newSolution.BackEdge[priorNode.Hash]

		jpCost := edge.Node.Layer.Pc.ConfigurationDistanceFunc(&edge.Segment)
		if newSolution.BestCost < 0 || priorNode.BestCost+jpCost < newSolution.BestCost {
			newSolution.BestCost = priorNode.BestCost + jpCost
			newSolution.BestCameFrom = priorNode
		}
	}

	// Now walk through the end of the graph updating each layer.
	dirtyNodes := map[*GraphNode]struct{}{newSolution: struct{}{}}
	for nextLayer := dirtyLayer.next; nextLayer != nil; nextLayer = nextLayer.next {
		newDirtyNodes := make(map[*GraphNode]struct{})

		// We only need to check nodes that have an updated score.
		for dirtyNode := range dirtyNodes {
			for _, existingSolution := range nextLayer.Solutions {
				edge := existingSolution.BackEdge[dirtyNode.Hash]
				jpCost := edge.Node.Layer.Pc.ConfigurationDistanceFunc(&edge.Segment)
				if existingSolution.BestCost < 0 || dirtyNode.BestCost+jpCost < existingSolution.BestCost {
					existingSolution.BestCost = dirtyNode.BestCost + jpCost
					existingSolution.BestCameFrom = dirtyNode
					// We're updating the score, this may result in a better path for nodes in the
					// next layer.
					newDirtyNodes[existingSolution] = struct{}{}
				}
			}
		}

		// Reassign `dirtyNodes` for walking the next layer.
		dirtyNodes = newDirtyNodes
	}
}

var verifiedCounter int = 0

func edgesVerified(graph *WeightedBipartiteGraph, edges []*Edge) bool {
	start := time.Now()
	defer func() {
		verifyingTiming += time.Since(start)
	}()
	verifiedCounter++

	ret := true
	for _, edge := range edges {
		// `CheckPath: != nil` implies `*CheckFinal` is true.
		if edge.CheckPath == nil {
			ret = false
			continue
		}

		if *edge.CheckPath == false {
			if edge.Nudge == nil {
				ret = false
				continue
			}

			if len(*edge.Nudge) == 0 {
				ret = false
				continue
			}
		}

		if edge.CheckPath != nil && (edge.Node.CheckFinal == nil || *edge.Node.CheckFinal == false) {
			panic("bad state")
		}
	}

	if verifiedCounter == 1000 && ret == false {
		panic("bad looping")
	}

	if ret == true {
		fmt.Println("Verified counter at success:", verifiedCounter)
	}

	return ret
}

var trueVar = true
var falseVar = false

func evaluateFinal(graph *WeightedBipartiteGraph, edges []*Edge) UnitOfWork {
	for _, edge := range edges {
		if edge.Node.CheckFinal == nil {
			return func(ctx context.Context) {
				node := edge.Node

				psc, err := NewPlanSegmentContext(
					ctx, edge.Node.Layer.Pc, edge.CameFrom.ConfigLI, node.Layer.GoalPoses)
				if err != nil {
					panic(err)
				}

				_, err = psc.Checker.CheckStateFSConstraints(ctx, &node.stateFS)
				if err == nil {
					node.CheckFinal = &trueVar
				} else {
					node.CheckFinal = &falseVar
					node.BestCost = math.Inf(1)
					graph.InvalidateNode(node)
				}
			}
		}
	}

	return nil
}

func evaluateEdges(graph *WeightedBipartiteGraph, edges []*Edge) UnitOfWork {
	for _, edge := range edges {
		if edge.CheckPath == nil && (edge.Node.CheckFinal == nil || *edge.Node.CheckFinal == true) {
			// psc.Checker.CheckStateConstraintsAcrossSegmentFS
			return func(ctx context.Context) {
				psc, err := NewPlanSegmentContext(
					ctx, edge.Node.Layer.Pc, edge.CameFrom.ConfigLI, edge.Node.Layer.GoalPoses)
				if err != nil {
					panic(err)
				}

				_, err = psc.Checker.CheckStateConstraintsAcrossSegmentFS(
					ctx, &edge.Segment, edge.Node.Layer.Pc.planOpts.Resolution, false)
				if err == nil {
					edge.CheckPath = &trueVar
				} else {
					edge.CheckPath = &falseVar
					edge.CheckPathErr = err
					// edge.Node.BestCost = -1.0
					// edge.Node.BestCameFrom = nil
					// graph.UpdateCosts(edge.Node.Layer, edge.Node)
				}
			}
		}
	}

	return nil
}

var emptyArr []*referenceframe.LinearInputs = make([]*referenceframe.LinearInputs, 0)

func evaluateNudges(graph *WeightedBipartiteGraph, edges []*Edge) UnitOfWork {
	for _, edge := range edges {
		if edge.CheckPath != nil && *edge.CheckPath == false && edge.Nudge == nil {
			if len(edge.Node.Layer.Request.Constraints.LinearConstraint) > 0 {
				fmt.Println("Linear constraint, nothing to nudge")
				edge.Nudge = &emptyArr
				continue
			}

			return func(ctx context.Context) {
				psc, err := NewPlanSegmentContext(
					ctx, edge.Node.Layer.Pc, edge.CameFrom.ConfigLI, edge.Node.Layer.GoalPoses)
				if err != nil {
					panic(err)
				}

				goalMap := rrtMap{
					&node{inputs: edge.Node.ConfigLI}: nil,
				}

				nudged := tryNudgedStraightLine(ctx, psc, goalMap, graph.IK.rng, edge.Node.Layer.logger.Sublogger("nudge"))
				// fmt.Println("Nudging got answer?", nudged != nil, "Length?", len(nudged))
				if nudged == nil {
					edge.Nudge = &emptyArr
					edge.Node.BestCost = -1
					edge.Node.BestCameFrom = nil
					return
				}

				edge.Nudge = &nudged
			}
		}
	}

	return nil
}

// actuatorChain is an end-most actuator (a frame with degrees of freedom and no actuated
// descendants) along with every frame that moves rigidly with it: the actuator itself and anything
// attached to it, directly or indirectly, without another actuator in between.
type actuatorChain struct {
	actuator string
	frames   map[string]struct{}
}

// newActuatorChains finds the motion chains of a frame system, sorted by actuator name.
func newActuatorChains(fs *referenceframe.FrameSystem) ([]actuatorChain, error) {
	tracebacks := map[string][]referenceframe.Frame{}
	hasActuatedDescendant := map[string]bool{}
	for _, frameName := range fs.FrameNames() {
		frame := fs.Frame(frameName)
		if frame == nil {
			continue
		}

		traceback, err := fs.TracebackFrame(frame)
		if err != nil {
			return nil, err
		}
		tracebacks[frameName] = traceback

		if len(frame.DoF()) == 0 {
			continue
		}
		for _, ancestor := range traceback[1:] {
			hasActuatedDescendant[ancestor.Name()] = true
		}
	}

	chains := map[string]*actuatorChain{}
	for frameName, traceback := range tracebacks {
		for _, ancestor := range traceback {
			if len(ancestor.DoF()) == 0 {
				continue
			}

			if !hasActuatedDescendant[ancestor.Name()] {
				chain, exists := chains[ancestor.Name()]
				if !exists {
					chain = &actuatorChain{actuator: ancestor.Name(), frames: map[string]struct{}{}}
					chains[ancestor.Name()] = chain
				}
				chain.frames[frameName] = struct{}{}
			}

			// Only the nearest actuator at or above a frame decides which chain it belongs to.
			break
		}
	}

	ret := []actuatorChain{}
	for _, chain := range chains {
		ret = append(ret, *chain)
	}
	slices.SortFunc(ret, func(left, right actuatorChain) int {
		return cmp.Compare(left.actuator, right.actuator)
	})

	return ret, nil
}

// validateAllActuatorsNamedInGoals checks that, for requests with linear constraints, every goal
// explicitly names exactly one frame per motion chain, and that each chain uses the same frame in
// every goal. The named frame can be the end-most actuator or any frame attached to it. Linear
// waypoints are interpolated from the previous goal's poses, so a frame the previous goal left
// unspecified has no defined start pose, and it could legitimately have been moved by whatever
// solved that goal. Relating poses of two different frames in a chain would need the actuator's
// joint values, which are not known when the waypoints are generated.
func validateAllActuatorsNamedInGoals(reqs []*PlanRequest) error {
	for reqIdx, req := range reqs {
		if req.Constraints == nil || len(req.Constraints.LinearConstraint) == 0 {
			continue
		}

		chains, err := newActuatorChains(req.FrameSystem)
		if err != nil {
			return err
		}

		namedFrameByActuator := map[string]string{}
		for goalIdx, goal := range req.Goals {
			namedFrames := map[string]struct{}{}
			for frameName := range goal.Poses() {
				namedFrames[frameName] = struct{}{}
			}
			for frameName := range goal.Configuration() {
				namedFrames[frameName] = struct{}{}
			}

			for _, chain := range chains {
				namedInChain := []string{}
				for frameName := range namedFrames {
					if _, inChain := chain.frames[frameName]; inChain {
						namedInChain = append(namedInChain, frameName)
					}
				}
				slices.Sort(namedInChain)

				switch len(namedInChain) {
				case 1:
					previousFrame, seen := namedFrameByActuator[chain.actuator]
					if seen && previousFrame != namedInChain[0] {
						return fmt.Errorf(
							"request %d goal %d: linear constraints require actuator %q to use the same frame in every goal, got %q after %q",
							reqIdx, goalIdx, chain.actuator, namedInChain[0], previousFrame)
					}
					namedFrameByActuator[chain.actuator] = namedInChain[0]
				case 0:
					return fmt.Errorf(
						"request %d goal %d: linear constraints require every goal to name a frame for actuator %q",
						reqIdx, goalIdx, chain.actuator)
				default:
					return fmt.Errorf(
						"request %d goal %d: linear constraints require exactly one named frame for actuator %q, got %v",
						reqIdx, goalIdx, chain.actuator, namedInChain)
				}
			}
		}
	}

	return nil
}

func PlanMotionSBE(ctx context.Context, reqs []*PlanRequest, logger logging.Logger) (motionplan.Plan, *PlanMeta, error) {
	if err := validateAllActuatorsNamedInGoals(reqs); err != nil {
		return nil, nil, err
	}

	logger.SetLevel(logging.INFO)
	graph := &WeightedBipartiteGraph{
		// +1 for the start state.
		Layers: make([]*Layer, 1, len(reqs)+1),
		IK: GraphIK{
			rng: rand.New(rand.NewSource(0)),
		},
	}
	defer graph.Close()

	initPc, err := NewPlanContext(ctx, logger, reqs[0], &PlanMeta{})
	if err != nil {
		panic(err)
	}

	li, err := initPc.lis.GetLinearInputs(reqs[0].StartState.Configuration())
	if err != nil {
		panic(err)
	}

	graph.Layers[0] = &Layer{
		Id: 0,
		Pc: initPc,
		Solutions: []*GraphNode{
			&GraphNode{
				ConfigLI: li,
				Hash:     hashLinearInputsRounded(li.GetLinearizedInputs()),
				// First node has a real, initialized cost of 0.
				BestCost:     0.0,
				BestCameFrom: nil,
				// Unnecessary for start state?
				stateFS: motionplan.StateFS{
					Configuration: li,
					FS:            reqs[0].FrameSystem,
				},
			},
		},
		solMap: make(map[uint64]*GraphNode),
	}
	graph.Layers[0].Solutions[0].Layer = graph.Layers[0]

	layerIdx := 1
	for _, req := range reqs {
		pc, err := NewPlanContext(ctx, logger, req, &PlanMeta{})
		if err != nil {
			panic(err)
		}

		for goalIdx, goal := range req.Goals {
			if len(req.Constraints.LinearConstraint) == 0 {
				minFunc := LinearizeFSMetric(pc.lis, req.FrameSystem, pc.planOpts.GetGoalMetric(goal.Poses()))
				goalPoses, err := goal.ComputePoses(ctx, pc.fs)
				if err != nil {
					panic(err)
				}

				newLayer := NewLayer(layerIdx, pc, goalPoses, minFunc, logger)
				newLayer.prev = graph.Layers[len(graph.Layers)-1]
				newLayer.prev.next = newLayer
				graph.Layers = append(graph.Layers, newLayer)
				layerIdx++
			} else {
				startPose, err := req.StartState.ComputePoses(ctx, req.FrameSystem)
				if err != nil {
					panic(err)
				}
				if goalIdx > 0 {
					startPose, err = req.Goals[goalIdx-1].ComputePoses(ctx, req.FrameSystem)
					if err != nil {
						panic(err)
					}
				}

				wps, _, err := generateWaypoints(ctx,
					startPose,
					goal.Poses(),
					req.Constraints.LinearConstraint,
					logger)
				if err != nil {
					panic(err)
				}

				for _, wp := range wps {
					minFunc := pc.LinearizeFSMetric(pc.planOpts.GetGoalMetric(wp))

					newLayer := NewLayer(layerIdx, pc, wp, minFunc, logger)
					newLayer.prev = graph.Layers[len(graph.Layers)-1]
					newLayer.prev.next = newLayer
					graph.Layers = append(graph.Layers, newLayer)
					layerIdx++
				}

			}
		}
	}

	for idx, layer := range graph.Layers {
		if idx > 0 {
			layer.prev = graph.Layers[idx-1]
		}
		if idx+1 < len(graph.Layers) {
			layer.next = graph.Layers[idx+1]
		}
	}

	var solution motionplan.Trajectory
	// for solution = graph.HasSolution(); solution == nil; solution = graph.HasSolution() {
	//  	ikWork := evaluateIkOptions(graph)
	//  	if ikWork != nil {
	//  		ikWork(ctx)
	//  		graph.PrintState()
	//  		continue
	//  	}
	// }

	ikWork := evaluateIkOptions(graph)
	for ; ikWork != nil; ikWork = evaluateIkOptions(graph) {
		start := time.Now()
		ikWork(ctx)
		ikTiming += time.Since(start)
		graph.PrintState()
	}
	var edges []*Edge
	var edgeWork UnitOfWork
	for solution, edges = graph.BestPotentialPathPossiblyUnverified(); !edgesVerified(graph, edges); solution, edges = graph.BestPotentialPathPossiblyUnverified() {
		nodeWork := evaluateFinal(graph, edges)
		if nodeWork != nil {
			start := time.Now()
			nodeWork(ctx)
			evalFinalTiming += time.Since(start)
			continue
		}

		edgeWork = evaluateEdges(graph, edges)
		if edgeWork != nil {
			start := time.Now()
			edgeWork(ctx)
			evalEdgesTiming += time.Since(start)
			continue
		}

		nudgeWork := evaluateNudges(graph, edges)
		if nudgeWork != nil {
			start := time.Now()
			nudgeWork(ctx)
			evalNudgeTiming += time.Since(start)
			continue
		}
	}

	if false {
		for idx, piece := range solution {
			fmt.Printf("Idx: %v Traj: %v\n", idx, piece)
		}

		for idx, piece := range graph.PathString() {
			fmt.Printf("Idx: %v Traj: %v\n", idx, piece)
		}

		fmt.Println("Num edges:", len(edges))
		for idx, edge := range edges {
			fmt.Println("Idx:", idx)
			fmt.Println("  Final:", *edge.Node.CheckFinal)
			if edge.CheckPath == nil {
				fmt.Println("Edge:", edge.String())
			}
			fmt.Println("  Path:", *edge.CheckPath)
			if *edge.CheckPath == false {
				fmt.Println("    Err:", edge.CheckPathErr)
				fmt.Println("    Nudged:", len(*edge.Nudge))
				fmt.Println("    Smoothed:", len(edge.Smoothed))
			}
		}

		fmt.Println("Moves:", len(solution), "Evaluations:", graph.IK.TotalSolves, "Since Improved:", graph.IK.SinceScoreImproved)
		fmt.Println("Best Cost Discovered on IK Solve:", graph.IK.TotalSolves-graph.IK.SinceScoreImproved)
	}

	fmt.Printf("Timing.\n\tIK: %v\n\tFinal: %v\n\tEdges: %v\n\tNudge: %v\n\tVerifying: %v\n\tBestPath: %v\n",
		ikTiming, evalFinalTiming, evalEdgesTiming, evalNudgeTiming, verifyingTiming, bestPathTiming)

	// pretty.Println("Layer 4:", graph.Layers[4].Solutions)
	return motionplan.NewSimplePlan(nil, solution), nil, nil
}
