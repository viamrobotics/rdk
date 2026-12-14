// package main for testing armplanning.
//
// It takes recorded plan request files, or directories of them, and replays them in the order
// given:
//
//	cmd-plan plan.json                     # the original single-request behavior
//	cmd-plan plan1.json plan2.json         # replay both exactly as recorded
//	cmd-plan capture/                      # replay every .json in capture/, alphabetically
//	cmd-plan -chain plan1.json plan2.json  # plan2 starts where plan1's plan ended
//	cmd-plan -batch plan1.json plan2.json  # same, planned as one sequence that backtracks
//	cmd-plan -fs-override limits.json plan1.json plan2.json  # both against edited DoF limits
//
// Replaying as recorded asks whether each plan still solves on its own. Chaining asks whether the
// robot could actually have run them back to back, which is the question when a captured sequence
// worked step by step but drifted somewhere along the way.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	viz "github.com/viam-labs/motion-tools/client/api"
	"github.com/viam-labs/motion-tools/draw"
	otelresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.viam.com/utils"
	"go.viam.com/utils/perf"
	"go.viam.com/utils/trace"

	"go.viam.com/rdk/cli"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/armplanning"
	"go.viam.com/rdk/motionplan/armplanning/mpserver"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/spatialmath"
)

func main() {
	err := realMain()
	if err != nil {
		panic(err)
	}
}

// runOptions carries the parsed flags that the per-request planning path needs, so each step
// doesn't have to thread a dozen parameters.
type runOptions struct {
	pseudolinearLine        float64
	pseudolinearOrientation float64
	seed                    int
	leaderFollower          bool
	leaderGoal              []float64
	loop                    int
	cpu                     string
	interactive             bool
	host                    string
	forceMotion             bool
	showPoses               bool
	tryManySeeds            int
	noViz                   bool
	chain                   bool
	batch                   bool
	noPartialPlans          bool
	sequenceOpts            *armplanning.SequenceOptions
	gripGap                 string
}

// runner replays the sequence of plan requests named on the command line.
type runner struct {
	opts     *runOptions
	override *frameSystemOverride
	logger   logging.Logger
	// mpLogger is what PlanMotion logs through; -quiet swaps it for a logger with no appenders.
	mpLogger logging.Logger
	mylog    *log.Logger
	// start is when the run began, and bounds the -cpu re-plan loop.
	start time.Time
	// single is true when exactly one request was given, which keeps the output identical to what
	// this tool printed before it understood sequences.
	single bool
}

// step is one request in the sequence.
type step struct {
	idx      int
	total    int
	file     string
	req      *armplanning.PlanRequest
	origPlan motionplan.Plan
	// recordedStart is the start state the request file recorded, kept only when chaining replaced
	// it with where the previous plan ended.
	recordedStart referenceframe.FrameSystemInputs
}

// stepResult is what one step produced, kept for the end-of-run summary and for chaining. A nil
// plan means the step did not produce one, which only happens when interactive mode consumed a
// planning failure.
type stepResult struct {
	file           string
	goals          int
	plan           motionplan.Plan
	meta           *armplanning.PlanMeta
	duration       time.Duration
	totalL2        float64
	totalCartesion float64
	// err is why planning failed. Set only for a step that has no plan because of it.
	err error
	// hasRecording is whether the request file held a recorded response, and startDrift how far
	// chaining moved the start from the recorded one. Both are what a failed step can still report.
	hasRecording bool
	startDrift   float64
	// div is how the plan compares to the response recorded in its file. Nil when the file had no
	// recorded response or the step produced no plan.
	div *divergence
}

func realMain() error {
	// The planner allocates heavily during search (per-state geometry
	// materialization); the default GC target spends a quarter of planning
	// CPU on mark work. A higher target trades memory headroom for planning
	// speed. Overridable with the GOGC env var.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(300)
	}

	ctx := context.Background()
	logger, reg := logging.NewLoggerWithRegistry("cmd-plan")

	runMotionPlanServer := flag.Bool("mp", false, "run the motion planning server. does not take a file as input.")
	pseudolinearLine := flag.Float64("pseudolinear-line", 0, "")
	pseudolinearOrientation := flag.Float64("pseudolinear-orientation", 0, "")
	seed := flag.Int("seed", -1, "")
	leaderFollower := flag.Bool("leader-follower", false,
		"set the leader_follower planner option on every request: relative-pose arms follow one arm, the leader")
	leaderGoalDeg := flag.String("leader-goal-deg", "",
		"comma-separated leader joint positions in degrees to try as the goal posture (adds to leader_goal_postures)")
	verbose := flag.Bool("v", false, "verbose")
	loop := flag.Int("loop", 1, "loop")
	cpu := flag.String("cpu", "", "cpu profiling")
	interactive := flag.Bool("i", false, "interactive")
	host := flag.String("host", "", "host to execute on")
	forceMotion := flag.Bool("force-move", false, "")
	waypointsFile := flag.String("output-waypoints", "", "json file to output waypoints")
	showPoses := flag.Bool("show-poses", false, "show shadows at each path position")
	tryManySeeds := flag.Int("try-many-seeds", 1, "try planning with more seeds and report L2 distances")
	quiet := flag.Bool("quiet", false, "quiet")
	noViz := flag.Bool("no-viz", false, "skip rendering the plan; useful for benchmarking success rate and planning speed")
	gripGap := flag.String("grip-gap", "",
		"two comma-separated frame names, e.g. the grips of a shared tool: "+
			"report how far the second strays from its start pose relative to the first along the plan")
	chain := flag.Bool("chain", false,
		"plan each request from the configuration the previous plan ended in, rather than from its own recorded start state")
	batch := flag.Bool("batch", false,
		"implies -chain. Plan every request in one armplanning.PlanMotionSequence call, which backtracks into "+
			"earlier requests when a later one cannot be planned")
	noPartialPlans := flag.Bool("no-partial-plans", false,
		"clear return_partial_plan on every request, so a request that only partly plans fails instead; "+
			"-batch always does this")
	backtrackBranchFactor := flag.Int("backtrack-branch-factor", 0,
		"with -batch, how many endings of a request to try from one start state before backtracking further; "+
			"0 keeps PlanMotionSequence's default")
	fsOverrideFile := flag.String("fs-override", "",
		"json file of frame system overrides to apply to every request, e.g. tighter DoF limits. See override.go for the schema")

	flag.Parse()

	var leaderGoal []float64
	if *leaderGoalDeg != "" {
		for _, s := range strings.Split(*leaderGoalDeg, ",") {
			d, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if err != nil {
				return fmt.Errorf("-leader-goal-deg: %w", err)
			}
			leaderGoal = append(leaderGoal, d*math.Pi/180)
		}
	}

	if *runMotionPlanServer {
		return mpserver.RunServer()
	}

	if *batch {
		*chain = true
	}

	if *backtrackBranchFactor < 0 {
		return errors.New("-backtrack-branch-factor cannot be negative")
	}
	if *backtrackBranchFactor > 0 && !*batch {
		return errors.New("-backtrack-branch-factor only applies with -batch")
	}
	sequenceOpts := armplanning.NewDefaultSequenceOptions()
	if *backtrackBranchFactor > 0 {
		sequenceOpts.BacktrackBranchFactor = *backtrackBranchFactor
	}

	files, err := collectRequestFiles(flag.Args())
	if err != nil {
		return err
	}

	if *cpu != "" {
		logger.Infof("writing cpu data to [%s]", *cpu)
		f, err := os.Create(*cpu)
		if err != nil {
			return fmt.Errorf("couldn't create %s %w", *cpu, err)
		}

		err = pprof.StartCPUProfile(f)
		if err != nil {
			return fmt.Errorf("could not start CPU profile: %w", err)
		}
		defer func() {
			pprof.StopCPUProfile()
			err = f.Close()
			if err != nil {
				logger.Errorf("couldn't write profiling file: %v", err)
			}
		}()

		if len(files) > 1 {
			logger.Info("-cpu: skipping the repeated re-plan loop, the sequence itself is what gets profiled")
		}
	}

	// Persist learned roadmaps across runs: harvested corridors and scene
	// verdicts are what make replans of a hard scene sub-second, and replaying
	// captures cold defeats them otherwise. Respect an explicit setting;
	// export MOTION_ROADMAP_CACHE_DIR="" to disable.
	if _, ok := os.LookupEnv("MOTION_ROADMAP_CACHE_DIR"); !ok {
		if cacheDir, err := os.UserCacheDir(); err == nil {
			utils.UncheckedError(os.Setenv("MOTION_ROADMAP_CACHE_DIR", filepath.Join(cacheDir, "viam-motion-roadmap")))
		}
	}

	// The default logger keeps `mp` at the default INFO level. But all loggers underneath only emit
	// WARN+ logs. Let's start with DEBUG everywhere and:
	logger.SetLevel(logging.DEBUG)
	if *verbose {
		// For verbose keep everything at DEBUG and only claw back `ik` logs to INFO.
		reg.Update([]logging.LoggerPatternConfig{
			{
				Pattern: "*.ik",
				Level:   "INFO",
			},
		}, logger)
	} else {
		// For regular cmd-plan runs, leave `mp` at DEBUG, and promote underneath loggers to emit
		// INFO+ logs.
		reg.Update([]logging.LoggerPatternConfig{
			{
				Pattern: "*.mp.*",
				Level:   "INFO",
			},
			{
				Pattern: "*.networking.*",
				Level:   "INFO",
			},
		}, logger)
	}

	var override *frameSystemOverride
	if *fsOverrideFile != "" {
		var err error
		if override, err = readFrameSystemOverride(*fsOverrideFile); err != nil {
			return err
		}
	}

	metricsExporter := perf.NewDevelopmentExporterWithOptions(perf.DevelopmentExporterOptions{
		ReportingInterval: time.Second * 10,
		TracesDisabled:    true,
	})
	if err := metricsExporter.Start(); err != nil {
		return err
	}

	spansExporter := perf.NewOtelDevelopmentExporter()
	//nolint: errcheck
	trace.SetProvider(ctx, sdktrace.WithResource(otelresource.Empty()))
	trace.AddExporters(spansExporter)

	mpLogger := logger
	if *quiet {
		// Suppress logs by using a logger that has no appenders to output to.
		mpLogger = logging.NewBlankLogger("mp")
	}

	r := &runner{
		opts: &runOptions{
			pseudolinearLine:        *pseudolinearLine,
			pseudolinearOrientation: *pseudolinearOrientation,
			seed:                    *seed,
			leaderFollower:          *leaderFollower,
			leaderGoal:              leaderGoal,
			loop:                    *loop,
			cpu:                     *cpu,
			interactive:             *interactive,
			host:                    *host,
			forceMotion:             *forceMotion,
			showPoses:               *showPoses,
			tryManySeeds:            *tryManySeeds,
			noViz:                   *noViz,
			chain:                   *chain,
			batch:                   *batch,
			noPartialPlans:          *noPartialPlans,
			sequenceOpts:            sequenceOpts,
			gripGap:                 *gripGap,
		},
		override: override,
		logger:   logger,
		mpLogger: mpLogger,
		mylog:    log.New(os.Stdout, "", 0),
		start:    time.Now(),
		single:   len(files) == 1,
	}

	if !r.single {
		mode := "as recorded"
		if r.opts.chain {
			mode = "chained, each plan starting where the previous one ended"
		}
		if r.opts.batch {
			mode += ", as one sequence that backtracks into earlier plans when a later one fails"
		}
		logger.Infof("replaying %d plan requests %s", len(files), mode)
	}

	var results []*stepResult

	// failure is the first planning error. It ends the sequence, but only after the summary and
	// waypoints for everything that did plan have been written.
	var failure error
	var notRun []string

	// carried is the configuration the previous plan ended in. Only ever populated in chained mode.
	var carried referenceframe.FrameSystemInputs

	// perFile is what the loop below plans one request at a time. A batch plans everything up
	// front, and is reported on in the same way afterwards.
	perFile := files
	var backtrack *backtrackReport
	if r.opts.batch {
		outcome, err := r.runBatch(ctx, files)
		if err != nil {
			return err
		}
		results, failure, backtrack = outcome.results, outcome.failure, outcome.backtrack
		perFile = nil
	}

	for i, file := range perFile {
		req, origPlan, err := r.loadRequest(file)
		if err != nil {
			return err
		}

		var recordedStart referenceframe.FrameSystemInputs
		if carried != nil {
			recordedStart = req.StartState.Configuration()

			if err := chainStartState(req, carried, logger); err != nil {
				return err
			}
		}

		res, err := r.planOne(ctx, &step{
			idx: i, total: len(files), file: file, req: req, origPlan: origPlan, recordedStart: recordedStart,
		})
		if err != nil {
			return err
		}
		results = append(results, res)

		if res.err != nil {
			failure = fmt.Errorf("plan %d/%d %s: %w", i+1, len(files), file, res.err)
			notRun = files[i+1:]
			break
		}

		if res.plan == nil {
			// Interactive mode consumed a planning failure. There is no end state to chain from,
			// and replaying the rest of a sequence past a failure isn't what the user asked for.
			break
		}

		if r.opts.chain {
			if res.meta != nil && res.meta.PartialError != nil {
				logger.Warnf("plan %d/%d is partial (%v); the next request starts from where it stopped",
					i+1, len(files), res.meta.PartialError)
			}
			if carried = endConfiguration(res.plan); carried == nil {
				return fmt.Errorf("cannot chain from %s: its plan has an empty trajectory", file)
			}
		}
	}

	if err := trace.Shutdown(ctx); err != nil {
		logger.Errorw("Got error while shutting down tracing", "err", err)
	}
	metricsExporter.Stop()

	if !r.single {
		printSummary(r.mylog, results, notRun, time.Since(r.start))
	}

	if backtrack != nil {
		r.printBacktrackSummary(backtrack)
	}

	if *waypointsFile != "" {
		plans := make([]motionplan.Plan, 0, len(results))
		for _, res := range results {
			if res.plan != nil {
				plans = append(plans, res.plan)
			}
		}
		if len(plans) == 0 {
			logger.Warnf("not writing %s, the run produced no plans", *waypointsFile)
		} else if err := writeWaypointsToFile(ctx, plans, *waypointsFile); err != nil {
			return err
		}
	}

	return failure
}

// sequenceOutcome is what planning a sequence of requests produced, in the form the end-of-run
// summary and waypoints output take.
type sequenceOutcome struct {
	results []*stepResult
	// failure is why the sequence could not be planned, if it could not.
	failure error
	// backtrack is what the backtrack summary is printed from. Nil when nothing was planned as a
	// sequence.
	backtrack *backtrackReport
}

// backtrackReport holds what printBacktrackSummary needs from one PlanMotionSequence call.
type backtrackReport struct {
	files     []string
	requests  []*armplanning.PlanRequest
	plans     []motionplan.Plan
	metas     []*armplanning.PlanMeta
	succeeded bool
}

// runBatch plans every file as one sequence with armplanning.PlanMotionSequence, which backtracks
// into earlier requests when a later one cannot be planned from where they ended. It then reports
// on each plan just as the one-at-a-time path would.
//
// PlanMotionSequence chooses each request's start itself, so unlike chainStartState it says
// nothing about frames that carried over with a different shape or outside their limits, and it
// does not say which request was the one that could not be planned.
func (r *runner) runBatch(ctx context.Context, files []string) (*sequenceOutcome, error) {
	var requests []*armplanning.PlanRequest
	var origPlans []motionplan.Plan
	var recordedStarts []referenceframe.FrameSystemInputs
	for idx, file := range files {
		req, origPlan, err := r.loadRequest(file)
		if err != nil {
			return nil, err
		}

		// PlanMotionSequence replaces every later request's start state, so keep the recorded one
		// to measure how far the sequence moved away from it.
		var recordedStart referenceframe.FrameSystemInputs
		if idx > 0 {
			recordedStart = req.StartState.Configuration()
		}

		requests = append(requests, req)
		origPlans = append(origPlans, origPlan)
		recordedStarts = append(recordedStarts, recordedStart)
	}

	r.logger.Infof("planning %d requests as one sequence", len(requests))
	plans, metas, err := armplanning.PlanMotionSequence(ctx, r.mpLogger, requests, r.opts.sequenceOpts)
	if err != nil {
		r.mylog.Printf("\nFAILED: no sequence of plans found for the %d requests: %v", len(requests), err)

		return &sequenceOutcome{
			failure:   fmt.Errorf("planning %d requests as a sequence: %w", len(requests), err),
			backtrack: &backtrackReport{files: files, requests: requests, plans: plans, metas: metas},
		}, nil
	}

	outcome := &sequenceOutcome{backtrack: &backtrackReport{files: files, requests: requests, plans: plans, metas: metas, succeeded: true}}
	for idx, file := range files {
		current := &step{
			idx: idx, total: len(files), file: file, req: requests[idx], origPlan: origPlans[idx], recordedStart: recordedStarts[idx],
		}
		r.printStepHeader(current)

		if metas[idx].BacktrackCounter > 0 {
			r.mylog.Printf("plan %d/%d was planned %d times because the sequence backtracked",
				idx+1, len(files), metas[idx].BacktrackCounter+1)
		}

		res, err := r.finishStep(ctx, current, plans[idx], metas[idx], nil, metas[idx].Duration)
		if err != nil {
			return nil, err
		}
		outcome.results = append(outcome.results, res)
	}

	return outcome, nil
}

// printBacktrackSummary shows, for every plan of a sequence that had solutions rejected, the
// configuration the plan started from, the configuration it finished with and each rejected end
// configuration. Rows are joints. Below them:
//
//   - Linf is the largest per-joint difference between a rejected end and the final end, which is
//     what decides whether a planner solution is dropped as a repeat of a rejected one: it must be
//     within rejectionTolerance on every joint of every frame to be dropped. Raw joint values are
//     compared, so an angle that differs by a full turn is a different solution.
//   - cost is the request's configuration distance metric (the L2 distance unless the planner
//     options say otherwise) from the start the solution was planned from to the solution. The
//     planner also adds a small bias for joints far from the middle of their range, which is not
//     included.
//
// When the sequence failed, the final end is whatever the plan's last attempt produced, which is
// not a working solution, and plans that were never planned have none.
func (r *runner) printBacktrackSummary(report *backtrackReport) {
	const rejectionTolerance = 0.01

	header := false
	for idx, meta := range report.metas {
		if meta == nil || len(meta.RejectedSolutions) == 0 {
			continue
		}

		if !header {
			r.mylog.Printf("\nBacktrack summary:")
			header = true
		}

		endLabel := "final"
		if !report.succeeded {
			endLabel = "last attempt"
		}

		var finalStart, finalEnd referenceframe.FrameSystemInputs
		if idx < len(report.plans) && report.plans[idx] != nil {
			trajectory := report.plans[idx].Trajectory()
			finalStart, finalEnd = trajectory[0], trajectory[len(trajectory)-1]
		}

		metric := motionplan.GetConfigurationDistanceFunc(motionplan.FSConfigurationL2DistanceMetric)
		if options := report.requests[idx].PlannerOptions; options != nil {
			metric = motionplan.GetConfigurationDistanceFunc(options.ConfigurationDistanceMetric)
		}

		cost := func(start, end referenceframe.FrameSystemInputs) string {
			if start == nil || end == nil {
				return "-"
			}

			return fmt.Sprintf("%.4f", metric(&motionplan.SegmentFS{
				StartConfiguration: start.ToLinearInputs(),
				EndConfiguration:   end.ToLinearInputs(),
			}))
		}

		r.mylog.Printf("plan %d/%d %s: %d rejected solutions, planned %d times",
			idx+1, len(report.files), filepath.Base(report.files[idx]), len(meta.RejectedSolutions), meta.BacktrackCounter+1)

		frameNames := map[string]bool{}
		for _, rejected := range meta.RejectedSolutions {
			for frameName, inputs := range rejected.End {
				if len(inputs) > 0 {
					frameNames[frameName] = true
				}
			}
		}

		for _, frameName := range slices.Sorted(maps.Keys(frameNames)) {
			r.mylog.Printf("  frame %q", frameName)

			// One column per configuration: the start, the final end, then each rejected end.
			columns := []referenceframe.FrameSystemInputs{finalStart, finalEnd}
			titles := []string{"start", endLabel}
			for rejectedIdx, rejected := range meta.RejectedSolutions {
				columns = append(columns, rejected.End)
				titles = append(titles, fmt.Sprintf("rejected %d", rejectedIdx+1))
			}

			line := fmt.Sprintf("    %-6s", "joint")
			for _, title := range titles {
				line += fmt.Sprintf(" %12s", title)
			}
			r.mylog.Printf("%s", line)

			for jointIdx := range meta.RejectedSolutions[0].End[frameName] {
				line = fmt.Sprintf("    %-6d", jointIdx)
				for _, column := range columns {
					if jointIdx < len(column[frameName]) {
						line += fmt.Sprintf(" %12.4f", column[frameName][jointIdx])
					} else {
						line += fmt.Sprintf(" %12s", "-")
					}
				}
				r.mylog.Printf("%s", line)
			}

			line = fmt.Sprintf("    %-6s %12s %12s", "Linf", "", "")
			for _, rejected := range meta.RejectedSolutions {
				if finalEnd == nil {
					line += fmt.Sprintf(" %12s", "-")
					continue
				}

				distance := referenceframe.InputsLinfDistance(finalEnd[frameName], rejected.End[frameName])
				marker := ""
				if distance <= rejectionTolerance {
					marker = "*"
				}
				line += fmt.Sprintf(" %11.4f%1s", distance, marker)
			}
			r.mylog.Printf("%s", line)
		}

		line := fmt.Sprintf("    %-6s %12s %12s", "cost", "", cost(finalStart, finalEnd))
		for _, rejected := range meta.RejectedSolutions {
			line += fmt.Sprintf(" %12s", cost(rejected.Start, rejected.End))
		}
		r.mylog.Printf("%s", line)

		for rejectedIdx, rejected := range meta.RejectedSolutions {
			if finalStart == nil || startsAgree(finalStart, rejected.Start, rejectionTolerance) {
				continue
			}

			r.mylog.Printf("  rejected %d was planned from a different start than the one above", rejectedIdx+1)
		}
	}

	if header {
		r.mylog.Printf("Linf is the largest per-joint difference from the plan's end. * marks a difference within %v.",
			rejectionTolerance)
	}
}

// startsAgree reports whether two configurations are within tolerance on every joint of every frame.
func startsAgree(first, second referenceframe.FrameSystemInputs, tolerance float64) bool {
	for frameName, inputs := range first {
		if referenceframe.InputsLinfDistance(inputs, second[frameName]) > tolerance {
			return false
		}
	}

	return true
}

// collectRequestFiles resolves the positional arguments into the sequence of requests to replay,
// expanding a directory to the .json files directly inside it, non-recursively.
//
// Order is os.ReadDir's, by filename, so step 10 sorts before step 2 in a sequence numbered
// without padding; name the files explicitly when the order matters. Every path is resolved up
// front so a typo in the last argument doesn't surface after minutes of planning the others.
func collectRequestFiles(args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New("need at least one json file or directory")
	}

	var files []string
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			return nil, err
		}

		if !info.IsDir() {
			files = append(files, arg)
			continue
		}

		entries, err := os.ReadDir(arg)
		if err != nil {
			return nil, err
		}

		found := 0
		for _, entry := range entries {
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
				continue
			}
			files = append(files, filepath.Join(arg, entry.Name()))
			found++
		}
		if found == 0 {
			return nil, fmt.Errorf("no json files in %s", arg)
		}
	}

	return files, nil
}

// loadRequest reads one request off disk and applies everything that is a property of the run
// rather than of the recorded request: the pseudolinear constraints, the seed, partial plans, leader/follower and the
// frame system override.
func (r *runner) loadRequest(file string) (*armplanning.PlanRequest, motionplan.Plan, error) {
	r.logger.Infof("reading plan from %s", file)
	req, origPlan, err := armplanning.ReadRequestAndResponseFromFile(file)
	if err != nil {
		return nil, nil, err
	}

	if r.opts.pseudolinearLine > 0 || r.opts.pseudolinearOrientation > 0 {
		req.Constraints.AddPseudolinearConstraint(
			motionplan.PseudolinearConstraint{r.opts.pseudolinearLine, r.opts.pseudolinearOrientation},
		)
	}

	if r.opts.seed >= 0 {
		req.PlannerOptions.RandomSeed = r.opts.seed
	}

	if r.opts.noPartialPlans && req.PlannerOptions.ReturnPartialPlan {
		req.PlannerOptions.ReturnPartialPlan = false
		r.logger.Infof("-no-partial-plans: cleared return_partial_plan on %s", filepath.Base(file))
	}

	if r.opts.leaderFollower {
		req.PlannerOptions.LeaderFollower = true
	}
	if len(r.opts.leaderGoal) > 0 {
		req.PlannerOptions.LeaderGoalPostures = append(req.PlannerOptions.LeaderGoalPostures, r.opts.leaderGoal)
	}

	if r.override != nil {
		if err := r.override.apply(req.FrameSystem, r.logger); err != nil {
			return nil, nil, fmt.Errorf("applying %s to %s: %w", r.override.source, file, err)
		}
	}

	// Must run after the override, because the seed cache is built from the frame system's limits.
	if err := armplanning.PrepSmartSeed(req.FrameSystem, r.logger); err != nil {
		return nil, nil, err
	}

	return req, origPlan, nil
}

// planOne plans a single request, reports on it, and renders and executes it if asked to.
func (r *runner) planOne(ctx context.Context, s *step) (*stepResult, error) {
	r.printStepHeader(s)

	r.logger.Infof("starting motion planning for %d goals", len(s.req.Goals))

	planStart := time.Now()
	plan, meta, planErr := armplanning.PlanMotion(ctx, r.mpLogger, s.req)

	return r.finishStep(ctx, s, plan, meta, planErr, time.Since(planStart))
}

// printStepHeader announces a step of a multi-request run.
func (r *runner) printStepHeader(s *step) {
	if !r.single {
		r.mylog.Printf("\n===== plan %d/%d: %s =====", s.idx+1, s.total, s.file)
	}
}

// finishStep is everything that follows planning a step: comparing it to the recording, reporting
// on it, and rendering and executing it if asked to. duration is how long planning took.
func (r *runner) finishStep(
	ctx context.Context,
	s *step,
	plan motionplan.Plan,
	meta *armplanning.PlanMeta,
	planErr error,
	duration time.Duration,
) (*stepResult, error) {
	req := s.req
	res := &stepResult{
		file:     s.file,
		goals:    len(req.Goals),
		plan:     plan,
		meta:     meta,
		duration: duration,
	}

	res.hasRecording = s.origPlan != nil
	res.startDrift = startDrift(s.recordedStart, req.StartState.Configuration())

	if planErr == nil {
		var err error
		if res.totalCartesion, res.totalL2, err = planDistances(plan); err != nil {
			return nil, err
		}

		res.div = compareToRecorded(s.origPlan, plan, s.recordedStart, req.StartState.Configuration())
	}

	if r.opts.interactive {
		if err := doInteractive(req, plan, planErr, r.mylog, r.opts.showPoses); err != nil {
			r.logger.Fatal("Interactive mode failed:", err)
		}
		if planErr != nil {
			// The user has already inspected the failure interactively, so exit cleanly rather
			// than surfacing the planning error a second time.
			res.plan = nil
		}
		return res, nil
	}

	if planErr != nil {
		if plan != nil {
			r.mylog.Printf("error but partial result of length: %d", len(plan.Trajectory()))
		}

		// Reported in the sequence summary, which the caller prints before surfacing the error.
		res.plan, res.err = nil, planErr

		return res, nil
	}

	if len(plan.Path()) != len(plan.Trajectory()) {
		return nil, fmt.Errorf("path and trajectory not the same %d vs %d", len(plan.Path()), len(plan.Trajectory()))
	}

	// Keep re-planning under the profiler so a single request yields a sample big enough to read.
	// A sequence is its own workload and needs no padding.
	for r.opts.cpu != "" && r.single && time.Since(r.start) < (45*time.Second) {
		ss := time.Now()
		if _, _, err := armplanning.PlanMotion(ctx, r.mpLogger, req); err != nil {
			return nil, err
		}
		r.mylog.Printf("extra plan took %v", time.Since(ss))
	}

	if r.opts.tryManySeeds > 1 {
		if err := r.reportManySeeds(ctx, req); err != nil {
			return nil, err
		}
	}

	r.reportPlan(req, plan, meta, s.origPlan, res)

	if r.opts.gripGap != "" {
		if err := reportGripGap(req, plan, r.opts.gripGap, r.mylog); err != nil {
			return nil, err
		}
	}

	for i := 0; !r.opts.noViz && i < r.opts.loop; i++ {
		if err := visualize(req, plan, r.mylog, r.opts.showPoses); err != nil {
			r.mylog.Println("Couldn't visualize motion plan. Motion-tools server is probably not running. Skipping. Err:", err)
			break
		}
	}

	if r.opts.host != "" {
		if err := executeOnArm(ctx, r.opts.host, plan, r.opts.forceMotion, r.logger); err != nil {
			return nil, err
		}
	}

	return res, nil
}

// reportManySeeds re-plans the request under a range of random seeds and reports the spread of
// joint space distances, to show how much of a plan's quality is luck.
func (r *runner) reportManySeeds(ctx context.Context, req *armplanning.PlanRequest) error {
	minDistance := 10000.0
	maxDistance := 0.0

	for i := 1; i < r.opts.tryManySeeds; i++ {
		req.PlannerOptions.RandomSeed = i
		seedPlan, _, err := armplanning.PlanMotion(ctx, r.logger, req)
		if err != nil {
			return fmt.Errorf("planning for seed %d failed %w", i, err)
		}

		seedTotalL2 := 0.0
		t := seedPlan.Trajectory()
		for idx := 1; idx < len(t); idx++ {
			for k := range t[idx] {
				myl2n := referenceframe.InputsL2Distance(t[idx-1][k], t[idx][k])
				seedTotalL2 += myl2n
			}
		}

		minDistance = min(minDistance, seedTotalL2)
		maxDistance = max(maxDistance, seedTotalL2)

		r.mylog.Printf("tryManySeeds seed %4d: traj_len=%d l2=%0.4f", i, len(t), seedTotalL2)
	}
	r.mylog.Printf("tryManySeeds result min: %0.2f max:%0.2f", minDistance, maxDistance)

	return nil
}

// planDistances is how far a plan travels in cartesian space and in joint space, summed over every
// moving frame. Kept separate from reportPlan so that modes which skip the report, interactive
// mode in particular, still have real numbers to put in the sequence summary.
func planDistances(plan motionplan.Plan) (totalCartesion, totalL2 float64, err error) {
	for idx, p := range plan.Path() {
		t := plan.Trajectory()[idx]
		if len(p) != len(t) {
			return 0, 0, fmt.Errorf("p and t are different sizes %d vs %d", len(p), len(t))
		}
		if idx == 0 {
			continue
		}

		// Keyed off the path rather than the trajectory so that a frame without a pose can never
		// be dereferenced, and skipping unnamed frames the way the step report does.
		for c, pose := range p {
			if c == "" || len(t[c]) == 0 {
				continue
			}
			totalL2 += referenceframe.InputsL2Distance(plan.Trajectory()[idx-1][c], t[c])
			totalCartesion += pose.Pose().Point().Distance(plan.Path()[idx-1][c].Pose().Point())
		}
	}

	return totalCartesion, totalL2, nil
}

// reportPlan prints the step-by-step breakdown of a plan.
func (r *runner) reportPlan(
	req *armplanning.PlanRequest,
	plan motionplan.Plan,
	meta *armplanning.PlanMeta,
	origPlan motionplan.Plan,
	res *stepResult,
) {
	mylog := r.mylog

	relevantParts := []string{}
	for c := range plan.Path()[0] {
		if len(c) == 0 {
			continue
		}
		relevantParts = append(relevantParts, c)
	}
	sort.Strings(relevantParts)

	if origPlan != nil {
		mylog.Printf("Original plan length: %v Current plan length: %v\n",
			len(origPlan.Trajectory()), len(plan.Trajectory()))
	}
	for idx, p := range plan.Path() {
		mylog.Printf("step %d", idx)

		t := plan.Trajectory()[idx]

		for _, c := range relevantParts {
			pp := p[c]
			if len(t[c]) == 0 {
				continue
			}
			mylog.Printf("\t\t %s", c)
			mylog.Printf("\t\t\t %v", pp)
			mylog.Printf("\t\t\t joints: %v", logging.FloatArrayFormat{"%0.2f", t[c]})
			if idx > 0 {
				p := plan.Trajectory()[idx-1][c]

				mylog.Printf("\t\t\t\t distances l2: %0.4f Linf %0.4f cartesion: %0.2f",
					referenceframe.InputsL2Distance(p, t[c]),
					referenceframe.InputsLinfDistance(p, t[c]),
					pp.Pose().Point().Distance(plan.Path()[idx-1][c].Pose().Point()))

				deltas := []float64{}
				for i, a := range t[c] {
					deltas = append(deltas, a-p[i])
				}

				mylog.Printf("\t\t\t\t deltas: %v", logging.FloatArrayFormat{"%0.5f", deltas})
			}
		}
	}

	if meta.PartialError != nil {
		mylog.Printf("partial results, error: %v", meta.PartialError)
	}

	mylog.Printf("planning took %v for %d goals => trajectory length: %d",
		res.duration.Truncate(time.Millisecond), len(req.Goals), len(plan.Trajectory()))
	mylog.Printf("totalCartesion: %0.4f\n", res.totalCartesion)
	mylog.Printf("totalL2: %0.4f\n", res.totalL2)

	// Print delta statistics if trajectory has more than 5 points
	if len(plan.Trajectory()) > 5 {
		stats := armplanning.TrajectoryDeltaStats(plan.Trajectory())
		mylog.Printf("\nDelta Statistics (trajectory length: %d):", len(plan.Trajectory()))
		for _, s := range stats {
			mylog.Printf("  %s:%d: avg=%0.5f stddev=%0.5f outside1=%d outside2=%d (n=%d)",
				s.Component, s.JointIdx, s.Mean, s.StdDev, s.Outside1, s.Outside2, s.Count)
		}
	}
}

// printSummary reports only what a sequence run has to say about its recorded responses: which
// plans diverged from them, and, if the run stopped on a planning failure, which plan that was and
// whether its request file recorded a solution. Callers skip it when a single request was given.
func printSummary(mylog *log.Logger, results []*stepResult, notRun []string, wallClock time.Duration) {
	mylog.Printf("\n===== sequence summary: %d plan(s) in %v =====", len(results), wallClock.Truncate(time.Millisecond))

	matched, unrecorded, diverged, first := 0, 0, 0, 0
	var failed *stepResult
	failedIdx := 0

	for idx, res := range results {
		switch {
		case res.err != nil:
			failed, failedIdx = res, idx+1
		case res.plan == nil || res.div == nil:
			unrecorded++
		case res.div.diverged():
			if diverged == 0 {
				first = idx + 1
			}
			diverged++

			mylog.Printf("  plan %d (%s) DIVERGES from its recorded response:", idx+1, filepath.Base(res.file))
			if res.div.startDrift > divergeStartDriftRad {
				mylog.Printf("    it started with a joint %0.4f rad from the recorded start", res.div.startDrift)
			}
			for _, reason := range res.div.reasons {
				mylog.Printf("    - %s", reason)
			}
		default:
			matched++
		}
	}

	switch {
	case diverged > 0:
		mylog.Printf("  first divergence: plan %d (%s)", first, filepath.Base(results[first-1].file))
	case matched > 0:
		mylog.Printf("  no divergence: all %d successful plan(s) matched their recorded responses", matched)
	}
	if unrecorded > 0 {
		mylog.Printf("  %d successful plan(s) had no recorded response to compare against", unrecorded)
	}

	if failed == nil {
		return
	}

	mylog.Printf("  FAILED: plan %d (%s): %v", failedIdx, filepath.Base(failed.file), failed.err)
	if failed.hasRecording {
		mylog.Printf("    its request file recorded a solution")
	} else {
		mylog.Printf("    its request file recorded no solution")
	}
	if failed.startDrift > divergeStartDriftRad {
		mylog.Printf("    it started with a joint %0.4f rad from the recorded start", failed.startDrift)
	}
	if len(notRun) > 0 {
		mylog.Printf("  %d later plan(s) not run", len(notRun))
	}
}

// endConfiguration is the configuration a plan leaves the robot in, or nil if the plan is empty.
func endConfiguration(plan motionplan.Plan) referenceframe.FrameSystemInputs {
	traj := plan.Trajectory()
	if len(traj) == 0 {
		return nil
	}
	return traj[len(traj)-1]
}

// chainStartState replaces req's recorded start state with the configuration the previous plan
// ended in, which is what -chain does.
//
// Only the configuration carries over. Each request keeps its own frame system, obstacles and
// goals, so a chained replay answers "could the robot have run these plans back to back" rather
// than re-planning the whole sequence as one motion. Frames the previous plan didn't cover keep
// whatever the request recorded for them, and every such divergence is logged: a chain that
// silently starts somewhere other than where the last one stopped is worse than no chain at all.
func chainStartState(req *armplanning.PlanRequest, prevEnd referenceframe.FrameSystemInputs, logger logging.Logger) error {
	merged := referenceframe.FrameSystemInputs{}
	for name, inputs := range req.StartState.Configuration() {
		merged[name] = slices.Clone(inputs)
	}

	for _, name := range sortedFrameNames(prevEnd) {
		inputs := prevEnd[name]
		if len(inputs) == 0 {
			// A frame that cannot move has nothing to carry over.
			continue
		}

		frame := req.FrameSystem.Frame(name)
		if frame == nil {
			logger.Warnf("chain: dropping the end configuration of frame %q, absent from the next request's frame system", name)
			continue
		}
		if len(frame.DoF()) != len(inputs) {
			return fmt.Errorf("chain: frame %q ended the previous plan with %d inputs but takes %d",
				name, len(inputs), len(frame.DoF()))
		}

		for i, limit := range frame.DoF() {
			if inputs[i] < limit.Min || inputs[i] > limit.Max {
				// Tightening a limit with -fs-override, or two requests captured against
				// different limits, can leave the robot parked outside the bounds it lands in.
				// The planner can still move it back inside, so say so and carry on.
				logger.Warnf("chain: frame %q joint %d carries over as %0.4f, outside its limit [%0.4f, %0.4f]",
					name, i, inputs[i], limit.Min, limit.Max)
			}
		}

		merged[name] = slices.Clone(inputs)
	}

	for _, name := range sortedFrameNames(merged) {
		if len(merged[name]) == 0 {
			continue
		}
		if _, carried := prevEnd[name]; !carried {
			logger.Warnf("chain: frame %q keeps the start configuration recorded in the request, "+
				"the previous plan did not cover it", name)
		}
	}

	req.StartState = armplanning.NewPlanState(nil, merged)

	return nil
}

// sortedFrameNames keeps the warnings emitted while walking a configuration in a stable order.
func sortedFrameNames(inputs referenceframe.FrameSystemInputs) []string {
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Red and blue are reserved for path shadows and goal poses, so no scene object uses them.
const (
	// staticColor marks geometry that never moves: obstacles and frames with no DoF anywhere in
	// their ancestry. It matches the visualizer's own fallback.
	staticColor = "magenta"
	// actuatedColor is shared by every frame that has its own DoF.
	actuatedColor = "gold"
	// allowedCollisionColor replaces staticColor for static geometry named in an allowed-collision
	// pair, drawn see-through so whatever it is allowed to overlap stays visible.
	allowedCollisionColor = "green"
	// allowedCollisionAlpha is 30% opacity, i.e. 70% transparency.
	allowedCollisionAlpha = 77
)

// staticGeometryColor colors static geometry, telling apart geometry the planner is allowed to
// collide with.
func staticGeometryColor(allowedCollision bool) draw.Color {
	if allowedCollision {
		return draw.ColorFromName(allowedCollisionColor).SetAlpha(allowedCollisionAlpha)
	}
	return draw.ColorFromName(staticColor)
}

// allowedCollisionNames returns every frame or geometry name that appears on either side of an
// allowed-collision pair.
func allowedCollisionNames(constraints *motionplan.Constraints) map[string]bool {
	names := map[string]bool{}
	if constraints == nil {
		return names
	}
	for _, spec := range constraints.CollisionSpecification {
		for _, allow := range spec.Allows {
			names[allow.Frame1] = true
			names[allow.Frame2] = true
		}
	}
	return names
}

// frameAllowsCollision mirrors how the planner resolves allowed-collision names: a component name
// also covers its "_origin" frame, and a geometry label covers that geometry. The visualizer colors
// whole frames, so one allowed geometry marks its entire frame.
func frameAllowsCollision(allowed map[string]bool, frameName string, gif *referenceframe.GeometriesInFrame) bool {
	if allowed[frameName] {
		return true
	}
	if component, ok := strings.CutSuffix(frameName, "_origin"); ok && allowed[component] {
		return true
	}
	return slices.ContainsFunc(gif.Geometries(), func(g spatialmath.Geometry) bool { return allowed[g.Label()] })
}

// carriedPalette colors frames that have no DoF of their own but ride on an ancestor that does
// (e.g. a gripper or camera on an arm). Each such frame gets its own entry; the palette wraps if
// there are more frames than colors.
var carriedPalette = []string{
	"darkorange", "teal", "darkviolet", "turquoise", "saddlebrown", "darkslategray", "tan", "olive", "black",
}

type frameMotion int

const (
	frameStatic frameMotion = iota
	frameActuated
	frameCarried
)

// classifyFrame reports whether frame name moves because of its own DoF, because of an
// ancestor's DoF, or not at all. Unknown frames are static.
func classifyFrame(fs *referenceframe.FrameSystem, name string) frameMotion {
	frame := fs.Frame(name)
	if frame == nil {
		return frameStatic
	}
	if len(frame.DoF()) > 0 {
		return frameActuated
	}
	parent, err := fs.Parent(frame)
	for parent != nil && err == nil {
		if len(parent.DoF()) > 0 {
			return frameCarried
		}
		parent, err = fs.Parent(parent)
	}
	return frameStatic
}

// enclosureNameParts are the name fragments of frames that box the scene in.
var enclosureNameParts = []string{"wall", "ceiling"}

// transparentEnclosureColors renders any frame whose name contains one of
// enclosureNameParts nearly see-through so walls and ceilings don't occlude the
// robot and scene. Matching on substring catches both prefixes (wall-back) and
// suffixes (right-wall). Frames absent from the returned map keep their default
// inherited color.
func transparentEnclosureColors(fs *referenceframe.FrameSystem) map[string]draw.Color {
	colors := map[string]draw.Color{}
	for _, name := range fs.FrameNames() {
		if slices.ContainsFunc(enclosureNameParts, func(part string) bool { return strings.Contains(name, part) }) {
			colors[name] = draw.NewColor(draw.WithRGBA(128, 128, 128, 40))
		}
	}
	return colors
}

// frameColors assigns a color to every frame that carries geometry, according to its
// classifyFrame motion. Enclosure frames keep their transparentEnclosureColors color regardless
// of motion.
// Carried frames are colored in sorted name order, so a given frame system gets the same colors on
// every render and every run. allowed holds the allowedCollisionNames.
func frameColors(
	fs *referenceframe.FrameSystem, inputs referenceframe.FrameSystemInputs, allowed map[string]bool,
) (map[string]draw.Color, error) {
	gifs, err := referenceframe.FrameSystemGeometries(fs, inputs)
	if err != nil {
		return nil, err
	}

	colors := transparentEnclosureColors(fs)
	carried := 0
	for _, name := range slices.Sorted(maps.Keys(gifs)) {
		if _, isEnclosure := colors[name]; isEnclosure {
			continue
		}
		switch classifyFrame(fs, name) {
		case frameActuated:
			colors[name] = draw.ColorFromName(actuatedColor)
		case frameCarried:
			colors[name] = draw.ColorFromName(carriedPalette[carried%len(carriedPalette)])
			carried++
		case frameStatic:
			colors[name] = staticGeometryColor(frameAllowsCollision(allowed, name, gifs[name]))
		}
	}
	return colors, nil
}

// obstacleColors returns one color per obstacle, in the order DrawWorldState draws them.
func obstacleColors(
	worldState *referenceframe.WorldState,
	fs *referenceframe.FrameSystem,
	inputs referenceframe.FrameSystemInputs,
	allowed map[string]bool,
) ([]draw.Color, error) {
	// Obstacles can be expressed in frames of the frame system (e.g. a camera mounted on an
	// arm), so resolving them needs the frame system and inputs.
	obstacles, err := worldState.ObstaclesInWorldFrame(fs, inputs)
	if err != nil {
		return nil, err
	}
	geoms := obstacles.Geometries()
	colors := make([]draw.Color, len(geoms))
	for i, geom := range geoms {
		colors[i] = staticGeometryColor(allowed[geom.Label()])
	}
	return colors, nil
}

// drawScene clears the visualizer and draws the obstacles and the frame system at inputs.
func drawScene(req *armplanning.PlanRequest, inputs referenceframe.FrameSystemInputs, colors map[string]draw.Color) error {
	if _, err := viz.RemoveAll(); err != nil {
		return err
	}

	worldState := req.GetWorldState()
	obstacles, err := obstacleColors(worldState, req.FrameSystem, inputs, allowedCollisionNames(req.Constraints))
	if err != nil {
		return err
	}
	if _, err := viz.DrawWorldState(viz.DrawWorldStateOptions{
		WorldState:  worldState,
		FrameSystem: req.FrameSystem,
		Inputs:      inputs,
		Colors:      obstacles,
	}); err != nil {
		return err
	}

	_, err = viz.DrawFrameSystem(viz.DrawFrameSystemOptions{
		FrameSystem: req.FrameSystem,
		Inputs:      inputs,
		Colors:      colors,
	})
	return err
}

func visualize(req *armplanning.PlanRequest, plan motionplan.Plan, mylog *log.Logger, showPoses bool) error {
	renderFramePeriod := 5 * time.Millisecond

	startInputs := req.StartState.Configuration()
	colors, err := frameColors(req.FrameSystem, startInputs, allowedCollisionNames(req.Constraints))
	if err != nil {
		return err
	}
	if err := drawScene(req, startInputs, colors); err != nil {
		return err
	}

	if err := drawGoalPoses(req); err != nil {
		return err
	}

	if showPoses {
		isMovingFrame := func(frameName string) bool {
			return classifyFrame(req.FrameSystem, frameName) != frameStatic
		}

		// Draw shadows for path positions - moving components and their descendants
		// Alternate colors to distinguish different path positions
		shadowColors := []string{"blue", "red"}
		for idx := range plan.Path() {
			gifs, err := referenceframe.FrameSystemGeometries(req.FrameSystem, plan.Trajectory()[idx])
			if err != nil {
				return err
			}
			// Pick color for this path position (alternating)
			shadowColor := shadowColors[idx%len(shadowColors)]

			// Draw shadows only for moving frames and their descendants
			for frameName, gif := range gifs {
				// Skip if this frame and all ancestors are static
				if !isMovingFrame(frameName) {
					continue
				}

				// Create copies with unique labels to not interfere with animation
				shadowGeometries := make([]spatialmath.Geometry, len(gif.Geometries()))
				for i, geom := range gif.Geometries() {
					// Copy geometry without additional transformation (identity transform)
					shadowGeom := geom.Transform(spatialmath.NewZeroPose())
					shadowGeom.SetLabel(fmt.Sprintf("shadow_%d_%s_%d", idx, geom.Label(), i))
					shadowGeometries[i] = shadowGeom
				}
				// Use the original parent frame from gif
				shadowGIF := referenceframe.NewGeometriesInFrame(gif.Parent(), shadowGeometries)
				colors := make([]draw.Color, len(shadowGeometries))
				for i := range colors {
					colors[i] = draw.ColorFromName(shadowColor)
				}
				if _, err := viz.DrawGeometriesInFrame(viz.DrawGeometriesInFrameOptions{
					Geometries: shadowGIF,
					Colors:     colors,
				}); err != nil {
					return err
				}
			}
		}
	}

	// Now animate through the path
	for idx := range plan.Path() {
		if idx > 0 {
			midPoints, err := motionplan.InterpolateSegmentFS(
				&motionplan.SegmentFS{
					StartConfiguration: plan.Trajectory()[idx-1].ToLinearInputs(),
					EndConfiguration:   plan.Trajectory()[idx].ToLinearInputs(),
					FS:                 req.FrameSystem,
				}, 2,
			)
			if err != nil {
				return err
			}

			for _, mp := range midPoints {
				if _, err := viz.DrawFrameSystem(viz.DrawFrameSystemOptions{
					FrameSystem: req.FrameSystem,
					Inputs:      mp.ToFrameSystemInputs(),
					Colors:      colors,
				}); err != nil {
					return err
				}

				time.Sleep(renderFramePeriod)
			}
		}

		if _, err := viz.DrawFrameSystem(viz.DrawFrameSystemOptions{
			FrameSystem: req.FrameSystem,
			Inputs:      plan.Trajectory()[idx],
			Colors:      colors,
		}); err != nil {
			return err
		}

		if idx == 0 {
			mylog.Println("Rendering motion plan. Num steps:", len(plan.Path()))
		}

		time.Sleep(renderFramePeriod)
	}

	return nil
}

func drawGoalPoses(req *armplanning.PlanRequest) error {
	var goalPoses []spatialmath.Pose
	for _, goalPlanState := range req.Goals {
		poses, err := goalPlanState.ComputePoses(context.Background(), req.FrameSystem)
		if err != nil {
			return err
		}

		for _, poseValue := range poses {
			// Dan: This is my guess on how to assure the goal pose is in the world reference
			// frame.
			poseInWorldFrame := poseValue.Transform(
				referenceframe.NewPoseInFrame(
					req.FrameSystem.World().Name(),
					spatialmath.NewZeroPose(),
				),
			).(*referenceframe.PoseInFrame)
			goalPoses = append(goalPoses, poseInWorldFrame.Pose())
		}
	}

	if _, err := viz.DrawPosesAsArrows(viz.DrawPosesAsArrowsOptions{
		Poses:  goalPoses,
		Colors: []draw.Color{draw.ColorFromName("blue")},
	}); err != nil {
		return err
	}

	return nil
}

func doInteractive(req *armplanning.PlanRequest, plan motionplan.Plan, planErr error, logger *log.Logger, showPoses bool) error {
	var ikErr *armplanning.IkConstraintError
	errors.As(planErr, &ikErr)
	colors, err := frameColors(req.FrameSystem, req.StartState.Configuration(), allowedCollisionNames(req.Constraints))
	if err != nil {
		return err
	}
	if err := drawScene(req, req.StartState.Configuration(), colors); err != nil {
		return err
	}

	// ikIterOrder is a hack for helping index into individual failures. Such that an interactive
	// user can deterministically reference errors.
	var ikIterOrder []string
	if ikErr != nil {
		for key := range ikErr.FailuresByType {
			ikIterOrder = append(ikIterOrder, key)
		}

		// We sort such that the failure index across runs of `cmd-plan` interactive mode will pull
		// out the same error. This does not have to be sorted in string order. That's just a
		// convenient stable comparison for now.
		slices.Sort(ikIterOrder)
	}

	stdinReader := bufio.NewReader(os.Stdin)
	render := true
	for {
		if render {
			if planErr == nil {
				if err := visualize(req, plan, logger, showPoses); err != nil {
					return err
				}
			} else {
				if ikErr != nil {
					logger.Println("Plan error:", ikErr.OutputString(true))
				} else {
					logger.Println("Plan error:", planErr)
				}
			}
			render = false
		}

		//nolint: forbidigo
		fmt.Print("$ ") // `logger.Print` seems to add a newline.
		cmd, err := stdinReader.ReadString('\n')
		cmd = strings.TrimSpace(cmd)
		switch {
		case err != nil && errors.Is(err, io.EOF):
			logger.Println("\nExiting...")
			return nil
		case cmd == "quit":
			logger.Println("Exiting...")
			return nil
		case cmd == "h" || cmd == "help":
			logger.Println("r, render")
			logger.Println("-  Rerender the selected motion plan.")
			logger.Println()
			logger.Println("le, list errors")
			logger.Println("-  If there were no IK solutions that satisfied constraints,",
				"this will list all of the failures grouped by error string.")
			logger.Println()
			logger.Println("de, detailed errors")
			logger.Println("-  If there were no IK solutions that satisfied constraints,",
				"this will list the configuration for each failed solution.")
			logger.Println()
			logger.Println("sg, show goals")
			logger.Println("-  show the goals in viz tool")
			logger.Println()
			logger.Println("re, render error <number>")
			logger.Println("-  Renders the configuration of a failed solution.")
			logger.Println()
			logger.Println("`quit` or Ctrl-d to exit")
		case cmd == "render" || cmd == "r":
			logger.Println("Rendering motion plan")
			render = true
		case cmd == "list errors" || cmd == "le":
			if ikErr == nil {
				logger.Println("The error was not an IK error. No further diagnostics.")
				logger.Println("  Err:", planErr)
				continue
			}

			logger.Println("Listing errors:")
			for _, errStr := range ikIterOrder {
				failedSolutions := ikErr.FailuresByType[errStr]
				logger.Printf("  Err: %q Count: %v", errStr, len(failedSolutions))
			}
		case cmd == "detailed errors" || cmd == "de":
			if ikErr == nil {
				logger.Println("The error was not an IK error. No further diagnostics.")
				logger.Println("  Err:", planErr)
				continue
			}

			logger.Println("Listing errors:")
			idxCounter := 1
			for _, errStr := range ikIterOrder {
				failedConfigurations := ikErr.FailuresByType[errStr]
				logger.Printf("  Err: %q Count: %v", errStr, len(failedConfigurations))
				for _, configuration := range failedConfigurations {
					logger.Printf("    %d Inputs: %v", idxCounter, configuration)
					idxCounter++
				}
			}
		case cmd == "show goals" || cmd == "sg":
			for gi, goalPlanState := range req.Goals {
				poses, err := goalPlanState.ComputePoses(context.Background(), req.FrameSystem)
				if err != nil {
					return err
				}
				for pi, poseValue := range poses {
					poseInWorldFrame := poseValue.Transform(
						referenceframe.NewPoseInFrame(
							req.FrameSystem.World().Name(),
							spatialmath.NewZeroPose(),
						),
					).(*referenceframe.PoseInFrame)
					sphere, err := spatialmath.NewSphere(poseInWorldFrame.Pose(), 10, fmt.Sprintf("goal-%d-%v", gi, pi))
					if err != nil {
						return err
					}
					if _, err := viz.DrawGeometry(viz.DrawGeometryOptions{
						Geometry: sphere,
						Color:    draw.ColorFromName("blue"),
					}); err != nil {
						return err
					}
				}
			}

		case strings.HasPrefix(cmd, "render error ") || strings.HasPrefix(cmd, "re "):
			pieces := strings.Split(cmd, " ")
			errorNumberStr := pieces[len(pieces)-1]
			errorNumber, err := strconv.Atoi(errorNumberStr)
			if err != nil {
				logger.Printf("Failed to parse error number. Val: %v Err: %v", errorNumberStr, err)
				logger.Println("Usage: `re <error number>`")
			}

			idxCounter := 1
		searchLoop:
			for _, errStr := range ikIterOrder {
				failedConfigurations := ikErr.FailuresByType[errStr]
				for _, configuration := range failedConfigurations {
					if idxCounter != errorNumber {
						idxCounter++
						continue
					}

					logger.Println("Rendering failed solution")
					logger.Println("  Err:", errStr)
					logger.Println("  Inputs:", configuration)
					if _, err := viz.DrawFrameSystem(viz.DrawFrameSystemOptions{
						FrameSystem: req.FrameSystem,
						Inputs:      configuration.ToFrameSystemInputs(),
						Colors:      colors,
					}); err != nil {
						return err
					}
					break searchLoop
				}
			}

		case len(cmd) == 0:
		default:
			logger.Println("Unknown command. Type `h` for help.")
		}
	}
}

func getFullTrajectoryByComponent(plan motionplan.Plan) map[string][][]referenceframe.Input {
	byComponent := map[string][][]referenceframe.Input{}

	for _, s := range plan.Trajectory() {
		for cName, inputs := range s {
			if len(inputs) > 0 {
				byComponent[cName] = append(byComponent[cName], inputs)
			}
		}
	}

	return byComponent
}

func executeOnArm(ctx context.Context, host string, plan motionplan.Plan, force bool, logger logging.Logger) error {
	byComponent := getFullTrajectoryByComponent(plan)

	if len(byComponent) > 1 {
		return fmt.Errorf("executeOnArm only supports one component moving right now, not: %d", len(byComponent))
	}

	c, err := cli.ConfigFromCache(nil)
	if err != nil {
		return err
	}

	dopts, err := c.DialOptions()
	if err != nil {
		return err
	}

	theRobot, err := client.New(
		ctx,
		host,
		logger,
		client.WithDialOptions(dopts...),
	)
	if err != nil {
		return err
	}
	defer func() {
		err := theRobot.Close(ctx)
		if err != nil {
			logger.Errorf("cannot close robot: %v", err)
		}
	}()

	for cName, allInputs := range byComponent {
		r, err := robot.ResourceByName(theRobot, cName)
		if err != nil {
			return err
		}

		ie, ok := r.(framesystem.InputEnabled)
		if !ok {
			return fmt.Errorf("%s is not InputEnabled, is %T", cName, r)
		}

		cur, err := ie.CurrentInputs(ctx)
		if err != nil {
			return err
		}

		for j, v := range cur {
			delta := math.Abs(v - allInputs[0][j])
			if delta > .01 {
				err = fmt.Errorf("joint %d for resource %s too far start: %0.5f go: %0.5f delta: %0.5f",
					j, cName, v, allInputs[0][j], delta)
				if force {
					logger.Warnf("ignoring %v", err)
				} else {
					return err
				}
			}
		}

		logger.Infof("sending %d positions to %s", len(allInputs), cName)

		err = ie.GoToInputs(ctx, allInputs...)
		if err != nil {
			return err
		}
	}

	return nil
}

// writeWaypointsToFile writes the waypoints of every plan in the run, concatenated in the order
// they were planned. The seam between two plans is left exactly as planned, so a chained sequence
// repeats a position there while an as-is replay carries a jump wherever one plan's end doesn't
// meet the next one's start.
func writeWaypointsToFile(ctx context.Context, plans []motionplan.Plan, fileName string) error {
	ff := &waypointsFileFormat{}
	moving := ""

	for _, plan := range plans {
		byComponent := getFullTrajectoryByComponent(plan)
		if len(byComponent) != 1 {
			return fmt.Errorf("to output waypointsFile need exactly one component moving, not %d", len(byComponent))
		}

		for cName, v := range byComponent {
			if moving != "" && cName != moving {
				return fmt.Errorf("to output waypointsFile the same component must move in every plan, got both %s and %s",
					moving, cName)
			}
			moving = cName
			ff.Waypoints = append(ff.Waypoints, v...)
		}
	}

	file, err := os.OpenFile(filepath.Clean(fileName), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(file.Close)

	data, err := json.Marshal(ff)
	if err != nil {
		return err
	}

	_, err = file.Write(data)
	if err != nil {
		return err
	}
	return nil
}

type waypointsFileFormat struct {
	Waypoints [][]float64 `json:"waypoints_rad"`
}

// frameSystemOverride is a set of edits applied to the frame system of every request in a run,
// before planning. Recorded requests carry the frame system the robot had at capture time, so an
// override is how you ask "what would these same plans do on hardware with different limits".
//
// The schema mirrors the builtin motion service's `input_range_override` config, so a limit worked
// out here can be pasted straight into a robot config:
//
//	{
//	  "input_range_override": {
//	    "arm1": {
//	      "0":                  {"min": -1.5707, "max": 1.5707},
//	      "shoulder_lift_joint": {"min": -3.1415, "max": 3.1415, "max_velocity": 1.0}
//	    }
//	  }
//	}
type frameSystemOverride struct {
	// InputRangeOverride is keyed by frame name, then by either a joint frame's name or its index
	// among the model's moveable joints.
	//
	// Positions are in the planner's own units, radians for revolute joints and millimeters for
	// prismatic ones, not the degrees a kinematics file uses. They replace what the model
	// declared. Velocity and acceleration bounds only ever tighten it, so an override can slow a
	// joint down but never speed it past what its model allows.
	InputRangeOverride map[string]map[string]referenceframe.Limit `json:"input_range_override"`

	// source is the file this was read from, for error messages.
	source string
}

// readFrameSystemOverride reads an override file. Unknown keys are rejected rather than ignored,
// because an override that silently does nothing looks exactly like a planner that ignored it.
func readFrameSystemOverride(fileName string) (*frameSystemOverride, error) {
	f, err := os.Open(filepath.Clean(fileName))
	if err != nil {
		return nil, err
	}
	defer utils.UncheckedErrorFunc(f.Close)

	override := &frameSystemOverride{source: fileName}
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(override); err != nil {
		return nil, fmt.Errorf("could not read frame system override %s: %w", fileName, err)
	}

	if len(override.InputRangeOverride) == 0 {
		return nil, fmt.Errorf("frame system override %s has no overrides in it", fileName)
	}

	return override, nil
}

// apply edits fs in place. The override is expected to hold for every request in a run, so a key
// that matches nothing is an error rather than a warning.
func (o *frameSystemOverride) apply(fs *referenceframe.FrameSystem, logger logging.Logger) error {
	for frameName, mods := range o.InputRangeOverride {
		frame := fs.Frame(frameName)
		if frame == nil {
			return fmt.Errorf("input_range_override names frame %q, which the frame system does not have. It has %v",
				frameName, fs.FrameNames())
		}

		model, ok := frame.(*referenceframe.SimpleModel)
		if !ok {
			return fmt.Errorf("can only override the joints of a SimpleModel, and frame %q is a %T", frameName, frame)
		}

		// Keys may name a joint frame or give its index among the moveable frames, matching what
		// `input_range_override` accepts in a robot config.
		moveableNames := model.MoveableFrameNames()
		resolved := make(map[string]referenceframe.Limit, len(mods))
		for key, limit := range mods {
			idx := slices.Index(moveableNames, key)
			if idx < 0 {
				keyAsIndex, err := strconv.Atoi(key)
				if err != nil || keyAsIndex < 0 || keyAsIndex >= len(moveableNames) {
					return fmt.Errorf("frame %q has no joint %q. Its moveable joints are %v", frameName, key, moveableNames)
				}
				idx = keyAsIndex
			}
			resolved[moveableNames[idx]] = limit
		}

		newModel, err := referenceframe.NewModelWithLimitOverrides(model, resolved)
		if err != nil {
			return err
		}
		if err := fs.ReplaceFrame(newModel); err != nil {
			return err
		}

		for _, name := range slices.Sorted(maps.Keys(resolved)) {
			logger.Infof("overrode limits of %s:%s to %s", frameName, name, describeLimit(resolved[name]))
		}
	}

	return nil
}

// describeLimit renders a Limit for a log line. Its velocity and acceleration bounds are pointers,
// so default formatting prints addresses.
func describeLimit(limit referenceframe.Limit) string {
	out := fmt.Sprintf("min %v max %v", limit.Min, limit.Max)
	if limit.MaxVelocity != nil {
		out += fmt.Sprintf(" max_velocity %v", *limit.MaxVelocity)
	}
	if limit.MaxAcceleration != nil {
		out += fmt.Sprintf(" max_acceleration %v", *limit.MaxAcceleration)
	}
	return out
}

// Planning is not deterministic, so a replayed plan is never expected to match the recorded response
// waypoint for waypoint. These thresholds decide when the difference is worth reporting.
const (
	// divergeEndJointRad bounds how far any single joint of the replayed plan's final configuration
	// may sit from the recorded one. The final configuration is what the next chained plan starts
	// from, so this is where a sequence begins to drift.
	divergeEndJointRad = 0.02
	// divergeTravelRatio is how much longer or shorter, as a multiple, the replayed plan's joint
	// travel may be before it is reported. divergeTravelFloorRad keeps tiny moves from tripping it.
	divergeTravelRatio    = 1.5
	divergeTravelFloorRad = 0.1
	// divergeStartDriftRad is how far a chained plan's start may sit from the recorded start before
	// the summary says so. It is not a divergence by itself, it explains the ones that follow.
	divergeStartDriftRad = 0.01
)

// divergence is how one replayed plan compares to the response recorded in its request file.
type divergence struct {
	// startDrift is the largest single joint difference, over all frames, between the start state
	// the request recorded and the one the plan actually ran from. Only chained steps can have one.
	startDrift float64
	// endJoint is the largest single joint difference between the final configurations, with the
	// frame and joint it happened at and the two values.
	endJoint         float64
	endJointFrame    string
	endJointIdx      int
	endJointRecorded float64
	endJointCurrent  float64
	recordedL2       float64
	currentL2        float64
	recordedLen      int
	currentLen       int
	// reasons holds one sentence per threshold crossed. Empty means the plan agrees with the
	// recording as far as these checks can tell.
	reasons []string
}

func (div *divergence) diverged() bool {
	return div != nil && len(div.reasons) > 0
}

// startDrift is the largest single joint difference, over all frames, between two start states.
func startDrift(recordedStart, actualStart referenceframe.FrameSystemInputs) float64 {
	drift := 0.0
	for name, recordedInputs := range recordedStart {
		actualInputs := actualStart[name]
		if len(recordedInputs) == 0 || len(recordedInputs) != len(actualInputs) {
			continue
		}
		drift = math.Max(drift, referenceframe.InputsLinfDistance(recordedInputs, actualInputs))
	}

	return drift
}

// compareToRecorded measures current against the recorded response. recordedStart and actualStart
// are the start configurations before and after chaining replaced it; pass nil for recordedStart
// when nothing was replaced. It returns nil when there is no recorded response to compare to.
func compareToRecorded(
	recorded, current motionplan.Plan,
	recordedStart, actualStart referenceframe.FrameSystemInputs,
) *divergence {
	if recorded == nil || current == nil {
		return nil
	}

	div := &divergence{
		recordedLen: len(recorded.Trajectory()),
		currentLen:  len(current.Trajectory()),
	}

	div.startDrift = startDrift(recordedStart, actualStart)

	if div.recordedLen == 0 || len(recorded.Path()) == 0 || len(current.Path()) == 0 {
		div.reasons = append(div.reasons, "the recorded response has no path to compare against")
		return div
	}

	div.compareEnd(recorded, current)

	// Starting somewhere else changes how far the plan has to move, so travel only says something
	// when both plans started from the same place.
	if div.startDrift <= divergeStartDriftRad {
		div.compareTravel(recorded, current)
	}

	return div
}

// compareEnd checks the joint positions each plan leaves every frame in. The final configuration
// is the solution, and it is what a chained plan inherits as its start.
func (div *divergence) compareEnd(recorded, current motionplan.Plan) {
	recordedJoints := recorded.Trajectory()[len(recorded.Trajectory())-1]
	currentJoints := current.Trajectory()[len(current.Trajectory())-1]

	for _, name := range sortedFrameNames(currentJoints) {
		if len(currentJoints[name]) == 0 {
			continue
		}

		recordedInputs, ok := recordedJoints[name]
		if !ok {
			div.reasons = append(div.reasons, fmt.Sprintf("frame %q is not in the recorded response", name))
			continue
		}
		if len(recordedInputs) != len(currentJoints[name]) {
			div.reasons = append(div.reasons, fmt.Sprintf("frame %q has %d joints, the recording has %d",
				name, len(currentJoints[name]), len(recordedInputs)))
			continue
		}

		for idx, value := range currentJoints[name] {
			gap := math.Abs(value - recordedInputs[idx])
			if gap > div.endJoint {
				div.endJoint, div.endJointFrame, div.endJointIdx = gap, name, idx
				div.endJointRecorded, div.endJointCurrent = recordedInputs[idx], value
			}
		}
	}

	if div.endJoint > divergeEndJointRad {
		div.reasons = append(div.reasons, fmt.Sprintf("%s joint %d ends at %0.4f, the recording at %0.4f (%0.4f rad apart)",
			div.endJointFrame, div.endJointIdx, div.endJointCurrent, div.endJointRecorded, div.endJoint))
	}
}

// compareTravel checks that the replayed plan moves about as far as the recorded one did. A plan
// that reaches the same pose by a much longer or shorter route is usually a different solution
// branch or a different obstacle response.
func (div *divergence) compareTravel(recorded, current motionplan.Plan) {
	_, recordedL2, recordedErr := planDistances(recorded)
	_, currentL2, currentErr := planDistances(current)
	if recordedErr != nil || currentErr != nil {
		div.reasons = append(div.reasons, "joint travel could not be compared, a plan is malformed")
		return
	}
	div.recordedL2, div.currentL2 = recordedL2, currentL2

	if math.Abs(currentL2-recordedL2) < divergeTravelFloorRad {
		return
	}

	switch {
	case recordedL2 == 0:
		div.reasons = append(div.reasons, fmt.Sprintf("moves %0.3f in joint space, the recording did not move", currentL2))
	case currentL2 == 0:
		div.reasons = append(div.reasons, fmt.Sprintf("does not move, the recording traveled %0.3f in joint space", recordedL2))
	case currentL2/recordedL2 > divergeTravelRatio:
		div.reasons = append(div.reasons,
			fmt.Sprintf("joint travel %0.2f is %0.1fx the recorded %0.2f", currentL2, currentL2/recordedL2, recordedL2))
	case recordedL2/currentL2 > divergeTravelRatio:
		div.reasons = append(div.reasons,
			fmt.Sprintf("joint travel %0.2f is %0.1fx shorter than the recorded %0.2f", currentL2, recordedL2/currentL2, recordedL2))
	}
}

// gripGapSubsteps is how finely each trajectory segment is sampled; the arms move in joint space
// between steps, so a gap can open between them.
const gripGapSubsteps = 10

// reportGripGap prints how far the second frame strays from its start pose relative to the first over
// the whole plan, e.g. the two grips of a shared tool, which a correct linked move keeps fixed.
func reportGripGap(req *armplanning.PlanRequest, plan motionplan.Plan, spec string, mylog *log.Logger) error {
	frames := strings.Split(spec, ",")
	if len(frames) != 2 {
		return fmt.Errorf("-grip-gap wants two comma-separated frame names, got %q", spec)
	}
	traj := plan.Trajectory()
	if len(traj) == 0 {
		return nil
	}
	pose := func(li *referenceframe.LinearInputs, name string) (spatialmath.Pose, error) {
		tf, err := req.FrameSystem.Transform(li, referenceframe.NewZeroPoseInFrame(name), referenceframe.World)
		if err != nil {
			return nil, err
		}
		return tf.(*referenceframe.PoseInFrame).Pose(), nil
	}
	base := req.StartState.LinearConfiguration()
	startA, err := pose(base, frames[0])
	if err != nil {
		return err
	}
	startB, err := pose(base, frames[1])
	if err != nil {
		return err
	}
	offset := spatialmath.PoseBetween(startA, startB)
	rot := spatialmath.QuatToR3AA(offset.Orientation().Quaternion()).Norm() * 180 / math.Pi
	// gap is how far the second frame is from where its start offset puts it.
	gap := func(li *referenceframe.LinearInputs) (mm, deg float64, err error) {
		a, err := pose(li, frames[0])
		if err != nil {
			return 0, 0, err
		}
		b, err := pose(li, frames[1])
		if err != nil {
			return 0, 0, err
		}
		dev := spatialmath.PoseBetween(spatialmath.Compose(a, offset), b)
		return dev.Point().Norm(), spatialmath.QuatToR3AA(dev.Orientation().Quaternion()).Norm() * 180 / math.Pi, nil
	}
	maxMM, maxDeg, worstStep := 0.0, 0.0, 0
	for i := 1; i < len(traj); i++ {
		for s := 1; s <= gripGapSubsteps; s++ {
			li := base.Copy()
			for name, b := range traj[i] {
				a := traj[i-1][name]
				if len(b) == 0 || len(a) != len(b) {
					continue
				}
				v := make([]referenceframe.Input, len(b))
				for j := range b {
					v[j] = a[j] + (b[j]-a[j])*float64(s)/gripGapSubsteps
				}
				li.Put(name, v)
			}
			mm, deg, err := gap(li)
			if err != nil {
				return err
			}
			if mm > maxMM {
				maxMM, worstStep = mm, i
			}
			maxDeg = math.Max(maxDeg, deg)
		}
	}
	mylog.Printf("grip gap %s <-> %s: offset %.2f mm, %.2f deg at the start; worst deviation from it %.2f mm (step %d of %d), %.2f deg",
		frames[0], frames[1], offset.Point().Norm(), rot, maxMM, worstStep, len(traj)-1, maxDeg)
	return nil
}
