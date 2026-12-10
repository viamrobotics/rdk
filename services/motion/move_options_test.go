package motion_test

import (
	"math"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/services/motion"
)

func TestMoveOptionsFromMap(t *testing.T) {
	with := func(v interface{}) map[string]interface{} {
		return map[string]interface{}{"timeout": 5.0, motion.MoveOptionsKey: v}
	}

	opts, err := motion.MoveOptionsFromMap(with(map[string]interface{}{"max_vel_degs_per_sec": 30, "max_acc_degs_per_sec2": 60.0}))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, opts.MaxVelRads, test.ShouldAlmostEqual, math.Pi/6)
	test.That(t, opts.MaxAccRads, test.ShouldAlmostEqual, math.Pi/3)

	opts, err = motion.MoveOptionsFromMap(with(map[string]interface{}{"max_vel_degs_per_sec": 30}))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, opts.MaxVelRads, test.ShouldAlmostEqual, math.Pi/6)
	test.That(t, opts.MaxAccRads, test.ShouldEqual, 0)

	for _, none := range []map[string]interface{}{nil, {"timeout": 5.0}, with(nil), with(map[string]interface{}{})} {
		opts, err = motion.MoveOptionsFromMap(none)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, opts, test.ShouldBeNil)
	}

	for _, bad := range []interface{}{
		"fast",
		30,
		map[string]interface{}{"max_vel_degs_per_sec": 0},
		map[string]interface{}{"max_vel_degs_per_sec": -5},
		map[string]interface{}{"max_vel_degs_per_sec": "NaN"},
		map[string]interface{}{"max_acc_degs_per_sec2": "Infinity"},
		map[string]interface{}{"max_vel_degs_per_sec": "fast"},
		map[string]interface{}{"max_speed": 30},
		map[string]interface{}{"max_vel_degs_per_sec_joints": []interface{}{30, 30}},
		map[string]interface{}{"max_acc_degs_per_sec2_joints": []interface{}{30, 30}},
		map[string]interface{}{"max_tcp_speed": 1},
	} {
		opts, err = motion.MoveOptionsFromMap(with(bad))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, opts, test.ShouldBeNil)
	}
}
