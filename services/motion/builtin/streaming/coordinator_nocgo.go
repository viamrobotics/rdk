//go:build windows || no_cgo || !viam_rdk_cgo_have_cxx20_rt

package streaming

import (
	"context"
	"errors"

	arm "go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion"
	"go.viam.com/rdk/services/motion/builtin/streaming/diagnostics"
)

// Run is the fallback for builds without trajex (windows, no_cgo, or missing the
// viam_rdk_cgo_have_cxx20_rt opt-in): arm streaming is unavailable, so a session
// fails immediately with a clear error instead of at link time.
func Run(
	ctx context.Context,
	logger logging.Logger,
	a arm.Arm,
	opts StreamOptions,
	jpCh <-chan []referenceframe.Input,
	seed []referenceframe.Input,
	diagnostics *diagnostics.SingleSessionDiagnostics,
	acks chan<- motion.TempStreamResponse,
) error {
	return errors.New("arm streaming requires a cgo build with trajex support (build tag viam_rdk_cgo_have_cxx20_rt)")
}

// TrajexAvailable reports whether this build includes trajex, which RunTrajectory needs.
const TrajexAvailable = false

// RunTrajectory is the fallback for builds without trajex: callers check TrajexAvailable first.
func RunTrajectory(ctx context.Context, logger logging.Logger, paths []ArmPath) error {
	return errors.New("coordinated arm trajectories require a cgo build with trajex support (build tag viam_rdk_cgo_have_cxx20_rt)")
}
