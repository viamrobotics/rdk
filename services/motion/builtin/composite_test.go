package builtin

import (
	"context"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/components/arm"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/gantry"
	"go.viam.com/rdk/components/gripper"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
)

// TestReconfigureCompositeComponentOwner: a composite surfaces once per API under one short name.
// ms.components must hold its kinematic owner (first InputEnabled sub in sorted API order), never
// whichever sub the deps map yields last, and a kinematic sub beats a non-kinematic one.
func TestReconfigureCompositeComponentOwner(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	duoArm := inject.NewArm("duo")
	duoGripper := inject.NewGripper("duo")
	mixArm := inject.NewArm("mix")
	mixCam := inject.NewCamera("mix")
	// camera sorts before gantry: the kinematic gantry must still win.
	ncCam := inject.NewCamera("noncanon")
	ncGantry := inject.NewGantry("noncanon")

	deps := resource.Dependencies{
		arm.Named("duo"):         duoArm,
		gripper.Named("duo"):     duoGripper,
		arm.Named("mix"):         mixArm,
		camera.Named("mix"):      mixCam,
		camera.Named("noncanon"): ncCam,
		gantry.Named("noncanon"): ncGantry,
	}
	conf := resource.Config{ConvertedAttributes: &Config{}}
	svc, err := NewBuiltIn(ctx, deps, conf, logger)
	test.That(t, err, test.ShouldBeNil)
	ms := svc.(*builtIn)
	for range 50 {
		test.That(t, ms.BuiltInReconfigure(ctx, deps, conf), test.ShouldBeNil)
		test.That(t, ms.components["duo"], test.ShouldEqual, duoArm)
		test.That(t, ms.components["mix"], test.ShouldEqual, mixArm)
		test.That(t, ms.components["noncanon"], test.ShouldEqual, ncGantry)
	}
}
