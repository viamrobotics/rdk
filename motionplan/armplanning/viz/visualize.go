// Package viz renders plan requests and their plans in the motion-tools visualizer.
package viz

import (
	"context"
	"fmt"
	"time"

	vizapi "github.com/viam-labs/motion-tools/client/api"
	"github.com/viam-labs/motion-tools/draw"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/motionplan/armplanning"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/spatialmath"
)

const defaultFramePeriod = 5 * time.Millisecond

// Options tunes Visualize. The zero value draws the scene and animates the plan, without clearing
// the visualizer first and with the visualizer's default colors.
type Options struct {
	// ClearScene removes everything already in the visualizer before drawing. Leave it false to
	// redraw in place when the same scene is already displayed.
	ClearScene bool
	// ShowShadows leaves a static copy of every moving frame at each step of the plan, alternating
	// colors to show ordering.
	ShowShadows bool
	// FramePeriod is the pause after drawing each animation frame. Defaults to 5ms.
	FramePeriod time.Duration
	// ColorByMotion colors frames and obstacles by what they are (see FrameColors and
	// ObstacleColors). Leave it false for the visualizer's default colors.
	ColorByMotion bool
	// GoalPosesID and GoalPosesName identify the goal pose arrows in the visualizer. Reusing the
	// same ID across calls updates the arrows in place instead of adding a new set.
	GoalPosesID   string
	GoalPosesName string
}

// Visualize draws req's world state, its frame system at the start configuration and its goal
// poses, then animates the frame system along plan's trajectory. A nil plan draws only the static
// scene. If ctx is cancelled, drawing stops and ctx's error is returned.
func Visualize(
	ctx context.Context, req *armplanning.PlanRequest, plan motionplan.Plan, opts Options, logger logging.Logger,
) error {
	framePeriod := opts.FramePeriod
	if framePeriod == 0 {
		framePeriod = defaultFramePeriod
	}

	startInputs := req.StartState.Configuration()
	var frameColors map[string]draw.Color
	var obstacleColors []draw.Color
	if opts.ColorByMotion {
		var err error
		frameColors, err = FrameColors(req, startInputs)
		if err != nil {
			return err
		}
		obstacleColors, err = ObstacleColors(req, startInputs)
		if err != nil {
			return err
		}
	}

	if opts.ClearScene {
		if _, err := vizapi.RemoveAll(); err != nil {
			return err
		}
	}
	if _, err := vizapi.DrawWorldState(vizapi.DrawWorldStateOptions{
		WorldState:  req.GetWorldState(),
		FrameSystem: req.FrameSystem,
		Inputs:      startInputs,
		Colors:      obstacleColors,
	}); err != nil {
		return err
	}
	if _, err := vizapi.DrawFrameSystem(vizapi.DrawFrameSystemOptions{
		FrameSystem: req.FrameSystem,
		Inputs:      startInputs,
		Colors:      frameColors,
	}); err != nil {
		return err
	}
	if err := drawGoalPoses(ctx, req, opts); err != nil {
		return err
	}

	if plan == nil {
		return nil
	}
	trajectory := plan.Trajectory()
	if opts.ShowShadows {
		if err := drawShadows(ctx, req.FrameSystem, trajectory); err != nil {
			return err
		}
	}

	for idx := range trajectory {
		if idx > 0 {
			midPoints, err := motionplan.InterpolateSegmentFS(
				&motionplan.SegmentFS{
					StartConfiguration: trajectory[idx-1].ToLinearInputs(),
					EndConfiguration:   trajectory[idx].ToLinearInputs(),
					FS:                 req.FrameSystem,
				}, 2,
			)
			if err != nil {
				return err
			}

			for _, midPoint := range midPoints {
				if err := drawFrame(ctx, req.FrameSystem, midPoint.ToFrameSystemInputs(), frameColors, framePeriod); err != nil {
					return err
				}
			}
		}

		if err := drawFrame(ctx, req.FrameSystem, trajectory[idx], frameColors, framePeriod); err != nil {
			return err
		}
		if idx == 0 {
			logger.Infof("Rendering motion plan. Num steps: %d", len(trajectory))
		}
	}

	return nil
}

func drawFrame(
	ctx context.Context,
	fs *referenceframe.FrameSystem,
	inputs referenceframe.FrameSystemInputs,
	colors map[string]draw.Color,
	framePeriod time.Duration,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := vizapi.DrawFrameSystem(vizapi.DrawFrameSystemOptions{
		FrameSystem: fs,
		Inputs:      inputs,
		Colors:      colors,
	}); err != nil {
		return err
	}

	timer := time.NewTimer(framePeriod)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func drawGoalPoses(ctx context.Context, req *armplanning.PlanRequest, opts Options) error {
	var goalPoses []spatialmath.Pose
	for _, goalPlanState := range req.Goals {
		poses, err := goalPlanState.FilteredPoses(ctx, req.FrameSystem)
		if err != nil {
			return err
		}

		for _, poseValue := range poses {
			poseInWorldFrame := poseValue.Transform(
				referenceframe.NewPoseInFrame(req.FrameSystem.World().Name(), spatialmath.NewZeroPose()),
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

// isMovingFrame reports whether the frame, or any ancestor of it, has a degree of freedom.
func isMovingFrame(fs *referenceframe.FrameSystem, name string) bool {
	frame := fs.Frame(name)
	if frame == nil {
		return false
	}
	if len(frame.DoF()) > 0 {
		return true
	}

	parent, err := fs.Parent(frame)
	for parent != nil && err == nil {
		if len(parent.DoF()) > 0 {
			return true
		}
		parent, err = fs.Parent(parent)
	}
	return false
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
			if !isMovingFrame(fs, frameName) {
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
