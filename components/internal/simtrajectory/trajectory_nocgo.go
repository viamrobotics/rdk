//go:build windows || no_cgo || !viam_rdk_cgo_have_cxx20_rt

package simtrajectory

import (
	"go.viam.com/rdk/logging"
)

// NewGenerator returns the no-cgo fallback. The fake ignores
// accelLimit and pathTolerance; see fakeTrajectoryGenerator's docs.
func NewGenerator(logger logging.Logger) Generator {
	return newFakeTrajectoryGenerator(logger)
}
