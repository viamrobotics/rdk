package viz

import (
	"math"
	"time"

	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
)

const (
	// DefaultVelocityLimit is the per-joint velocity, in rad/s, NewDefaultOptions plays plans back at.
	DefaultVelocityLimit = 1.0
	// DefaultAccelerationLimit is the per-joint acceleration, in rad/s^2, NewDefaultOptions plays plans
	// back at.
	DefaultAccelerationLimit = 1.0
	// DefaultPathTolerance is how far, in radians, trajex may cut a corner of the path.
	DefaultPathTolerance = 0.5 * math.Pi / 180

	defaultFramePeriod = 5 * time.Millisecond

	// periodInterpolationResolution is how finely a straight line in joint space between two
	// waypoints is subdivided when pacing by frame period.
	periodInterpolationResolution = 2
)

// JointLimits are the limits of one frame (for example an arm), one entry per degree of freedom in
// the frame's order. A nil slice falls back to TrajexLimits' scalar value for every joint.
type JointLimits struct {
	// Velocity is each joint's maximum speed.
	Velocity []float64
	// Acceleration is each joint's maximum acceleration.
	Acceleration []float64
}

// TrajexLimits bound the motion trajex plans when retiming a plan for playback. Velocity and
// Acceleration apply to every joint of every frame, unless PerFrame overrides them.
type TrajexLimits struct {
	// Velocity is the maximum speed of a joint, in rad/s.
	Velocity float64
	// Acceleration is the maximum acceleration of a joint, in rad/s^2.
	Acceleration float64
	// PathTolerance is how far, in radians, the motion may deviate from the planned path to blend
	// corners.
	PathTolerance float64
	// PerFrame overrides Velocity and Acceleration for the frames (resource names, such as an arm's)
	// it names. Frames it names that a plan doesn't move are ignored, so a map covering a whole robot
	// can be reused across plans.
	PerFrame map[string]JointLimits
}

// NewJointLimitsFromFrame reads the velocity and acceleration limits a frame's kinematics declare
// for each of its joints. A frame either declares both for every joint or declares none: it is
// decided by whether the first joint has a MaxVelocity. If it doesn't, every joint gets
// fallbackVelocity and fallbackAcceleration. If it does, the declared values are copied verbatim,
// negative ones included, and a joint missing one panics on the nil dereference. A frame without
// joints gets no limits.
func NewJointLimitsFromFrame(frame referenceframe.Frame, fallbackVelocity, fallbackAcceleration float64) JointLimits {
	dofs := frame.DoF()
	if len(dofs) == 0 {
		return JointLimits{}
	}

	declared := dofs[0].MaxVelocity != nil
	joints := JointLimits{Velocity: make([]float64, len(dofs)), Acceleration: make([]float64, len(dofs))}
	for jointIdx, limit := range dofs {
		if declared {
			joints.Velocity[jointIdx] = *limit.MaxVelocity
			joints.Acceleration[jointIdx] = *limit.MaxAcceleration
		} else {
			joints.Velocity[jointIdx] = fallbackVelocity
			joints.Acceleration[jointIdx] = fallbackAcceleration
		}
	}

	return joints
}

// NewTrajexLimitsFromFrameSystem returns limits with PerFrame set from every frame of fs that has
// joints (see NewJointLimitsFromFrame). defaultVelocity and defaultAcceleration are both the
// scalar limits and what frames that declare none get. PathTolerance is DefaultPathTolerance.
func NewTrajexLimitsFromFrameSystem(fs *referenceframe.FrameSystem, defaultVelocity, defaultAcceleration float64) TrajexLimits {
	limits := TrajexLimits{
		Velocity:      defaultVelocity,
		Acceleration:  defaultAcceleration,
		PathTolerance: DefaultPathTolerance,
		PerFrame:      map[string]JointLimits{},
	}

	for _, name := range fs.FrameNames() {
		frame := fs.Frame(name)
		if len(frame.DoF()) == 0 {
			continue
		}

		limits.PerFrame[name] = NewJointLimitsFromFrame(frame, defaultVelocity, defaultAcceleration)
	}

	return limits
}

// DefaultTrajexLimits returns limits slow enough to be safe for most arms.
func DefaultTrajexLimits() TrajexLimits {
	return TrajexLimits{
		Velocity:      DefaultVelocityLimit,
		Acceleration:  DefaultAccelerationLimit,
		PathTolerance: DefaultPathTolerance,
	}
}

// pvat is the state of every frame at one instant of a timed trajectory.
type pvat struct {
	// Time is seconds since the start of the trajectory.
	Time         float64
	Position     referenceframe.FrameSystemInputs
	Velocity     referenceframe.FrameSystemInputs
	Acceleration referenceframe.FrameSystemInputs
}

// periodTimeTrajectory is the timing used when trajex isn't. It subdivides each step of the
// trajectory and spaces every resulting position framePeriod apart. It does not model velocity or
// acceleration, so those are nil.
func periodTimeTrajectory(
	fs *referenceframe.FrameSystem, trajectory motionplan.Trajectory, framePeriod time.Duration,
) ([]pvat, error) {
	var timed []pvat
	add := func(position referenceframe.FrameSystemInputs) {
		timed = append(timed, pvat{Time: float64(len(timed)) * framePeriod.Seconds(), Position: position})
	}

	for idx, waypoint := range trajectory {
		if idx > 0 {
			midPoints, err := motionplan.InterpolateSegmentFS(
				&motionplan.SegmentFS{
					//nolint:gosec
					StartConfiguration: trajectory[idx-1].ToLinearInputs(),
					EndConfiguration:   waypoint.ToLinearInputs(),
					FS:                 fs,
				}, periodInterpolationResolution,
			)
			if err != nil {
				return nil, err
			}

			for _, midPoint := range midPoints {
				add(midPoint.ToFrameSystemInputs())
			}
		}

		add(waypoint)
	}

	return timed, nil
}
