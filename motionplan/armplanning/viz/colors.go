package viz

import (
	"maps"
	"slices"
	"strings"

	"github.com/viam-labs/motion-tools/draw"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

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

// FrameColors assigns a color to every frame of fs that carries geometry, by whether it is static,
// moves on its own, or rides on something that does. Frames named in an allowed-collision pair of
// constraints (which may be nil) are drawn see-through.
func FrameColors(
	fs *referenceframe.FrameSystem, inputs referenceframe.FrameSystemInputs, constraints *motionplan.Constraints,
) (map[string]draw.Color, error) {
	return frameColors(fs, inputs, allowedCollisionNames(constraints))
}

// ObstacleColors returns one color per obstacle in worldState, in the order the world state draws
// them.
func ObstacleColors(
	worldState *referenceframe.WorldState,
	fs *referenceframe.FrameSystem,
	inputs referenceframe.FrameSystemInputs,
	constraints *motionplan.Constraints,
) ([]draw.Color, error) {
	return obstacleColors(worldState, fs, inputs, allowedCollisionNames(constraints))
}
