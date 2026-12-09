package armplanning

import (
	"context"
	"fmt"
	"math/rand"

	"github.com/kr/pretty"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
)

func PlanMotionGraph(ctx context.Context, req *BatchRequest, logger logging.Logger) (motionplan.Plan, *PlanMeta, error) {
	rng := rand.New(rand.NewSource(0))
	meta := PlanMeta{}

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
		leftLayerIdx, rightLayerIdx := goalIdx, goalIdx+1

		minFunc := LinearizeFSMetric(lis, goal.FrameSystem, pc.planOpts.GetGoalMetric(goal.GoalState.Poses()))
		graph.Layers[rightLayerIdx] = NewLayer(rightLayerIdx, goal, goal.GoalState.Poses(), minFunc, limits, lis, logger)
		goalLayer := graph.Layers[rightLayerIdx]

		for _, startStateNode := range graph.Layers[leftLayerIdx].Solutions {
			for ikSolves := 0; ikSolves < 100; ikSolves++ {
				ikSeed := startStateNode.Config
				if ikSolves > 0 {
					ikSeed = generateRandomPositionsPackedLimits(rng, lis.GetLimits())
				}

				sol, err := goalLayer.IK.Solver.Optimize(ctx, ikSeed)
				if err != nil {
					continue
				}
				if !sol.Exact {
					continue
				}

				startToIKCost := pc.ConfigurationDistanceFunc(&motionplan.SegmentFS{
					StartConfiguration: lis.MustFloatsToInputs(startStateNode.Config),
					EndConfiguration:   lis.MustFloatsToInputs(sol.Configuration),
					FS:                 goal.FrameSystem,
				})

				// GetGraphNode does not create new nodes for the same IK solution. But we will keep
				// track of whether the `startStateNode` is a better option for getting to that
				// node.
				graphNode, _ := goalLayer.GetGraphNode(sol.Configuration)
				if graphNode.BestCost < 0 || startStateNode.BestCost+startToIKCost < graphNode.BestCost {
					graphNode.BestCost = startStateNode.BestCost + startToIKCost
					graphNode.BestCameFrom = startStateNode
				}
			}
		}

		if len(graph.Layers[rightLayerIdx].solMap) == 0 {
			panic(fmt.Sprintf("No answers: %v", rightLayerIdx))
		}
	}

	var best *GraphNode
	for _, endState := range graph.Layers[len(req.Goals)].Solutions {
		if best == nil || endState.BestCost < best.BestCost {
			best = endState
		}
		//pretty.Println(endState.PathString())
	}
	for _, piece := range best.PathString(lis) {
		fmt.Println(piece)
	}

	// return motionplan.NewSimplePlan(nil, best.Path(lis)), nil, nil
	return nil, nil, nil
}

func PlanMotionOptimized(ctx context.Context, req *BatchRequest, logger logging.Logger) (motionplan.Plan, *PlanMeta, error) {
	fmt.Println("NumGoals:", len(req.Goals))
	meta := PlanMeta{}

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

	// ikTable[goalIdx][candidateIdx]
	pscStarts := []*referenceframe.LinearInputs{req.StartState.LinearConfiguration()}
	ikTable := make([][]*node, len(req.Goals))
	for idx, goal := range req.Goals {
		seenStarts := make(map[uint64]any)

		nextStarts := []*referenceframe.LinearInputs{}
		for _, pscStart := range pscStarts {
			if _, exists := seenStarts[hashLinearInputsRounded(pscStart.GetLinearizedInputs())]; exists {
				continue
			}
			seenStarts[hashLinearInputsRounded(pscStart.GetLinearizedInputs())] = true

			pc.pscs[idx], err = NewPlanSegmentContextOptimized(ctx, &pc, pscStart, goal.GoalState.Poses(), &goal)
			if err != nil {
				return nil, nil, fmt.Errorf("Error generating PlanSegmentContext. Idx: %v Err: %w", idx, err)
			}

			fmt.Println("Idx:", idx, "Start:", pscStart)
			ikTable[idx], err = getSolutions(ctx, pc.pscs[idx], logger)
			if err != nil {
				return nil, nil, fmt.Errorf("Error getting IK solutions. Idx: %v Start: %v Err: %w", idx, pscStart, err)
			}

			for _, node := range ikTable[idx] {
				start := node.inputs
				nextStarts = append(nextStarts, start)
			}
		}
		pscStarts = nextStarts
	}

	type solution struct {
		cost   float64
		config []float64
	}

	type myNode struct {
		filename   string
		linearCons []motionplan.LinearConstraint
		orientCons []motionplan.OrientationConstraint
		sols       []solution
	}

	// nodes[requestId].sols[solIdx][jointIdx]
	nodes := make([]myNode, len(req.Goals))
	for reqIdx, sols := range ikTable {
		nodes[reqIdx] = myNode{
			filename:   req.Goals[reqIdx].Filename,
			linearCons: req.Goals[reqIdx].Constraints.LinearConstraint,
			orientCons: req.Goals[reqIdx].Constraints.OrientationConstraint,
			sols:       make([]solution, len(sols)),
		}

		for solIdx, sol := range sols {
			nodes[reqIdx].sols[solIdx] = solution{
				cost:   sol.cost,
				config: sol.inputs.Get("arm"),
			}
		}
	}
	pretty.Println(nodes)

	return nil, nil, nil
}
