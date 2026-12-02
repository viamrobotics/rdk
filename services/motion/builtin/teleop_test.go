package builtin

import (
	"context"
	"sync"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
)

func TestExecuteTeleopOnlyCommandsPipelineComponents(t *testing.T) {
	var mu sync.Mutex
	sent := map[string][][]referenceframe.Input{}
	newArm := func(name string) *inject.Arm {
		a := inject.NewArm(name)
		a.MoveThroughJointPositionsFunc = func(
			ctx context.Context, positions [][]referenceframe.Input, options *arm.MoveOptions, extra map[string]interface{},
		) error {
			mu.Lock()
			defer mu.Unlock()
			sent[name] = append(sent[name], positions...)
			return nil
		}
		return a
	}

	ms := &builtIn{
		components: map[string]resource.Resource{
			"leader":   newArm("leader"),
			"follower": newArm("follower"),
		},
		logger: logging.NewTestLogger(t),
	}
	// Only the follower is teleop'd; the leader is in the frame system as planning context.
	tp := &teleopPipeline{
		logger:         logging.NewTestLogger(t),
		components:     map[string]*teleopComponent{"follower": {name: "follower"}},
		smoothedJoints: map[string][]referenceframe.Input{},
	}

	leaderSnapshot := []referenceframe.Input{0.1, 0.2}
	traj := motionplan.Trajectory{
		{"leader": leaderSnapshot, "follower": {0, 0}},
		{"leader": leaderSnapshot, "follower": {0.5, 0.5}},
		{"leader": leaderSnapshot, "follower": {1, 1}},
	}
	test.That(t, tp.executeTeleop(context.Background(), ms, traj), test.ShouldBeNil)

	test.That(t, sent["leader"], test.ShouldBeEmpty)
	test.That(t, len(sent["follower"]), test.ShouldEqual, 2)
}
