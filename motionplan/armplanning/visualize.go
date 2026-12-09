package armplanning

import (
	"context"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	viz "github.com/viam-labs/motion-tools/client/api"
	vizServer "github.com/viam-labs/motion-tools/client/server"
	"github.com/viam-labs/motion-tools/draw"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

func visualize(req *PlanRequest, plan motionplan.Plan, mylog *log.Logger, showPoses bool) error {
	defer vizServer.Stop()

	renderFramePeriod := 5 * time.Millisecond

	// Limits applied to every joint when retiming the trajectory for playback.
	const (
		trajexVelocityLimit     = 1.0 // rad/s
		trajexAccelerationLimit = 1.0 // rad/s^2
		trajexPathTolerance     = 0.5 * math.Pi / 180
	)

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
		for idx, wp := range plan.Trajectory() {
			gifs, err := referenceframe.FrameSystemGeometries(req.FrameSystem, wp)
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

	// Retime the path with trajex so playback matches what a real arm would do. If that is
	// unavailable, fall back to a fixed frame period between waypoints.
	samples, sampleTimes, err := timeTrajectory(
		plan.Trajectory(), trajexVelocityLimit, trajexAccelerationLimit, trajexPathTolerance)
	if err != nil {
		mylog.Println("Not retiming with trajex, using fixed frame period:", err)
	} else {
		mylog.Printf("Rendering motion plan with trajex timing. Samples: %d Duration: %.2fs",
			len(samples), sampleTimes[len(sampleTimes)-1])
		playbackStart := time.Now()
		for idx, sample := range samples {
			if _, err := viz.DrawFrameSystem(viz.DrawFrameSystemOptions{
				FrameSystem: req.FrameSystem,
				Inputs:      sample,
				Colors:      colors,
			}); err != nil {
				return err
			}

			// Sleep to an absolute deadline so draw latency doesn't stretch the playback.
			time.Sleep(time.Until(playbackStart.Add(time.Duration(sampleTimes[idx] * float64(time.Second)))))
		}
		return nil
	}

	// Now animate through the path
	for idx, wp := range plan.Trajectory() {
		if idx > 0 {
			midPoints, err := motionplan.InterpolateSegmentFS(
				&motionplan.SegmentFS{
					StartConfiguration: plan.Trajectory()[idx-1].ToLinearInputs(),
					EndConfiguration:   wp.ToLinearInputs(),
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
			Inputs:      wp,
			Colors:      colors,
		}); err != nil {
			return err
		}

		if idx == 0 {
			mylog.Println("Rendering motion plan. Num steps:", len(plan.Trajectory()))
		}

		time.Sleep(renderFramePeriod)
	}

	return nil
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
func drawScene(req *PlanRequest, inputs referenceframe.FrameSystemInputs, colors map[string]draw.Color) error {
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

func drawGoalPoses(req *PlanRequest) error {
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
