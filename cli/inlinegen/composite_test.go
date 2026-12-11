package inlinegen

import (
	"go/parser"
	gotoken "go/token"
	"strings"
	"testing"

	"go.viam.com/test"
)

// sectionFor builds a minimal Go stub section for one API, as the catalog carries it:
// method receivers are the ${inline_...} sentinel the assembler rewrites.
func sectionFor(subtype, importPath, methods string) Section {
	return Section{
		API:             "rdk:component:" + subtype,
		ResourceType:    "component",
		ResourceSubtype: subtype,
		Imports:         "\t\"" + importPath + "\"",
		MainModels:      "resource.APIModel{ " + subtype + ".API, ${inline_module_name_lower}.${inline_model_name_pascal}}",
		Methods:         methods,
	}
}

// method renders one stub method on the sentinel receiver the assembler rewrites.
func method(name, sig, body string) string {
	return "func (s *${inline_module_name_camel}${inline_model_name_pascal}) " + name + sig + " {\n\t" + body + "\n}"
}

func joinMethods(methods ...string) string {
	return strings.Join(methods, "\n\n")
}

const doCommandSig = "(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)"

func substituteNames(content string) string {
	return strings.NewReplacer(
		"${inline_module_name_pascal}", "Combo",
		"${inline_module_name_camel}", "combo",
		"${inline_module_name_lower}", "combomod",
		"${inline_model_name_pascal}", "Device",
		"${inline_module_name}", "combo",
		"${inline_model_name}", "device",
		"${inline_namespace}", "acme",
	).Replace(content)
}

func TestAssembleGoComposite(t *testing.T) {
	// Position collides (float64 vs []float64) -> facades; DoCommand is shared -> one copy on the core.
	motor := sectionFor("motor", "go.viam.com/rdk/components/motor", joinMethods(
		method("DoCommand", doCommandSig, "return nil, errUnimplemented"),
		method("Position", "(ctx context.Context, extra map[string]interface{}) (float64, error)", "return 0, errUnimplemented"),
		method("SetPower", "(ctx context.Context, power float64, extra map[string]interface{}) error", "return errUnimplemented"),
	))
	gantry := sectionFor("gantry", "go.viam.com/rdk/components/gantry", joinMethods(
		method("DoCommand", doCommandSig, "return nil, errUnimplemented"),
		method("Position", "(ctx context.Context, extra map[string]interface{}) ([]float64, error)", "return nil, errUnimplemented"),
	))

	assembled, err := AssembleGoComposite([]Section{motor, gantry})
	test.That(t, err, test.ShouldBeNil)

	src := substituteNames(assembled)

	_, parseErr := parser.ParseFile(gotoken.NewFileSet(), "module.go", src, parser.AllErrors)
	test.That(t, parseErr, test.ShouldBeNil)

	test.That(t, strings.Contains(src, "resource.RegisterMultiAPI("), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "[]resource.API{motor.API, gantry.API}"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "resource.Compose("), test.ShouldBeTrue)

	test.That(t, strings.Contains(src, "type inlineMotorFacade struct {"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "type inlineGantryFacade struct {"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "motor.AsSub(&inlineMotorFacade{"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "gantry.AsSub(&inlineGantryFacade{"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "(float64, error)"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "([]float64, error)"), test.ShouldBeTrue)

	test.That(t, strings.Count(src, "func (s *comboDeviceCore) DoCommand("), test.ShouldEqual, 1)
	test.That(t, strings.Contains(src, "func (s *comboDeviceCore) SetPower("), test.ShouldBeTrue)
	test.That(t, strings.Count(src, " Position("), test.ShouldEqual, 2)
}

func TestAssembleGoCompositeNoCollision(t *testing.T) {
	// camera + sensor share only DoCommand; no collisions -> no facades, both AsSub(core).
	cam := sectionFor("camera", "go.viam.com/rdk/components/camera", method(
		"Image",
		"(ctx context.Context, mimeType string, extra map[string]interface{}) ([]byte, camera.ImageMetadata, error)",
		"return nil, camera.ImageMetadata{}, errUnimplemented",
	))
	sensor := sectionFor("sensor", "go.viam.com/rdk/components/sensor", method(
		"Readings",
		"(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error)",
		"return nil, errUnimplemented",
	))

	assembled, err := AssembleGoComposite([]Section{cam, sensor})
	test.That(t, err, test.ShouldBeNil)
	src := substituteNames(assembled)

	_, parseErr := parser.ParseFile(gotoken.NewFileSet(), "module.go", src, parser.AllErrors)
	test.That(t, parseErr, test.ShouldBeNil)
	test.That(t, strings.Contains(src, "Facade"), test.ShouldBeFalse)
	test.That(t, strings.Contains(src, "camera.AsSub(core)"), test.ShouldBeTrue)
	test.That(t, strings.Contains(src, "sensor.AsSub(core)"), test.ShouldBeTrue)
}

func TestAssembleGoCompositeNeedsTwoAPIs(t *testing.T) {
	_, err := AssembleGoComposite([]Section{sectionFor("motor", "go.viam.com/rdk/components/motor", "")})
	test.That(t, err, test.ShouldNotBeNil)
}

// TestAssembleGoCompositeImportsAndComments covers the import union and doc-comment placement:
// a section import that matches a shell base import must not duplicate it, module is only needed by
// the separate main file, and a colliding method's doc comment follows it into its facade.
func TestAssembleGoCompositeImportsAndComments(t *testing.T) {
	motor := Section{
		API: "rdk:component:motor", ResourceType: "component", ResourceSubtype: "motor",
		Imports: "\t\"context\"\n\t\"errors\"\n\t\"go.viam.com/rdk/logging\"\n\t\"go.viam.com/rdk/resource\"\n" +
			"\tmotor \"go.viam.com/rdk/components/motor\"",
		MainModels: "resource.APIModel{ motor.API, ${inline_module_name_lower}.${inline_model_name_pascal}}",
		Methods: joinMethods(
			method("DoCommand", doCommandSig, "return nil, errUnimplemented"),
			"// Position reports the motor position.\n"+
				method("Position", "(ctx context.Context, extra map[string]interface{}) (float64, error)", "return 0, errUnimplemented"),
		),
	}
	gantry := sectionFor("gantry", "go.viam.com/rdk/components/gantry", joinMethods(
		method("DoCommand", doCommandSig, "return nil, errUnimplemented"),
		method("Position", "(ctx context.Context, extra map[string]interface{}) ([]float64, error)", "return nil, errUnimplemented"),
	))

	assembled, err := AssembleGoComposite([]Section{motor, gantry})
	test.That(t, err, test.ShouldBeNil)
	src := substituteNames(assembled)

	f, parseErr := parser.ParseFile(gotoken.NewFileSet(), "module.go", src, parser.ParseComments)
	test.That(t, parseErr, test.ShouldBeNil)

	imports := map[string]int{}
	for _, imp := range f.Imports {
		imports[imp.Path.Value]++
	}
	for path, count := range imports {
		test.That(t, []any{path, count}, test.ShouldResemble, []any{path, 1})
	}
	test.That(t, imports[`"go.viam.com/rdk/module"`], test.ShouldEqual, 0)

	// Position collides (float64 vs []float64) -> facade; its doc comment rides with the facade
	// method rather than stranding on the previous core method.
	test.That(t, strings.Contains(src,
		"// Position reports the motor position.\nfunc (s *inlineMotorFacade) Position("), test.ShouldBeTrue)
}

// TestAssembleGoCompositeImportCollisions covers a path imported both plain and aliased, and two
// paths that resolve to the same package name. Both must leave one import each so the file compiles.
func TestAssembleGoCompositeImportCollisions(t *testing.T) {
	// vision imports camera plain (for its NamedImage signatures) and pkg/errors (package "errors").
	vision := Section{
		API: "rdk:service:vision", ResourceType: "service", ResourceSubtype: "vision",
		Imports: "\t\"github.com/pkg/errors\"\n\t\"go.viam.com/rdk/components/camera\"\n" +
			"\tvision \"go.viam.com/rdk/services/vision\"",
		MainModels: "resource.APIModel{ vision.API, ${inline_module_name_lower}.${inline_model_name_pascal}}",
		Methods: method("Detections",
			"(ctx context.Context, img *camera.NamedImage, extra map[string]interface{}) error", "return errUnimplemented"),
	}
	// camera imports the same path aliased for its own API registration.
	cam := Section{
		API: "rdk:component:camera", ResourceType: "component", ResourceSubtype: "camera",
		Imports:    "\tcamera \"go.viam.com/rdk/components/camera\"",
		MainModels: "resource.APIModel{ camera.API, ${inline_module_name_lower}.${inline_model_name_pascal}}",
		Methods: method("Images",
			"(ctx context.Context, extra map[string]interface{}) ([]camera.NamedImage, error)", "return nil, errUnimplemented"),
	}

	assembled, err := AssembleGoComposite([]Section{vision, cam})
	test.That(t, err, test.ShouldBeNil)
	src := substituteNames(assembled)

	f, parseErr := parser.ParseFile(gotoken.NewFileSet(), "module.go", src, parser.AllErrors)
	test.That(t, parseErr, test.ShouldBeNil)

	imports := map[string]int{}
	for _, imp := range f.Imports {
		imports[imp.Path.Value]++
	}
	for path, count := range imports {
		test.That(t, []any{path, count}, test.ShouldResemble, []any{path, 1})
	}
	test.That(t, imports[`"github.com/pkg/errors"`], test.ShouldEqual, 0)
	test.That(t, imports[`"go.viam.com/rdk/components/camera"`], test.ShouldEqual, 1)
	test.That(t, imports[`"errors"`], test.ShouldEqual, 1)
}
