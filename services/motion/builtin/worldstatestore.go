package builtin

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	commonpb "go.viam.com/api/common/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/structpb"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/worldstatestore"
	"go.viam.com/rdk/spatialmath"
)

// This file feeds the configured world state stores into planning. Every `Move` reads the stores
// afresh and plans around what they hold, in addition to any world state the request carries.
//
// A stored transform's geometry, unless the transform is marked visual only, becomes an
// obstacle. A stored transform becomes a frame if it has no geometry, or if another stored
// transform is parented to it. So a transform can be parented to any frame the frame system has
// and to any other stored transform, while a store full of obstacles in the world frame adds no
// frames at all.
//
// The geometry is deliberately not left on the frame. The planner treats a frame's geometry as
// part of the robot rather than as an obstacle, and with stored geometry in that role it failed
// to find paths that it finds when the same geometry is an obstacle.
//
// A `Move` is refused if it cannot be planned around everything the configured stores hold: a
// store is unavailable or cannot be read, or one of its obstacles cannot be placed. Naming a
// store in the config is a statement that its obstacles matter, and a move planned as though
// they were not there could drive the arm through one. What costs no obstacle, such as a frame
// whose name is already taken, is logged and skipped.
//
// A builtin store in this process is read directly, as one snapshot. Any other store is read
// through the world state store API, one transform at a time.
//
// This is deliberately naive: the stores are read one after another on every `Move`, nothing is
// cached, and only `Move` consults the stores. Each of those is a known follow-up rather than an
// oversight.

// originSuffix is what the frame system appends to a transform's name for the frame that holds
// the transform's pose. The frame with the transform's own name sits on top of that one, and is
// what things are parented to. The frames made here for stored transforms are paired the same way.
const originSuffix = "_origin"

// storeReadTimeout bounds reading one store through the world state store API. It is a variable
// so that tests can shorten it.
var storeReadTimeout = 5 * time.Second

// storeLink is one transform read from a world state store.
type storeLink struct {
	store string
	link  *referenceframe.LinkInFrame
	// visualOnly is set for a transform that is marked as not to be planned around. Its link has
	// no geometry, whether or not the transform has one.
	visualOnly bool
}

// withStoreWorldState adds what the configured world state stores hold to a move's world. Frames
// are added to `frameSys`, which is the move's own, built from the robot and the request.
// Obstacles are returned in a world state that also has the request's. The request's world state
// is never modified, and is returned as it came if the stores add no obstacles.
//
// It returns an error, which refuses the move, if any obstacle the stores hold would be left out.
func (ms *builtIn) withStoreWorldState(
	ctx context.Context, request *referenceframe.WorldState, frameSys *referenceframe.FrameSystem,
) (*referenceframe.WorldState, error) {
	if len(ms.missingWorldStateStores) > 0 {
		return nil, fmt.Errorf("refusing to plan without the obstacles of world state stores that are configured but not available: %s",
			strings.Join(ms.missingWorldStateStores, ", "))
	}
	if len(ms.worldStateStores) == 0 {
		return request, nil
	}

	// Every store is read before anything is placed, so that a transform can be parented to one
	// from a store that is listed after its own.
	var links []storeLink
	for _, store := range ms.worldStateStores {
		storeLinks, err := ms.readStore(ctx, store)
		if err != nil {
			return nil, fmt.Errorf("refusing to plan without the obstacles of world state store %q, which could not be read: %w",
				store.Name().Name, err)
		}
		links = append(links, storeLinks...)
	}
	numFrames := ms.addStoreFrames(ctx, links, frameSys)

	// A world state's obstacle labels have to be unique. The request's are left alone, and a
	// stored obstacle that would repeat a label is given another.
	labels := request.ObstacleNames()
	if labels == nil {
		labels = make(map[string]bool)
	}
	obstacles := slices.Clone(request.Obstacles())
	for _, entry := range links {
		link := entry.link
		if link.Geometry() == nil {
			continue
		}
		if frameSys.Frame(link.Parent()) == nil {
			return nil, fmt.Errorf("refusing to plan without obstacle %q of world state store %q, whose parent frame %q does not exist",
				link.Name(), entry.store, link.Parent())
		}

		// The transform's pose is baked into the geometry. The planner later moves it from the
		// parent frame into the world frame.
		geometry := link.Geometry().Transform(link.Pose())
		label := link.Name()
		for suffix := 2; labels[label]; suffix++ {
			label = fmt.Sprintf("%s#%d", link.Name(), suffix)
		}
		labels[label] = true
		geometry.SetLabel(label)
		obstacles = append(obstacles, referenceframe.NewGeometriesInFrame(link.Parent(), []spatialmath.Geometry{geometry}))
	}
	numObstacles := len(obstacles) - len(request.Obstacles())
	ms.logger.CDebugw(ctx, "Read the world state stores for a move", "numObstacles", numObstacles, "numFrames", numFrames)
	if numObstacles == 0 {
		return request, nil
	}

	merged, err := referenceframe.NewWorldState(obstacles, request.Transforms())
	if err != nil {
		return nil, fmt.Errorf("refusing to plan without the obstacles of the world state stores, which could not be added: %w", err)
	}
	return merged, nil
}

// addStoreFrames adds a frame to the frame system for each stored transform that needs one, and
// returns how many it added. `links` is in the order the stores are configured.
//
// A frame name has one definition: the frame system's own, which covers the robot and the
// request, else that of the store listed first in the config among those that define it. A later
// definition is skipped, and what is parented to that name attaches to the definition that stood.
func (ms *builtIn) addStoreFrames(ctx context.Context, links []storeLink, frameSys *referenceframe.FrameSystem) int {
	isParent := make(map[string]bool, len(links))
	for _, entry := range links {
		isParent[entry.link.Parent()] = true
	}

	// Decide which definition of each name stands before looking at parents, so that the answer
	// depends only on the order of the stores.
	var pending []storeLink
	definedBy := make(map[string]string)
	for _, entry := range links {
		name := entry.link.Name()
		// A transform with a geometry is only a frame if something is parented to it. One that is
		// visual only is no different, though its link has lost the geometry.
		hasGeometry := entry.link.Geometry() != nil || entry.visualOnly
		switch {
		case hasGeometry && !isParent[name]:
		case frameSys.Frame(name) != nil || frameSys.Frame(name+originSuffix) != nil:
			ms.logger.CWarnw(ctx, "Not making a frame for a world state store transform named like an existing frame",
				"store", entry.store, "transform", name)
		case definedBy[name] != "" || definedBy[name+originSuffix] != "":
			ms.logger.CWarnw(ctx, "Not making a frame for a world state store transform whose name another transform already defines",
				"store", entry.store, "transform", name, "definedByStore", definedBy[name])
		default:
			definedBy[name], definedBy[name+originSuffix] = entry.store, entry.store
			pending = append(pending, entry)
		}
	}

	// A frame is added once its parent exists. Repeating until nothing more is added handles
	// transforms parented to each other, in whatever order and store they were listed.
	numAdded := 0
	for added := true; added; {
		added = false
		remaining := pending[:0]
		for _, entry := range pending {
			parent := frameSys.Frame(entry.link.Parent())
			if parent == nil {
				remaining = append(remaining, entry)
				continue
			}
			origin, err := referenceframe.NewStaticFrame(entry.link.Name()+originSuffix, entry.link.Pose())
			if err == nil {
				err = frameSys.AddFrame(origin, parent)
			}
			if err == nil {
				err = frameSys.AddFrame(referenceframe.NewZeroStaticFrame(entry.link.Name()), origin)
			}
			if err != nil {
				ms.logger.CWarnw(ctx, "Failed to make a frame for a world state store transform",
					"store", entry.store, "transform", entry.link.Name(), "err", err)
				continue
			}
			numAdded++
			added = true
		}
		pending = remaining
	}
	for _, entry := range pending {
		// An obstacle parented to this transform has no frame to be in, and that refuses the move.
		ms.logger.CWarnw(ctx, "Not making a frame for a world state store transform whose parent frame does not exist",
			"store", entry.store, "transform", entry.link.Name(), "parent", entry.link.Parent())
	}
	return numAdded
}

// transformSnapshotter is implemented by a world state store that can hand over everything it
// holds at once. The builtin store does, when it runs in this process. The transforms are the
// store's own and must not be modified.
type transformSnapshotter interface {
	Snapshot() []*commonpb.Transform
}

// readStore returns the transforms of one store as links. The link of a transform that is marked
// visual only has no geometry. Any transform that cannot be read or converted is an error: it
// might be an obstacle.
func (ms *builtIn) readStore(ctx context.Context, store worldstatestore.Service) ([]storeLink, error) {
	storeName := store.Name().Name
	transforms, err := storeTransforms(ctx, store)
	if err != nil {
		return nil, err
	}

	ret := make([]storeLink, 0, len(transforms))
	for _, transform := range transforms {
		link, err := referenceframe.LinkInFrameFromTransformProtobuf(withGeometryCenter(transform))
		if err != nil {
			return nil, fmt.Errorf("transform %q is malformed: %w", transform.GetUuid(), err)
		}
		visualOnly := ms.isVisualOnly(ctx, storeName, transform)
		if visualOnly {
			link = referenceframe.NewLinkInFrame(link.Parent(), link.Pose(), link.Name(), nil)
		}
		ret = append(ret, storeLink{store: storeName, link: link, visualOnly: visualOnly})
	}
	return ret, nil
}

// storeTransforms returns everything one store holds, or an error if any of it could not be
// read. The transforms may be the store's own, so they are read and never modified.
func storeTransforms(ctx context.Context, store worldstatestore.Service) ([]*commonpb.Transform, error) {
	// A store in this process that offers a snapshot is read in one step: no copies, and no
	// chance of seeing half of a change. That is the builtin store.
	if snapshotter, ok := store.(transformSnapshotter); ok {
		return snapshotter.Snapshot(), nil
	}

	// Any other store, such as one in a module or on a remote, only has the world state store
	// API, where every call is a round trip and the transforms can change between calls. The
	// whole read is bounded, so that a store which does not answer fails the move promptly.
	ctx, cancel := context.WithTimeout(ctx, storeReadTimeout)
	defer cancel()
	uuids, err := store.ListUUIDs(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("listing its transforms: %w", err)
	}

	ret := make([]*commonpb.Transform, 0, len(uuids))
	for _, uuid := range uuids {
		transform, err := store.GetTransform(ctx, uuid, nil)
		if err != nil {
			return nil, fmt.Errorf("getting transform %q, after %d of %d: %w", uuid, len(ret), len(uuids), err)
		}
		if transform == nil {
			return nil, fmt.Errorf("getting transform %q: the store listed it but returned nothing", uuid)
		}
		ret = append(ret, transform)
	}
	return ret, nil
}

// isVisualOnly reports whether a transform's metadata marks it as not to be planned around. Only
// a boolean true does. Anything else leaves the transform an obstacle, which is the safe reading
// of a value that was probably meant as true.
func (ms *builtIn) isVisualOnly(ctx context.Context, storeName string, transform *commonpb.Transform) bool {
	value, ok := transform.GetMetadata().GetFields()[worldstatestore.VisualOnlyMetadataKey]
	if !ok {
		return false
	}
	if _, isBool := value.GetKind().(*structpb.Value_BoolValue); !isBool {
		ms.logger.CWarnw(ctx, "A world state store transform's visual_only is not a boolean. Treating it as an obstacle.",
			"store", storeName, "transform", transform.GetReferenceFrame(), "value", value.AsInterface())
		return false
	}
	return value.GetBoolValue()
}

// withGeometryCenter gives a transform's geometry an identity center when it has none, which
// converting the geometry requires. The transform may be the store's own, so it is not modified:
// the transform and its geometry are copied, and the copies share everything else, such as the
// points of a point cloud, with the originals.
func withGeometryCenter(transform *commonpb.Transform) *commonpb.Transform {
	if transform.GetPhysicalObject() == nil || transform.GetPhysicalObject().GetCenter() != nil {
		return transform
	}
	ret := shallowCopy(transform)
	ret.PhysicalObject = shallowCopy(transform.GetPhysicalObject())
	ret.PhysicalObject.Center = &commonpb.Pose{OZ: 1}
	return ret
}

// shallowCopy returns a new message with the fields of `msg`, sharing their memory with it.
func shallowCopy[T proto.Message](msg T) T {
	ret := msg.ProtoReflect().New()
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		ret.Set(fd, value)
		return true
	})
	return ret.Interface().(T)
}
