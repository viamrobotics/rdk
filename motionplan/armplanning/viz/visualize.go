// Package viz renders scenes and the plans through them in the motion-tools visualizer.
package viz

import (
	"context"
	"fmt"
	"time"

	vizapi "github.com/viam-labs/motion-tools/client/api"
	"github.com/viam-labs/motion-tools/draw"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

// Options tunes Visualize and DrawScene, which ignore the fields that only apply to a plan. The
// zero value draws the scene and animates the plan, without clearing the visualizer first, with the
// visualizer's default colors and paced by FramePeriod. NewDefaultOptions has different defaults.
type Options struct {
	// ClearScene removes everything already in the visualizer before drawing. Leave it false to
	// redraw in place when the same scene is already displayed.
	ClearScene bool
	// ShowShadows leaves a static copy of every moving frame at each step of the plan, alternating
	// colors to show ordering, as breadcrumbs for the animation.
	ShowShadows bool
	// TrajexTiming plays the plan back at the speed trajex would execute it, within Limits. Without
	// it, or if trajex can't time the plan, or in builds without cgo, playback is paced by
	// FramePeriod.
	TrajexTiming bool
	// Limits bound the motion when TrajexTiming is set.
	Limits TrajexLimits
	// FramePeriod is the pause after drawing each animation frame when playback isn't retimed by
	// trajex. Defaults to 5ms.
	FramePeriod time.Duration
	// ColorByMotion colors frames and obstacles by what they are (see FrameColors and
	// ObstacleColors). Leave it false for the visualizer's default colors.
	ColorByMotion bool
	// Constraints names the geometry the planner is allowed to collide with, which ColorByMotion
	// draws see-through. Visualize defaults it to the scene's constraints.
	Constraints *motionplan.Constraints
	// GoalPosesID and GoalPosesName identify the goal pose arrows in the visualizer. Reusing the
	// same ID across calls updates the arrows in place instead of adding a new set.
	GoalPosesID   string
	GoalPosesName string
}

// NewDefaultOptions returns Options that clear the visualizer first, color by motion, and retime the
// plan with trajex at DefaultTrajexLimits, falling back to FramePeriod pacing where trajex is
// unavailable. Turn TrajexTiming off to always pace by FramePeriod.
func NewDefaultOptions() Options {
	return Options{
		ClearScene:    true,
		ColorByMotion: true,
		TrajexTiming:  true,
		Limits:        DefaultTrajexLimits(),
		FramePeriod:   defaultFramePeriod,
	}
}

// Scene is what a plan is drawn against.
type Scene struct {
	FrameSystem *referenceframe.FrameSystem
	WorldState  *referenceframe.WorldState
	// Start is the configuration the scene is first drawn at.
	Start referenceframe.FrameSystemInputs
	// Goals are the poses to draw as arrows, which may be expressed in any frame of FrameSystem.
	Goals []referenceframe.FrameSystemPoses
	// Constraints names the geometry the planner is allowed to collide with. Options.Constraints
	// takes precedence.
	Constraints *motionplan.Constraints
}

// Visualize draws scene's world state, its frame system at the start configuration and its goal
// poses, then animates the frame system along plan's trajectory. A nil plan draws only the static
// scene. If ctx is cancelled, drawing stops and ctx's error is returned.
func Visualize(
	ctx context.Context, scene Scene, plan motionplan.Plan, opts Options, logger logging.Logger,
) error {
	if opts.FramePeriod == 0 {
		opts.FramePeriod = defaultFramePeriod
	}

	startInputs := scene.Start
	if opts.Constraints == nil {
		opts.Constraints = scene.Constraints
	}
	frameColors, obstacleColors, err := sceneColors(scene.FrameSystem, scene.WorldState, startInputs, opts)
	if err != nil {
		return err
	}
	if err := drawScene(scene.FrameSystem, scene.WorldState, startInputs, opts.ClearScene, frameColors, obstacleColors); err != nil {
		return err
	}
	if err := drawGoalPoses(scene, opts); err != nil {
		return err
	}

	if plan == nil {
		return nil
	}
	trajectory := plan.Trajectory()
	if opts.ShowShadows {
		if err := drawShadows(ctx, scene.FrameSystem, trajectory); err != nil {
			return err
		}
	}

	timed, err := timeTrajectory(scene.FrameSystem, trajectory, opts, logger)
	if err != nil {
		return err
	}
	if len(timed) == 0 {
		return nil
	}

	logger.Infof("Rendering motion plan. Num steps: %d Frames: %d Duration: %.2fs",
		len(trajectory), len(timed), timed[len(timed)-1].Time)
	playbackStart := time.Now()
	for _, state := range timed {
		// Wait to an absolute deadline so draw latency doesn't stretch the playback.
		deadline := playbackStart.Add(time.Duration(state.Time * float64(time.Second)))
		if err := drawFrame(ctx, scene.FrameSystem, state.Position, frameColors, deadline); err != nil {
			return err
		}
	}

	return nil
}

// DrawScene draws the obstacles of worldState and the frame system fs at inputs. Obstacles whose
// parent frame moves with inputs are placed according to inputs, so callers decide what
// configuration the scene reflects.
func DrawScene(
	fs *referenceframe.FrameSystem,
	worldState *referenceframe.WorldState,
	inputs referenceframe.FrameSystemInputs,
	opts Options,
) error {
	frameColors, obstacleColors, err := sceneColors(fs, worldState, inputs, opts)
	if err != nil {
		return err
	}

	return drawScene(fs, worldState, inputs, opts.ClearScene, frameColors, obstacleColors)
}

func sceneColors(
	fs *referenceframe.FrameSystem,
	worldState *referenceframe.WorldState,
	inputs referenceframe.FrameSystemInputs,
	opts Options,
) (map[string]draw.Color, []draw.Color, error) {
	if !opts.ColorByMotion {
		return nil, nil, nil
	}

	frameColors, err := FrameColors(fs, inputs, opts.Constraints)
	if err != nil {
		return nil, nil, err
	}
	obstacleColors, err := ObstacleColors(worldState, fs, inputs, opts.Constraints)
	if err != nil {
		return nil, nil, err
	}
	return frameColors, obstacleColors, nil
}

func drawScene(
	fs *referenceframe.FrameSystem,
	worldState *referenceframe.WorldState,
	inputs referenceframe.FrameSystemInputs,
	clearScene bool,
	frameColors map[string]draw.Color,
	obstacleColors []draw.Color,
) error {
	if clearScene {
		if _, err := vizapi.RemoveAll(); err != nil {
			return err
		}
	}
	if _, err := vizapi.DrawWorldState(vizapi.DrawWorldStateOptions{
		WorldState:  worldState,
		FrameSystem: fs,
		Inputs:      inputs,
		Colors:      obstacleColors,
	}); err != nil {
		return err
	}

	_, err := vizapi.DrawFrameSystem(vizapi.DrawFrameSystemOptions{
		FrameSystem: fs,
		Inputs:      inputs,
		Colors:      frameColors,
	})
	return err
}

// drawFrame waits until deadline, then draws the frame system at inputs.
func drawFrame(
	ctx context.Context,
	fs *referenceframe.FrameSystem,
	inputs referenceframe.FrameSystemInputs,
	colors map[string]draw.Color,
	deadline time.Time,
) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}

	_, err := vizapi.DrawFrameSystem(vizapi.DrawFrameSystemOptions{
		FrameSystem: fs,
		Inputs:      inputs,
		Colors:      colors,
	})
	return err
}

func drawGoalPoses(scene Scene, opts Options) error {
	var goalPoses []spatialmath.Pose
	for _, goal := range scene.Goals {
		for _, poseValue := range goal {
			poseInWorldFrame := poseValue.Transform(
				referenceframe.NewPoseInFrame(scene.FrameSystem.World().Name(), spatialmath.NewZeroPose()),
			).(*referenceframe.PoseInFrame)
			goalPoses = append(goalPoses, poseInWorldFrame.Pose())
		}
	}

	_, err := vizapi.DrawPosesAsArrows(vizapi.DrawPosesAsArrowsOptions{
		ID:     opts.GoalPosesID,
		Name:   opts.GoalPosesName,
		Poses:  goalPoses,
		Colors: []draw.Color{draw.ColorFromName("blue")},
	})
	return err
}

// drawShadows draws each trajectory step as a static copy of the moving frames' geometries.
func drawShadows(ctx context.Context, fs *referenceframe.FrameSystem, trajectory motionplan.Trajectory) error {
	shadowColors := []string{"blue", "red"}
	for idx, inputs := range trajectory {
		if err := ctx.Err(); err != nil {
			return err
		}

		gifs, err := referenceframe.FrameSystemGeometries(fs, inputs)
		if err != nil {
			return err
		}
		shadowColor := draw.ColorFromName(shadowColors[idx%len(shadowColors)])

		for frameName, gif := range gifs {
			if classifyFrame(fs, frameName) == frameStatic {
				continue
			}

			// Unique labels keep the shadows from colliding with the animated frame system.
			shadowGeometries := make([]spatialmath.Geometry, len(gif.Geometries()))
			colors := make([]draw.Color, len(shadowGeometries))
			for geomIdx, geom := range gif.Geometries() {
				shadowGeom := geom.Transform(spatialmath.NewZeroPose())
				shadowGeom.SetLabel(fmt.Sprintf("shadow_%d_%s_%d", idx, geom.Label(), geomIdx))
				shadowGeometries[geomIdx] = shadowGeom
				colors[geomIdx] = shadowColor
			}
			if _, err := vizapi.DrawGeometriesInFrame(vizapi.DrawGeometriesInFrameOptions{
				Geometries: referenceframe.NewGeometriesInFrame(gif.Parent(), shadowGeometries),
				Colors:     colors,
			}); err != nil {
				return err
			}
		}
	}

	return nil
}
