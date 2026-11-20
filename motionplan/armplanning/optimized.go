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

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/ik"
	"go.viam.com/rdk/referenceframe"
)

type UnitOfWork func(context.Context)

type BatchRequest struct {
	StartState *PlanState
	Goals      []IndividualGoal
	Options    *PlannerOptions
}

type IndividualGoal struct {
	Filename              string
	FrameSystem           *referenceframe.FrameSystem
	GoalState             *PlanState
	ObstaclesInWorldFrame *referenceframe.GeometriesInFrame
	Constraints           *motionplan.Constraints
	CollisionBufferMM     float64
}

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

type GraphNode struct {
	Config       []float64
	BestCost     float64
	BestCameFrom *GraphNode
}

func (gn *GraphNode) GetHash() uint64 {
	return hashLinearInputsRounded(gn.Config)
}

func (gn *GraphNode) Path(lis *referenceframe.LinearInputsSchema) motionplan.Trajectory {
	if gn == nil {
		return nil
	}

	return append(gn.BestCameFrom.Path(lis), lis.MustFloatsToInputs(gn.Config).ToFrameSystemInputs())
}

func (gn *GraphNode) PathString(lis *referenceframe.LinearInputsSchema) []string {
	if gn == nil {
		return nil
	}

	return append(gn.BestCameFrom.PathString(lis),
		fmt.Sprintf("Cost: %v Inputs: %v", gn.BestCost, lis.MustFloatsToInputs(gn.Config).ToFrameSystemInputs()))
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
	IdvGoal   *IndividualGoal
	GoalPoses referenceframe.FrameSystemPoses
	// Solutions contains nodes/configurations that all result in the `Goal` state.
	Solutions []*GraphNode
	// solMap is used to deduplicate solutions that are similar. It is a map keyed by a hash of
	// truncated floats of the value `GraphNode.Config`.
	solMap map[uint64]*GraphNode

	// Used to generate more `Solutions`.
	IK struct {
		Solver         *ik.NloptOptimizer
		Solves         int
		UniqueFamilies int
		// pointer to prior layer
		// seed cache?
	}

	// Map from prior layer `Solutions` to this `Goal`.
	PSCs map[uint64]*PlanSegmentContext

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

func (layer *Layer) BestCost() float64 {
	if layer.prev == nil {
		// We are the start layer. Our cost is 0.
		return 0.0
	}

	if len(layer.Solutions) == 0 || layer.Solutions[0].BestCost < 0.0 {
		// If any node/solution does not have a cost, none of them have a cost.
		return -1.0
	}

	ret := -1.0
	for _, sol := range layer.Solutions {
		if ret < 0.0 || sol.BestCost < ret {
			ret = sol.BestCost
		}
	}

	return ret
}

func NewLayer(idvGoal *IndividualGoal, minFunc ik.CostFunc, limits []referenceframe.Limit, logger logging.Logger) *Layer {
	ret := &Layer{
		solMap:    make(map[uint64]*GraphNode),
		IdvGoal:   idvGoal,
		GoalPoses: idvGoal.GoalState.Poses(),
		logger:    logger,
	}

	var err error
	ret.IK.Solver, err = ik.NewNloptOptimizer(logger, minFunc, limits, true)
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
	key := hashLinearInputsRounded(solution)
	if node, exists := layer.solMap[key]; exists {
		return node, true
	}

	ret := &GraphNode{
		Config: solution,
		// We don't pass in the *GraphNode this solution came from. Because that's the natural
		// API. Just leave as a sentinel value which the updating code will understanding.
		BestCost: -1,
	}
	layer.solMap[key] = ret
	layer.Solutions = append(layer.Solutions, ret)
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
	pc     *PlanContext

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
		fmt.Println("Cost:", bestCost)

		minSols, maxSols, minIks, maxIks, totIks := -1, -1, -1, -1, 0.0
		for _, layer := range graph.Layers[1:] {
			minSols = myMin(minSols, len(layer.Solutions))
			maxSols = myMax(maxSols, len(layer.Solutions))
			minIks = myMin(minIks, layer.IK.Solves)
			maxIks = myMin(maxIks, layer.IK.Solves)
			totIks += float64(layer.IK.Solves)
		}

		fmt.Printf("SinceScoreImproved: %v MinSols: %v MaxSols: %v MinIks: %v MaxIks: %v TotIks: %v AvgIks: %v\n",
			graph.IK.SinceScoreImproved, minSols, maxSols, minIks, maxIks, totIks, totIks/float64(len(graph.Layers)-1))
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

func (graph *WeightedBipartiteGraph) HasSolution() motionplan.Trajectory {
	var ret *GraphNode
	for _, candidateEndState := range graph.LastLayer().Solutions {
		if candidateEndState.BestCost < 0 {
			continue
		}

		if ret == nil || candidateEndState.BestCost < ret.BestCost {
			ret = candidateEndState
		}
	}
	if ret == nil {
		return nil
	}

	return ret.Path(graph.pc.lis)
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

	return ret.PathString(graph.pc.lis)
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
		if layer.IK.UniqueFamilies >= 2 || layer.IK.Solves >= 1000 {
			continue
		}

		candidates = append(candidates, candidate{layer, len(layer.Solutions)})
	}
	if len(candidates) == 0 {
		return nil
	}

	// least solutions -> most solutions
	slices.SortFunc(candidates, func(left, right candidate) int {
		return cmp.Compare(left.SolutionCnt, right.SolutionCnt)
	})
	layer := candidates[0].Layer

	return func(ctx context.Context) {
		graph.IK.TotalSolves++
		layer.IK.Solves++
		currBestScore := graph.LastLayer().BestCost()
		ikSeed := generateRandomPositionsPackedLimits(graph.IK.rng, graph.pc.lis.GetLimits())
		sol, err := layer.IK.Solver.Optimize(ctx, ikSeed)
		if err != nil || !sol.Exact {
			graph.IK.SinceLastSuccess++
			graph.IK.SinceScoreImproved++
			return
		}
		graph.IK.SinceLastSuccess = 0

		expandedSolutions := expandIKFamily(sol.Configuration, graph.pc.lis)
		// fmt.Println("Expanded:", sol.Configuration, "->")
		// pretty.Println(expandedSolutions)
		for _, config := range expandedSolutions {
			node, existed := layer.GetGraphNode(config)
			if existed {
				// We always expand the entire IK family. If one exists, all exist.
				graph.IK.SinceScoreImproved++
				return
			}

			graph.UpdateCosts(layer, node)
		}

		// If we didn't early-return, this was a unique family.
		layer.IK.UniqueFamilies++
		if newBest := graph.LastLayer().BestCost(); newBest < currBestScore {
			graph.IK.SinceScoreImproved = 0
		} else {
			graph.IK.SinceScoreImproved++
		}
	}
}

func (graph *WeightedBipartiteGraph) LastLayer() *Layer {
	return graph.Layers[len(graph.Layers)-1]
}

// When `newSolution` is introduced to `dirtyLayer`, update the running costs of the graph. Nodes
// will only have a cost if they are connected to the start layer/node.
func (graph *WeightedBipartiteGraph) UpdateCosts(dirtyLayer *Layer, newSolution *GraphNode) {
	// First update costs from prior layer to this layer.
	prevLayer := dirtyLayer.prev
	if !prevLayer.HasCosts() {
		return
	}

	for _, priorNode := range prevLayer.Solutions {
		jpCost := graph.pc.ConfigurationDistanceFunc(&motionplan.SegmentFS{
			StartConfiguration: graph.pc.lis.MustFloatsToInputs(priorNode.Config),
			EndConfiguration:   graph.pc.lis.MustFloatsToInputs(newSolution.Config),
			FS:                 dirtyLayer.IdvGoal.FrameSystem,
		})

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
				jpCost := graph.pc.ConfigurationDistanceFunc(&motionplan.SegmentFS{
					StartConfiguration: graph.pc.lis.MustFloatsToInputs(dirtyNode.Config),
					EndConfiguration:   graph.pc.lis.MustFloatsToInputs(existingSolution.Config),
					FS:                 nextLayer.IdvGoal.FrameSystem,
				})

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

func PlanMotionSBE(ctx context.Context, req *BatchRequest, logger logging.Logger) (motionplan.Plan, *PlanMeta, error) {
	meta := PlanMeta{}

	// Invariant/Limitation: The `FrameSystem` of every individual goal must have the same actuating
	// frames -> DoF. `FrameSystem`s can vary in terms of transforms and obstacles, but the semantic
	// degrees of freedom must be constant.
	lis, err := referenceframe.NewLinearInputs().GetSchema(req.Goals[0].FrameSystem)
	if err != nil {
		return nil, nil, fmt.Errorf("Error generating input schema: %w", err)
	}

	logger.SetLevel(logging.INFO)
	pc := PlanContext{
		ConfigurationDistanceFunc: motionplan.FSConfigurationL2Distance,
		planOpts:                  req.Options,
		randseed:                  rand.New(rand.NewSource(int64(req.Options.RandomSeed))), //nolint:gosec
		planMeta:                  &meta,
		logger:                    logger.Sublogger("planning"),
		collisionCache:            motionplan.NewCollisionCache(),
		lis:                       lis,
		req:                       req,
		pscs:                      make([]*PlanSegmentContext, len(req.Goals)),
	}

	graph := &WeightedBipartiteGraph{
		// +1 for the start state.
		Layers: make([]*Layer, len(req.Goals)+1),
		pc:     &pc,
		IK: GraphIK{
			rng: rand.New(rand.NewSource(0)),
		},
	}
	defer graph.Close()
	graph.Layers[0] = &Layer{
		Solutions: []*GraphNode{
			&GraphNode{
				Config:       req.StartState.LinearConfiguration().GetLinearizedInputs(),
				BestCost:     0.0,
				BestCameFrom: nil,
			},
		},
		solMap: make(map[uint64]*GraphNode),
	}

	limits := pc.lis.GetLimits()
	for goalIdx := range req.Goals {
		goal := &req.Goals[goalIdx]
		// The first layer is the start state. Hence the goal -> layer mapping requires a +1.
		layerIdx := goalIdx + 1

		minFunc := LinearizeFSMetric(lis, goal.FrameSystem, pc.planOpts.GetGoalMetric(goal.GoalState.Poses()))
		graph.Layers[layerIdx] = NewLayer(goal, minFunc, limits, logger)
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
		ikWork(ctx)
		graph.PrintState()
	}
	solution = graph.HasSolution()

	for idx, piece := range graph.PathString() {
		_ = idx
		// fmt.Printf("LayerSize: %v Node: %v\n", len(graph.Layers[idx].Solutions), piece)
		fmt.Println(piece)
	}
	fmt.Println("Moves:", len(solution), "Evaluations:", graph.IK.TotalSolves)
	fmt.Println("Best Cost Discovered on IK Solve:", graph.IK.TotalSolves-graph.IK.SinceScoreImproved)
	// pretty.Println("Layer 4:", graph.Layers[4].Solutions)
	return motionplan.NewSimplePlan(nil, solution), nil, nil
}
