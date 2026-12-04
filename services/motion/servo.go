package motion

import (
	"github.com/golang/geo/r3"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/spatialmath"
)

// StreamMoveState mirrors pb.StreamMoveState.
type StreamMoveState int

// The servo states.
const (
	StreamMoveStateUnspecified StreamMoveState = iota
	StreamMoveStateRunning
	StreamMoveStateConverged
	// StreamMoveStateStalled: no progress for a second while out of tolerance (jammed, or chasing an
	// unreachable target). The session keeps running.
	StreamMoveStateStalled
	StreamMoveStateStopped
	StreamMoveStateStoppedTimeout
	StreamMoveStateFaulted
)

// StreamMoveLimit mirrors pb.StreamMoveLimit.
type StreamMoveLimit int

// The servo limits.
const (
	StreamMoveLimitUnspecified StreamMoveLimit = iota
	StreamMoveLimitJointPosition
	StreamMoveLimitJointSpeed
	StreamMoveLimitTCPSpeed
	StreamMoveLimitSingularity
)

// StreamMoveConfig is StreamMove's Init. Nil pointers take the implementation's defaults: a 2000 ms
// dead-man, and no step bounds.
type StreamMoveConfig struct {
	Limits                  *arm.MoveOptions
	MaxAngularVelDegsPerSec *float64
	TimeoutMs               *uint32
	MaxTargetStepMM         *float64
	MaxTargetStepDeg        *float64
}

// StreamMoveUpdate is one command. With Pose set, it is a pose target and the velocities are its
// feed-forward; otherwise it is a velocity command. A nil velocity is zero. Frame applies to all
// of them; "" is world.
//
// A velocity command over the session's limits is rejected; a pose's feed-forward over them is
// scaled down to them and the pose accepted.
type StreamMoveUpdate struct {
	Pose              spatialmath.Pose
	LinearMMPerSec    *r3.Vector
	AngularDegsPerSec *r3.Vector
	Frame             string
}

// StreamMoveStarted is the session's first response: the effective limits.
type StreamMoveStarted struct {
	Limits                  arm.MoveOptions
	MaxAngularVelDegsPerSec float64
	TimeoutMs               uint32
	RateHz                  float64
}

// StreamMoveStatus acknowledges an update (Ack set) or reports a state change (Ack nil).
type StreamMoveStatus struct {
	State     StreamMoveState
	ErrMM     float64
	ErrDeg    float64
	Ack       *uint64
	Rejected  *string
	LimitedBy []StreamMoveLimit
}

// StreamMoveResponse is one message to the client: exactly one field is set.
type StreamMoveResponse struct {
	Started *StreamMoveStarted
	Status  *StreamMoveStatus
}
