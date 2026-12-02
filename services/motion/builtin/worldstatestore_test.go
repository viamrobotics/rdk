package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/framesystem"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/worldstatestore"
	wssbuiltin "go.viam.com/rdk/services/worldstatestore/builtin"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/testutils/inject"
)

// storeTransform builds a transform for a world state store. With a non-zero `boxSize` it carries
// a cube of that size, which makes it an obstacle.
func storeTransform(name, parent string, center r3.Vector, boxSize float64) *commonpb.Transform {
	ret := &commonpb.Transform{
		Uuid:           []byte(name),
		ReferenceFrame: name,
		PoseInObserverFrame: &commonpb.PoseInFrame{
			ReferenceFrame: parent,
			Pose:           &commonpb.Pose{X: center.X, Y: center.Y, Z: center.Z, OZ: 1},
		},
	}
	if boxSize != 0 {
		ret.PhysicalObject = &commonpb.Geometry{
			GeometryType: &commonpb.Geometry_Box{
				Box: &commonpb.RectangularPrism{DimsMm: &commonpb.Vector3{X: boxSize, Y: boxSize, Z: boxSize}},
			},
		}
	}
	return ret
}

// newStore returns a builtin world state store holding the given transforms, added the way a
// client would add them.
func newStore(t *testing.T, transforms ...*commonpb.Transform) worldstatestore.Service {
	t.Helper()
	return newNamedStore(t, "store", transforms...)
}

// withMetadata returns the transform with its metadata set.
func withMetadata(t *testing.T, transform *commonpb.Transform, metadata map[string]interface{}) *commonpb.Transform {
	t.Helper()

	var err error
	transform.Metadata, err = structpb.NewStruct(metadata)
	test.That(t, err, test.ShouldBeNil)
	return transform
}

// visualOnly returns the transform marked as not to be planned around.
func visualOnly(t *testing.T, transform *commonpb.Transform) *commonpb.Transform {
	t.Helper()
	return withMetadata(t, transform, map[string]interface{}{worldstatestore.VisualOnlyMetadataKey: true})
}

func newNamedStore(t *testing.T, name string, transforms ...*commonpb.Transform) worldstatestore.Service {
	t.Helper()

	store, err := wssbuiltin.NewBuiltIn(worldstatestore.Named(name), logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, store.Close(context.Background()), test.ShouldBeNil) })

	items := make([]interface{}, 0, len(transforms))
	for _, transform := range transforms {
		encoded, err := protojson.Marshal(transform)
		test.That(t, err, test.ShouldBeNil)
		var item map[string]interface{}
		test.That(t, json.Unmarshal(encoded, &item), test.ShouldBeNil)
		items = append(items, item)
	}
	if len(items) > 0 {
		_, err = store.DoCommand(context.Background(), map[string]interface{}{wssbuiltin.DoAdd: items})
		test.That(t, err, test.ShouldBeNil)
	}
	return store
}

// newMotionWithStores returns a motion service that only has what reading stores needs: the
// stores, in the order given.
func newMotionWithStores(t *testing.T, stores ...worldstatestore.Service) *builtIn {
	t.Helper()
	return &builtIn{logger: logging.NewTestLogger(t), conf: &Config{}, worldStateStores: stores}
}

// newFrameSystem returns a frame system with the given frames, each a child of the world frame.
// Like the robot's, it has an origin frame for each of them as well.
func newFrameSystem(t *testing.T, frames ...string) *referenceframe.FrameSystem {
	t.Helper()

	links := make([]*referenceframe.LinkInFrame, 0, len(frames))
	for _, frame := range frames {
		links = append(links, referenceframe.NewLinkInFrame(referenceframe.World, spatialmath.NewZeroPose(), frame, nil))
	}
	ret, err := referenceframe.NewFrameSystem("test", nil, links)
	test.That(t, err, test.ShouldBeNil)
	return ret
}

// storeWorld is what the stores added to a move's world.
type storeWorld struct {
	// frames maps each frame the stores added to its parent.
	frames map[string]string
	// obstacles maps each obstacle's label to the frame it is in.
	obstacles map[string]string
	// centers maps each obstacle's label to where it is in that frame.
	centers    map[string]r3.Vector
	frameSys   *referenceframe.FrameSystem
	worldState *referenceframe.WorldState
}

// refusal returns the error with which the motion service refuses a move, given its stores and a
// frame system that has the given frames. It fails the test if the move would not be refused.
func refusal(t *testing.T, ms *builtIn, frames ...string) string {
	t.Helper()

	_, err := ms.withStoreWorldState(context.Background(), nil, newFrameSystem(t, frames...))
	test.That(t, err, test.ShouldNotBeNil)
	return err.Error()
}

// applyStores runs the motion service's stores against a frame system that has the given frames,
// with no world state from the request. It fails the test if the move would be refused.
func applyStores(t *testing.T, ms *builtIn, frames ...string) storeWorld {
	t.Helper()
	return applyStoresTo(t, ms, nil, newFrameSystem(t, frames...))
}

func applyStoresTo(
	t *testing.T, ms *builtIn, request *referenceframe.WorldState, frameSys *referenceframe.FrameSystem,
) storeWorld {
	t.Helper()

	before := slices.Clone(frameSys.FrameNames())
	ret := storeWorld{
		frames: make(map[string]string), obstacles: make(map[string]string), centers: make(map[string]r3.Vector),
		frameSys: frameSys,
	}
	var err error
	ret.worldState, err = ms.withStoreWorldState(context.Background(), request, frameSys)
	test.That(t, err, test.ShouldBeNil)
	for _, name := range frameSys.FrameNames() {
		if slices.Contains(before, name) || strings.HasSuffix(name, originSuffix) {
			continue
		}
		// Each frame the stores add sits on an origin frame that holds its pose.
		origin, err := frameSys.Parent(frameSys.Frame(name))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, origin.Name(), test.ShouldEqual, name+originSuffix)
		parent, err := frameSys.Parent(origin)
		test.That(t, err, test.ShouldBeNil)
		ret.frames[name] = parent.Name()
	}
	requestLabels := request.ObstacleNames()
	for _, inFrame := range ret.worldState.Obstacles() {
		for _, geometry := range inFrame.Geometries() {
			if requestLabels[geometry.Label()] {
				continue
			}
			ret.obstacles[geometry.Label()] = inFrame.Parent()
			ret.centers[geometry.Label()] = geometry.Pose().Point()
		}
	}

	// Whatever the stores added, the planner has to be able to place every obstacle.
	_, err = ret.worldState.ObstaclesInWorldFrame(frameSys, referenceframe.NewZeroInputs(frameSys))
	test.That(t, err, test.ShouldBeNil)
	return ret
}

// TestStoreWorld asserts how the contents of a store reach a move: a geometry as an obstacle at
// its transform's pose, and a frame only for a transform that has no geometry or has something
// parented to it.
func TestStoreWorld(t *testing.T) {
	store := newStore(t,
		storeTransform("box-in-world", referenceframe.World, r3.Vector{X: 100}, 10),
		storeTransform("box-on-gripper", "gripper", r3.Vector{Y: 200}, 10),
		// An obstacle parented to the origin frame that the frame system makes for the gripper.
		storeTransform("box-on-gripper-origin", "gripper_origin", r3.Vector{}, 10),
		// A transform without a geometry, an obstacle parented to it, and an obstacle parented to
		// that obstacle.
		storeTransform("marker", referenceframe.World, r3.Vector{Z: 300}, 0),
		storeTransform("box-on-marker", "marker", r3.Vector{X: 1}, 10),
		storeTransform("box-on-box", "box-on-marker", r3.Vector{Z: 10}, 10),
	)
	world := applyStores(t, newMotionWithStores(t, store), "gripper")

	test.That(t, world.obstacles, test.ShouldResemble, map[string]string{
		"box-in-world":          referenceframe.World,
		"box-on-gripper":        "gripper",
		"box-on-gripper-origin": "gripper_origin",
		"box-on-marker":         "marker",
		"box-on-box":            "box-on-marker",
	})
	test.That(t, world.centers["box-in-world"], test.ShouldResemble, r3.Vector{X: 100})
	test.That(t, world.centers["box-on-box"], test.ShouldResemble, r3.Vector{Z: 10})

	// Only the transform without a geometry and the box that another box is parented to are
	// frames. The other four obstacles add nothing to the frame system.
	test.That(t, world.frames, test.ShouldResemble, map[string]string{
		"marker":        referenceframe.World,
		"box-on-marker": "marker",
	})

	// In the world frame, the box on the box is where its chain of parents puts it.
	inWorld, err := world.worldState.ObstaclesInWorldFrame(world.frameSys, referenceframe.NewZeroInputs(world.frameSys))
	test.That(t, err, test.ShouldBeNil)
	for _, geometry := range inWorld.Geometries() {
		if geometry.Label() == "box-on-box" {
			test.That(t, geometry.Pose().Point(), test.ShouldResemble, r3.Vector{X: 1, Z: 310})
		}
	}
}

// TestStoreWorldRefuses asserts that a move is refused when it could not be planned around
// everything the stores hold, and that the refusal says which store and why.
func TestStoreWorldRefuses(t *testing.T) {
	t.Run("obstacle whose parent frame does not exist", func(t *testing.T) {
		store := newStore(t,
			storeTransform("known", "gripper", r3.Vector{}, 10),
			storeTransform("orphan", "nonexistent", r3.Vector{}, 10),
		)
		err := refusal(t, newMotionWithStores(t, store), "gripper")
		test.That(t, err, test.ShouldContainSubstring, `obstacle "orphan" of world state store "store"`)
		test.That(t, err, test.ShouldContainSubstring, `parent frame "nonexistent" does not exist`)
	})

	t.Run("obstacle on a frame that could not be made", func(t *testing.T) {
		store := newStore(t,
			storeTransform("orphan-frame", "nonexistent", r3.Vector{}, 0),
			storeTransform("on-orphan-frame", "orphan-frame", r3.Vector{}, 10),
		)
		err := refusal(t, newMotionWithStores(t, store))
		test.That(t, err, test.ShouldContainSubstring, `obstacle "on-orphan-frame"`)
	})

	t.Run("store that cannot be listed", func(t *testing.T) {
		broken := inject.NewWorldStateStoreService("broken")
		broken.ListUUIDsFunc = func(ctx context.Context, extra map[string]any) ([][]byte, error) {
			return nil, errors.New("boom")
		}
		working := newStore(t, storeTransform("box", referenceframe.World, r3.Vector{}, 10))
		err := refusal(t, newMotionWithStores(t, working, broken))
		test.That(t, err, test.ShouldContainSubstring, `world state store "broken", which could not be read`)
		test.That(t, err, test.ShouldContainSubstring, "boom")
	})

	t.Run("transform that cannot be read", func(t *testing.T) {
		flaky := inject.NewWorldStateStoreService("flaky")
		flaky.ListUUIDsFunc = func(ctx context.Context, extra map[string]any) ([][]byte, error) {
			return [][]byte{[]byte("box"), []byte("gone"), []byte("nothing")}, nil
		}
		answer := map[string]*commonpb.Transform{"box": storeTransform("box", referenceframe.World, r3.Vector{}, 10)}
		flaky.GetTransformFunc = func(ctx context.Context, uuid []byte, extra map[string]any) (*commonpb.Transform, error) {
			if string(uuid) == "gone" {
				return nil, errors.New("not found")
			}
			return answer[string(uuid)], nil
		}
		err := refusal(t, newMotionWithStores(t, flaky))
		test.That(t, err, test.ShouldContainSubstring, `world state store "flaky"`)
		test.That(t, err, test.ShouldContainSubstring, `getting transform "gone", after 1 of 3: not found`)

		// A transform the store lists but then returns nothing for is no better.
		answer["gone"] = storeTransform("gone", referenceframe.World, r3.Vector{}, 10)
		flaky.GetTransformFunc = func(ctx context.Context, uuid []byte, extra map[string]any) (*commonpb.Transform, error) {
			return answer[string(uuid)], nil
		}
		err = refusal(t, newMotionWithStores(t, flaky))
		test.That(t, err, test.ShouldContainSubstring, `getting transform "nothing": the store listed it but returned nothing`)
	})

	t.Run("transform that is malformed", func(t *testing.T) {
		malformed := storeTransform("malformed", referenceframe.World, r3.Vector{}, 10)
		malformed.PoseInObserverFrame.ReferenceFrame = ""
		store := &snapshotStore{
			WorldStateStoreService: inject.NewWorldStateStoreService("snapshot"),
			transforms:             []*commonpb.Transform{malformed},
		}
		err := refusal(t, newMotionWithStores(t, store))
		test.That(t, err, test.ShouldContainSubstring, `transform "malformed" is malformed`)
	})

	t.Run("configured store that is not available", func(t *testing.T) {
		ms := newMotionWithStores(t, newStore(t))
		ms.missingWorldStateStores = []string{"detections", "scene"}
		err := refusal(t, ms)
		test.That(t, err, test.ShouldContainSubstring, "configured but not available: detections, scene")
	})
}

// TestStoreWorldSkips asserts that what costs no obstacle is left out without refusing the move.
func TestStoreWorldSkips(t *testing.T) {
	t.Run("frame with nothing on it whose parent does not exist", func(t *testing.T) {
		store := newStore(t,
			storeTransform("known", "gripper", r3.Vector{}, 10),
			storeTransform("orphan-frame", "nonexistent", r3.Vector{}, 0),
		)
		world := applyStores(t, newMotionWithStores(t, store), "gripper")
		test.That(t, world.obstacles, test.ShouldResemble, map[string]string{"known": "gripper"})
		test.That(t, world.frames, test.ShouldBeEmpty)
	})

	t.Run("name the frame system already has", func(t *testing.T) {
		// Each of these would need a frame, and each name is taken: by the robot, by the origin
		// frame the frame system made for the robot's, and by a transform earlier in the store.
		store := newStore(t,
			storeTransform("gripper", referenceframe.World, r3.Vector{X: 5}, 10),
			storeTransform("on-gripper", "gripper", r3.Vector{}, 10),
			storeTransform("gripper_origin", referenceframe.World, r3.Vector{}, 0),
			// The origin frame of the "marker" below already has this name.
			storeTransform("marker_origin", referenceframe.World, r3.Vector{}, 0),
			storeTransform("marker", referenceframe.World, r3.Vector{X: 1}, 0),
		)
		clashing := newNamedStore(t, "clashing",
			storeTransform("marker", referenceframe.World, r3.Vector{X: 9}, 10),
			storeTransform("on-marker", "marker", r3.Vector{}, 10),
		)
		world := applyStores(t, newMotionWithStores(t, store, clashing), "gripper")

		// Only the first definition of "marker" became a frame.
		test.That(t, world.frames, test.ShouldResemble, map[string]string{"marker": referenceframe.World})
		pose, err := world.frameSys.Frame("marker" + originSuffix).Transform(nil)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, pose.Point(), test.ShouldResemble, r3.Vector{X: 1})

		// No obstacle was lost over it. The stored "gripper" box and the second "marker" box are
		// obstacles where they said they were, and what is parented to those names hangs off the
		// frames that stood.
		test.That(t, world.obstacles, test.ShouldResemble, map[string]string{
			"gripper":    referenceframe.World,
			"on-gripper": "gripper",
			"marker":     referenceframe.World,
			"on-marker":  "marker",
		})
		test.That(t, world.centers["gripper"], test.ShouldResemble, r3.Vector{X: 5})
		test.That(t, world.centers["marker"], test.ShouldResemble, r3.Vector{X: 9})
	})
}

// TestStoreWorldVisualOnly asserts that a transform marked visual only is not an obstacle, that
// it is a frame only when something is parented to it, and that only a boolean true marks it.
func TestStoreWorldVisualOnly(t *testing.T) {
	store := newStore(t,
		visualOnly(t, storeTransform("visual", referenceframe.World, r3.Vector{X: 100}, 10)),
		visualOnly(t, storeTransform("visual-parent", referenceframe.World, r3.Vector{X: 100}, 10)),
		storeTransform("box-on-visual", "visual-parent", r3.Vector{}, 10),
		withMetadata(t, storeTransform("marked-false", referenceframe.World, r3.Vector{}, 10),
			map[string]interface{}{worldstatestore.VisualOnlyMetadataKey: false}),
		withMetadata(t, storeTransform("marked-with-a-string", referenceframe.World, r3.Vector{}, 10),
			map[string]interface{}{worldstatestore.VisualOnlyMetadataKey: "true"}),
		withMetadata(t, storeTransform("marked-with-a-number", referenceframe.World, r3.Vector{}, 10),
			map[string]interface{}{worldstatestore.VisualOnlyMetadataKey: 1}),
		withMetadata(t, storeTransform("other-metadata", referenceframe.World, r3.Vector{}, 10),
			map[string]interface{}{"color": "red"}),
	)
	world := applyStores(t, newMotionWithStores(t, store))

	test.That(t, world.obstacles, test.ShouldResemble, map[string]string{
		"box-on-visual":        "visual-parent",
		"marked-false":         referenceframe.World,
		"marked-with-a-string": referenceframe.World,
		"marked-with-a-number": referenceframe.World,
		"other-metadata":       referenceframe.World,
	})
	test.That(t, world.frames, test.ShouldResemble, map[string]string{"visual-parent": referenceframe.World})
}

// TestStoreWorldAcrossStores asserts that which store a transform is in does not limit what can
// be parented to it, and that the order of the stores alone decides whose definition of a frame
// name stands.
func TestStoreWorldAcrossStores(t *testing.T) {
	// Each store's transforms are parented to ones that only the other store has.
	first := newNamedStore(t, "first",
		storeTransform("first-box", "second-frame", r3.Vector{}, 10),
		storeTransform("first-frame", referenceframe.World, r3.Vector{X: 1}, 0),
		storeTransform("first-on-second", "second-frame", r3.Vector{X: 3}, 0),
	)
	second := newNamedStore(t, "second",
		storeTransform("second-frame", "first-frame", r3.Vector{X: 2}, 0),
	)
	world := applyStores(t, newMotionWithStores(t, first, second))
	test.That(t, world.frames, test.ShouldResemble, map[string]string{
		"first-frame":     referenceframe.World,
		"first-on-second": "second-frame",
		"second-frame":    "first-frame",
	})
	test.That(t, world.obstacles, test.ShouldResemble, map[string]string{"first-box": "second-frame"})

	// Both stores define "contested". The first store's definition stands even though its parent
	// only exists once the second store's frames do.
	first = newNamedStore(t, "first",
		storeTransform("contested", "from-second", r3.Vector{X: 10}, 0),
	)
	second = newNamedStore(t, "second",
		storeTransform("from-second", referenceframe.World, r3.Vector{}, 0),
		storeTransform("contested", referenceframe.World, r3.Vector{X: 999}, 0),
	)
	contestedAt := func(stores ...worldstatestore.Service) r3.Vector {
		world := applyStores(t, newMotionWithStores(t, stores...))
		pose, err := world.frameSys.Frame("contested" + originSuffix).Transform(nil)
		test.That(t, err, test.ShouldBeNil)
		return pose.Point()
	}
	test.That(t, contestedAt(first, second), test.ShouldResemble, r3.Vector{X: 10})
	// Read the other way round, the other store's definition stands.
	test.That(t, contestedAt(second, first), test.ShouldResemble, r3.Vector{X: 999})

	// A frame the frame system already has stands over both.
	world = applyStores(t, newMotionWithStores(t, first, second), "contested")
	test.That(t, world.frames, test.ShouldResemble, map[string]string{"from-second": referenceframe.World})
}

// snapshotStore is a world state store that can hand over its transforms in one call, as the
// builtin store can. It fails the test if it is read through the world state store API instead.
type snapshotStore struct {
	*inject.WorldStateStoreService
	transforms []*commonpb.Transform
}

func (store *snapshotStore) Snapshot() []*commonpb.Transform {
	return store.transforms
}

// TestStoreWorldReadDirectly asserts that a store which offers a snapshot is read through it and
// not through the world state store API, and that reading never changes what the store holds,
// which the store shares rather than copies.
func TestStoreWorldReadDirectly(t *testing.T) {
	// The builtin store is such a store.
	_, ok := newStore(t).(transformSnapshotter)
	test.That(t, ok, test.ShouldBeTrue)

	// One transform has a geometry without a center, which reading has to supply without touching
	// the store's transform. Another is marked visual only.
	box := storeTransform("box", referenceframe.World, r3.Vector{X: 1}, 10)
	centered := storeTransform("centered", referenceframe.World, r3.Vector{X: 2}, 10)
	centered.PhysicalObject.Center = &commonpb.Pose{Z: 5, OZ: 1}
	visual := visualOnly(t, storeTransform("visual", referenceframe.World, r3.Vector{X: 3}, 10))
	transforms := []*commonpb.Transform{box, centered, visual}
	copies := make([]proto.Message, 0, len(transforms))
	for _, transform := range transforms {
		copies = append(copies, proto.Clone(transform))
	}

	store := &snapshotStore{WorldStateStoreService: inject.NewWorldStateStoreService("snapshot"), transforms: transforms}
	store.ListUUIDsFunc = func(ctx context.Context, extra map[string]any) ([][]byte, error) {
		t.Error("the store was listed, though it offers a snapshot")
		return nil, nil
	}
	store.GetTransformFunc = func(ctx context.Context, uuid []byte, extra map[string]any) (*commonpb.Transform, error) {
		t.Error("a transform was fetched, though the store offers a snapshot")
		return nil, nil
	}
	world := applyStores(t, newMotionWithStores(t, store))
	test.That(t, world.obstacles, test.ShouldResemble, map[string]string{
		"box": referenceframe.World, "centered": referenceframe.World,
	})

	// The store's transforms are exactly as they were.
	for idx, transform := range transforms {
		test.That(t, transform, test.ShouldResembleProto, copies[idx])
	}
	test.That(t, box.GetPhysicalObject().GetCenter(), test.ShouldBeNil)
	test.That(t, box.GetPhysicalObject().GetLabel(), test.ShouldBeEmpty)
}

// TestStoreWorldAndRequest asserts that the request's own world state is kept and never changed,
// and that a stored obstacle whose label the request already uses is given another.
func TestStoreWorldAndRequest(t *testing.T) {
	box, err := spatialmath.NewBox(spatialmath.NewZeroPose(), r3.Vector{X: 50, Y: 50, Z: 50}, "shared-label")
	test.That(t, err, test.ShouldBeNil)
	request, err := referenceframe.NewWorldState(
		[]*referenceframe.GeometriesInFrame{referenceframe.NewGeometriesInFrame(referenceframe.World, []spatialmath.Geometry{box})},
		[]*referenceframe.LinkInFrame{referenceframe.NewLinkInFrame(referenceframe.World, spatialmath.NewZeroPose(), "from-request", nil)},
	)
	test.That(t, err, test.ShouldBeNil)
	// The move's frame system has the request's transform in it, as it does in a real move.
	requestFrameSystem := func() *referenceframe.FrameSystem { return newFrameSystem(t, "from-request") }

	store := newStore(t,
		storeTransform("shared-label", "from-request", r3.Vector{X: 7}, 10),
		storeTransform("from-request", referenceframe.World, r3.Vector{X: 999}, 0),
	)
	world := applyStoresTo(t, newMotionWithStores(t, store), request, requestFrameSystem())

	// The request's obstacle and transform are there, and its transform is the one that stands.
	test.That(t, world.worldState.ObstacleNames(), test.ShouldResemble, map[string]bool{
		"shared-label": true, "shared-label#2": true,
	})
	test.That(t, world.worldState.Transforms(), test.ShouldHaveLength, 1)
	test.That(t, world.worldState.Transforms()[0].Name(), test.ShouldEqual, "from-request")
	test.That(t, world.obstacles, test.ShouldResemble, map[string]string{"shared-label#2": "from-request"})
	test.That(t, world.frames, test.ShouldBeEmpty)

	// The request's world state is as it was.
	test.That(t, request.ObstacleNames(), test.ShouldResemble, map[string]bool{"shared-label": true})
	test.That(t, request.Obstacles(), test.ShouldHaveLength, 1)

	// With no obstacles to add, the request's world state is handed back as it came.
	for _, ms := range []*builtIn{
		newMotionWithStores(t),
		newMotionWithStores(t, newNamedStore(t, "empty")),
		newMotionWithStores(t, newNamedStore(t, "frames-only", storeTransform("marker", referenceframe.World, r3.Vector{}, 0))),
	} {
		test.That(t, applyStoresTo(t, ms, request, requestFrameSystem()).worldState, test.ShouldEqual, request)
	}
}

// TestWorldStateStoreConfig asserts that naming stores makes them optional dependencies, and that
// the motion service uses the ones that are there, in the order the config names them.
func TestWorldStateStoreConfig(t *testing.T) {
	ctx := context.Background()

	// Without a store named, the only dependency is the frame system.
	required, optional, err := (&Config{}).Validate("")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, required, test.ShouldResemble, []string{framesystem.InternalServiceName.String()})
	test.That(t, optional, test.ShouldBeEmpty)

	// Named stores are optional, so the motion service does not need them to start.
	conf := &Config{WorldStateStores: []string{"second", "first"}}
	required, optional, err = conf.Validate("")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, required, test.ShouldResemble, []string{framesystem.InternalServiceName.String()})
	test.That(t, optional, test.ShouldResemble, []string{
		worldstatestore.Named("second").String(),
		worldstatestore.Named("first").String(),
	})

	// A name that is empty or repeated is rejected.
	_, _, err = (&Config{WorldStateStores: []string{"store", ""}}).Validate("")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "world_state_stores[1] is empty")
	_, _, err = (&Config{WorldStateStores: []string{"store", "store"}}).Validate("")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, `names "store" more than once`)

	// The stores that are named are the ones used, in the config's order, whatever else is among
	// the dependencies.
	first, second := newNamedStore(t, "first"), newNamedStore(t, "second")
	other := inject.NewWorldStateStoreService("other")
	resourceConf := resource.Config{Name: "builtin", API: motion.API, ConvertedAttributes: conf}
	ms := &builtIn{logger: logging.NewTestLogger(t)}
	err = ms.BuiltInReconfigure(ctx, resource.Dependencies{
		worldstatestore.Named("first"):  first,
		worldstatestore.Named("other"):  other,
		worldstatestore.Named("second"): second,
	}, resourceConf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ms.worldStateStores, test.ShouldHaveLength, 2)
	test.That(t, ms.worldStateStores[0], test.ShouldEqual, second)
	test.That(t, ms.worldStateStores[1], test.ShouldEqual, first)

	// A named store that is missing does not stop the motion service being configured. It is
	// remembered as missing, and moves are refused while it is.
	err = ms.BuiltInReconfigure(ctx, resource.Dependencies{worldstatestore.Named("first"): first}, resourceConf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ms.worldStateStores, test.ShouldHaveLength, 1)
	test.That(t, ms.worldStateStores[0], test.ShouldEqual, first)
	test.That(t, ms.missingWorldStateStores, test.ShouldResemble, []string{"second"})
	test.That(t, refusal(t, ms), test.ShouldContainSubstring, "configured but not available: second")

	// When it appears, the motion service is reconfigured and uses it again.
	err = ms.BuiltInReconfigure(ctx, resource.Dependencies{
		worldstatestore.Named("first"):  first,
		worldstatestore.Named("second"): second,
	}, resourceConf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ms.worldStateStores, test.ShouldHaveLength, 2)
	test.That(t, ms.missingWorldStateStores, test.ShouldBeEmpty)
	_, err = ms.withStoreWorldState(ctx, nil, newFrameSystem(t))
	test.That(t, err, test.ShouldBeNil)

	// Reconfiguring without stores named stops using them.
	resourceConf.ConvertedAttributes = &Config{}
	test.That(t, ms.BuiltInReconfigure(ctx, nil, resourceConf), test.ShouldBeNil)
	test.That(t, ms.worldStateStores, test.ShouldBeEmpty)
}

// TestStoreWorldSlowStore asserts that a store which stops answering refuses the move promptly,
// and does not hold it up for as long as the caller is willing to wait.
func TestStoreWorldSlowStore(t *testing.T) {
	previous := storeReadTimeout
	storeReadTimeout = 50 * time.Millisecond
	defer func() { storeReadTimeout = previous }()

	// The first transform comes back at once. The second never does until the read is given up.
	slow := inject.NewWorldStateStoreService("slow")
	slow.ListUUIDsFunc = func(ctx context.Context, extra map[string]any) ([][]byte, error) {
		return [][]byte{[]byte("quick"), []byte("stuck"), []byte("never-asked-for")}, nil
	}
	asked := 0
	slow.GetTransformFunc = func(ctx context.Context, uuid []byte, extra map[string]any) (*commonpb.Transform, error) {
		asked++
		if string(uuid) == "quick" {
			return storeTransform("quick", referenceframe.World, r3.Vector{}, 10), nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	start := time.Now()
	err := refusal(t, newMotionWithStores(t, slow))
	test.That(t, time.Since(start), test.ShouldBeLessThan, 5*time.Second)
	test.That(t, err, test.ShouldContainSubstring, `world state store "slow", which could not be read`)
	test.That(t, err, test.ShouldContainSubstring, `getting transform "stuck", after 1 of 3: context deadline exceeded`)
	test.That(t, asked, test.ShouldEqual, 2)
}

// planRequestWithStore plans a move on the moving arm test robot, with its motion service reading
// a store that holds the given transforms.
func planRequestWithStore(t *testing.T, req motion.MoveReq, transforms ...*commonpb.Transform) error {
	t.Helper()

	ms, teardown := setupMotionServiceFromConfig(t, "../data/moving_arm.json")
	defer teardown()
	ms.(*builtIn).worldStateStores = []worldstatestore.Service{newStore(t, transforms...)}
	_, _, err := ms.(*builtIn).plan(context.Background(), req, logging.NewTestLogger(t))
	return err
}

// TestMoveWithWorldStateStore plans a real move against a store, to assert that what the store
// holds decides whether the move can be planned.
func TestMoveWithWorldStateStore(t *testing.T) {
	moveReq := motion.MoveReq{
		ComponentName: "pieceGripper",
		Destination:   referenceframe.NewPoseInFrame("c", spatialmath.NewPoseFromPoint(r3.Vector{X: 0, Y: -30, Z: -50})),
	}

	planWithStore := func(t *testing.T, transforms ...*commonpb.Transform) error {
		t.Helper()
		return planRequestWithStore(t, moveReq, transforms...)
	}

	t.Run("an empty store changes nothing", func(t *testing.T) {
		test.That(t, planWithStore(t), test.ShouldBeNil)
	})

	t.Run("an obstacle out of the way is planned around", func(t *testing.T) {
		test.That(t, planWithStore(t, storeTransform("far", referenceframe.World, r3.Vector{X: 5000, Y: 5000, Z: 5000}, 100)), test.ShouldBeNil)
	})

	// The same move and obstacle as TestArmMoveWithObstacles, with the obstacle coming from the
	// store instead of the request: a slab between the arm and its goal. The move can be planned
	// without the slab and cannot with it, which shows the planner received the store's obstacle.
	t.Run("an obstacle in the way blocks the move", func(t *testing.T) {
		blockedReq := motion.MoveReq{
			ComponentName: "pieceArm",
			Destination: referenceframe.NewPoseInFrame(
				referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}),
			),
		}
		test.That(t, planRequestWithStore(t, blockedReq), test.ShouldBeNil)

		slab := storeTransform("slab", referenceframe.World, r3.Vector{Z: 370}, 0)
		slab.PhysicalObject = &commonpb.Geometry{
			GeometryType: &commonpb.Geometry_Box{
				Box: &commonpb.RectangularPrism{DimsMm: &commonpb.Vector3{X: 2000, Y: 2000, Z: 20}},
			},
		}
		test.That(t, planRequestWithStore(t, blockedReq, slab), test.ShouldNotBeNil)
	})

	// The same slab marked visual only is not in the way.
	t.Run("a visual-only obstacle in the way does not block the move", func(t *testing.T) {
		blockedReq := motion.MoveReq{
			ComponentName: "pieceArm",
			Destination: referenceframe.NewPoseInFrame(
				referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}),
			),
		}
		slab := visualOnly(t, storeTransform("slab", referenceframe.World, r3.Vector{Z: 370}, 0))
		slab.PhysicalObject = &commonpb.Geometry{
			GeometryType: &commonpb.Geometry_Box{
				Box: &commonpb.RectangularPrism{DimsMm: &commonpb.Vector3{X: 2000, Y: 2000, Z: 20}},
			},
		}
		test.That(t, planRequestWithStore(t, blockedReq, slab), test.ShouldBeNil)
	})

	// The slab is parented to another stored obstacle rather than to a frame of the robot's.
	t.Run("an obstacle parented to another obstacle blocks the move", func(t *testing.T) {
		blockedReq := motion.MoveReq{
			ComponentName: "pieceArm",
			Destination: referenceframe.NewPoseInFrame(
				referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}),
			),
		}
		base := storeTransform("base", referenceframe.World, r3.Vector{X: 5000}, 10)
		slab := storeTransform("slab", "base", r3.Vector{X: -5000, Z: 370}, 0)
		slab.PhysicalObject = &commonpb.Geometry{
			GeometryType: &commonpb.Geometry_Box{
				Box: &commonpb.RectangularPrism{DimsMm: &commonpb.Vector3{X: 2000, Y: 2000, Z: 20}},
			},
		}
		test.That(t, planRequestWithStore(t, blockedReq, base, slab), test.ShouldNotBeNil)
	})

	// The request and the store both have an obstacle labeled "far".
	t.Run("a label the request also uses does not fail the move", func(t *testing.T) {
		box, err := spatialmath.NewBox(spatialmath.NewPoseFromPoint(r3.Vector{X: 5000}), r3.Vector{X: 50, Y: 50, Z: 50}, "far")
		test.That(t, err, test.ShouldBeNil)
		worldState, err := referenceframe.NewWorldState([]*referenceframe.GeometriesInFrame{
			referenceframe.NewGeometriesInFrame(referenceframe.World, []spatialmath.Geometry{box}),
		}, nil)
		test.That(t, err, test.ShouldBeNil)
		req := moveReq
		req.WorldState = worldState
		test.That(t, planRequestWithStore(t, req,
			storeTransform("far", referenceframe.World, r3.Vector{X: 5000, Y: 5000, Z: 5000}, 100)), test.ShouldBeNil)
	})

	// None of these loses an obstacle: frames whose names the robot's frame system already uses,
	// a frame with nothing on it whose parent does not exist, and an obstacle named like a frame.
	t.Run("store contents that cost no obstacle do not fail the move", func(t *testing.T) {
		test.That(t, planWithStore(t,
			storeTransform("orphan-frame", "nonexistent_frame", r3.Vector{}, 0),
			storeTransform("pieceArm", referenceframe.World, r3.Vector{}, 0),
			storeTransform("pieceArm_origin", referenceframe.World, r3.Vector{}, 0),
			storeTransform("pieceGripper_origin", referenceframe.World, r3.Vector{X: 5000}, 100),
		), test.ShouldBeNil)
	})

	t.Run("an obstacle that cannot be placed refuses the move", func(t *testing.T) {
		err := planWithStore(t, storeTransform("orphan", "nonexistent_frame", r3.Vector{X: 5000}, 100))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `refusing to plan without obstacle "orphan"`)
	})
}

// TestMoveWithConfiguredWorldStateStore builds a robot from a config that has a world state store
// and a motion service naming it, to assert that the config alone connects the two.
func TestMoveWithConfiguredWorldStateStore(t *testing.T) {
	ctx := context.Background()

	// Add the two services to the moving arm config.
	raw, err := os.ReadFile("../data/moving_arm.json")
	test.That(t, err, test.ShouldBeNil)
	var cfg map[string]interface{}
	test.That(t, json.Unmarshal(raw, &cfg), test.ShouldBeNil)
	cfg["services"] = []interface{}{
		map[string]interface{}{"name": "world-state", "api": worldstatestore.API.String(), "model": "rdk:builtin:builtin"},
		map[string]interface{}{
			"name":       "builtin",
			"api":        motion.API.String(),
			"model":      "rdk:builtin:builtin",
			"attributes": map[string]interface{}{"world_state_stores": []interface{}{"world-state"}},
		},
	}
	raw, err = json.Marshal(cfg)
	test.That(t, err, test.ShouldBeNil)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	test.That(t, os.WriteFile(cfgPath, raw, 0o600), test.ShouldBeNil)

	ms, teardown := setupMotionServiceFromConfig(t, cfgPath)
	defer teardown()
	test.That(t, ms.(*builtIn).worldStateStores, test.ShouldHaveLength, 1)
	store := ms.(*builtIn).worldStateStores[0]
	test.That(t, store, test.ShouldNotBeNil)
	test.That(t, store.Name(), test.ShouldResemble, worldstatestore.Named("world-state"))

	// The move is possible while the store is empty.
	moveReq := motion.MoveReq{
		ComponentName: "pieceArm",
		Destination: referenceframe.NewPoseInFrame(
			referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}),
		),
	}
	_, _, err = ms.(*builtIn).plan(ctx, moveReq, logging.NewTestLogger(t))
	test.That(t, err, test.ShouldBeNil)

	// Adding a slab between the arm and its goal through the store's DoCommand makes the same move
	// impossible, with nothing passed in the request.
	_, err = store.DoCommand(ctx, map[string]interface{}{wssbuiltin.DoAdd: []interface{}{
		map[string]interface{}{
			"referenceFrame": "slab",
			"poseInObserverFrame": map[string]interface{}{
				"referenceFrame": referenceframe.World,
				"pose":           map[string]interface{}{"z": 370.0, "oZ": 1.0},
			},
			"physicalObject": map[string]interface{}{
				"box": map[string]interface{}{"dimsMm": map[string]interface{}{"x": 2000.0, "y": 2000.0, "z": 20.0}},
			},
		},
	}})
	test.That(t, err, test.ShouldBeNil)
	_, _, err = ms.(*builtIn).plan(ctx, moveReq, logging.NewTestLogger(t))
	test.That(t, err, test.ShouldNotBeNil)
}

// TestMoveWithMissingWorldStateStore builds a robot whose motion service names a store that the
// config does not have. The motion service still starts, and refuses moves until the store
// appears, which the robot tells it about by reconfiguring it.
func TestMoveWithMissingWorldStateStore(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	// writeConfig writes the moving arm config with the given services added, and reads it back
	// the way viam-server would.
	writeConfig := func(services ...interface{}) *config.Config {
		raw, err := os.ReadFile("../data/moving_arm.json")
		test.That(t, err, test.ShouldBeNil)
		var cfg map[string]interface{}
		test.That(t, json.Unmarshal(raw, &cfg), test.ShouldBeNil)
		cfg["services"] = services
		raw, err = json.Marshal(cfg)
		test.That(t, err, test.ShouldBeNil)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		test.That(t, os.WriteFile(cfgPath, raw, 0o600), test.ShouldBeNil)
		ret, err := config.Read(ctx, cfgPath, logger, nil)
		test.That(t, err, test.ShouldBeNil)
		return ret
	}
	storeService := func(name string) interface{} {
		return map[string]interface{}{"name": name, "api": worldstatestore.API.String(), "model": "rdk:builtin:builtin"}
	}
	motionService := map[string]interface{}{
		"name":       "builtin",
		"api":        motion.API.String(),
		"model":      "rdk:builtin:builtin",
		"attributes": map[string]interface{}{"world_state_stores": []interface{}{"late", "world-state"}},
	}
	moveReq := motion.MoveReq{
		ComponentName: "pieceArm",
		Destination: referenceframe.NewPoseInFrame(
			referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}),
		),
	}
	plan := func(r robot.Robot) error {
		ms, err := motion.FromProvider(r, "builtin")
		test.That(t, err, test.ShouldBeNil)
		_, _, err = ms.(*builtIn).plan(ctx, moveReq, logger)
		return err
	}

	// The motion service names two stores and only one exists. It starts, and refuses the move
	// with an error that names the missing store.
	myRobot, err := robotimpl.New(ctx, writeConfig(storeService("world-state"), motionService), nil, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, myRobot.Close(ctx), test.ShouldBeNil) }()
	err = plan(myRobot)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "configured but not available: late")

	// The store is added to the machine. The motion service picks it up and plans again.
	myRobot.Reconfigure(ctx, writeConfig(storeService("world-state"), storeService("late"), motionService))
	test.That(t, plan(myRobot), test.ShouldBeNil)

	// What the late store holds is planned around: a slab in it blocks the same move.
	late, err := worldstatestore.FromProvider(myRobot, "late")
	test.That(t, err, test.ShouldBeNil)
	_, err = late.DoCommand(ctx, map[string]interface{}{wssbuiltin.DoAdd: []interface{}{
		map[string]interface{}{
			"referenceFrame": "slab",
			"poseInObserverFrame": map[string]interface{}{
				"referenceFrame": referenceframe.World,
				"pose":           map[string]interface{}{"z": 370.0, "oZ": 1.0},
			},
			"physicalObject": map[string]interface{}{
				"box": map[string]interface{}{"dimsMm": map[string]interface{}{"x": 2000.0, "y": 2000.0, "z": 20.0}},
			},
		},
	}})
	test.That(t, err, test.ShouldBeNil)
	err = plan(myRobot)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldNotContainSubstring, "refusing to plan")

	// The store is taken away again, and moves are refused again.
	myRobot.Reconfigure(ctx, writeConfig(storeService("world-state"), motionService))
	err = plan(myRobot)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "configured but not available: late")
}

// TestMoveWithStoreConfiguredTransforms asserts that an obstacle listed in the store's config
// blocks a move from the moment the robot starts, with nothing added at runtime.
func TestMoveWithStoreConfiguredTransforms(t *testing.T) {
	raw, err := os.ReadFile("../data/moving_arm.json")
	test.That(t, err, test.ShouldBeNil)
	var cfg map[string]interface{}
	test.That(t, json.Unmarshal(raw, &cfg), test.ShouldBeNil)
	cfg["services"] = []interface{}{
		map[string]interface{}{
			"name":  "world-state",
			"api":   worldstatestore.API.String(),
			"model": "rdk:builtin:builtin",
			"attributes": map[string]interface{}{"transforms": []interface{}{
				map[string]interface{}{
					"referenceFrame": "slab",
					"poseInObserverFrame": map[string]interface{}{
						"referenceFrame": referenceframe.World,
						"pose":           map[string]interface{}{"z": 370.0, "oZ": 1.0},
					},
					"physicalObject": map[string]interface{}{
						"box": map[string]interface{}{"dimsMm": map[string]interface{}{"x": 2000.0, "y": 2000.0, "z": 20.0}},
					},
				},
			}},
		},
		map[string]interface{}{
			"name":       "builtin",
			"api":        motion.API.String(),
			"model":      "rdk:builtin:builtin",
			"attributes": map[string]interface{}{"world_state_stores": []interface{}{"world-state"}},
		},
	}
	raw, err = json.Marshal(cfg)
	test.That(t, err, test.ShouldBeNil)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	test.That(t, os.WriteFile(cfgPath, raw, 0o600), test.ShouldBeNil)

	ms, teardown := setupMotionServiceFromConfig(t, cfgPath)
	defer teardown()

	// The store holds the configured slab, under its reference frame name.
	slab, err := ms.(*builtIn).worldStateStores[0].GetTransform(context.Background(), []byte("slab"), nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, slab.GetPhysicalObject().GetBox().GetDimsMm().GetX(), test.ShouldEqual, 2000)

	// The move that TestMoveWithConfiguredWorldStateStore can plan with an empty store is blocked.
	moveReq := motion.MoveReq{
		ComponentName: "pieceArm",
		Destination: referenceframe.NewPoseInFrame(
			referenceframe.World, spatialmath.NewPoseFromPoint(r3.Vector{X: -600, Y: -400, Z: 460}),
		),
	}
	_, _, err = ms.(*builtIn).plan(context.Background(), moveReq, logging.NewTestLogger(t))
	test.That(t, err, test.ShouldNotBeNil)
}
