package builtin

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/statemachine"
	"go.viam.com/rdk/services/task"
)

func init() {
	resource.RegisterService(statemachine.API, resource.DefaultServiceModel, resource.Registration[statemachine.Service, *Config]{
		Constructor: NewBuiltIn,
	})
}

type cmdKind int

const (
	cmdEvent cmdKind = iota
	cmdStop
	cmdReset
)

type command struct {
	kind        cmdKind
	event       string
	payload     map[string]interface{}
	expectedSeq *uint64
	reply       chan commandResult
}

type commandResult struct {
	handled bool
	path    []string
	seq     uint64
	err     error
}

// execution is one run of a state's task.
type execution struct {
	node    *node
	svc     task.Service
	attempt int
	cancel  context.CancelFunc
	// done is closed once the task has returned, before taskDone is sent.
	done chan struct{}
}

// progress asks a running task resource for its latest progress. Built-in
// tasks report none.
func (e *execution) progress(ctx context.Context) *task.Progress {
	if e == nil || e.svc == nil {
		return nil
	}
	st, err := e.svc.GetTaskStatus(ctx, nil)
	if err != nil || st.Phase != task.PhaseRunning {
		return nil
	}
	return st.Progress
}

type taskDone struct {
	exec     *execution
	res      task.Result
	err      error
	timedOut bool
}

type watcherEvent struct {
	event   string
	payload map[string]interface{}
}

// builtIn drives a compiled statechart. One goroutine (loop) owns the
// machine's state; API calls hand it commands and read a published snapshot.
type builtIn struct {
	resource.Named
	logger        logging.Logger
	conf          *Config
	definition    statemachine.Definition
	root          *node
	runners       map[*node]*runner
	watchers      map[*node][]*watcher
	cancelTimeout time.Duration
	historyLimit  int

	cmds     chan command
	taskDone chan taskDone
	events   chan watcherEvent

	// Owned by loop.
	status         statemachine.Status
	active         *node
	enteredAt      time.Time
	context        map[string]interface{}
	exec           *execution
	activeWatchers map[*node]context.CancelFunc

	// Published for readers. seq is written by loop only, under snapMu.
	snapMu   sync.RWMutex
	snap     statemachine.State
	snapExec *execution
	history  []statemachine.JobHistory
	jobID    string
	seq      uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewBuiltIn constructs a state machine from its config and enters the
// initial state.
func NewBuiltIn(
	ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
) (statemachine.Service, error) {
	cfg, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return nil, err
	}
	root, err := compile(cfg)
	if err != nil {
		return nil, err
	}
	cancelTimeout, err := cfg.cancelTimeout()
	if err != nil {
		return nil, err
	}

	b := &builtIn{
		Named:          conf.ResourceName().AsNamed(),
		logger:         logger,
		conf:           cfg,
		definition:     definitionOf(root, cfg.Initial),
		root:           root,
		runners:        map[*node]*runner{},
		watchers:       map[*node][]*watcher{},
		cancelTimeout:  cancelTimeout,
		historyLimit:   cfg.historyLimit(),
		cmds:           make(chan command),
		taskDone:       make(chan taskDone, 16),
		events:         make(chan watcherEvent, 16),
		status:         statemachine.StatusRunning,
		context:        copyMap(cfg.Context),
		activeWatchers: map[*node]context.CancelFunc{},
	}
	root.walk(func(n *node) {
		if err != nil {
			return
		}
		if n.task != nil {
			var r *runner
			if r, err = buildRunner(n.task, deps); err != nil {
				return
			}
			b.runners[n] = r
		}
		for _, wc := range n.watchers {
			var w *watcher
			if w, err = buildWatcher(wc, deps); err != nil {
				return
			}
			b.watchers[n] = append(b.watchers[n], w)
		}
	})
	if err != nil {
		return nil, err
	}

	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.newJob()
	b.enter(root.children[cfg.Initial], nil, statemachine.TriggerInitial, statemachine.SourceInitial, nil, nil)
	b.wg.Add(1)
	go b.loop()
	return b, nil
}

func (b *builtIn) loop() {
	defer b.wg.Done()
	for {
		select {
		case <-b.ctx.Done():
			return
		case c := <-b.cmds:
			c.reply <- b.handleCommand(c)
		case d := <-b.taskDone:
			b.handleTaskDone(d)
		case e := <-b.events:
			// A watcher event already queued when the machine stopped or faulted
			// must not move it: only Reset or a person's SendEvent may.
			if b.status != statemachine.StatusRunning {
				b.logger.Debugw("watcher event dropped: machine is not running", "event", e.event, "status", b.status.String())
				continue
			}
			b.handleEvent(e.event, e.payload, statemachine.SourceWatcher)
		}
	}
}

func (b *builtIn) handleCommand(c command) commandResult {
	switch c.kind {
	case cmdEvent:
		if c.expectedSeq != nil && *c.expectedSeq != b.seq {
			return commandResult{path: b.active.path(), seq: b.seq, err: statemachine.ErrSeqMismatch}
		}
		handled := b.handleEvent(c.event, c.payload, statemachine.SourceEvent)
		return commandResult{handled: handled, path: b.active.path(), seq: b.seq}
	case cmdStop:
		b.stop()
	case cmdReset:
		b.reset()
	}
	return commandResult{path: b.active.path(), seq: b.seq}
}

// handleEvent looks an event up from the active state outward and takes the
// first transition that matches. An unmatched event is dropped.
func (b *builtIn) handleEvent(event string, payload map[string]interface{}, source statemachine.TransitionSource) bool {
	handler, target, ok := lookup(b.active, event)
	if !ok {
		b.logger.Debugw("event has no transition in the active state or its ancestors; dropped", "event", event, "state", b.active.pathString())
		return false
	}
	b.logger.Infow("event", "event", event, "state", b.active.pathString(), "target", target, "source", source.String())
	b.takeTransition(handler, target, event, source, payload, nil)
	return true
}

func (b *builtIn) handleTaskDone(d taskDone) {
	if d.exec != b.exec {
		return
	}
	b.exec = nil
	n := d.exec.node
	var result *task.Result
	source := statemachine.SourceOutcome
	switch {
	case d.timedOut:
		result = &task.Result{Outcome: task.OutcomeTimeout}
		source = statemachine.SourceTimeout
	case d.err != nil:
		if b.retry(n, d.exec.attempt, d.err.Error()) {
			return
		}
		result = &task.Result{Outcome: task.OutcomeError, Output: map[string]interface{}{"error": d.err.Error()}}
	default:
		res := d.res
		if res.Outcome == "" {
			res.Outcome = task.OutcomeDone
		}
		if res.Outcome == task.OutcomeError && b.retry(n, d.exec.attempt, "task returned outcome error") {
			return
		}
		if res.Outcome != task.OutcomeError {
			for k, v := range res.Output {
				b.context[k] = v
			}
		}
		result = &res
	}
	b.logger.Infow("task finished", "state", n.pathString(), "outcome", result.Outcome)
	b.handleOutcome(n, result, source)
}

// retry re-runs the state's task if it has attempts left.
func (b *builtIn) retry(n *node, attempt int, reason string) bool {
	if n.retry == nil || attempt >= n.retry.Max {
		return false
	}
	b.logger.Warnw("task failed; retrying", "state", n.pathString(), "attempt", attempt+1, "max", n.retry.Max, "reason", reason)
	b.startTask(n, nil, attempt+1)
	return true
}

// handleOutcome looks the outcome up from the state outward. An outcome no
// state handles faults the machine: with no task running and no transition
// it would otherwise sit RUNNING forever, which hides a misspelt outcome.
func (b *builtIn) handleOutcome(from *node, result *task.Result, source statemachine.TransitionSource) {
	handler, target, ok := lookup(from, result.Outcome)
	if !ok {
		b.fault("task in state "+from.pathString()+" returned outcome "+result.Outcome+" with no handler", result)
		return
	}
	b.takeTransition(handler, target, result.Outcome, source, nil, result)
}

// takeTransition resolves target relative to the handler that declared it
// and enters it. $done re-raises the trigger as the enclosing compound
// state's outcome; $history re-enters the handler's previously active sibling.
func (b *builtIn) takeTransition(
	handler *node, target, trigger string, source statemachine.TransitionSource, payload map[string]interface{}, result *task.Result,
) {
	for {
		switch target {
		case TargetDone:
			exit := handler
			if handler.isLeaf() {
				exit = handler.parent
			}
			if exit == nil || exit.parent == nil {
				b.logger.Errorw("$done used outside a sub-machine; ignored", "state", handler.pathString(), "trigger", trigger)
				return
			}
			var ok bool
			start := exit
			if exit == handler {
				start = exit.parent
			}
			if handler, target, ok = lookup(start, trigger); !ok {
				b.fault("sub-machine "+exit.pathString()+" finished with outcome "+trigger+" that no state handles", result)
				return
			}
		case TargetHistory:
			scope := handler.parent
			if scope == nil {
				scope = handler
			}
			prev := scope.lastLeaf
			if prev == nil || isUnder(prev, handler) && handler != scope {
				b.enter(scope.children[scope.initial], nil, trigger, source, payload, result)
				return
			}
			b.enter(childContaining(scope, prev), prev, trigger, source, payload, result)
			return
		default:
			b.enter(resolveTarget(handler, target), nil, trigger, source, payload, result)
			return
		}
	}
}

// enter leaves the active state, records the transition and enters target,
// descending through initial states (or to prevLeaf, for history) to a leaf.
func (b *builtIn) enter(
	target, prevLeaf *node, trigger string, source statemachine.TransitionSource, payload map[string]interface{}, result *task.Result,
) {
	if !b.cancelCurrent() {
		return
	}
	newLeaf := target
	if prevLeaf != nil && isUnder(prevLeaf, target) {
		newLeaf = prevLeaf
	}
	for !newLeaf.isLeaf() {
		newLeaf = newLeaf.children[newLeaf.initial]
	}

	old := b.active
	oldPath := []string{}
	if old != nil {
		oldPath = old.path()
		for a := old.parent; a != nil; a = a.parent {
			if childContaining(a, old) != childContaining(a, newLeaf) {
				a.lastLeaf = old
			}
		}
	}
	b.record(statemachine.Transition{
		From: oldPath, To: newLeaf.path(), Trigger: trigger, Source: source, Timestamp: time.Now(), TaskResult: result,
	})
	if old != nil {
		b.logger.Infow("transition", "from", old.pathString(), "to", newLeaf.pathString(), "trigger", trigger)
	}

	for n, cancel := range b.activeWatchers {
		if !isUnder(newLeaf, n) {
			cancel()
			delete(b.activeWatchers, n)
		}
	}
	b.active = newLeaf
	b.enteredAt = time.Now()
	b.status = statemachine.StatusRunning
	for n := newLeaf; n != nil; n = n.parent {
		if _, running := b.activeWatchers[n]; !running && len(b.watchers[n]) > 0 {
			b.startWatchers(n)
		}
	}
	b.startTask(newLeaf, payload, 0)
}

func (b *builtIn) startWatchers(n *node) {
	ctx, cancel := context.WithCancel(b.ctx)
	b.activeWatchers[n] = cancel
	for _, w := range b.watchers[n] {
		b.wg.Add(1)
		go func(w *watcher) {
			defer b.wg.Done()
			w.run(ctx, b.logger, func(event string, payload map[string]interface{}) {
				select {
				case b.events <- watcherEvent{event: event, payload: payload}:
				case <-ctx.Done():
				}
			})
		}(w)
	}
}

// startTask runs the leaf's task, if it has one, with the machine's context
// merged with the event payload as input.
func (b *builtIn) startTask(leaf *node, payload map[string]interface{}, attempt int) {
	b.exec = nil
	run, ok := b.runners[leaf]
	if !ok {
		b.publish()
		return
	}
	input := copyMap(b.context)
	for k, v := range payload {
		input[k] = v
	}
	ctx, cancel := context.WithCancel(b.ctx)
	if leaf.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, leaf.timeout)
	}
	exec := &execution{node: leaf, svc: run.svc, attempt: attempt, cancel: cancel, done: make(chan struct{})}
	b.exec = exec
	b.publish()

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer cancel()
		d := taskDone{exec: exec}
		if attempt > 0 && leaf.backoff > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(leaf.backoff):
			}
		}
		if ctx.Err() == nil {
			d.res, d.err = run.run(ctx, input)
		} else {
			d.err = ctx.Err()
		}
		d.timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded) && (d.err != nil || d.res.Outcome == task.OutcomeCancelled)
		close(exec.done)
		select {
		case b.taskDone <- d:
		case <-b.ctx.Done():
		}
	}()
}

// cancelCurrent cancels the running task and waits for it to stop, bounded
// by the cancel timeout. A task that will not yield in time faults the machine.
func (b *builtIn) cancelCurrent() bool {
	exec := b.exec
	if exec == nil {
		return true
	}
	b.exec = nil
	exec.cancel()
	select {
	case <-exec.done:
		return true
	case <-time.After(b.cancelTimeout):
		b.fault("task in state "+exec.node.pathString()+" did not stop within "+b.cancelTimeout.String(), nil)
		return false
	}
}

// pauseWatchers cancels every running watcher. enter starts them again when
// the machine next moves.
func (b *builtIn) pauseWatchers() {
	for n, cancel := range b.activeWatchers {
		cancel()
		delete(b.activeWatchers, n)
	}
}

// stop holds a running machine where it is. A stopped or faulted machine is
// left as it is, so Stop never hides a fault.
func (b *builtIn) stop() {
	if b.status != statemachine.StatusRunning {
		b.logger.Infow("stop ignored: machine is not running", "state", b.active.pathString(), "status", b.status.String())
		return
	}
	b.logger.Infow("stop", "state", b.active.pathString())
	if !b.cancelCurrent() {
		return
	}
	b.pauseWatchers()
	b.status = statemachine.StatusStopped
	path := b.active.path()
	b.record(statemachine.Transition{
		From: path, To: path, Trigger: statemachine.TriggerStop, Source: statemachine.SourceStop, Timestamp: time.Now(),
	})
	b.publish()
}

func (b *builtIn) reset() {
	b.logger.Infow("reset", "state", b.active.pathString())
	b.context = copyMap(b.conf.Context)
	b.root.walk(func(n *node) { n.lastLeaf = nil })
	b.newJob()
	b.enter(b.root.children[b.conf.Initial], nil, statemachine.TriggerReset, statemachine.SourceReset, nil, nil)
}

// newJob starts a new job: the machine is about to enter its initial state
// from the outside.
func (b *builtIn) newJob() {
	b.snapMu.Lock()
	defer b.snapMu.Unlock()
	b.jobID = uuid.NewString()
}

// fault holds the machine in its state with StatusFaulted. The recorded
// transition carries result when the fault came from a task's outcome, and
// otherwise an error result describing the reason.
func (b *builtIn) fault(reason string, result *task.Result) {
	b.logger.Errorw("state machine faulted", "state", b.active.pathString(), "reason", reason)
	b.exec = nil
	b.pauseWatchers()
	b.status = statemachine.StatusFaulted
	path := b.active.path()
	if result == nil {
		result = &task.Result{Outcome: task.OutcomeError, Output: map[string]interface{}{"error": reason}}
	}
	b.record(statemachine.Transition{
		From: path, To: path, Trigger: statemachine.TriggerFault, Source: statemachine.SourceFault, Timestamp: time.Now(),
		TaskResult: result,
	})
	b.publish()
}

// record appends a transition to the current job's history, trimming the
// oldest transitions once the retained total exceeds the history limit.
func (b *builtIn) record(tr statemachine.Transition) {
	b.snapMu.Lock()
	defer b.snapMu.Unlock()
	b.seq++
	tr.Seq = b.seq
	n := len(b.history)
	if n == 0 || b.history[n-1].JobID != b.jobID {
		b.history = append(b.history, statemachine.JobHistory{JobID: b.jobID, StartedAt: tr.Timestamp})
		n++
	}
	b.history[n-1].Transitions = append(b.history[n-1].Transitions, tr)
	total := 0
	for _, job := range b.history {
		total += len(job.Transitions)
	}
	for excess := total - b.historyLimit; excess > 0; {
		oldest := &b.history[0]
		drop := min(excess, len(oldest.Transitions))
		oldest.Transitions = oldest.Transitions[drop:]
		excess -= drop
		if len(oldest.Transitions) == 0 {
			b.history = b.history[1:]
		}
	}
}

func (b *builtIn) publish() {
	b.snapMu.Lock()
	defer b.snapMu.Unlock()
	b.snap = statemachine.State{
		Path: b.active.path(), Status: b.status, Context: copyMap(b.context), EnteredAt: b.enteredAt, JobID: b.jobID, Seq: b.seq,
	}
	b.snapExec = b.exec
}

func (b *builtIn) send(ctx context.Context, c command) (commandResult, error) {
	c.reply = make(chan commandResult, 1)
	select {
	case b.cmds <- c:
	case <-ctx.Done():
		return commandResult{}, ctx.Err()
	case <-b.ctx.Done():
		return commandResult{}, errors.New("state machine is closed")
	}
	select {
	case r := <-c.reply:
		return r, nil
	case <-ctx.Done():
		return commandResult{}, ctx.Err()
	case <-b.ctx.Done():
		return commandResult{}, errors.New("state machine is closed")
	}
}

func (b *builtIn) GetState(ctx context.Context, extra map[string]interface{}) (statemachine.State, error) {
	b.snapMu.RLock()
	st := b.snap
	exec := b.snapExec
	b.snapMu.RUnlock()
	st.Path = append([]string{}, st.Path...)
	st.Context = copyMap(st.Context)
	st.TaskProgress = exec.progress(ctx)
	return st, nil
}

func (b *builtIn) SendEvent(
	ctx context.Context, event string, payload map[string]interface{}, expectedSeq *uint64, extra map[string]interface{},
) (statemachine.EventResult, error) {
	r, err := b.send(ctx, command{kind: cmdEvent, event: event, payload: payload, expectedSeq: expectedSeq})
	if err != nil {
		return statemachine.EventResult{}, err
	}
	if r.err != nil {
		return statemachine.EventResult{}, r.err
	}
	return statemachine.EventResult{Handled: r.handled, Path: r.path, Seq: r.seq}, nil
}

func (b *builtIn) GetHistory(
	ctx context.Context, jobID string, limit int, extra map[string]interface{},
) ([]statemachine.JobHistory, error) {
	b.snapMu.RLock()
	defer b.snapMu.RUnlock()
	jobs := make([]statemachine.JobHistory, 0, len(b.history))
	for _, job := range b.history {
		if jobID != "" && job.JobID != jobID {
			continue
		}
		job.Transitions = append([]statemachine.Transition{}, job.Transitions...)
		jobs = append(jobs, job)
	}
	if limit > 0 && limit < len(jobs) {
		jobs = jobs[len(jobs)-limit:]
	}
	return jobs, nil
}

func (b *builtIn) GetDefinition(ctx context.Context, extra map[string]interface{}) (statemachine.Definition, error) {
	return b.definition, nil
}

func (b *builtIn) Stop(ctx context.Context, extra map[string]interface{}) error {
	_, err := b.send(ctx, command{kind: cmdStop})
	return err
}

func (b *builtIn) Reset(ctx context.Context, extra map[string]interface{}) error {
	_, err := b.send(ctx, command{kind: cmdReset})
	return err
}

// Status reports the active path and status, for the generic GetStatus.
func (b *builtIn) Status(ctx context.Context) (map[string]interface{}, error) {
	st, err := b.GetState(ctx, nil)
	if err != nil {
		return nil, err
	}
	path := make([]interface{}, len(st.Path))
	for i, p := range st.Path {
		path[i] = p
	}
	return map[string]interface{}{"path": path, "status": st.Status.String()}, nil
}

// Close cancels the running task and every watcher.
func (b *builtIn) Close(ctx context.Context) error {
	b.cancel()
	b.wg.Wait()
	return nil
}

// lookup finds the first transition for trigger in from's on map or any ancestor's.
func lookup(from *node, trigger string) (handler *node, target string, ok bool) {
	for n := from; n != nil; n = n.parent {
		if t, found := n.on[trigger]; found {
			return n, t, true
		}
	}
	return nil, "", false
}

// isUnder reports whether n is ancestor or self of... that is, whether leaf is
// ancestor itself or one of its descendants.
func isUnder(leaf, ancestor *node) bool {
	for n := leaf; n != nil; n = n.parent {
		if n == ancestor {
			return true
		}
	}
	return false
}

// childContaining returns the child of parent that is or contains n.
func childContaining(parent, n *node) *node {
	for c := n; c != nil; c = c.parent {
		if c.parent == parent {
			return c
		}
	}
	return nil
}

func copyMap(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
