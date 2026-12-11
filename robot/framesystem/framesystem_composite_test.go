package framesystem

import (
	"context"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
)

// kinematicRes implements framesystem.InputEnabled (a kinematic resource); plainRes does not.
type kinematicRes struct {
	resource.Named
	resource.TriviallyCloseable
}

func (kinematicRes) Kinematics(context.Context) (referenceframe.Model, error) { return nil, nil }

func (kinematicRes) CurrentInputs(context.Context) ([]referenceframe.Input, error) { return nil, nil }
func (kinematicRes) GoToInputs(context.Context, ...[]referenceframe.Input) error   { return nil }

type plainRes struct {
	resource.Named
	resource.TriviallyCloseable
}

// modelFramerRes implements framesystem.ModelFramer but not InputEnabled: it has a model, but is not
// actuatable.
type modelFramerRes struct {
	resource.Named
	resource.TriviallyCloseable
}

func (modelFramerRes) Kinematics(context.Context) (referenceframe.Model, error) { return nil, nil }

// shapedRes implements resource.Shaped: it carries geometry but no model.
type shapedRes struct {
	resource.Named
	resource.TriviallyCloseable
}

func (shapedRes) Geometries(context.Context, map[string]interface{}) ([]spatialmath.Geometry, error) {
	return nil, nil
}

// TestBuiltInReconfigureComposite covers how BuiltInReconfigure maps each resource name to its kinematic
// handle. It keeps the kinematic sub even under a non-canonical API, and gives a non-kinematic resource no
// entry.
func TestBuiltInReconfigureComposite(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)

	svcIface, err := New(ctx, resource.Dependencies{}, logger)
	test.That(t, err, test.ShouldBeNil)
	svc := svcIface.(*frameSystemService)

	armAPI := resource.APINamespaceRDK.WithComponentType("arm")
	gantryAPI := resource.APINamespaceRDK.WithComponentType("gantry")
	camAPI := resource.APINamespaceRDK.WithComponentType("camera")

	// "combo": a composite serving arm (kinematic) + camera (non-kinematic).
	comboArm := &kinematicRes{Named: resource.NewName(armAPI, "combo").AsNamed()}
	comboCam := &plainRes{Named: resource.NewName(camAPI, "combo").AsNamed()}
	// "solo": an ordinary resource.
	solo := &plainRes{Named: resource.NewName(camAPI, "solo").AsNamed()}
	// "noncanon": a composite whose kinematic API is not the canonical one, camera (canonical,
	// non-kinematic) + gantry (kinematic). The kinematic sub must still be kept, independent of which
	// API sorts first.
	ncCam := &plainRes{Named: resource.NewName(camAPI, "noncanon").AsNamed()}
	ncGantry := &kinematicRes{Named: resource.NewName(gantryAPI, "noncanon").AsNamed()}

	deps := resource.Dependencies{
		resource.NewName(armAPI, "combo"):       comboArm,
		resource.NewName(camAPI, "combo"):       comboCam,
		resource.NewName(camAPI, "solo"):        solo,
		resource.NewName(camAPI, "noncanon"):    ncCam,
		resource.NewName(gantryAPI, "noncanon"): ncGantry,
	}

	// No error on the duplicate short names.
	err = svc.BuiltInReconfigure(ctx, deps, resource.Config{ConvertedAttributes: &Config{}})
	test.That(t, err, test.ShouldBeNil)

	// The composite is unwrapped to its kinematic (arm) sub, not the opaque wrapper, so its stored
	// InputEnabled handle is that sub.
	test.That(t, svc.components["combo"], test.ShouldEqual, comboArm)
	// A non-kinematic ordinary resource has no inputs entry.
	_, soloPresent := svc.components["solo"]
	test.That(t, soloPresent, test.ShouldBeFalse)
	// The kinematic sub is kept even when it is the non-canonical API (gantry under a camera-canonical
	// composite).
	test.That(t, svc.components["noncanon"], test.ShouldEqual, ncGantry)

	// "duo": a composite of two kinematic APIs, arm + gripper. The arm (sorted first) owns the frame,
	// whatever order the deps map iterates in.
	gripperAPI := resource.APINamespaceRDK.WithComponentType("gripper")
	duoArm := &kinematicRes{Named: resource.NewName(armAPI, "duo").AsNamed()}
	duoGripper := &kinematicRes{Named: resource.NewName(gripperAPI, "duo").AsNamed()}
	deps[resource.NewName(armAPI, "duo")] = duoArm
	deps[resource.NewName(gripperAPI, "duo")] = duoGripper
	for range 50 {
		err = svc.BuiltInReconfigure(ctx, deps, resource.Config{ConvertedAttributes: &Config{}})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, svc.components["duo"], test.ShouldEqual, duoArm)
	}
}

// TestFrameContribution checks the helper that resolves a resource's frame contribution across every API
// it serves: its kinematic (InputEnabled), model (ModelFramer), and shaped (geometry) impls, any of which
// may be nil.
func TestFrameContribution(t *testing.T) {
	armAPI := resource.APINamespaceRDK.WithComponentType("arm")
	gantryAPI := resource.APINamespaceRDK.WithComponentType("gantry")
	camAPI := resource.APINamespaceRDK.WithComponentType("camera")

	// Ordinary kinematic resource: its own kinematic impl, and a ModelFramer too, but not shaped.
	arm := &kinematicRes{Named: resource.NewName(armAPI, "arm").AsNamed()}
	ie, model, shaped := FrameContribution(arm)
	test.That(t, ie, test.ShouldEqual, arm)
	test.That(t, model, test.ShouldEqual, arm)
	test.That(t, shaped, test.ShouldBeNil)

	// Ordinary resource implementing none of the frame interfaces: all nil.
	ie, model, shaped = FrameContribution(&plainRes{Named: resource.NewName(camAPI, "cam").AsNamed()})
	test.That(t, ie, test.ShouldBeNil)
	test.That(t, model, test.ShouldBeNil)
	test.That(t, shaped, test.ShouldBeNil)

	// ModelFramer that is not InputEnabled: a model, no kinematic or shaped impl.
	mf := &modelFramerRes{Named: resource.NewName(camAPI, "mf").AsNamed()}
	ie, model, shaped = FrameContribution(mf)
	test.That(t, ie, test.ShouldBeNil)
	test.That(t, model, test.ShouldEqual, mf)
	test.That(t, shaped, test.ShouldBeNil)

	// Shaped resource: a geometry, no kinematic or model impl.
	shp := &shapedRes{Named: resource.NewName(camAPI, "shp").AsNamed()}
	ie, model, shaped = FrameContribution(shp)
	test.That(t, ie, test.ShouldBeNil)
	test.That(t, model, test.ShouldBeNil)
	test.That(t, shaped, test.ShouldEqual, shp)

	// A composite whose capabilities come from different subs: the gantry sub implements InputEnabled, the
	// camera sub implements resource.Shaped. FrameContribution collects each from whichever sub provides it.
	ncCam := &shapedRes{Named: resource.NewName(camAPI, "noncanon").AsNamed()}
	ncGantry := &kinematicRes{Named: resource.NewName(gantryAPI, "noncanon").AsNamed()}
	ncWrapper := resource.NewMultiAPIResource(
		resource.NewName(camAPI, "noncanon"),
		map[resource.API]resource.Resource{camAPI: ncCam, gantryAPI: ncGantry},
	)
	ie, model, shaped = FrameContribution(ncWrapper)
	test.That(t, ie, test.ShouldEqual, ncGantry)
	test.That(t, model, test.ShouldEqual, ncGantry)
	test.That(t, shaped, test.ShouldEqual, ncCam)
}

// TestCheckSingleKinematic rejects a composite assembled with more than one kinematic (InputEnabled) API and
// accepts one with at most one.
func TestCheckSingleKinematic(t *testing.T) {
	armAPI := resource.APINamespaceRDK.WithComponentType("arm")
	gantryAPI := resource.APINamespaceRDK.WithComponentType("gantry")
	camAPI := resource.APINamespaceRDK.WithComponentType("camera")
	name := resource.NewName(armAPI, "multi")

	// One kinematic API alongside a non-kinematic one: allowed.
	oneKinematic := map[resource.API]resource.Resource{
		armAPI: &kinematicRes{Named: resource.NewName(armAPI, "multi").AsNamed()},
		camAPI: &shapedRes{Named: resource.NewName(camAPI, "multi").AsNamed()},
	}
	test.That(t, CheckSingleKinematic(name, oneKinematic), test.ShouldBeNil)

	// Two kinematic APIs: rejected.
	twoKinematic := map[resource.API]resource.Resource{
		armAPI:    &kinematicRes{Named: resource.NewName(armAPI, "multi").AsNamed()},
		gantryAPI: &kinematicRes{Named: resource.NewName(gantryAPI, "multi").AsNamed()},
	}
	err := CheckSingleKinematic(name, twoKinematic)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "multiple kinematic APIs")
}

// TestSortForFrameOwnership pins the order every short-name-keyed consumer iterates in: short name,
// then API string -- the same API order FrameContribution uses, so all sites agree on the owner.
func TestSortForFrameOwnership(t *testing.T) {
	armAPI := resource.APINamespaceRDK.WithComponentType("arm")
	gripperAPI := resource.APINamespaceRDK.WithComponentType("gripper")
	camAPI := resource.APINamespaceRDK.WithComponentType("camera")
	names := []resource.Name{
		resource.NewName(gripperAPI, "b"),
		resource.NewName(camAPI, "a"),
		resource.NewName(armAPI, "b"),
		resource.NewName(armAPI, "a"),
	}
	SortForFrameOwnership(names)
	test.That(t, names, test.ShouldResemble, []resource.Name{
		resource.NewName(armAPI, "a"),
		resource.NewName(camAPI, "a"),
		resource.NewName(armAPI, "b"),
		resource.NewName(gripperAPI, "b"),
	})
}
