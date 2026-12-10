package motion

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	armpb "go.viam.com/api/component/arm/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"go.viam.com/rdk/components/arm"
)

// MoveOptionsKey is the key in a Move's extra, or beside DoExecute in a DoCommand, that limits how fast
// the builtin motion service moves arms. Its value has the fields of the arm API's MoveOptions, of which
// the speed and acceleration for all joints are supported:
//
//	{"move_options": {"max_vel_degs_per_sec": 30, "max_acc_degs_per_sec2": 60}}
const MoveOptionsKey = "move_options"

// MoveOptionsFromMap returns the move options under MoveOptionsKey in m, or nil if there are none.
func MoveOptionsFromMap(m map[string]interface{}) (*arm.MoveOptions, error) {
	raw, ok := m[MoveOptionsKey]
	if !ok || raw == nil {
		return nil, nil
	}
	js, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("bad %s: %w", MoveOptionsKey, err)
	}
	var pb armpb.MoveOptions
	if err := protojson.Unmarshal(js, &pb); err != nil {
		return nil, fmt.Errorf("bad %s: %w", MoveOptionsKey, err)
	}
	if len(pb.MaxVelDegsPerSecJoints) > 0 || len(pb.MaxAccDegsPerSec2Joints) > 0 || pb.MaxTcpSpeed != nil {
		return nil, errors.New(MoveOptionsKey + " supports only max_vel_degs_per_sec and max_acc_degs_per_sec2")
	}
	if pb.MaxVelDegsPerSec == nil && pb.MaxAccDegsPerSec2 == nil {
		return nil, nil
	}
	for name, v := range map[string]*float64{
		"max_vel_degs_per_sec": pb.MaxVelDegsPerSec, "max_acc_degs_per_sec2": pb.MaxAccDegsPerSec2,
	} {
		if v != nil && (!(*v > 0) || math.IsInf(*v, 0)) {
			return nil, fmt.Errorf("%s.%s must be a positive number", MoveOptionsKey, name)
		}
	}
	return arm.MoveOptionsFromProtobuf(&pb), nil
}
