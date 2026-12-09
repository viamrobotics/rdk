//go:build windows || no_cgo || !viam_rdk_cgo_have_cxx20_rt

package armplanning

import (
	"errors"

	"go.viam.com/rdk/referenceframe"
)

func timeTrajectory(
	_ []referenceframe.FrameSystemInputs, _, _, _ float64,
) ([]referenceframe.FrameSystemInputs, []float64, error) {
	return nil, nil, errors.New("trajex timing requires the viam_rdk_cgo_have_cxx20_rt build tag")
}
