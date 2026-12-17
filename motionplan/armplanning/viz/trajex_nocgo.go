//go:build windows || no_cgo || !viam_rdk_cgo_have_cxx20_rt

package viz

import (
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
)

// timeTrajectory times trajectory for playback. Without cgo there is no trajex, so it always paces
// by opts.FramePeriod.
func timeTrajectory(
	fs *referenceframe.FrameSystem, trajectory motionplan.Trajectory, opts Options, _ logging.Logger,
) ([]pvat, error) {
	return periodTimeTrajectory(fs, trajectory, opts.FramePeriod)
}
