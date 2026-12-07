package builtin

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"go.viam.com/test"
	"google.golang.org/protobuf/encoding/protojson"

	"go.viam.com/rdk/components/arm"
	fakearm "go.viam.com/rdk/components/arm/fake"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/framesystem"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/motion/builtin/teleop"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
)

const (
	teleopTestArm       = "pieceArm"
	teleopTestComponent = "pieceGripper"
	teleopTestLeftArm   = "leftArm"
	teleopTestRightArm  = "rightArm"
	teleopTestTimeout   = 30 * time.Second

	teleopTestMaxVelDegs = 60.0
	teleopTestMaxAccDegs = 300.0
)

type fakeTeleopArmStreamRunner struct {
	mu            sync.Mutex
	runs          int
	returns       int
	closedCleanly int
	arms          []string
	seeds         [][]referenceframe.Input
	targets       [][]referenceframe.Input
	armTargets    map[string]int
	armClosed     map[string]int
	chases        []teleop.Chaser
	failErr       error
}

func (f *fakeTeleopArmStreamRunner) run(
	ctx context.Context,
	_ logging.Logger,
	a arm.Arm,
	chase teleop.Chaser,
	targets <-chan []referenceframe.Input,
	seed []referenceframe.Input,
) error {
	name := a.Name().ShortName()
	f.mu.Lock()
	f.runs++
	f.arms = append(f.arms, name)
	f.seeds = append(f.seeds, seed)
	f.chases = append(f.chases, chase)
	failErr := f.failErr
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.returns++
		f.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case jp, ok := <-targets:
			if !ok {
				f.mu.Lock()
				f.closedCleanly++
				if f.armClosed == nil {
					f.armClosed = map[string]int{}
				}
				f.armClosed[name]++
				f.mu.Unlock()
				return nil
			}
			f.mu.Lock()
			f.targets = append(f.targets, jp)
			if f.armTargets == nil {
				f.armTargets = map[string]int{}
			}
			f.armTargets[name]++
			f.mu.Unlock()
			if failErr != nil {
				return failErr
			}
		}
	}
}

type fakeRunnerState struct {
	runs, returns, closedCleanly int
	arms                         []string
	seeds, targets               [][]referenceframe.Input
	armTargets, armClosed        map[string]int
}

func (f *fakeTeleopArmStreamRunner) snapshot() fakeRunnerState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeRunnerState{
		runs:          f.runs,
		returns:       f.returns,
		closedCleanly: f.closedCleanly,
		arms:          append([]string(nil), f.arms...),
		seeds:         append([][]referenceframe.Input(nil), f.seeds...),
		targets:       append([][]referenceframe.Input(nil), f.targets...),
		armTargets:    maps.Clone(f.armTargets),
		armClosed:     maps.Clone(f.armClosed),
	}
}

func setupTeleopTest(t *testing.T) (*builtIn, arm.Arm, func()) {
	t.Helper()
	svc, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
	ms, ok := svc.(*builtIn)
	test.That(t, ok, test.ShouldBeTrue)
	ms.mu.RLock()
	r := ms.components[teleopTestArm]
	ms.mu.RUnlock()
	a, ok := r.(arm.Arm)
	test.That(t, ok, test.ShouldBeTrue)
	ms.mu.Lock()
	ms.conf.TeleopStream.MaxVelDegsPerSec = teleopTestMaxVelDegs
	ms.conf.TeleopStream.MaxAccDegsPerSec2 = teleopTestMaxAccDegs
	ms.mu.Unlock()
	return ms, a, teardown
}

// setupTwoArmTeleopTest builds a robot with two arms far enough apart that a goal for one
// never needs the other to move.
func setupTwoArmTeleopTest(t *testing.T) (*builtIn, func()) {
	t.Helper()
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	armConf := func(name string, x float64) resource.Config {
		return resource.Config{
			Name:                name,
			API:                 arm.API,
			Model:               resource.DefaultModelFamily.WithModel("fake"),
			ConvertedAttributes: &fakearm.Config{ArmModel: "ur5e"},
			Frame:               &referenceframe.LinkConfig{Parent: referenceframe.World, Translation: r3.Vector{X: x}},
		}
	}
	cfg := &config.Config{
		Components: []resource.Config{armConf(teleopTestLeftArm, 0), armConf(teleopTestRightArm, 3000)},
		Services: []resource.Config{{
			Name:      "builtin",
			API:       motion.API,
			Model:     resource.DefaultServiceModel,
			DependsOn: []string{framesystem.InternalServiceName.String()},
			ConvertedAttributes: &Config{TeleopStream: TeleopStreamConfig{
				MaxVelDegsPerSec:  teleopTestMaxVelDegs,
				MaxAccDegsPerSec2: teleopTestMaxAccDegs,
			}},
		}},
	}
	myRobot, err := robotimpl.New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	svc, err := motion.FromProvider(myRobot, "builtin")
	test.That(t, err, test.ShouldBeNil)
	ms, ok := svc.(*builtIn)
	test.That(t, ok, test.ShouldBeTrue)
	return ms, func() { myRobot.Close(context.Background()) }
}

func teleopStart(t *testing.T, ms *builtIn) *referenceframe.PoseInFrame {
	t.Helper()
	return teleopStartComponent(t, ms, teleopTestComponent)
}

func teleopStartComponent(t *testing.T, ms *builtIn, name string) *referenceframe.PoseInFrame {
	t.Helper()
	ctx := context.Background()
	pose, err := ms.GetPose(ctx, name, referenceframe.World, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	req := motion.MoveReq{ComponentName: name, Destination: pose}
	proto, err := req.ToProto(ms.Name().Name)
	test.That(t, err, test.ShouldBeNil)
	bytes, err := protojson.Marshal(proto)
	test.That(t, err, test.ShouldBeNil)
	resp, err := ms.DoCommand(ctx, map[string]interface{}{DoTeleopStart: string(bytes)})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp[DoTeleopStart], test.ShouldBeTrue)
	return pose
}

func teleopMove(t *testing.T, ms *builtIn, pose *referenceframe.PoseInFrame, seq int) {
	t.Helper()
	teleopMoveComponent(t, ms, teleopTestComponent, pose, seq)
}

func teleopMoveComponent(t *testing.T, ms *builtIn, name string, pose *referenceframe.PoseInFrame, seq int) {
	t.Helper()
	bytes, err := protojson.Marshal(referenceframe.PoseInFrameToProtobuf(pose))
	test.That(t, err, test.ShouldBeNil)
	resp, err := ms.DoCommand(context.Background(), map[string]interface{}{
		DoTeleopMove:     string(bytes),
		"component_name": name,
		"seq":            float64(seq),
	})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp[DoTeleopMove], test.ShouldBeTrue)
}

func teleopStop(t *testing.T, ms *builtIn) {
	t.Helper()
	resp, err := ms.DoCommand(context.Background(), map[string]interface{}{DoTeleopStop: true})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp[DoTeleopStop], test.ShouldBeTrue)
}

func teleopStopComponent(t *testing.T, ms *builtIn, name string) {
	t.Helper()
	resp, err := ms.DoCommand(context.Background(), map[string]interface{}{DoTeleopStop: true, "component_name": name})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp[DoTeleopStop], test.ShouldBeTrue)
}

func teleopStatus(t *testing.T, ms *builtIn) map[string]any {
	t.Helper()
	resp, err := ms.DoCommand(context.Background(), map[string]interface{}{DoTeleopStatus: true})
	test.That(t, err, test.ShouldBeNil)
	st, ok := resp[DoTeleopStatus].(map[string]any)
	test.That(t, ok, test.ShouldBeTrue)
	return st
}

func armStreamStatus(t *testing.T, ms *builtIn) map[string]any {
	t.Helper()
	info, _ := streamStatuses(t, ms)[teleopTestArm].(map[string]any)
	return info
}

func streamStatuses(t *testing.T, ms *builtIn) map[string]any {
	t.Helper()
	streams, _ := teleopStatus(t, ms)["streams"].(map[string]any)
	return streams
}

func offsetPose(pose *referenceframe.PoseInFrame, dz float64) *referenceframe.PoseInFrame {
	p := pose.Pose()
	pt := p.Point()
	shifted := spatialmath.NewPose(r3.Vector{X: pt.X, Y: pt.Y, Z: pt.Z + dz}, p.Orientation())
	return referenceframe.NewPoseInFrame(pose.Parent(), shifted)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(teleopTestTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTeleopStreamedExecutor(t *testing.T) {
	ms, a, teardown := setupTeleopTest(t)
	defer teardown()
	ctx := context.Background()

	fake := &fakeTeleopArmStreamRunner{}
	ms.teleopRunArmStream = fake.run

	initial, err := a.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	pose := teleopStart(t, ms)
	st := teleopStatus(t, ms)
	test.That(t, st["running"], test.ShouldBeTrue)
	test.That(t, pipelineArmStream(ms, teleopTestArm), test.ShouldNotBeNil)
	test.That(t, armStreamStatus(t, ms)["open"], test.ShouldBeTrue)

	teleopMove(t, ms, offsetPose(pose, 5), 1)
	waitFor(t, "first target to reach the arm stream", func() bool {
		return len(fake.snapshot().targets) > 0
	})

	state := fake.snapshot()
	test.That(t, state.runs, test.ShouldEqual, 1)
	test.That(t, state.arms, test.ShouldResemble, []string{teleopTestArm})
	test.That(t, state.seeds[0], test.ShouldResemble, initial)
	fake.mu.Lock()
	chase := fake.chases[0]
	fake.mu.Unlock()
	test.That(t, len(chase.VelMax), test.ShouldEqual, len(initial))
	test.That(t, chase.VelMax[0], test.ShouldAlmostEqual, utils.DegToRad(teleopTestMaxVelDegs), 1e-9)
	test.That(t, chase.AccMax[0], test.ShouldAlmostEqual, utils.DegToRad(teleopTestMaxAccDegs), 1e-9)
	for _, target := range state.targets {
		test.That(t, len(target), test.ShouldEqual, len(initial))
	}

	info := armStreamStatus(t, ms)
	test.That(t, info, test.ShouldNotBeNil)
	test.That(t, info["open"], test.ShouldBeTrue)
	test.That(t, info["failed"], test.ShouldBeFalse)

	after, err := a.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, after, test.ShouldResemble, initial)

	teleopStop(t, ms)
	waitFor(t, "arm stream to drain and return", func() bool {
		return fake.snapshot().returns == 1
	})
	test.That(t, fake.snapshot().closedCleanly, test.ShouldEqual, 1)
	test.That(t, teleopStatus(t, ms)["running"], test.ShouldBeFalse)
}

func TestTeleopDeadStreamEndsArmSession(t *testing.T) {
	ms, a, teardown := setupTeleopTest(t)
	defer teardown()
	ctx := context.Background()

	fake := &fakeTeleopArmStreamRunner{failErr: errors.New("arm faulted")}
	ms.teleopRunArmStream = fake.run

	initial, err := a.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	pose := teleopStart(t, ms)

	seq := 0
	waitFor(t, "the arm to be reported failed", func() bool {
		seq++
		teleopMove(t, ms, offsetPose(pose, float64(seq)), seq)
		info := armStreamStatus(t, ms)
		return info != nil && info["failed"] == true
	})
	info := armStreamStatus(t, ms)
	test.That(t, info["failure_reason"], test.ShouldContainSubstring, "arm faulted")
	test.That(t, info["open"], test.ShouldBeFalse)

	test.That(t, fake.snapshot().runs, test.ShouldEqual, 1)
	after, err := a.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, after, test.ShouldResemble, initial)

	fake.mu.Lock()
	fake.failErr = nil
	fake.mu.Unlock()
	targetsBefore := len(fake.snapshot().targets)
	teleopStart(t, ms)
	waitFor(t, "a working stream after starting the component again", func() bool {
		seq++
		teleopMove(t, ms, offsetPose(pose, float64(seq)), seq)
		return len(fake.snapshot().targets) > targetsBefore+1
	})
	test.That(t, fake.snapshot().runs, test.ShouldEqual, 2)
	info = armStreamStatus(t, ms)
	test.That(t, info["open"], test.ShouldBeTrue)
	test.That(t, info["failed"], test.ShouldBeFalse)
	teleopStop(t, ms)
}

func TestTeleopStreamsOnlyStartedArms(t *testing.T) {
	ms, teardown := setupTwoArmTeleopTest(t)
	defer teardown()

	fake := &fakeTeleopArmStreamRunner{}
	ms.teleopRunArmStream = fake.run

	pose := teleopStartComponent(t, ms, teleopTestLeftArm)
	seq := 0
	waitFor(t, "several trajectories to reach the left arm", func() bool {
		seq++
		teleopMoveComponent(t, ms, teleopTestLeftArm, offsetPose(pose, float64(seq)), seq)
		return teleopStatus(t, ms)["exec_count"].(int64) >= 3 && len(fake.snapshot().targets) > 0
	})

	test.That(t, fake.snapshot().arms, test.ShouldResemble, []string{teleopTestLeftArm})
	streams := streamStatuses(t, ms)
	test.That(t, streams, test.ShouldContainKey, teleopTestLeftArm)
	test.That(t, streams, test.ShouldNotContainKey, teleopTestRightArm)
	teleopStop(t, ms)
}

func newTestTeleopPipeline(t *testing.T, ms *builtIn, fake *fakeTeleopArmStreamRunner) *teleopPipeline {
	t.Helper()
	ms.mu.RLock()
	fs, err := ms.getFrameSystem(context.Background(), nil)
	ms.mu.RUnlock()
	test.That(t, err, test.ShouldBeNil)
	streamCtx, streamCancel := context.WithCancel(context.Background())
	return &teleopPipeline{
		logger:          logging.NewTestLogger(t),
		cachedFrameSys:  fs,
		streamConf:      ms.conf.TeleopStream,
		runArmStream:    fake.run,
		streamCtx:       streamCtx,
		streamCancel:    streamCancel,
		arms:            map[string]*teleopArmState{},
		components:      map[string]*teleopComponent{},
		planningHead:    referenceframe.FrameSystemInputs{},
		commandedJoints: map[string][]referenceframe.Input{},
	}
}

func executeTestTrajectory(t *testing.T, ms *builtIn, tp *teleopPipeline, traj motionplan.Trajectory) {
	t.Helper()
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	test.That(t, tp.executeTeleop(context.Background(), ms, traj), test.ShouldBeNil)
}

func pipelineArmStream(ms *builtIn, name string) *teleopArmStream {
	ms.teleopMu.RLock()
	tp := ms.teleopPipeline
	ms.teleopMu.RUnlock()
	if tp == nil {
		return nil
	}
	tp.armsMu.Lock()
	defer tp.armsMu.Unlock()
	if st := tp.arms[name]; st != nil {
		return st.stream
	}
	return nil
}

// twoArmTrajectory moves both arms from start by by per step.
func twoArmTrajectory(start map[string][]referenceframe.Input, by float64, steps int) motionplan.Trajectory {
	traj := motionplan.Trajectory{}
	for i := range steps + 1 {
		step := referenceframe.FrameSystemInputs{}
		for name, inputs := range start {
			moved := append([]referenceframe.Input(nil), inputs...)
			moved[0] += by * float64(i)
			step[name] = moved
		}
		traj = append(traj, step)
	}
	return traj
}

// unitTeleopPipeline installs a hand-built pipeline, with no planner or executor, on the two-arm
// robot. The returned start function starts a component on it as teleop_start would.
func unitTeleopPipeline(t *testing.T) (
	*builtIn, *teleopPipeline, *fakeTeleopArmStreamRunner, map[string][]referenceframe.Input, func(string), func(),
) {
	t.Helper()
	ms, teardown := setupTwoArmTeleopTest(t)
	fake := &fakeTeleopArmStreamRunner{}
	tp := newTestTeleopPipeline(t, ms, fake)
	joints := map[string][]referenceframe.Input{}
	for _, name := range []string{teleopTestLeftArm, teleopTestRightArm} {
		a, ok := ms.components[name].(arm.Arm)
		test.That(t, ok, test.ShouldBeTrue)
		jp, err := a.JointPositions(context.Background(), nil)
		test.That(t, err, test.ShouldBeNil)
		joints[name] = jp
	}
	ms.teleopMu.Lock()
	ms.teleopPipeline = tp
	ms.teleopMu.Unlock()
	start := func(name string) {
		t.Helper()
		ms.mu.RLock()
		defer ms.mu.RUnlock()
		arms := armsMovingFrame(tp.cachedFrameSys, ms.components, name)
		test.That(t, tp.openArmStreams(context.Background(), ms.components, arms), test.ShouldBeNil)
		tp.componentsMu.Lock()
		tp.components[name] = &teleopComponent{name: name, arms: arms}
		tp.componentsMu.Unlock()
	}
	return ms, tp, fake, joints, start, func() {
		ms.teleopMu.Lock()
		ms.teleopPipeline = nil
		ms.teleopMu.Unlock()
		tp.closeStreams(context.Background())
		teardown()
	}
}

func TestTeleopComponentWithoutArmOpensNothing(t *testing.T) {
	ms, tp, fake, joints, start, cleanup := unitTeleopPipeline(t)
	defer cleanup()

	start("not-a-frame")
	executeTestTrajectory(t, ms, tp, twoArmTrajectory(joints, 0.01, 1))
	test.That(t, tp.streamStatus(), test.ShouldBeEmpty)

	start(teleopTestLeftArm)
	test.That(t, pipelineArmStream(ms, teleopTestLeftArm), test.ShouldNotBeNil)
	executeTestTrajectory(t, ms, tp, twoArmTrajectory(joints, 0.01, 1))
	waitFor(t, "the left arm to receive the trajectory", func() bool {
		return fake.snapshot().armTargets[teleopTestLeftArm] == 1
	})
	test.That(t, fake.snapshot().arms, test.ShouldResemble, []string{teleopTestLeftArm})

	ms.removeTeleopComponent(context.Background(), teleopTestLeftArm)
	waitFor(t, "the left arm stream to close gracefully", func() bool {
		return fake.snapshot().armClosed[teleopTestLeftArm] == 1
	})
	test.That(t, tp.streamStatus(), test.ShouldBeEmpty)
}

func TestTeleopPlanFromBeforeStopStillDrivesOtherArm(t *testing.T) {
	ms, tp, fake, joints, start, cleanup := unitTeleopPipeline(t)
	defer cleanup()
	start(teleopTestLeftArm)
	start(teleopTestRightArm)
	leftStream := pipelineArmStream(ms, teleopTestLeftArm)

	planned := twoArmTrajectory(joints, 0.01, 3)
	ms.removeTeleopComponent(context.Background(), teleopTestRightArm)
	waitFor(t, "the right arm stream to close gracefully", func() bool {
		return fake.snapshot().armClosed[teleopTestRightArm] == 1
	})

	executeTestTrajectory(t, ms, tp, planned)
	waitFor(t, "the left arm to receive the plan made before the stop", func() bool {
		return fake.snapshot().armTargets[teleopTestLeftArm] == 3
	})
	test.That(t, fake.snapshot().armTargets[teleopTestRightArm], test.ShouldEqual, 0)
	test.That(t, fake.snapshot().runs, test.ShouldEqual, 2)
	test.That(t, pipelineArmStream(ms, teleopTestRightArm), test.ShouldBeNil)
	test.That(t, pipelineArmStream(ms, teleopTestLeftArm), test.ShouldEqual, leftStream)
}

func TestTeleopStartSkipsTrajectoryPlannedBeforeIt(t *testing.T) {
	ms, tp, fake, joints, start, cleanup := unitTeleopPipeline(t)
	defer cleanup()
	start(teleopTestLeftArm)

	stale := twoArmTrajectory(joints, 0.01, 2)
	stale[0][teleopTestRightArm] = append([]referenceframe.Input(nil), joints[teleopTestRightArm]...)
	stale[0][teleopTestRightArm][1] += 0.5
	start(teleopTestRightArm)
	executeTestTrajectory(t, ms, tp, stale)
	waitFor(t, "the left arm to receive the trajectory", func() bool {
		return fake.snapshot().armTargets[teleopTestLeftArm] == 2
	})
	test.That(t, fake.snapshot().armTargets[teleopTestRightArm], test.ShouldEqual, 0)
	tp.planningHeadMu.RLock()
	test.That(t, tp.planningHead[teleopTestRightArm], test.ShouldResemble, joints[teleopTestRightArm])
	test.That(t, tp.planningHead[teleopTestLeftArm], test.ShouldResemble, joints[teleopTestLeftArm])
	tp.planningHeadMu.RUnlock()
}

func TestTeleopPushRacingReleaseIsNotAFailure(t *testing.T) {
	ms, tp, fake, joints, start, cleanup := unitTeleopPipeline(t)
	defer cleanup()
	ctx := context.Background()
	start(teleopTestLeftArm)
	start(teleopTestRightArm)
	tp.armsMu.Lock()
	right := tp.arms[teleopTestRightArm]
	tp.armsMu.Unlock()

	onlyRight := twoArmTrajectory(map[string][]referenceframe.Input{teleopTestRightArm: joints[teleopTestRightArm]}, 0.01, 2)
	tp.planningHeadMu.Lock()
	execErr := make(chan error, 1)
	go func() {
		ms.mu.RLock()
		defer ms.mu.RUnlock()
		execErr <- tp.executeTeleop(ctx, ms, onlyRight)
	}()
	// Give the executor time to look up the right arm's state and block before pushing to it.
	time.Sleep(20 * time.Millisecond)
	ms.removeTeleopComponent(ctx, teleopTestRightArm)
	tp.planningHeadMu.Unlock()

	test.That(t, <-execErr, test.ShouldBeNil)
	right.mu.Lock()
	test.That(t, right.failed, test.ShouldBeNil)
	right.mu.Unlock()
	waitFor(t, "the released stream to close gracefully", func() bool {
		return fake.snapshot().armClosed[teleopTestRightArm] == 1
	})
	test.That(t, fake.snapshot().runs, test.ShouldEqual, 2)
}

func TestTeleopPerNameStopReleasesArm(t *testing.T) {
	ms, teardown := setupTwoArmTeleopTest(t)
	defer teardown()
	ctx := context.Background()

	fake := &fakeTeleopArmStreamRunner{}
	ms.teleopRunArmStream = fake.run

	leftPose := teleopStartComponent(t, ms, teleopTestLeftArm)
	rightPose := teleopStartComponent(t, ms, teleopTestRightArm)
	seq := 0
	moveLeft := func() {
		seq++
		teleopMoveComponent(t, ms, teleopTestLeftArm, offsetPose(leftPose, float64(seq%50)), seq)
	}
	waitFor(t, "both arms to receive targets", func() bool {
		moveLeft()
		teleopMoveComponent(t, ms, teleopTestRightArm, offsetPose(rightPose, float64(seq%50)), seq)
		state := fake.snapshot()
		return state.armTargets[teleopTestLeftArm] > 0 && state.armTargets[teleopTestRightArm] > 0
	})
	leftStream := pipelineArmStream(ms, teleopTestLeftArm)
	test.That(t, leftStream, test.ShouldNotBeNil)

	teleopStopComponent(t, ms, teleopTestRightArm)
	waitFor(t, "the right arm stream to close gracefully", func() bool {
		return fake.snapshot().armClosed[teleopTestRightArm] == 1
	})
	test.That(t, pipelineArmStream(ms, teleopTestRightArm), test.ShouldBeNil)
	test.That(t, streamStatuses(t, ms), test.ShouldNotContainKey, teleopTestRightArm)

	leftTargets := fake.snapshot().armTargets[teleopTestLeftArm]
	waitFor(t, "the left arm to keep receiving targets", func() bool {
		moveLeft()
		return fake.snapshot().armTargets[teleopTestLeftArm] > leftTargets+2
	})
	test.That(t, pipelineArmStream(ms, teleopTestLeftArm), test.ShouldEqual, leftStream)
	info, _ := streamStatuses(t, ms)[teleopTestLeftArm].(map[string]any)
	test.That(t, info["open"], test.ShouldBeTrue)
	test.That(t, info["failed"], test.ShouldBeFalse)
	test.That(t, fake.snapshot().armClosed[teleopTestLeftArm], test.ShouldEqual, 0)

	rightArm, ok := ms.components[teleopTestRightArm].(arm.Arm)
	test.That(t, ok, test.ShouldBeTrue)
	rightJoints, err := rightArm.JointPositions(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	rightPose = teleopStartComponent(t, ms, teleopTestRightArm)
	test.That(t, pipelineArmStream(ms, teleopTestRightArm), test.ShouldNotBeNil)
	waitFor(t, "the new right arm stream to run", func() bool { return fake.snapshot().runs == 3 })
	state := fake.snapshot()
	test.That(t, state.arms[2], test.ShouldEqual, teleopTestRightArm)
	test.That(t, state.seeds[2], test.ShouldResemble, rightJoints)
	rightTargets := state.armTargets[teleopTestRightArm]
	waitFor(t, "the new right arm stream to receive targets", func() bool {
		moveLeft()
		teleopMoveComponent(t, ms, teleopTestRightArm, offsetPose(rightPose, float64(seq%50)), seq)
		return fake.snapshot().armTargets[teleopTestRightArm] > rightTargets
	})
	info, _ = streamStatuses(t, ms)[teleopTestRightArm].(map[string]any)
	test.That(t, info["open"], test.ShouldBeTrue)
	test.That(t, info["failed"], test.ShouldBeFalse)
	test.That(t, teleopStatus(t, ms)["components"], test.ShouldHaveLength, 2)
	test.That(t, pipelineArmStream(ms, teleopTestLeftArm), test.ShouldEqual, leftStream)

	teleopStop(t, ms)
}

func TestTeleopSharedArmStaysStreamed(t *testing.T) {
	ms, _, teardown := setupTeleopTest(t)
	defer teardown()

	fake := &fakeTeleopArmStreamRunner{}
	ms.teleopRunArmStream = fake.run

	teleopStart(t, ms)
	stream := pipelineArmStream(ms, teleopTestArm)
	test.That(t, stream, test.ShouldNotBeNil)

	teleopStartComponent(t, ms, teleopTestArm)
	test.That(t, pipelineArmStream(ms, teleopTestArm), test.ShouldEqual, stream)
	teleopStopComponent(t, ms, teleopTestArm)
	test.That(t, pipelineArmStream(ms, teleopTestArm), test.ShouldEqual, stream)

	teleopStartComponent(t, ms, teleopTestArm)
	teleopStopComponent(t, ms, teleopTestComponent)
	test.That(t, pipelineArmStream(ms, teleopTestArm), test.ShouldEqual, stream)
	test.That(t, fake.snapshot().returns, test.ShouldEqual, 0)

	teleopStopComponent(t, ms, teleopTestArm)
	test.That(t, teleopStatus(t, ms)["running"], test.ShouldBeFalse)
	state := fake.snapshot()
	test.That(t, state.runs, test.ShouldEqual, 1)
	test.That(t, state.closedCleanly, test.ShouldEqual, 1)
}

func TestTeleopStopLastOrAllClosesStreams(t *testing.T) {
	ms, teardown := setupTwoArmTeleopTest(t)
	defer teardown()

	fake := &fakeTeleopArmStreamRunner{}
	ms.teleopRunArmStream = fake.run

	startBoth := func() {
		t.Helper()
		runs := fake.snapshot().runs
		teleopStartComponent(t, ms, teleopTestLeftArm)
		teleopStartComponent(t, ms, teleopTestRightArm)
		waitFor(t, "both arm streams to run", func() bool { return fake.snapshot().runs == runs+2 })
	}

	startBoth()
	teleopStopComponent(t, ms, teleopTestRightArm)
	teleopStopComponent(t, ms, teleopTestLeftArm)
	test.That(t, teleopStatus(t, ms)["running"], test.ShouldBeFalse)
	state := fake.snapshot()
	test.That(t, state.returns, test.ShouldEqual, 2)
	test.That(t, state.closedCleanly, test.ShouldEqual, 2)

	startBoth()
	teleopStop(t, ms)
	test.That(t, teleopStatus(t, ms)["running"], test.ShouldBeFalse)
	state = fake.snapshot()
	test.That(t, state.runs, test.ShouldEqual, 4)
	test.That(t, state.returns, test.ShouldEqual, 4)
	test.That(t, state.closedCleanly, test.ShouldEqual, 4)
}

func TestTeleopStreamJointLimits(t *testing.T) {
	limit := func(velDegs, accDegs float64) referenceframe.Limit {
		vel, acc := utils.DegToRad(velDegs), utils.DegToRad(accDegs)
		return referenceframe.Limit{Min: -3, Max: 3, MaxVelocity: &vel, MaxAcceleration: &acc}
	}
	published := []referenceframe.Limit{limit(180, 1000), limit(90, 400)}
	unpublished := []referenceframe.Limit{{Min: -3, Max: 3}, {Min: -3, Max: 3}}
	degs := func(rads []float64) []float64 {
		out := make([]float64, len(rads))
		for i, r := range rads {
			out[i] = utils.RadToDeg(r)
		}
		return out
	}
	shouldBe := func(got []float64, want ...float64) {
		t.Helper()
		test.That(t, len(got), test.ShouldEqual, len(want))
		for i := range want {
			test.That(t, got[i], test.ShouldAlmostEqual, want[i], 1e-6)
		}
	}

	vel, acc, err := TeleopStreamConfig{}.jointLimits(published)
	test.That(t, err, test.ShouldBeNil)
	shouldBe(degs(vel), 180*teleopStreamLimitMargin, 90*teleopStreamLimitMargin)
	shouldBe(degs(acc), 1000*teleopStreamLimitMargin, 400*teleopStreamLimitMargin)

	vel, acc, err = TeleopStreamConfig{MaxVelDegsPerSec: 100, MaxAccDegsPerSec2: 5000}.jointLimits(published)
	test.That(t, err, test.ShouldBeNil)
	shouldBe(degs(vel), 100, 90*teleopStreamLimitMargin)
	shouldBe(degs(acc), 1000*teleopStreamLimitMargin, 400*teleopStreamLimitMargin)

	vel, acc, err = TeleopStreamConfig{MaxVelDegsPerSec: 50, MaxAccDegsPerSec2: 200}.jointLimits(unpublished)
	test.That(t, err, test.ShouldBeNil)
	shouldBe(degs(vel), 50, 50)
	shouldBe(degs(acc), 200, 200)
	_, _, err = TeleopStreamConfig{MaxVelDegsPerSec: 50}.jointLimits(unpublished)
	test.That(t, err, test.ShouldBeError, errTeleopNoStreamLimits)
	_, _, err = TeleopStreamConfig{}.jointLimits(unpublished)
	test.That(t, err, test.ShouldBeError, errTeleopNoStreamLimits)
}

func TestTeleopArmWithoutLimitsFails(t *testing.T) {
	ms, _, teardown := setupTeleopTest(t)
	defer teardown()
	ctx := context.Background()

	fake := &fakeTeleopArmStreamRunner{}
	ms.teleopRunArmStream = fake.run
	ms.mu.Lock()
	ms.conf.TeleopStream = TeleopStreamConfig{}
	ms.mu.Unlock()

	pose, err := ms.GetPose(ctx, teleopTestComponent, referenceframe.World, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	err = ms.addTeleopComponent(ctx, motion.MoveReq{ComponentName: teleopTestComponent, Destination: pose})
	test.That(t, err, test.ShouldBeError)
	test.That(t, err.Error(), test.ShouldContainSubstring, "publishes no joint velocity")
	test.That(t, teleopStatus(t, ms)["running"], test.ShouldBeFalse)
	test.That(t, ms.teleopPipeline, test.ShouldBeNil)
	test.That(t, fake.snapshot().runs, test.ShouldEqual, 0)
}

func TestTeleopConfigValidate(t *testing.T) {
	valid := func(c Config) error {
		_, _, err := c.Validate("")
		return err
	}
	test.That(t, valid(Config{}), test.ShouldBeNil)
	test.That(t, valid(Config{TeleopStream: TeleopStreamConfig{ChaseGainPerSec: -1}}), test.ShouldNotBeNil)
	test.That(t, valid(Config{TeleopStream: TeleopStreamConfig{MaxVelDegsPerSec: -1}}), test.ShouldNotBeNil)
	test.That(t, valid(Config{TeleopStream: TeleopStreamConfig{MaxAccDegsPerSec2: -1}}), test.ShouldNotBeNil)
	test.That(t, valid(Config{TeleopStream: TeleopStreamConfig{
		MaxVelDegsPerSec: 120, MaxAccDegsPerSec2: 500, ChaseGainPerSec: 20,
	}}), test.ShouldBeNil)

	test.That(t, TeleopStreamConfig{}.chase(), test.ShouldResemble, teleop.Chaser{GainPerSec: teleop.DefaultGainPerSec})
	test.That(t, TeleopStreamConfig{ChaseGainPerSec: 20}.chase(), test.ShouldResemble, teleop.Chaser{GainPerSec: 20})
	test.That(t, TeleopStreamConfig{ChaseGainPerSec: 60}.chase(), test.ShouldResemble, teleop.Chaser{GainPerSec: teleop.MaxGainPerSec})
}
