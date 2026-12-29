package builtin

import (
	"context"
	"errors"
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
	teleopTestMaxVel    = 60.0
)

type fakeArmStreams struct {
	mu      sync.Mutex
	failErr error
	runs    []string
	seeds   map[string][]referenceframe.Input
	chases  []teleop.Chaser
	targets map[string]int
	closed  map[string]int
}

func (f *fakeArmStreams) run(
	ctx context.Context, _ logging.Logger, a arm.Arm, chase teleop.Chaser,
	targets <-chan []referenceframe.Input, seed []referenceframe.Input,
) error {
	name := a.Name().ShortName()
	f.mu.Lock()
	f.runs = append(f.runs, name)
	f.seeds[name] = seed
	f.chases = append(f.chases, chase)
	failErr := f.failErr
	f.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-targets:
			f.mu.Lock()
			if ok {
				f.targets[name]++
			} else {
				f.closed[name]++
			}
			f.mu.Unlock()
			if !ok {
				return nil
			}
			if failErr != nil {
				return failErr
			}
		}
	}
}

func (f *fakeArmStreams) check(cond func() bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cond()
}

func newTeleopTest(t *testing.T, cfg *config.Config) (*builtIn, *fakeArmStreams) {
	t.Helper()
	ctx := context.Background()
	myRobot, err := robotimpl.New(ctx, cfg, nil, logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { myRobot.Close(ctx) })
	svc, err := motion.FromProvider(myRobot, "builtin")
	test.That(t, err, test.ShouldBeNil)
	ms := svc.(*builtIn)
	fake := &fakeArmStreams{seeds: map[string][]referenceframe.Input{}, targets: map[string]int{}, closed: map[string]int{}}
	ms.mu.Lock()
	ms.conf.TeleopStream = TeleopStreamConfig{MaxVelDegsPerSec: teleopTestMaxVel, MaxAccDegsPerSec2: 300}
	ms.teleopRunArmStream = fake.run
	ms.mu.Unlock()
	return ms, fake
}

func oneArmTeleopTest(t *testing.T) (*builtIn, *fakeArmStreams) {
	t.Helper()
	cfg, err := config.Read(context.Background(), "../data/moving_arm.json", logging.NewTestLogger(t), nil)
	test.That(t, err, test.ShouldBeNil)
	return newTeleopTest(t, cfg)
}

func twoArmTeleopTest(t *testing.T) (*builtIn, *fakeArmStreams) {
	t.Helper()
	armConf := func(name string, x float64) resource.Config {
		return resource.Config{
			Name:                name,
			API:                 arm.API,
			Model:               resource.DefaultModelFamily.WithModel("fake"),
			ConvertedAttributes: &fakearm.Config{ArmModel: "ur5e"},
			Frame:               &referenceframe.LinkConfig{Parent: referenceframe.World, Translation: r3.Vector{X: x}},
		}
	}
	return newTeleopTest(t, &config.Config{
		Components: []resource.Config{armConf(teleopTestLeftArm, 0), armConf(teleopTestRightArm, 3000)},
		Services: []resource.Config{{
			Name:                "builtin",
			API:                 motion.API,
			Model:               resource.DefaultServiceModel,
			DependsOn:           []string{framesystem.InternalServiceName.String()},
			ConvertedAttributes: &Config{},
		}},
	})
}

func teleopDo(t *testing.T, ms *builtIn, cmd map[string]interface{}) (map[string]interface{}, error) {
	t.Helper()
	return ms.DoCommand(context.Background(), cmd)
}

func teleopStart(t *testing.T, ms *builtIn, name string) (*referenceframe.PoseInFrame, error) {
	t.Helper()
	pose, err := ms.GetPose(context.Background(), name, referenceframe.World, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	proto, err := motion.MoveReq{ComponentName: name, Destination: pose}.ToProto(ms.Name().Name)
	test.That(t, err, test.ShouldBeNil)
	bytes, err := protojson.Marshal(proto)
	test.That(t, err, test.ShouldBeNil)
	_, err = teleopDo(t, ms, map[string]interface{}{DoTeleopStart: string(bytes)})
	return pose, err
}

func teleopMove(t *testing.T, ms *builtIn, name string, pose *referenceframe.PoseInFrame, dz float64) {
	t.Helper()
	pt := pose.Pose().Point()
	moved := spatialmath.NewPose(r3.Vector{X: pt.X, Y: pt.Y, Z: pt.Z + dz}, pose.Pose().Orientation())
	bytes, err := protojson.Marshal(referenceframe.PoseInFrameToProtobuf(referenceframe.NewPoseInFrame(pose.Parent(), moved)))
	test.That(t, err, test.ShouldBeNil)
	_, err = teleopDo(t, ms, map[string]interface{}{DoTeleopMove: string(bytes), "component_name": name})
	test.That(t, err, test.ShouldBeNil)
}

func teleopStop(t *testing.T, ms *builtIn, name string) {
	t.Helper()
	_, err := teleopDo(t, ms, map[string]interface{}{DoTeleopStop: true, "component_name": name})
	test.That(t, err, test.ShouldBeNil)
}

func teleopStatus(t *testing.T, ms *builtIn) map[string]any {
	t.Helper()
	resp, err := teleopDo(t, ms, map[string]interface{}{DoTeleopStatus: true})
	test.That(t, err, test.ShouldBeNil)
	return resp[DoTeleopStatus].(map[string]any)
}

func armStream(ms *builtIn, name string) *teleopArmStream {
	ms.teleopMu.RLock()
	tp := ms.teleopPipeline
	ms.teleopMu.RUnlock()
	if tp == nil {
		return nil
	}
	if st := tp.armState(name); st != nil {
		return st.stream
	}
	return nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTeleopStartMoveStop(t *testing.T) {
	ms, fake := oneArmTeleopTest(t)
	pose, err := teleopStart(t, ms, teleopTestComponent)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, armStream(ms, teleopTestArm), test.ShouldNotBeNil)

	seq := 0
	waitFor(t, "a target to reach the stream", func() bool {
		seq++
		teleopMove(t, ms, teleopTestComponent, pose, float64(seq%20))
		return fake.check(func() bool { return fake.targets[teleopTestArm] > 0 })
	})
	fake.mu.Lock()
	test.That(t, fake.runs, test.ShouldResemble, []string{teleopTestArm})
	test.That(t, fake.chases[0].VelMax[0], test.ShouldAlmostEqual, utils.DegToRad(teleopTestMaxVel))
	fake.mu.Unlock()

	teleopStop(t, ms, "")
	test.That(t, fake.check(func() bool { return fake.closed[teleopTestArm] == 1 }), test.ShouldBeTrue)
	test.That(t, teleopStatus(t, ms)["running"], test.ShouldBeFalse)
}

func TestTeleopStartFailsWithoutLimits(t *testing.T) {
	ms, fake := oneArmTeleopTest(t)
	ms.mu.Lock()
	ms.conf.TeleopStream = TeleopStreamConfig{}
	ms.mu.Unlock()
	_, err := teleopStart(t, ms, teleopTestComponent)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "publishes no joint velocity")
	test.That(t, ms.teleopPipeline, test.ShouldBeNil)
	test.That(t, fake.runs, test.ShouldBeEmpty)
}

func TestTeleopStreamJointLimits(t *testing.T) {
	vel, acc := utils.DegToRad(180), utils.DegToRad(1000)
	published := []referenceframe.Limit{{Min: -3, Max: 3, MaxVelocity: &vel, MaxAcceleration: &acc}}
	for _, tc := range []struct {
		conf             TeleopStreamConfig
		limits           []referenceframe.Limit
		wantVel, wantAcc float64
		wantErr          bool
	}{
		{TeleopStreamConfig{}, published, 180 * teleopStreamLimitMargin, 1000 * teleopStreamLimitMargin, false},
		{TeleopStreamConfig{MaxVelDegsPerSec: 100, MaxAccDegsPerSec2: 5000}, published, 100, 1000 * teleopStreamLimitMargin, false},
		{TeleopStreamConfig{MaxVelDegsPerSec: 50, MaxAccDegsPerSec2: 200}, []referenceframe.Limit{{Min: -3, Max: 3}}, 50, 200, false},
		{TeleopStreamConfig{MaxVelDegsPerSec: 50}, []referenceframe.Limit{{Min: -3, Max: 3}}, 0, 0, true},
	} {
		v, a, err := tc.conf.jointLimits(tc.limits)
		if tc.wantErr {
			test.That(t, err, test.ShouldBeError, errTeleopNoStreamLimits)
			continue
		}
		test.That(t, err, test.ShouldBeNil)
		test.That(t, utils.RadToDeg(v[0]), test.ShouldAlmostEqual, tc.wantVel, 1e-6)
		test.That(t, utils.RadToDeg(a[0]), test.ShouldAlmostEqual, tc.wantAcc, 1e-6)
	}
}

func TestTeleopTwoArms(t *testing.T) {
	ms, fake := twoArmTeleopTest(t)
	leftPose, err := teleopStart(t, ms, teleopTestLeftArm)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, armStream(ms, teleopTestRightArm), test.ShouldBeNil)

	_, err = teleopStart(t, ms, teleopTestRightArm)
	test.That(t, err, test.ShouldBeNil)
	leftStream := armStream(ms, teleopTestLeftArm)
	test.That(t, armStream(ms, teleopTestRightArm), test.ShouldNotBeNil)

	teleopStop(t, ms, teleopTestRightArm)
	test.That(t, armStream(ms, teleopTestRightArm), test.ShouldBeNil)
	waitFor(t, "the right stream to close", func() bool { return fake.check(func() bool { return fake.closed[teleopTestRightArm] == 1 }) })
	fake.mu.Lock()
	before := fake.targets[teleopTestLeftArm]
	fake.mu.Unlock()
	seq := 0
	waitFor(t, "the left arm to keep receiving targets", func() bool {
		seq++
		teleopMove(t, ms, teleopTestLeftArm, leftPose, float64(seq%20))
		return fake.check(func() bool { return fake.targets[teleopTestLeftArm] > before })
	})
	test.That(t, armStream(ms, teleopTestLeftArm), test.ShouldEqual, leftStream)

	rightArm := ms.components[teleopTestRightArm].(arm.Arm)
	joints, err := rightArm.JointPositions(context.Background(), nil)
	test.That(t, err, test.ShouldBeNil)
	_, err = teleopStart(t, ms, teleopTestRightArm)
	test.That(t, err, test.ShouldBeNil)
	waitFor(t, "a new right stream", func() bool { return fake.check(func() bool { return len(fake.runs) == 3 }) })
	fake.mu.Lock()
	test.That(t, fake.runs[2], test.ShouldEqual, teleopTestRightArm)
	test.That(t, fake.seeds[teleopTestRightArm], test.ShouldResemble, joints)
	fake.mu.Unlock()
	test.That(t, armStream(ms, teleopTestLeftArm), test.ShouldEqual, leftStream)
	teleopStop(t, ms, "")
}

func TestTeleopStalePlansSkipChangedArms(t *testing.T) {
	ms, fake := twoArmTeleopTest(t)
	ctx := context.Background()
	fs, err := ms.getFrameSystem(ctx, nil)
	test.That(t, err, test.ShouldBeNil)
	streamCtx, streamCancel := context.WithCancel(ctx)
	tp := &teleopPipeline{
		logger: logging.NewTestLogger(t), cachedFrameSys: fs, streamConf: ms.conf.TeleopStream, runArmStream: fake.run,
		streamCtx: streamCtx, streamCancel: streamCancel, arms: map[string]*teleopArmState{},
		components: map[string]*teleopComponent{}, planningHead: referenceframe.FrameSystemInputs{},
		commandedJoints: map[string][]referenceframe.Input{},
	}
	ms.teleopPipeline = tp
	t.Cleanup(func() { ms.teleopPipeline = nil; tp.closeStreams(ctx) })
	start := func(name string) {
		arms := armsMovingFrame(fs, ms.components, name)
		test.That(t, tp.openArmStreams(ctx, ms.components, arms), test.ShouldBeNil)
		tp.components[name] = &teleopComponent{name: name, arms: arms}
	}
	from := map[string][]referenceframe.Input{}
	for _, name := range []string{teleopTestLeftArm, teleopTestRightArm} {
		from[name], err = ms.components[name].(arm.Arm).JointPositions(ctx, nil)
		test.That(t, err, test.ShouldBeNil)
		start(name)
	}
	plan := func(rightOffset float64) motionplan.Trajectory {
		traj := motionplan.Trajectory{}
		for i := range 3 {
			step := referenceframe.FrameSystemInputs{}
			for name, inputs := range from {
				step[name] = append([]referenceframe.Input(nil), inputs...)
				step[name][0] += 0.01 * float64(i)
			}
			step[teleopTestRightArm][1] += rightOffset
			traj = append(traj, step)
		}
		from[teleopTestLeftArm] = traj[2][teleopTestLeftArm]
		return traj
	}

	for _, tc := range []struct {
		rightOffset    float64
		change         func()
		rightStreaming bool
	}{
		{0, func() { ms.removeTeleopComponent(ctx, teleopTestRightArm) }, false},
		{0.5, func() { start(teleopTestRightArm) }, true},
	} {
		traj := plan(tc.rightOffset)
		tc.change()
		fake.mu.Lock()
		left, right := fake.targets[teleopTestLeftArm], fake.targets[teleopTestRightArm]
		fake.mu.Unlock()
		test.That(t, tp.executeTeleop(ctx, ms, traj), test.ShouldBeNil)
		waitFor(t, "the left arm to get the stale plan", func() bool {
			return fake.check(func() bool { return fake.targets[teleopTestLeftArm] == left+2 })
		})
		test.That(t, fake.check(func() bool { return fake.targets[teleopTestRightArm] == right }), test.ShouldBeTrue)
		test.That(t, armStream(ms, teleopTestRightArm) != nil, test.ShouldEqual, tc.rightStreaming)
	}
	test.That(t, fake.check(func() bool { return len(fake.runs) == 3 }), test.ShouldBeTrue)
}

func TestTeleopDeadStreamReplacedOnStart(t *testing.T) {
	ms, fake := oneArmTeleopTest(t)
	fake.failErr = errors.New("arm faulted")
	pose, err := teleopStart(t, ms, teleopTestComponent)
	test.That(t, err, test.ShouldBeNil)
	seq := 0
	waitFor(t, "the stream to die", func() bool {
		seq++
		teleopMove(t, ms, teleopTestComponent, pose, float64(seq%20))
		return armStream(ms, teleopTestArm).isDone()
	})

	fake.mu.Lock()
	fake.failErr = nil
	fake.mu.Unlock()
	_, err = teleopStart(t, ms, teleopTestComponent)
	test.That(t, err, test.ShouldBeNil)
	waitFor(t, "the new stream to receive targets", func() bool {
		seq++
		teleopMove(t, ms, teleopTestComponent, pose, float64(seq%20))
		return fake.check(func() bool { return fake.targets[teleopTestArm] > 1 })
	})
	test.That(t, armStream(ms, teleopTestArm).isDone(), test.ShouldBeFalse)
	test.That(t, fake.check(func() bool { return len(fake.runs) == 2 }), test.ShouldBeTrue)
	teleopStop(t, ms, "")
}

func TestTeleopConfigValidate(t *testing.T) {
	for _, bad := range []TeleopStreamConfig{{ChaseGainPerSec: -1}, {MaxVelDegsPerSec: -1}, {MaxAccDegsPerSec2: -1}} {
		_, _, err := (&Config{TeleopStream: bad}).Validate("")
		test.That(t, err, test.ShouldNotBeNil)
	}
	_, _, err := (&Config{TeleopStream: TeleopStreamConfig{MaxVelDegsPerSec: 120, MaxAccDegsPerSec2: 500, ChaseGainPerSec: 20}}).Validate("")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, TeleopStreamConfig{ChaseGainPerSec: 60}.chase().GainPerSec, test.ShouldEqual, teleop.MaxGainPerSec)
}
