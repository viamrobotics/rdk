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
	motor := sectionFor("motor", "go.viam.com/rdk/components/motor", strings.Join([]string{
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {\n\treturn nil, errUnimplemented\n}",
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) Position(ctx context.Context, extra map[string]interface{}) (float64, error) {\n\treturn 0, errUnimplemented\n}",
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) SetPower(ctx context.Context, power float64, extra map[string]interface{}) error {\n\treturn errUnimplemented\n}",
	}, "\n\n"))
	gantry := sectionFor("gantry", "go.viam.com/rdk/components/gantry", strings.Join([]string{
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {\n\treturn nil, errUnimplemented\n}",
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) Position(ctx context.Context, extra map[string]interface{}) ([]float64, error) {\n\treturn nil, errUnimplemented\n}",
	}, "\n\n"))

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
	cam := sectionFor("camera", "go.viam.com/rdk/components/camera",
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) Image(ctx context.Context, mimeType string, extra map[string]interface{}) ([]byte, camera.ImageMetadata, error) {\n\treturn nil, camera.ImageMetadata{}, errUnimplemented\n}")
	sensor := sectionFor("sensor", "go.viam.com/rdk/components/sensor",
		"func (s *${inline_module_name_camel}${inline_model_name_pascal}) Readings(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {\n\treturn nil, errUnimplemented\n}")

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
