package builtin

import (
	"context"
	"math"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/services/motion/builtin/streaming"
	"go.viam.com/rdk/testutils/inject"
)

func twoJointModel(t *testing.T, limits string) referenceframe.Model {
	t.Helper()
	m, err := referenceframe.UnmarshalModelJSON([]byte(`{
		"name": "two",
		"links": [
			{"id": "base", "parent": "world", "translation": {"x": 0, "y": 0, "z": 0}},
			{"id": "l1", "parent": "j1", "translation": {"x": 100, "y": 0, "z": 0}},
			{"id": "l2", "parent": "j2", "translation": {"x": 100, "y": 0, "z": 0}}
		],
		"joints": [
			{"id": "j1", "type": "revolute", "parent": "base", "axis": {"x": 0, "y": 0, "z": 1}, "min": -90, "max": 90`+limits+`},
			{"id": "j2", "type": "revolute", "parent": "l1", "axis": {"x": 0, "y": 0, "z": 1}, "min": -90, "max": 90`+limits+`}
		]
	}`), "two")
	test.That(t, err, test.ShouldBeNil)
	return m
}

func TestJointLimitsFromKinematics(t *testing.T) {
	ctx := context.Background()
	withLimits := inject.NewArm("a")
	withLimits.KinematicsFunc = func(context.Context) (referenceframe.Model, error) {
		return twoJointModel(t, `, "max_velocity": 30, "max_acceleration": 60`), nil
	}
	vel, acc := jointLimits(ctx, withLimits, 2)
	test.That(t, vel[0], test.ShouldAlmostEqual, 30*math.Pi/180)
	test.That(t, vel[1], test.ShouldAlmostEqual, 30*math.Pi/180)
	test.That(t, acc[0], test.ShouldAlmostEqual, 60*math.Pi/180)

	defVel, defAcc := streaming.DefaultJointLimits(2)

	without := inject.NewArm("b")
	without.KinematicsFunc = func(context.Context) (referenceframe.Model, error) {
		return twoJointModel(t, ""), nil
	}
	vel, acc = jointLimits(ctx, without, 2)
	test.That(t, vel, test.ShouldResemble, defVel)
	test.That(t, acc, test.ShouldResemble, defAcc)

	velocityOnly := inject.NewArm("c")
	velocityOnly.KinematicsFunc = func(context.Context) (referenceframe.Model, error) {
		return twoJointModel(t, `, "max_velocity": 30`), nil
	}
	vel, _ = jointLimits(ctx, velocityOnly, 2)
	test.That(t, vel, test.ShouldResemble, defVel)

	vel, _ = jointLimits(ctx, withLimits, 3)
	test.That(t, vel, test.ShouldResemble, func() []float64 { v, _ := streaming.DefaultJointLimits(3); return v }())
}
