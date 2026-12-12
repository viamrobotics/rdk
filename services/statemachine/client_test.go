package statemachine_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"go.viam.com/test"
	"go.viam.com/utils/rpc"

	viamgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/statemachine"
	"go.viam.com/rdk/services/task"
	"go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/inject"
)

const testName = "sm1"

func TestClient(t *testing.T) {
	logger := logging.NewTestLogger(t)
	//nolint: noctx
	listener, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)
	rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
	test.That(t, err, test.ShouldBeNil)

	injectSM := inject.NewStateMachine(testName)
	coll, err := resource.NewAPIResourceCollection(
		statemachine.API, map[resource.Name]statemachine.Service{statemachine.Named(testName): injectSM},
	)
	test.That(t, err, test.ShouldBeNil)
	resourceAPI, ok, err := resource.LookupAPIRegistration[statemachine.Service](statemachine.API)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, resourceAPI.RegisterRPCService(context.Background(), rpcServer, coll, logger), test.ShouldBeNil)
	go rpcServer.Serve(listener)
	defer rpcServer.Stop()

	t.Run("failing client", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := viamgrpc.Dial(cancelCtx, listener.Addr().String(), logger)
		test.That(t, err, test.ShouldBeError, context.Canceled)
	})

	conn, err := viamgrpc.Dial(context.Background(), listener.Addr().String(), logger)
	test.That(t, err, test.ShouldBeNil)
	client, err := statemachine.NewClientFromConn(context.Background(), conn, "", statemachine.Named(testName), logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, conn.Close(), test.ShouldBeNil) }()
	ctx := context.Background()

	enteredAt := time.Now().UTC().Truncate(time.Millisecond)
	injectSM.GetStateFunc = func(ctx context.Context, extra map[string]interface{}) (statemachine.State, error) {
		test.That(t, extra["e"], test.ShouldEqual, 1.0)
		return statemachine.State{
			Path:         []string{"auto", "pour"},
			Status:       statemachine.StatusStopped,
			Context:      map[string]interface{}{"pour_ml": 150.0},
			EnteredAt:    enteredAt,
			TaskProgress: &task.Progress{Message: "m", Fraction: task.Fraction(0.5)},
			JobID:        "job-1",
			Seq:          7,
		}, nil
	}
	st, err := client.GetState(ctx, map[string]interface{}{"e": 1.0})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.JobID, test.ShouldEqual, "job-1")
	test.That(t, st.Path, test.ShouldResemble, []string{"auto", "pour"})
	test.That(t, st.Status, test.ShouldEqual, statemachine.StatusStopped)
	test.That(t, st.Context, test.ShouldResemble, map[string]interface{}{"pour_ml": 150.0})
	test.That(t, st.EnteredAt.Equal(enteredAt), test.ShouldBeTrue)
	test.That(t, st.TaskProgress, test.ShouldResemble, &task.Progress{Message: "m", Fraction: task.Fraction(0.5)})
	test.That(t, st.Seq, test.ShouldEqual, uint64(7))

	injectSM.GetStateFunc = func(ctx context.Context, extra map[string]interface{}) (statemachine.State, error) {
		return statemachine.State{Path: []string{"idle"}}, nil
	}
	st, err = client.GetState(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.Status, test.ShouldEqual, statemachine.StatusRunning)
	test.That(t, st.EnteredAt.IsZero(), test.ShouldBeTrue)
	test.That(t, st.TaskProgress, test.ShouldBeNil)

	var gotSeq *uint64
	injectSM.SendEventFunc = func(
		ctx context.Context, event string, payload map[string]interface{}, expectedSeq *uint64, extra map[string]interface{},
	) (statemachine.EventResult, error) {
		test.That(t, event, test.ShouldEqual, "pour_button")
		test.That(t, payload, test.ShouldResemble, map[string]interface{}{"glass": "a"})
		gotSeq = expectedSeq
		if expectedSeq != nil && *expectedSeq != 7 {
			return statemachine.EventResult{}, statemachine.ErrSeqMismatch
		}
		return statemachine.EventResult{Handled: true, Path: []string{"manual", "pour"}, Seq: 8}, nil
	}
	res, err := client.SendEvent(ctx, "pour_button", map[string]interface{}{"glass": "a"}, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, gotSeq, test.ShouldBeNil)
	test.That(t, res, test.ShouldResemble, statemachine.EventResult{Handled: true, Path: []string{"manual", "pour"}, Seq: 8})
	seq := uint64(7)
	res, err = client.SendEvent(ctx, "pour_button", map[string]interface{}{"glass": "a"}, &seq, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, *gotSeq, test.ShouldEqual, uint64(7))
	test.That(t, res.Seq, test.ShouldEqual, uint64(8))
	seq = 6
	_, err = client.SendEvent(ctx, "pour_button", map[string]interface{}{"glass": "a"}, &seq, nil)
	test.That(t, errors.Is(err, statemachine.ErrSeqMismatch), test.ShouldBeTrue)

	ts := time.Now().UTC().Truncate(time.Millisecond)
	injectSM.GetHistoryFunc = func(
		ctx context.Context, jobID string, limit int, extra map[string]interface{},
	) ([]statemachine.JobHistory, error) {
		test.That(t, jobID, test.ShouldEqual, "j")
		test.That(t, limit, test.ShouldEqual, 3)
		return []statemachine.JobHistory{{JobID: "j", StartedAt: ts, Transitions: []statemachine.Transition{
			{From: []string{}, To: []string{"idle"}, Trigger: "initial", Source: statemachine.SourceInitial, Timestamp: ts, Seq: 1},
			{
				From: []string{"idle"}, To: []string{"work"}, Trigger: "go", Source: statemachine.SourceWatcher, Timestamp: ts, Seq: 2,
				TaskResult: &task.Result{Outcome: "done", Output: map[string]interface{}{"k": "v"}},
			},
		}}}, nil
	}
	jobs, err := client.GetHistory(ctx, "j", 3, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, jobs, test.ShouldHaveLength, 1)
	test.That(t, jobs[0].JobID, test.ShouldEqual, "j")
	test.That(t, jobs[0].StartedAt.Equal(ts), test.ShouldBeTrue)
	history := jobs[0].Transitions
	test.That(t, history, test.ShouldHaveLength, 2)
	test.That(t, history[0].Trigger, test.ShouldEqual, "initial")
	test.That(t, history[0].Source, test.ShouldEqual, statemachine.SourceInitial)
	test.That(t, history[1].Source, test.ShouldEqual, statemachine.SourceWatcher)
	test.That(t, history[1].Seq, test.ShouldEqual, uint64(2))
	test.That(t, history[0].TaskResult, test.ShouldBeNil)
	test.That(t, history[0].Timestamp.Equal(ts), test.ShouldBeTrue)
	test.That(t, history[1].From, test.ShouldResemble, []string{"idle"})
	test.That(t, history[1].TaskResult, test.ShouldResemble, &task.Result{Outcome: "done", Output: map[string]interface{}{"k": "v"}})

	wantDef := statemachine.Definition{
		Initial: "idle",
		States: []statemachine.StateDefinition{
			{Path: []string{"idle"}, On: map[string]statemachine.TransitionTarget{"go": stateTarget("work")}},
			{Path: []string{"work"}, On: map[string]statemachine.TransitionTarget{
				"done": stateTarget("idle"),
				"back": {Kind: statemachine.TargetKindHistory, Name: "$history"},
			}, Task: "work", Timeout: 2 * time.Second},
		},
		Events: []string{"back", "done", "error", "go"},
		On:     map[string]statemachine.TransitionTarget{"error": stateTarget("idle")},
	}
	injectSM.GetDefinitionFunc = func(ctx context.Context, extra map[string]interface{}) (statemachine.Definition, error) {
		return wantDef, nil
	}
	def, err := client.GetDefinition(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, def, test.ShouldResemble, wantDef)

	var stopped, reset bool
	injectSM.StopFunc = func(ctx context.Context, extra map[string]interface{}) error { stopped = true; return nil }
	injectSM.ResetFunc = func(ctx context.Context, extra map[string]interface{}) error { reset = true; return nil }
	test.That(t, client.Stop(ctx, nil), test.ShouldBeNil)
	test.That(t, client.Reset(ctx, nil), test.ShouldBeNil)
	test.That(t, stopped, test.ShouldBeTrue)
	test.That(t, reset, test.ShouldBeTrue)

	injectSM.ResetFunc = func(ctx context.Context, extra map[string]interface{}) error { return errors.New("no") }
	err = client.Reset(ctx, nil)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "no")

	injectSM.DoFunc = testutils.EchoFunc
	resp, err := client.DoCommand(ctx, testutils.TestCommand)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp["command"], test.ShouldEqual, testutils.TestCommand["command"])

	status, err := client.Status(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, status, test.ShouldResemble, map[string]interface{}{})
}

func stateTarget(path ...string) statemachine.TransitionTarget {
	return statemachine.TransitionTarget{Kind: statemachine.TargetKindState, Path: path, Name: path[len(path)-1]}
}
