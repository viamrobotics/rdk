package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	armpb "go.viam.com/api/component/arm/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/motionplan"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion/builtin/streaming"
)

// MoveOptionsKey is the key, in a Move request's extra or a DoExecute command, of the joint
// velocity and acceleration limits for each component, keyed by component name. Each value has
// the JSON shape of an arm MoveOptions message, in degrees. Execution only uses them when the
// trajectory moves several components: if every one of those is an arm with limits here that
// supports MoveThroughJointPositionsStreamed, they follow one time-parameterized trajectory
// together instead of moving in lockstep.
const MoveOptionsKey = "move_options"

// moveOptionsFromExtra parses the MoveOptionsKey entry of extra, if any.
func moveOptionsFromExtra(extra map[string]interface{}) (map[string]arm.MoveOptions, error) {
	raw, ok := extra[MoveOptionsKey]
	if !ok {
		return nil, nil
	}
	byName, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("%s must map component names to move options, got %T", MoveOptionsKey, raw)
	}
	out := make(map[string]arm.MoveOptions, len(byName))
	for name, v := range byName {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("%s for %q: %w", MoveOptionsKey, name, err)
		}
		var pbOpts armpb.MoveOptions
		if err := protojson.Unmarshal(b, &pbOpts); err != nil {
			return nil, fmt.Errorf("%s for %q: %w", MoveOptionsKey, name, err)
		}
		out[name] = *arm.MoveOptionsFromProtobuf(&pbOpts)
	}
	return out, nil
}

// coordinatedArmPaths returns each moving component's path when trajectory can be executed as one
// coordinated streamed motion: it moves several components, and every one of them is an arm with
// limits in moveOptions that supports MoveThroughJointPositionsStreamed, in a build with trajex.
// Otherwise it returns nil, and logs why when moveOptions asked for coordinated motion.
func (ms *builtIn) coordinatedArmPaths(
	ctx context.Context,
	trajectory motionplan.Trajectory,
	moveOptions map[string]arm.MoveOptions,
) ([]streaming.ArmPath, error) {
	if len(moveOptions) == 0 {
		return nil, nil
	}
	moving := movingComponents(trajectory)
	if len(moving) < 2 {
		return nil, nil
	}
	fallback := func(reason string, args ...any) ([]streaming.ArmPath, error) {
		ms.logger.CInfof(ctx, "moving %v in lockstep instead of as one streamed trajectory: "+reason, append([]any{moving}, args...)...)
		return nil, nil
	}
	if !streaming.TrajexAvailable {
		return fallback("this build does not include trajex")
	}

	paths := make([]streaming.ArmPath, 0, len(moving))
	for _, name := range moving {
		limits, ok := moveOptions[name]
		if !ok {
			return fallback("%s has no %s", name, MoveOptionsKey)
		}
		a, ok := ms.components[name].(arm.Arm)
		if !ok {
			return fallback("%s is not an arm", name)
		}
		waypoints := make([][]referenceframe.Input, len(trajectory))
		for i, step := range trajectory {
			waypoints[i] = step[name]
		}
		paths = append(paths, streaming.ArmPath{Arm: a, Waypoints: waypoints, Limits: limits})
	}
	for _, p := range paths {
		supported, err := streaming.Supported(ctx, p.Arm)
		if err != nil {
			return nil, fmt.Errorf("checking whether %s supports streamed trajectories: %w", p.Arm.Name().ShortName(), err)
		}
		if !supported {
			return fallback("%s does not implement MoveThroughJointPositionsStreamed", p.Arm.Name().ShortName())
		}
	}
	return paths, nil
}

// movingComponents returns, sorted, the names of the components whose inputs change somewhere
// along trajectory.
func movingComponents(trajectory motionplan.Trajectory) []string {
	if len(trajectory) == 0 {
		return nil
	}
	var names []string
	for name, start := range trajectory[0] {
		if len(start) == 0 {
			continue
		}
		for _, step := range trajectory[1:] {
			if referenceframe.InputsLinfDistance(start, step[name]) > 0 {
				names = append(names, name)
				break
			}
		}
	}
	sort.Strings(names)
	return names
}
