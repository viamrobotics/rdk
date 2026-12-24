package builtin

import (
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	"github.com/pkg/errors"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"
	testutils "go.viam.com/utils/testutils"

	"go.viam.com/rdk/components/arm"
	fakearm "go.viam.com/rdk/components/arm/fake"
	_ "go.viam.com/rdk/components/register"
	"go.viam.com/rdk/config"
	viamgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/armplanning"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/framesystem"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/spatialmath"
)

func setupMotionServiceFromConfig(t *testing.T, configFilename string) (motion.Service, func()) {
	t.Helper()
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	cfg, err := config.Read(ctx, configFilename, logger, nil)
	test.That(t, err, test.ShouldBeNil)
	myRobot, err := robotimpl.New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	svc, err := motion.FromProvider(myRobot, "builtin")
	test.That(t, err, test.ShouldBeNil)
	return svc, func() {
		myRobot.Close(context.Background())
	}
}

// dialMotionClient serves ms over gRPC and returns a motion client connected to it.
func dialMotionClient(t *testing.T, ms motion.Service) motion.Service {
	t.Helper()
	logger := logging.NewTestLogger(t)
	//nolint: noctx
	listener, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)
	rpcServer, err := rpc.NewServer(logger, rpc.WithUnauthenticated())
	test.That(t, err, test.ShouldBeNil)
	coll, err := resource.NewAPIResourceCollection(motion.API, map[resource.Name]motion.Service{ms.Name(): ms})
	test.That(t, err, test.ShouldBeNil)
	resourceAPI, ok, err := resource.LookupAPIRegistration[motion.Service](motion.API)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, resourceAPI.RegisterRPCService(context.Background(), rpcServer, coll, logger), test.ShouldBeNil)
	go rpcServer.Serve(listener)
	t.Cleanup(func() { test.That(t, rpcServer.Stop(), test.ShouldBeNil) })

	conn, err := viamgrpc.Dial(context.Background(), listener.Addr().String(), logger)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, conn.Close(), test.ShouldBeNil) })
	client, err := motion.NewClientFromConn(context.Background(), conn, "", ms.Name(), logger)
	test.That(t, err, test.ShouldBeNil)
	return client
}

func TestMoveFailures(t *testing.T) {
	var err error
	ms, teardown := setupMotionServiceFromConfig(t, "../data/arm_gantry.json")
	defer teardown()
	ctx := context.Background()
	t.Run("fail on not finding gripper", func(t *testing.T) {
		grabPose := referenceframe.NewPoseInFrame("fakeGripper", spatialmath.NewPoseFromPoint(r3.Vector{X: 10.0, Y: 10.0, Z: 10.0}))
		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "fake", Destination: grabPose})
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("fail on nil destination", func(t *testing.T) {
		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "arm1"})
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("fail on disconnected supplemental frames in world state", func(t *testing.T) {
		testPose := spatialmath.NewPose(
			r3.Vector{X: 1., Y: 2., Z: 3.},
			&spatialmath.R4AA{Theta: math.Pi / 2, RX: 0., RY: 1., RZ: 0.},
		)
		transforms := []*referenceframe.LinkInFrame{
			referenceframe.NewLinkInFrame("noParent", testPose, "frame2", nil),
		}
		worldState, err := referenceframe.NewWorldState(nil, transforms)
		test.That(t, err, test.ShouldBeNil)
		poseInFrame := referenceframe.NewPoseInFrame("frame2", spatialmath.NewZeroPose())
		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "arm1", Destination: poseInFrame, WorldState: worldState})
		test.That(t, err, test.ShouldBeError,
			errors.New("Cannot construct frame system. Some parts are not linked to the world frame. Parts: [frame2]"))
	})
}

func TestArmMove(t *testing.T) {
	var err error
	ctx := context.Background()

	t.Run("succeeds when all frame info in config", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()
		grabPose := referenceframe.NewPoseInFrame("c", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -30, Z: -50}))
		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "pieceGripper", Destination: grabPose})
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("succeeds when mobile component can be solved for destinations in own frame", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()
		grabPose := referenceframe.NewPoseInFrame("pieceArm", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -30, Z: -50}))
		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "pieceArm", Destination: grabPose})
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("succeeds when immobile component can be solved for destinations in own frame", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()
		grabPose := referenceframe.NewPoseInFrame("pieceGripper", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -30, Z: -50}))
		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "pieceGripper", Destination: grabPose})
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("succeeds with supplemental info in world state", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()
		testPose := spatialmath.NewPose(
			r3.Vector{X: 1., Y: 2., Z: 3.},
			&spatialmath.R4AA{Theta: math.Pi / 2, RX: 0., RY: 1., RZ: 0.},
		)

		transforms := []*referenceframe.LinkInFrame{
			referenceframe.NewLinkInFrame(referenceframe.World, testPose, "testFrame2", nil),
			referenceframe.NewLinkInFrame("pieceArm", testPose, "testFrame", nil),
		}

		worldState, err := referenceframe.NewWorldState(nil, transforms)
		test.That(t, err, test.ShouldBeNil)
		grabPose := referenceframe.NewPoseInFrame("testFrame2", spatialmath.NewPoseFromPoint(r3.Vector{X: -20, Y: -130, Z: -40}))
		moveReq := motion.MoveReq{ComponentName: "pieceGripper", Destination: grabPose, WorldState: worldState}
		_, err = ms.Move(context.Background(), moveReq)
		test.That(t, err, test.ShouldBeNil)
	})
}

func TestArmMoveWithObstacles(t *testing.T) {
	t.Run("check a movement that should not succeed due to obstacles", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()
		testPose1 := spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: 0, Z: 370})
		testPose2 := spatialmath.NewPoseFromPoint(r3.Vector{X: 300, Y: 300, Z: -3500})
		_ = testPose2
		grabPose := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}))
		obsMsgs := []*commonpb.GeometriesInFrame{
			{
				ReferenceFrame: "world",
				Geometries: []*commonpb.Geometry{
					{
						Center: spatialmath.PoseToProtobuf(testPose2),
						GeometryType: &commonpb.Geometry_Box{
							Box: &commonpb.RectangularPrism{DimsMm: &commonpb.Vector3{
								X: 20,
								Y: 40,
								Z: 40,
							}},
						},
					},
				},
			},
			{
				ReferenceFrame: "world",
				Geometries: []*commonpb.Geometry{
					{
						Center: spatialmath.PoseToProtobuf(testPose1),
						GeometryType: &commonpb.Geometry_Box{
							Box: &commonpb.RectangularPrism{DimsMm: &commonpb.Vector3{
								X: 2000,
								Y: 2000,
								Z: 20,
							}},
						},
					},
				},
			},
		}
		worldState, err := referenceframe.WorldStateFromProtobuf(&commonpb.WorldState{Obstacles: obsMsgs})
		test.That(t, err, test.ShouldBeNil)
		_, err = ms.Move(
			context.Background(),
			motion.MoveReq{ComponentName: "pieceArm", Destination: grabPose, WorldState: worldState},
		)
		// This fails due to a large obstacle being in the way
		test.That(t, err, test.ShouldNotBeNil)
	})
}

func TestMultiplePieces(t *testing.T) {
	var err error
	ms, teardown := setupMotionServiceFromConfig(t, "../data/fake_tomato.json")
	defer teardown()
	grabPose := referenceframe.NewPoseInFrame("c", spatialmath.NewPoseFromPoint(r3.Vector{X: -0, Y: -30, Z: -50}))
	_, err = ms.Move(context.Background(), motion.MoveReq{ComponentName: "gr", Destination: grabPose})
	test.That(t, err, test.ShouldBeNil)
}

func TestGetPose(t *testing.T) {
	var err error
	ms, teardown := setupMotionServiceFromConfig(t, "../data/arm_gantry.json")
	defer teardown()

	pose, err := ms.GetPose(context.Background(), "gantry1", "", nil, map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Parent(), test.ShouldEqual, referenceframe.World)
	test.That(t, pose.Pose().Point().X, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Y, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Z, test.ShouldAlmostEqual, 0)

	pose, err = ms.GetPose(context.Background(), "arm1", "", nil, map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Parent(), test.ShouldEqual, referenceframe.World)
	test.That(t, pose.Pose().Point().X, test.ShouldAlmostEqual, 500)
	test.That(t, pose.Pose().Point().Y, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Z, test.ShouldAlmostEqual, 300)

	pose, err = ms.GetPose(context.Background(), "arm1", "gantry1", nil, map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Parent(), test.ShouldEqual, "gantry1")
	test.That(t, pose.Pose().Point().X, test.ShouldAlmostEqual, 500)
	test.That(t, pose.Pose().Point().Y, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Z, test.ShouldAlmostEqual, 300)

	pose, err = ms.GetPose(context.Background(), "gantry1", "gantry1", nil, map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Parent(), test.ShouldEqual, "gantry1")
	test.That(t, pose.Pose().Point().X, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Y, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Z, test.ShouldAlmostEqual, 0)

	pose, err = ms.GetPose(context.Background(), "arm1", "arm1", nil, map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Parent(), test.ShouldEqual, "arm1")
	test.That(t, pose.Pose().Point().X, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Y, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Z, test.ShouldAlmostEqual, 0)

	testPose := spatialmath.NewPoseFromOrientation(&spatialmath.R4AA{Theta: math.Pi / 2, RX: 0., RY: 1., RZ: 0.})
	transforms := []*referenceframe.LinkInFrame{
		referenceframe.NewLinkInFrame(referenceframe.World, testPose, "testFrame", nil),
		referenceframe.NewLinkInFrame("testFrame", testPose, "testFrame2", nil),
	}

	pose, err = ms.GetPose(context.Background(), "arm1", "testFrame2", transforms, map[string]interface{}{})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, pose.Pose().Point().X, test.ShouldAlmostEqual, -500)
	test.That(t, pose.Pose().Point().Y, test.ShouldAlmostEqual, 0)
	test.That(t, pose.Pose().Point().Z, test.ShouldAlmostEqual, -300)
	test.That(t, pose.Pose().Orientation().AxisAngles().RX, test.ShouldEqual, 0)
	test.That(t, pose.Pose().Orientation().AxisAngles().RY, test.ShouldEqual, -1)
	test.That(t, pose.Pose().Orientation().AxisAngles().RZ, test.ShouldEqual, 0)
	test.That(t, pose.Pose().Orientation().AxisAngles().Theta, test.ShouldAlmostEqual, math.Pi)

	transforms = []*referenceframe.LinkInFrame{
		referenceframe.NewLinkInFrame("noParent", testPose, "testFrame", nil),
	}
	pose, err = ms.GetPose(context.Background(), "arm1", "testFrame", transforms, map[string]interface{}{})
	test.That(t, err, test.ShouldBeError,
		errors.New("Cannot construct frame system. Some parts are not linked to the world frame. Parts: [testFrame]"))
	test.That(t, pose, test.ShouldBeNil)
}

func TestDoCommand(t *testing.T) {
	ctx := context.Background()
	box, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{1000, 1000, 1000}), r3.Vector{1, 1, 1}, "box")
	test.That(t, err, test.ShouldBeNil)
	geometries := []*referenceframe.GeometriesInFrame{referenceframe.NewGeometriesInFrame("world", []spatialmath.Geometry{box})}
	worldState, err := referenceframe.NewWorldState(geometries, nil)
	test.That(t, err, test.ShouldBeNil)
	moveReq := motion.MoveReq{
		ComponentName: "pieceGripper",
		WorldState:    worldState,
		Destination:   referenceframe.NewPoseInFrame("c", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -30, Z: -50})),
		Extra:         nil,
	}

	// need to simulate what happens when the DoCommand message is serialized/deserialized into proto
	doOverWire := func(ms motion.Service, cmd map[string]interface{}) (map[string]interface{}, error) {
		command, err := protoutils.StructToStructPb(cmd)
		test.That(t, err, test.ShouldBeNil)
		resp, err := ms.DoCommand(ctx, command.AsMap())
		if err != nil {
			return map[string]interface{}{}, err
		}
		respProto, err := protoutils.StructToStructPb(resp)
		test.That(t, err, test.ShouldBeNil)
		return respProto.AsMap(), nil
	}

	testDoPlan := func(moveReq motion.MoveReq) (motionplan.Trajectory, error) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()

		resp, err := dialMotionClient(t, ms).DoCommand(ctx, map[string]interface{}{motion.DoPlan: moveReq})
		if err != nil {
			return nil, err
		}
		test.That(t, resp, test.ShouldNotContainKey, motion.DoPlanPartialWaypoint)
		trajectory, ok := resp[motion.DoPlan].(motionplan.Trajectory)
		test.That(t, ok, test.ShouldBeTrue)
		return trajectory, nil
	}

	t.Run("DoPlan in-process", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()
		resp, err := ms.DoCommand(ctx, map[string]interface{}{motion.DoPlan: moveReq})
		test.That(t, err, test.ShouldBeNil)
		trajectory, ok := resp[motion.DoPlan].(motionplan.Trajectory)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, len(trajectory), test.ShouldEqual, 2)
	})

	t.Run("DoPlan partial", func(t *testing.T) {
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()

		reachable := armplanning.NewPlanState(referenceframe.FrameSystemPoses{
			"pieceGripper": referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -180, Z: 30})),
		}, nil)
		partialReq := motion.MoveReq{
			ComponentName: "pieceGripper",
			Destination:   referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: 50000})),
			Extra: map[string]interface{}{
				"waypoints":           []interface{}{reachable.Serialize()},
				"return_partial_plan": true,
				"timeout":             5.0,
			},
		}
		resp, err := dialMotionClient(t, ms).DoCommand(ctx, map[string]interface{}{motion.DoPlan: partialReq})
		test.That(t, err, test.ShouldBeNil)
		trajectory, ok := resp[motion.DoPlan].(motionplan.Trajectory)
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, len(trajectory), test.ShouldBeGreaterThan, 0)
		test.That(t, resp[motion.DoPlanPartialWaypoint], test.ShouldEqual, 1)
	})

	t.Run("DoPlan", func(t *testing.T) {
		trajectory, err := testDoPlan(moveReq)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(trajectory), test.ShouldEqual, 2)
	})

	t.Run("DoExectute", func(t *testing.T) {
		logger := logging.NewTestLogger(t)
		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()

		plan, _, err := ms.(*builtIn).plan(ctx, moveReq, logger)
		test.That(t, err, test.ShouldBeNil)

		// format the command to sent DoCommand
		cmd := map[string]interface{}{DoExecute: plan.Trajectory()}

		// simulate going over the wire
		respMap, err := doOverWire(ms, cmd)
		test.That(t, err, test.ShouldBeNil)
		resp, ok := respMap[DoExecute]
		test.That(t, ok, test.ShouldBeTrue)

		// the client will need to decode the response still
		test.That(t, resp, test.ShouldBeTrue)
	})
	t.Run("DoExecuteCheckStart", func(t *testing.T) {
		// generate a separate trajectory plan first. that way this state will not be affected by future executions
		trajectory, err := testDoPlan(moveReq)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(trajectory), test.ShouldEqual, 2)

		ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
		defer teardown()

		// format the command to sent DoCommand
		cmd := map[string]interface{}{DoExecute: trajectory, DoExecuteCheckStart: "not a float"}

		// simulate going over the wire
		respMap, err := doOverWire(ms, cmd)
		test.That(t, err, test.ShouldBeNil)
		resp, ok := respMap[DoExecute]
		test.That(t, ok, test.ShouldBeTrue)

		// the client will need to decode the response still
		test.That(t, resp, test.ShouldBeTrue)
		test.That(t, respMap[DoExecuteCheckStart], test.ShouldEqual, "resource at starting location")

		start := trajectory[0]["pieceArm"]
		end := trajectory[len(trajectory)-1]["pieceArm"]
		// do it again
		respMap, err = doOverWire(ms, cmd)
		test.That(t, err, test.ShouldBeError,
			fmt.Errorf("component %v is not within %v of the current position. Expected inputs %v current inputs %v",
				"pieceArm", defaultExecuteEpsilon, start, end))
		test.That(t, respMap, test.ShouldBeEmpty)
	})
}

func TestMultiWaypointPlanning(t *testing.T) {
	ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
	defer teardown()
	ctx := context.Background()

	// Helper function to extract plan from Move call using DoCommand
	getPlanFromMove := func(t *testing.T, req motion.MoveReq) motionplan.Trajectory {
		t.Helper()
		resp, err := ms.DoCommand(ctx, map[string]interface{}{motion.DoPlan: req})
		test.That(t, err, test.ShouldBeNil)
		plan, ok := resp[motion.DoPlan].(motionplan.Trajectory)
		test.That(t, ok, test.ShouldBeTrue)
		return plan
	}

	t.Run("plan through multiple pose waypoints", func(t *testing.T) {
		// Define waypoints as poses relative to world frame
		waypoint1 := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -180, Z: 30}))
		waypoint2 := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -190, Z: 30}))
		finalPose := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -200, Z: 30}))

		wp1State := armplanning.NewPlanState(referenceframe.FrameSystemPoses{"pieceGripper": waypoint1}, nil)
		wp2State := armplanning.NewPlanState(referenceframe.FrameSystemPoses{"pieceGripper": waypoint2}, nil)

		moveReq := motion.MoveReq{
			ComponentName: "pieceGripper",
			Destination:   finalPose,
			Extra: map[string]interface{}{
				"waypoints":   []interface{}{wp1State.Serialize(), wp2State.Serialize()},
				"smooth_iter": 5,
			},
		}

		plan := getPlanFromMove(t, moveReq)
		test.That(t, len(plan), test.ShouldBeGreaterThan, 0)

		// Verify start configuration matches current robot state
		fsInputs, err := ms.(*builtIn).fsService.CurrentInputs(ctx)
		test.That(t, err, test.ShouldBeNil)

		// Trajectories only carry frames with degrees of freedom.
		movableInputs := referenceframe.FrameSystemInputs{}
		for frameName, inputs := range fsInputs {
			if len(inputs) > 0 {
				movableInputs[frameName] = inputs
			}
		}
		test.That(t, plan[0], test.ShouldResemble, movableInputs)

		// Verify final pose
		frameSys, err := framesystem.NewFromService(ctx, ms.(*builtIn).fsService, nil)
		test.That(t, err, test.ShouldBeNil)

		finalConfig := plan[len(plan)-1]
		finalPoseInWorld, err := frameSys.Transform(finalConfig.ToLinearInputs(),
			referenceframe.NewPoseInFrame("pieceGripper", spatialmath.NewZeroPose()),
			"world")
		test.That(t, err, test.ShouldBeNil)
		plannedPose := finalPoseInWorld.(*referenceframe.PoseInFrame).Pose()
		test.That(t, spatialmath.PoseAlmostEqualEps(plannedPose, finalPose.Pose(), .01), test.ShouldBeTrue)
	})

	t.Run("plan through mixed pose and configuration waypoints", func(t *testing.T) {
		// Define specific arm configuration for first waypoint
		armConfig := []float64{0.2, 0.3, 0.4, 0.5, 0.6, 0.7}
		wp1State := armplanning.NewPlanState(nil, referenceframe.FrameSystemInputs{
			"pieceArm": armConfig,
		})

		// Define pose for second waypoint
		intermediatePose := spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -190, Z: 30})
		wp2State := armplanning.NewPlanState(
			referenceframe.FrameSystemPoses{"pieceGripper": referenceframe.NewPoseInFrame("world", intermediatePose)},
			nil,
		)

		finalPose := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -180, Z: 34}))

		moveReq := motion.MoveReq{
			ComponentName: "pieceGripper",
			Destination:   finalPose,
			Extra: map[string]interface{}{
				"waypoints":   []interface{}{wp1State.Serialize(), wp2State.Serialize()},
				"smooth_iter": 5,
			},
		}

		plan := getPlanFromMove(t, moveReq)
		test.That(t, len(plan), test.ShouldBeGreaterThan, 0)

		// Find configuration closest to first waypoint
		foundMatchingConfig := false
		for _, config := range plan {
			if armInputs, ok := config["pieceArm"]; ok {
				// Check if this configuration matches our waypoint within some epsilon
				matches := true
				for i, val := range armInputs {
					if math.Abs(val-armConfig[i]) > 1e-3 {
						matches = false
						break
					}
				}
				if matches {
					foundMatchingConfig = true
					break
				}
			}
		}
		test.That(t, foundMatchingConfig, test.ShouldBeTrue)

		// Verify final pose
		frameSys, err := framesystem.NewFromService(ctx, ms.(*builtIn).fsService, nil)
		test.That(t, err, test.ShouldBeNil)

		finalConfig := plan[len(plan)-1]
		finalPoseInWorld, err := frameSys.Transform(finalConfig.ToLinearInputs(),
			referenceframe.NewPoseInFrame("pieceGripper", spatialmath.NewZeroPose()),
			"world")
		test.That(t, err, test.ShouldBeNil)
		plannedPose := finalPoseInWorld.(*referenceframe.PoseInFrame).Pose()
		test.That(t, spatialmath.PoseAlmostEqualEps(plannedPose, finalPose.Pose(), .01), test.ShouldBeTrue)
	})

	t.Run("plan with custom start state", func(t *testing.T) {
		startConfig := []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6}
		startState := armplanning.NewPlanState(nil, referenceframe.FrameSystemInputs{
			"pieceArm": startConfig,
		})

		finalPose := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: -800, Y: -180, Z: 34}))

		moveReq := motion.MoveReq{
			ComponentName: "pieceGripper",
			Destination:   finalPose,
			Extra: map[string]interface{}{
				"start_state": startState.Serialize(),
				"smooth_iter": 5,
			},
		}

		plan := getPlanFromMove(t, moveReq)
		test.That(t, len(plan), test.ShouldBeGreaterThan, 0)

		// Verify start configuration matches specified start state
		startArmConfig := plan[0]["pieceArm"]
		test.That(t, startArmConfig, test.ShouldResemble, startConfig)

		// Verify final pose
		frameSys, err := framesystem.NewFromService(ctx, ms.(*builtIn).fsService, nil)
		test.That(t, err, test.ShouldBeNil)

		finalConfig := plan[len(plan)-1]
		finalPoseInWorld, err := frameSys.Transform(finalConfig.ToLinearInputs(),
			referenceframe.NewPoseInFrame("pieceGripper", spatialmath.NewZeroPose()),
			"world")
		test.That(t, err, test.ShouldBeNil)
		plannedPose := finalPoseInWorld.(*referenceframe.PoseInFrame).Pose()
		test.That(t, spatialmath.PoseAlmostEqualEps(plannedPose, finalPose.Pose(), .01), test.ShouldBeTrue)
	})

	t.Run("plan with explicit goal state configuration", func(t *testing.T) {
		goalConfig := []float64{0.7, 0.6, 0.5, 0.4, 0.3, 0.2}

		goalState := armplanning.NewPlanState(nil, referenceframe.FrameSystemInputs{"pieceArm": goalConfig})

		moveReq := motion.MoveReq{
			ComponentName: "pieceGripper",
			Extra: map[string]interface{}{
				"goal_state":  goalState.Serialize(),
				"smooth_iter": 5,
			},
		}

		plan := getPlanFromMove(t, moveReq)
		test.That(t, len(plan), test.ShouldBeGreaterThan, 0)

		// Verify final configuration matches goal state
		finalArmConfig := plan[len(plan)-1]["pieceArm"]
		test.That(t, finalArmConfig, test.ShouldResemble, goalConfig)
	})
}

func TestConfigureJointLimits(t *testing.T) {
	ctx := context.Background()

	ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
	defer teardown()

	svc := ms.(*builtIn)

	fs, err := svc.getFrameSystem(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	f := fs.Frame("pieceArm")
	test.That(t, f.DoF()[0].Min, test.ShouldAlmostEqual, -2*math.Pi)
	test.That(t, f.DoF()[1].Min, test.ShouldAlmostEqual, -2*math.Pi)

	svc.conf.InputRangeOverride = map[string]map[string]referenceframe.Limit{
		"pieceArm": {"0": referenceframe.Limit{Min: 0, Max: 1}},
	}

	fs, err = svc.getFrameSystem(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	f = fs.Frame("pieceArm")
	test.That(t, f.DoF()[0].Min, test.ShouldAlmostEqual, 0)

	svc.conf.InputRangeOverride = map[string]map[string]referenceframe.Limit{}

	fs, err = svc.getFrameSystem(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	f = fs.Frame("pieceArm")
	test.That(t, f.DoF()[0].Min, test.ShouldAlmostEqual, -2*math.Pi)

	svc.conf.InputRangeOverride = map[string]map[string]referenceframe.Limit{
		"pieceArm": {"shoulder_lift_joint": referenceframe.Limit{Min: 0, Max: 1}},
	}

	fs, err = svc.getFrameSystem(ctx, nil)
	test.That(t, err, test.ShouldBeNil)

	f = fs.Frame("pieceArm")
	test.That(t, f.DoF()[1].Min, test.ShouldAlmostEqual, 0)
}

func TestWritePlanRequest(t *testing.T) {
	logger := logging.NewTestLogger(t)

	// Go's testing will clean this up on test exit.
	planDir := t.TempDir()
	msConfig := Config{
		PlanFilePath: planDir,
		// For simplicity, we'll only exercise the `PlanDirectoryIncludeTraceID` is true case. But
		// we'll exercise it with both a non-existent TraceID as well as a valid one.
		PlanDirectoryIncludeTraceID: true,
	}

	// Assert no files exist in the configured `PlanFilePath`.
	planDirEntries, err := os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 0)

	// Create a builtin motion service to assert on its `writePlanRequest` functionality.
	msBuiltinI, err := NewBuiltIn(t.Context(), nil, resource.Config{
		Name:                "builtin",
		API:                 motion.API,
		Model:               resource.DefaultServiceModel,
		ConvertedAttributes: &msConfig,
	}, logger)
	test.That(t, err, test.ShouldBeNil)
	msBuiltin := msBuiltinI.(*builtIn)

	// First case: full plan, no TraceID → under tag=motion-plan only.
	err = msBuiltin.writePlanRequest(
		&armplanning.PlanRequest{},
		&motionplan.SimplePlan{},
		&armplanning.PlanMeta{},
		// start time of plan request -- encoded as a "time spent" string in the filename.
		time.Now(),
		// No traceID here.
		"",
		// No planTag here.
		"",
		nil,
	)
	test.That(t, err, test.ShouldBeNil)

	planDirEntries, err = os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	test.That(t, planDirEntries[0].IsDir(), test.ShouldBeTrue)
	test.That(t, planDirEntries[0].Name(), test.ShouldEqual, "tag=motion-plan")

	typeTagDir := filepath.Join(planDir, planDirEntries[0].Name())
	planDirEntries, err = os.ReadDir(typeTagDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	test.That(t, planDirEntries[0].IsDir(), test.ShouldBeFalse)
	test.That(t, filepath.Ext(planDirEntries[0].Name()), test.ShouldEqual, ".json")

	// For test simplicity, remove so later cases assume an empty PlanFilePath.
	test.That(t, os.RemoveAll(typeTagDir), test.ShouldBeNil)
	planDirEntries, err = os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 0)

	// Second case: full plan with TraceID → tag=motion-plan/tag=<traceID>/.
	err = msBuiltin.writePlanRequest(
		// The contents of the plan request file are not interesting to this test. So long as the
		// plan request and plan are non-nil, we ought to get a file placed in the right location.
		&armplanning.PlanRequest{},
		&motionplan.SimplePlan{},
		&armplanning.PlanMeta{},
		// start time of plan request -- encoded as a "time spent" string in the filename.
		time.Now(),
		// An explicit trace ID.
		"1234-abc-56-no-78",
		// No planTag here.
		"",
		nil,
	)
	test.That(t, err, test.ShouldBeNil)

	planDirEntries, err = os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	typeTagDirEntry := planDirEntries[0]
	test.That(t, typeTagDirEntry.IsDir(), test.ShouldBeTrue)
	test.That(t, typeTagDirEntry.Name(), test.ShouldEqual, "tag=motion-plan")

	typeTagDir = filepath.Join(planDir, typeTagDirEntry.Name())
	planDirEntries, err = os.ReadDir(typeTagDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	traceIDDirEntry := planDirEntries[0]
	test.That(t, traceIDDirEntry.IsDir(), test.ShouldBeTrue)
	test.That(t, traceIDDirEntry.Name(), test.ShouldEqual, "tag=1234-abc-56-no-78")

	traceIDDir := filepath.Join(typeTagDir, traceIDDirEntry.Name())
	planDirEntries, err = os.ReadDir(traceIDDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	planFile := planDirEntries[0]
	test.That(t, planFile.IsDir(), test.ShouldBeFalse)
	test.That(t, filepath.Ext(planFile.Name()), test.ShouldEqual, ".json")
	test.That(t, planFile.Name(), test.ShouldNotContainSubstring, "cbirrt")

	test.That(t, os.RemoveAll(typeTagDir), test.ShouldBeNil)

	// Third case: full plan with custom plan tag in the filename (still under tag=motion-plan).
	err = msBuiltin.writePlanRequest(
		&armplanning.PlanRequest{},
		&motionplan.SimplePlan{},
		&armplanning.PlanMeta{GoalsCBIRRTSolved: 4},
		time.Now(),
		"",
		"custom-test-tag", // Custom plan tag
		nil,
	)
	test.That(t, err, test.ShouldBeNil)

	planDirEntries, err = os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	test.That(t, planDirEntries[0].IsDir(), test.ShouldBeTrue)
	test.That(t, planDirEntries[0].Name(), test.ShouldEqual, "tag=motion-plan")

	typeTagDir = filepath.Join(planDir, planDirEntries[0].Name())
	planDirEntries, err = os.ReadDir(typeTagDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	planFile = planDirEntries[0]
	test.That(t, planFile.IsDir(), test.ShouldBeFalse)
	test.That(t, filepath.Ext(planFile.Name()), test.ShouldEqual, ".json")
	test.That(t, planFile.Name(), test.ShouldContainSubstring, "custom-test-tag")
	test.That(t, planFile.Name(), test.ShouldContainSubstring, "cbirrt")

	test.That(t, os.RemoveAll(typeTagDir), test.ShouldBeNil)

	// Fourth case: request-only error dump (plan == nil) → tag=motion-plan-err/tag=<traceID>/.
	err = msBuiltin.writePlanRequest(
		&armplanning.PlanRequest{},
		nil,
		&armplanning.PlanMeta{},
		time.Now(),
		"1234-abc-56-no-78",
		"",
		errors.New("planning failed"),
	)
	test.That(t, err, test.ShouldBeNil)

	planDirEntries, err = os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	test.That(t, planDirEntries[0].IsDir(), test.ShouldBeTrue)
	test.That(t, planDirEntries[0].Name(), test.ShouldEqual, "tag=motion-plan-err")

	typeTagDir = filepath.Join(planDir, planDirEntries[0].Name())
	planDirEntries, err = os.ReadDir(typeTagDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	traceIDDirEntry = planDirEntries[0]
	test.That(t, traceIDDirEntry.IsDir(), test.ShouldBeTrue)
	test.That(t, traceIDDirEntry.Name(), test.ShouldEqual, "tag=1234-abc-56-no-78")

	traceIDDir = filepath.Join(typeTagDir, traceIDDirEntry.Name())
	planDirEntries, err = os.ReadDir(traceIDDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	planFile = planDirEntries[0]
	test.That(t, planFile.IsDir(), test.ShouldBeFalse)
	test.That(t, planFile.Name(), test.ShouldContainSubstring, "-err")

	test.That(t, os.RemoveAll(typeTagDir), test.ShouldBeNil)

	// Fifth case: error dump with no TraceID → under tag=motion-plan-err only.
	err = msBuiltin.writePlanRequest(
		&armplanning.PlanRequest{},
		nil,
		&armplanning.PlanMeta{},
		time.Now(),
		"",
		"",
		errors.New("planning failed"),
	)
	test.That(t, err, test.ShouldBeNil)

	planDirEntries, err = os.ReadDir(planDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	test.That(t, planDirEntries[0].IsDir(), test.ShouldBeTrue)
	test.That(t, planDirEntries[0].Name(), test.ShouldEqual, "tag=motion-plan-err")

	typeTagDir = filepath.Join(planDir, planDirEntries[0].Name())
	planDirEntries, err = os.ReadDir(typeTagDir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, planDirEntries, test.ShouldHaveLength, 1)
	planFile = planDirEntries[0]
	test.That(t, planFile.IsDir(), test.ShouldBeFalse)
	test.That(t, planFile.Name(), test.ShouldContainSubstring, "-err")
}

// TestInputRangeOverrideAcceptsReturningInsideRange demonstrates that once an arm's joint position
// has drifted outside of an `input_range_override` bound, the motion service can still be used to
// move it back inside the acceptable range.
func TestInputRangeOverrideAcceptsReturningInsideRange(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	fakeModel := resource.DefaultModelFamily.WithModel("fake")
	cfg := &config.Config{
		Components: []resource.Config{
			{
				Name:  "arm1",
				API:   arm.API,
				Model: fakeModel,
				ConvertedAttributes: &fakearm.Config{
					ArmModel: "ur5e",
				},
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
		},
		Services: []resource.Config{
			{
				Name:  "builtin",
				API:   motion.API,
				Model: resource.DefaultServiceModel,
				// The motion service Config.Validate is what normally declares the framesystem
				// dependency. But because `ConvertedAttributes` is non-nil, we do not call
				// validate. Explicitly declare the motion service -> frame system service
				// dependency.
				DependsOn: []string{framesystem.InternalServiceName.String()},
				ConvertedAttributes: &Config{
					// Restrict arm1's shoulder_lift_joint to a narrow range around zero.
					InputRangeOverride: map[string]map[string]referenceframe.Limit{
						"arm1": {
							"shoulder_lift_joint": {Min: -math.Pi / 4, Max: math.Pi / 4},
						},
					},
				},
			},
		},
	}

	myRobot, err := robotimpl.New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	defer myRobot.Close(ctx)

	ms, err := motion.FromProvider(myRobot, "builtin")
	test.That(t, err, test.ShouldBeNil)

	armComponent, err := arm.FromProvider(myRobot, "arm1")
	test.That(t, err, test.ShouldBeNil)

	homePoseInWorld, err := ms.GetPose(ctx, "arm1", "world", nil, nil)
	test.That(t, err, test.ShouldBeNil)

	// Move the arm directly outside of the motion service's override bounds. This works because
	// we're manipulating the arm directly, bypassing the motion service entirely.
	err = armComponent.MoveToJointPositions(ctx, []referenceframe.Input{math.Pi, math.Pi, math.Pi, math.Pi, math.Pi, math.Pi}, nil)
	test.That(t, err, test.ShouldBeNil)

	// Ask the motion service to move the arm back to that in-range pose. We want this to work
	// despite the arm starting out of bounds.
	_, err = ms.Move(ctx, motion.MoveReq{
		ComponentName: "arm1",
		Destination:   homePoseInWorld,
	})

	test.That(t, err, test.ShouldBeNil)

	// Repeat the same test, but now move the arm out of bounds in the negative direction. This is
	// important as some nlopt seeds create custom limits relative to the current arms position. And
	// without careful error handling, can create scenarios where the min/max values are not
	// consistent.
	err = armComponent.MoveToJointPositions(ctx, []referenceframe.Input{math.Pi, -math.Pi, math.Pi, math.Pi, math.Pi, math.Pi}, nil)
	test.That(t, err, test.ShouldBeNil)

	// Ask the motion service to move the arm back to that in-range pose. We want this to work
	// despite the arm starting out of bounds.
	_, err = ms.Move(ctx, motion.MoveReq{
		ComponentName: "arm1",
		Destination:   homePoseInWorld,
	})

	test.That(t, err, test.ShouldBeNil)
}

// TestInputRangeOverridePinsJoint uses an `input_range_override` with equal min and max to pin
// arm1's shoulder_lift_joint at zero, and verifies the motion service keeps that joint still both
// when it starts at the only allowed angle and after it was moved away with a direct arm call.
func TestInputRangeOverridePinsJoint(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	const pinnedJointIdx = 1
	const jointTolerance = 1e-3

	fakeModel := resource.DefaultModelFamily.WithModel("fake")
	cfg := &config.Config{
		Components: []resource.Config{
			{
				Name:  "arm1",
				API:   arm.API,
				Model: fakeModel,
				ConvertedAttributes: &fakearm.Config{
					ArmModel: "ur5e",
				},
				Frame: &referenceframe.LinkConfig{
					Parent: referenceframe.World,
				},
			},
		},
		Services: []resource.Config{
			{
				Name:      "builtin",
				API:       motion.API,
				Model:     resource.DefaultServiceModel,
				DependsOn: []string{framesystem.InternalServiceName.String()},
				ConvertedAttributes: &Config{
					InputRangeOverride: map[string]map[string]referenceframe.Limit{
						"arm1": {
							"shoulder_lift_joint": {Min: 0, Max: 0},
						},
					},
				},
			},
		},
	}

	myRobot, err := robotimpl.New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	defer myRobot.Close(ctx)

	ms, err := motion.FromProvider(myRobot, "builtin")
	test.That(t, err, test.ShouldBeNil)

	armComponent, err := arm.FromProvider(myRobot, "arm1")
	test.That(t, err, test.ShouldBeNil)

	homeJoints := []referenceframe.Input{0, 0, 0, 0, 0, 0}

	// Find a goal that is reachable with the shoulder lift pinned at zero by moving the other
	// joints directly, reading the resulting pose, and then returning home.
	err = armComponent.MoveToJointPositions(ctx, []referenceframe.Input{0.3, 0, -0.4, 0.3, 0.2, 0.1}, nil)
	test.That(t, err, test.ShouldBeNil)

	goalPose, err := ms.GetPose(ctx, "arm1", "world", nil, nil)
	test.That(t, err, test.ShouldBeNil)

	err = armComponent.MoveToJointPositions(ctx, homeJoints, nil)
	test.That(t, err, test.ShouldBeNil)

	assertPinnedJoint := func(t *testing.T) {
		t.Helper()

		joints, err := armComponent.JointPositions(ctx, nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, joints[pinnedJointIdx], test.ShouldAlmostEqual, 0, jointTolerance)
	}

	t.Run("starts at the only allowed angle", func(t *testing.T) {
		_, err := ms.Move(ctx, motion.MoveReq{ComponentName: "arm1", Destination: goalPose})
		test.That(t, err, test.ShouldBeNil)

		assertPinnedJoint(t)
	})

	t.Run("starts moved out of position", func(t *testing.T) {
		err := armComponent.MoveToJointPositions(ctx, []referenceframe.Input{0, 0.5, 0, 0, 0, 0}, nil)
		test.That(t, err, test.ShouldBeNil)

		_, err = ms.Move(ctx, motion.MoveReq{ComponentName: "arm1", Destination: goalPose})
		test.That(t, err, test.ShouldBeNil)

		assertPinnedJoint(t)
	})
}

func TestArmMoveWithinObstacle(t *testing.T) {
	// moving_arm_obstacle.json encloses a UR5e in an rdk:builtin:obstacle whose six wall
	// geometries span z in [-300, 300]. The walls reach the frame system through the obstacle's
	// kinematic model, so this exercises the ModelFramer frame system path end to end.
	ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm_obstacle.json")
	defer teardown()
	ctx := context.Background()

	aboveCeiling := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -500, Z: 500}))
	inside := referenceframe.NewPoseInFrame("world", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -500, Z: 100}))

	t.Run("goal inside the enclosure succeeds", func(t *testing.T) {
		// Timeout >300s forces IK to use the full request budget instead of a 1s cap on slow runners.
		_, err := ms.Move(ctx, motion.MoveReq{ComponentName: "pieceArm", Destination: inside, Extra: map[string]interface{}{"timeout": 301.0}})
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("goal through the ceiling fails", func(t *testing.T) {
		_, err := ms.Move(ctx, motion.MoveReq{ComponentName: "pieceArm", Destination: aboveCeiling})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "cage:ceiling")
	})

	t.Run("goal through the ceiling succeeds when that wall is allowed", func(t *testing.T) {
		constraints := &motionplan.Constraints{CollisionSpecification: []motionplan.CollisionSpecification{{
			Allows: []motionplan.CollisionSpecificationAllowedFrameCollisions{{Frame1: "pieceArm", Frame2: "cage:ceiling"}},
		}}}
		// Timeout >300s forces IK to use the full request budget instead of a 1s cap on slow runners.
		_, err := ms.Move(ctx, motion.MoveReq{
			ComponentName: "pieceArm",
			Destination:   aboveCeiling,
			Constraints:   constraints,
			Extra:         map[string]interface{}{"timeout": 301.0},
		})
		test.That(t, err, test.ShouldBeNil)
	})
}

func TestConfigValidateStreamDiagnosticsMetadataKeysToUseAsFileTags(t *testing.T) {
	_, _, err := (&Config{StreamDiagnosticsMetadataKeysToUseAsFileTags: []string{"pass-id"}}).Validate("")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "stream_diagnostics_file_path")

	_, _, err = (&Config{StreamDiagnosticsFilePath: "/tmp/x", StreamDiagnosticsMetadataKeysToUseAsFileTags: []string{"pass-id"}}).Validate("")
	test.That(t, err, test.ShouldBeNil)
}

func TestPrepSmartSeedOnStart(t *testing.T) {
	armplanning.ClearSeedCache()
	defer armplanning.ClearSeedCache()

	cfgJSON := `{
		"components": [{
			"name": "gantry1", "api": "rdk:component:gantry", "model": "fake",
			"attributes": {"model-path": "./../../../components/gantry/fake/test_gantry_model.json"},
			"frame": {"parent": "world"}
		}],
		"services": [{
			"name": "builtin", "api": "rdk:service:motion", "model": "builtin",
			"attributes": {"prep_smart_seed": true}
		}]
	}`
	cfgFile := filepath.Join(t.TempDir(), "prep.json")
	test.That(t, os.WriteFile(cfgFile, []byte(cfgJSON), 0o600), test.ShouldBeNil)

	logger, logs := logging.NewObservedTestLogger(t)
	ctx := context.Background()
	cfg, err := config.Read(ctx, cfgFile, logger, nil)
	test.That(t, err, test.ShouldBeNil)
	myRobot, err := robotimpl.New(ctx, cfg, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	defer myRobot.Close(ctx)

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		test.That(tb, logs.FilterMessageSnippet("smart seed cache ready").Len(), test.ShouldBeGreaterThanOrEqualTo, 1)
	})
}
