package cli

import (
	"encoding/json"
	"go/parser"
	gotoken "go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"go.viam.com/test"

	"go.viam.com/rdk/cli/module_generate/modulegen"
	gen "go.viam.com/rdk/cli/module_generate/scripts"
)

// inlinePlaceholders names a module the way the inline-module catalog does. The app
// substitutes the placeholders after rendering.
var inlinePlaceholders = modulegen.ModuleInputs{
	Namespace:       "${inline_namespace}",
	ModuleName:      "${inline_module_name}",
	ModelName:       "${inline_model_name}",
	ModulePascal:    "${inline_module_name_pascal}",
	ModuleCamel:     "${inline_module_name_camel}",
	ModuleLowercase: "${inline_module_name_lower}",
	ModelPascal:     "${inline_model_name_pascal}",
}

// comboDevice names a module the way viam module generate does.
var comboDevice = modulegen.ModuleInputs{
	Namespace:       "acme",
	ModuleName:      "combo",
	ModelName:       "device",
	ModulePascal:    "Combo",
	ModuleCamel:     "combo",
	ModuleLowercase: "combomod",
	ModelPascal:     "Device",
}

const comboDeviceReceiver = "comboDevice"

var kinematicCatalogAPIs = []string{"rdk:component:arm", "rdk:component:gantry", "rdk:component:gripper"}

// TestCompositeGoModulesBuild assembles composites from the real catalog stubs and compiles them
// against this checkout: every pair of APIs in both orders, and every API at once.
func TestCompositeGoModulesBuild(t *testing.T) {
	root := rdkRoot(t)
	bundle := goBundleWithFakeTidy(t, root, "v1.2.3")
	modules, err := inlineModules(golang)
	test.That(t, err, test.ShouldBeNil)
	pairs := placeholderPairs(modules[0])

	sections := map[string]gen.CompositeSection{}
	var apis, nonKinematic []string
	for api, stub := range bundle.StubSections {
		catalogJSON, err := json.Marshal(stub)
		test.That(t, err, test.ShouldBeNil)
		var section gen.CompositeSection
		test.That(t, json.Unmarshal(catalogJSON, &section), test.ShouldBeNil)
		sections[api] = section
		apis = append(apis, api)
		if !slices.Contains(kinematicCatalogAPIs, api) {
			nonKinematic = append(nonKinematic, api)
		}
	}
	sort.Strings(apis)
	sort.Strings(nonKinematic)
	for _, api := range kinematicCatalogAPIs {
		test.That(t, apis, test.ShouldContain, api)
	}

	assemble := func(t *testing.T, apis []string) string {
		t.Helper()
		selected := make([]gen.CompositeSection, len(apis))
		for i, api := range apis {
			selected[i] = sections[api]
		}
		assembled, err := gen.RenderGoComposite(inlinePlaceholders, selected, true)
		if err != nil {
			t.Fatalf("%v: %v", apis, err)
		}
		// Every API has DoCommand and Status. A facade's copy would answer only that API's calls.
		for _, shared := range []string{"Facade) DoCommand(", "Facade) Status("} {
			if strings.Contains(assembled, shared) {
				t.Fatalf("%v: shared method is on a facade: %s", apis, shared)
			}
		}
		return restoreGeneratorNames(assembled, pairs)
	}

	build := func(t *testing.T, dir, modulePath string) {
		t.Helper()
		goMod := "module " + modulePath + "\n\ngo 1.26.10\n\nrequire go.viam.com/rdk v0.0.0\n\nreplace go.viam.com/rdk => " + root + "\n"
		test.That(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644), test.ShouldBeNil)
		copyGoSum(t, root, dir)
		cmd := exec.CommandContext(t.Context(), "go", "build", "-mod=mod", "./...")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("composites failed to build: %v\n%s", err, out)
		}
	}

	writeFile := func(t *testing.T, path, content string) {
		t.Helper()
		test.That(t, os.MkdirAll(filepath.Dir(path), 0o750), test.ShouldBeNil)
		test.That(t, os.WriteFile(path, []byte(content), 0o644), test.ShouldBeNil)
	}

	everyAPIWith := func(kinematic string) []string {
		all := append(slices.Clone(nonKinematic), kinematic)
		sort.Strings(all)
		return all
	}

	t.Run("module.go", func(t *testing.T) {
		composites := map[string][]string{}
		for _, first := range apis {
			for _, second := range apis {
				if first == second {
					continue
				}
				pair := []string{first, second}
				if slices.Contains(kinematicCatalogAPIs, first) && slices.Contains(kinematicCatalogAPIs, second) {
					_, err := gen.RenderGoComposite(inlinePlaceholders, []gen.CompositeSection{sections[first], sections[second]}, true)
					test.That(t, err, test.ShouldNotBeNil)
					continue
				}
				composites[strings.ReplaceAll(first+"__"+second, ":", "_")] = pair
			}
		}
		for _, kinematic := range kinematicCatalogAPIs {
			all := everyAPIWith(kinematic)
			name := "all_with_" + strings.ReplaceAll(kinematic, ":", "_")
			composites[name] = all
			reversed := slices.Clone(all)
			slices.Reverse(reversed)
			composites[name+"_reversed"] = reversed
		}

		dir := t.TempDir()
		for name, apis := range composites {
			writeFile(t, filepath.Join(dir, name, "module.go"), assemble(t, apis))
		}
		build(t, dir, "example.com/inlinecheck")
	})

	t.Run("main.go", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "module.go"), assemble(t, everyAPIWith("rdk:component:arm")))
		mainGo, err := gen.RenderGoCompositeMain(inlinePlaceholders)
		test.That(t, err, test.ShouldBeNil)
		writeFile(t, filepath.Join(dir, "cmd", "module", "main.go"), restoreGeneratorNames(mainGo, pairs))
		// The catalog shell's CLI entrypoint calls the exported constructor.
		writeFile(t, filepath.Join(dir, "cmd", "cli", "main.go"), restoreGeneratorNames(bundle.Shell["cmd/cli/main.go"], pairs))
		build(t, dir, restoreGeneratorNames("${inline_module_name_lower}", pairs))
	})

	t.Run("comments match the single-API shell", func(t *testing.T) {
		composite, err := gen.RenderGoComposite(inlinePlaceholders, []gen.CompositeSection{
			sections["rdk:component:sensor"], sections["rdk:component:button"],
		}, true)
		test.That(t, err, test.ShouldBeNil)
		commentLines := func(source string) []string {
			var lines []string
			inBlock := false
			for _, line := range strings.Split(source, "\n") {
				line = strings.TrimSpace(line)
				switch {
				case strings.HasPrefix(line, "/*"):
					inBlock = !strings.Contains(line, "*/")
				case strings.HasPrefix(line, "*/"):
					inBlock = false
				case line != "" && (inBlock || strings.HasPrefix(line, "//")):
					lines = append(lines, line)
				}
			}
			return lines
		}
		compositeComments := commentLines(composite)
		for _, line := range commentLines(bundle.Shell["module.go"]) {
			// Example regions are filled only for the single-API generic example.
			if strings.Contains(line, "inline-example:") {
				continue
			}
			if !slices.ContainsFunc(compositeComments, func(c string) bool { return strings.HasPrefix(c, line) }) {
				t.Errorf("composite shell is missing the single-API shell comment %q", line)
			}
		}
	})
}

const (
	doCommandSig = "(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error)"
	statusSig    = "(ctx context.Context) (map[string]interface{}, error)"
	extraSig     = "(ctx context.Context, extra map[string]interface{}) "
)

func stubMethod(name, sig, body string) string {
	return stubMethodOn(comboDeviceReceiver, name, sig, body)
}

func stubMethodOn(receiver, name, sig, body string) string {
	return "func (s *" + receiver + ") " + name + sig + " {\n\t" + body + "\n}"
}

func componentSection(subtype string, methods ...string) gen.CompositeSection {
	return gen.CompositeSection{
		API:     "rdk:component:" + subtype,
		Imports: "\t\"go.viam.com/rdk/components/" + strings.ReplaceAll(subtype, "_", "") + "\"",
		Methods: strings.Join(methods, "\n\n"),
	}
}

func withImports(section gen.CompositeSection, lines ...string) gen.CompositeSection {
	section.Imports += "\n\t" + strings.Join(lines, "\n\t")
	return section
}

func assembleComposite(t *testing.T, sections ...gen.CompositeSection) string {
	t.Helper()
	src, err := gen.RenderGoComposite(comboDevice, sections, false)
	test.That(t, err, test.ShouldBeNil)
	_, err = parser.ParseFile(gotoken.NewFileSet(), "module.go", src, parser.AllErrors)
	test.That(t, err, test.ShouldBeNil)
	return src
}

func importLines(src string) []string {
	_, block, _ := strings.Cut(src, "import (\n")
	block, _, _ = strings.Cut(block, "\n)")
	var lines []string
	for _, line := range strings.Split(block, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestCompositeCollidingMethodsGetFacades(t *testing.T) {
	motor := componentSection("motor",
		stubMethod("DoCommand", doCommandSig, "return nil, errUnimplemented"),
		"// Position reports the motor position.\n"+
			stubMethod("Position", extraSig+"(float64, error)", "return 0, errUnimplemented"),
		stubMethod("SetPower", "(ctx context.Context, power float64, extra map[string]interface{}) error", "return errUnimplemented"),
	)
	gantry := componentSection("gantry",
		stubMethod("DoCommand", doCommandSig, "return nil, errUnimplemented"),
		stubMethod("Position", extraSig+"([]float64, error)", "return nil, errUnimplemented"),
		stubMethod("Home", extraSig+"(bool, error)", "return false, errUnimplemented"),
	)

	src := assembleComposite(t, motor, gantry)

	test.That(t, src, test.ShouldContainSubstring, "[]resource.API{motor.API, gantry.API}")
	test.That(t, src, test.ShouldContainSubstring, "type motorFacade struct {\n\t*comboDeviceCore\n}")
	test.That(t, src, test.ShouldContainSubstring, "type gantryFacade struct {\n\t*comboDeviceCore\n}")
	test.That(t, src, test.ShouldContainSubstring, "motor.AsSub(&motorFacade{comboDeviceCore: core}),")
	test.That(t, src, test.ShouldContainSubstring, "gantry.AsSub(&gantryFacade{comboDeviceCore: core}),")
	test.That(t, src, test.ShouldContainSubstring,
		"// Position reports the motor position.\nfunc (s *motorFacade) Position(")
	test.That(t, src, test.ShouldContainSubstring, "func (s *gantryFacade) Position(")
	test.That(t, strings.Count(src, " Position("), test.ShouldEqual, 2)

	test.That(t, strings.Count(src, "func (s *comboDeviceCore) DoCommand("), test.ShouldEqual, 1)
	test.That(t, src, test.ShouldNotContainSubstring, "inline")
	test.That(t, src, test.ShouldContainSubstring, "func (s *comboDeviceCore) SetPower(")
	test.That(t, src, test.ShouldContainSubstring, "func (s *comboDeviceCore) Home(")
}

func TestCompositeSameTypesAreNotACollision(t *testing.T) {
	sensor := componentSection("sensor",
		stubMethod("DoCommand", doCommandSig, "return nil, errUnimplemented"),
		stubMethod("Status", statusSig, "return nil, errUnimplemented"),
	)
	// Same types as sensor, spelled with any and other parameter names.
	button := componentSection("button",
		stubMethod("DoCommand", "(c context.Context, command map[string]any) (map[string]any, error)", "return nil, errUnimplemented"),
		stubMethod("Status", "(c context.Context) (map[string]any, error)", "return nil, errUnimplemented"),
	)

	src := assembleComposite(t, sensor, button)

	test.That(t, src, test.ShouldNotContainSubstring, "Facade")
	test.That(t, strings.Count(src, ") DoCommand("), test.ShouldEqual, 1)
	test.That(t, strings.Count(src, ") Status("), test.ShouldEqual, 1)
}

func TestCompositeShellOwnsNameAndClose(t *testing.T) {
	sensor := componentSection("sensor",
		stubMethod("Name", "() resource.Name", "return s.name"),
		stubMethod("Close", "(ctx context.Context) error", "return nil"),
	)
	button := componentSection("button", stubMethod("Push", extraSig+"error", "return errUnimplemented"))

	src := assembleComposite(t, sensor, button)

	test.That(t, src, test.ShouldNotContainSubstring, ") Name(")
	test.That(t, strings.Count(src, ") Close("), test.ShouldEqual, 1)
}

func TestCompositeHelperTypesStayOnTheCore(t *testing.T) {
	pinClient := "type pinClient struct {\n\t*" + comboDeviceReceiver + "\n\tpin string\n}"
	board := componentSection("board",
		stubMethod("PinByName", "(name string) (board.Pin, error)",
			"return &pinClient{"+comboDeviceReceiver+": s, pin: name}, nil"),
		stubMethod("Status", statusSig, "return nil, errUnimplemented"),
		pinClient,
		stubMethodOn("pinClient", "Name", "() string", `return ""`),
		stubMethodOn("pinClient", "Position", "() int", "return 0"),
		stubMethod("Position", extraSig+"(int, error)", "return 0, errUnimplemented"),
	)
	motor := componentSection("motor",
		stubMethod("Status", statusSig, "return nil, errUnimplemented"),
		stubMethod("Position", extraSig+"(float64, error)", "return 0, errUnimplemented"),
	)

	for _, sections := range [][]gen.CompositeSection{{board, motor}, {motor, board}} {
		src := assembleComposite(t, sections...)

		test.That(t, src, test.ShouldContainSubstring, "type pinClient struct {\n\t*comboDeviceCore\n")
		test.That(t, src, test.ShouldContainSubstring, "func (s *pinClient) Name() string {")
		test.That(t, src, test.ShouldContainSubstring, "func (s *pinClient) Position() int {")
		test.That(t, src, test.ShouldContainSubstring, "&pinClient{comboDeviceCore: s, pin: name}")
		test.That(t, src, test.ShouldContainSubstring, "func (s *boardFacade) Position(")
		test.That(t, src, test.ShouldContainSubstring, "func (s *motorFacade) Position(")
		test.That(t, strings.Count(src, ") Status("), test.ShouldEqual, 1)
	}
}

func TestCompositeCommentsFollowTheirMethod(t *testing.T) {
	sensor := componentSection("sensor",
		stubMethod("Readings", extraSig+"(map[string]interface{}, error)", "return nil, errUnimplemented"),
		"// DoCommand runs a custom command.\n"+stubMethod("DoCommand", doCommandSig,
			"// inline-example:do-command\n\treturn nil, errUnimplemented\n\t// inline-example:do-command-end"),
	)
	button := componentSection("button", stubMethod("Push", extraSig+"error", "return errUnimplemented"))

	src := assembleComposite(t, sensor, button)

	test.That(t, src, test.ShouldContainSubstring, "errUnimplemented\n}\n\n"+
		"// DoCommand runs a custom command.\nfunc (s *comboDeviceCore) DoCommand(")
	test.That(t, src, test.ShouldContainSubstring,
		"\t// inline-example:do-command\n\treturn nil, errUnimplemented\n\t// inline-example:do-command-end\n}")
}

func TestCompositeImports(t *testing.T) {
	shell := []string{`"context"`, `"errors"`, `"go.viam.com/rdk/logging"`, `"go.viam.com/rdk/resource"`}
	readings := stubMethod("Readings", extraSig+"(map[string]interface{}, error)", "return nil, errUnimplemented")

	for _, tc := range []struct {
		name     string
		sections []gen.CompositeSection
		imports  []string
		contains []string
	}{
		{
			name: "shell imports and unused imports are not repeated",
			sections: []gen.CompositeSection{
				withImports(componentSection("sensor", readings),
					`"context"`, `"errors"`, `"time"`, `"go.viam.com/rdk/logging"`, `"go.viam.com/rdk/resource"`),
				componentSection("button"),
			},
			imports: append(shell[:2:2], `"go.viam.com/rdk/components/button"`, `"go.viam.com/rdk/components/sensor"`,
				shell[2], shell[3]),
		},
		{
			name: "a redundant alias is dropped",
			sections: []gen.CompositeSection{
				{API: "rdk:component:sensor", Imports: `sensor "go.viam.com/rdk/components/sensor"`, Methods: readings},
				componentSection("button"),
			},
			imports: append(shell[:2:2], `"go.viam.com/rdk/components/button"`, `"go.viam.com/rdk/components/sensor"`,
				shell[2], shell[3]),
		},
		{
			name: "one path under two names keeps the first name",
			sections: []gen.CompositeSection{
				withImports(componentSection("sensor", stubMethod("Mesh", "() *commonpb.Mesh", "return nil")),
					`commonpb "go.viam.com/api/common/v1"`),
				withImports(componentSection("button", stubMethod("Transform", "() *commonPB.Transform", "return &commonPB.Transform{}")),
					`commonPB "go.viam.com/api/common/v1"`),
			},
			imports: append(shell[:2:2], `commonpb "go.viam.com/api/common/v1"`, `"go.viam.com/rdk/components/button"`,
				`"go.viam.com/rdk/components/sensor"`, shell[2], shell[3]),
			contains: []string{"Transform() *commonpb.Transform {\n\treturn &commonpb.Transform{}"},
		},
		{
			name: "an unused import that shares a name is dropped",
			sections: []gen.CompositeSection{
				withImports(componentSection("sensor", readings), `"github.com/pkg/errors"`),
				componentSection("button"),
			},
			imports: append(shell[:2:2], `"go.viam.com/rdk/components/button"`, `"go.viam.com/rdk/components/sensor"`,
				shell[2], shell[3]),
		},
		{
			name: "two used paths that share a name both stay",
			sections: []gen.CompositeSection{
				withImports(componentSection("sensor", stubMethod("Wrap", "(err error) error", `return errors.Wrap(err, "sensor")`)),
					`"github.com/pkg/errors"`),
				withImports(componentSection("button", stubMethod("Point", "() geo.Point", "return geo.Point{}")), `"example.com/a/geo"`),
				withImports(componentSection("encoder", stubMethod("Other", "() geo.Point", "return geo.Point{}")), `"example.com/b/geo"`),
				withImports(componentSection("servo", stubMethod("Third", "() geo.Point", "return geo.Point{}")), `"example.com/c/b/geo"`),
			},
			imports: append(shell[:2:2], `"example.com/a/geo"`, `bgeo "example.com/b/geo"`, `bgeo2 "example.com/c/b/geo"`,
				`pkgerrors "github.com/pkg/errors"`, `"go.viam.com/rdk/components/button"`, `"go.viam.com/rdk/components/encoder"`,
				`"go.viam.com/rdk/components/sensor"`, `"go.viam.com/rdk/components/servo"`, shell[2], shell[3]),
			contains: []string{
				`return pkgerrors.Wrap(err, "sensor")`,
				"Point() geo.Point {\n\treturn geo.Point{}",
				"Other() bgeo.Point {\n\treturn bgeo.Point{}",
				"Third() bgeo2.Point {\n\treturn bgeo2.Point{}",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := assembleComposite(t, tc.sections...)
			test.That(t, importLines(src), test.ShouldResemble, tc.imports)
			for _, want := range tc.contains {
				test.That(t, src, test.ShouldContainSubstring, want)
			}
		})
	}
}

func TestCompositeAPIPackageAliasIsKept(t *testing.T) {
	sw := gen.CompositeSection{
		API:     "rdk:component:switch",
		Imports: `sw "go.viam.com/rdk/components/switch"`,
		Methods: stubMethod("SetPosition", "(ctx context.Context, position uint32) error", "return errUnimplemented"),
	}
	movementSensor := componentSection("movement_sensor",
		stubMethod("Properties", extraSig+"(*movementsensor.Properties, error)", "return nil, errUnimplemented"))
	camera := componentSection("camera", stubMethod("Properties", "(ctx context.Context) (camera.Properties, error)",
		"return camera.Properties{}, errUnimplemented"))

	src := assembleComposite(t, sw, movementSensor, camera)

	test.That(t, src, test.ShouldContainSubstring, "[]resource.API{sw.API, movementsensor.API, camera.API}")
	test.That(t, src, test.ShouldContainSubstring, "sw.AsSub(core),")
	test.That(t, src, test.ShouldContainSubstring, "movementsensor.AsSub(&movementSensorFacade{comboDeviceCore: core}),")
	test.That(t, src, test.ShouldContainSubstring, "camera.AsSub(&cameraFacade{comboDeviceCore: core}),")
}

func TestCompositeSameSubtypeUnderTwoResourceTypes(t *testing.T) {
	componentGeneric := componentSection("generic", stubMethod("Mode", "() string", `return ""`))
	serviceGeneric := gen.CompositeSection{
		API:     "rdk:service:generic",
		Imports: `"go.viam.com/rdk/services/generic"`,
		Methods: stubMethod("Mode", "() int", "return 0"),
	}

	src := assembleComposite(t, componentGeneric, serviceGeneric)

	test.That(t, src, test.ShouldContainSubstring, "[]resource.API{generic.API, servicesgeneric.API}")
	test.That(t, src, test.ShouldContainSubstring, `servicesgeneric "go.viam.com/rdk/services/generic"`)
	test.That(t, src, test.ShouldContainSubstring, "generic.AsSub(&genericComponentFacade{comboDeviceCore: core}),")
	test.That(t, src, test.ShouldContainSubstring, "servicesgeneric.AsSub(&genericServiceFacade{comboDeviceCore: core}),")
}

func TestCompositeRejectedSections(t *testing.T) {
	sensor := componentSection("sensor")
	const oneKinematic = "only one of arm, gantry, and gripper"
	for _, tc := range []struct {
		name     string
		sections []gen.CompositeSection
		message  string
	}{
		{"no APIs", nil, "at least two APIs"},
		{"one API", []gen.CompositeSection{sensor}, "at least two APIs"},
		{"the same API twice", []gen.CompositeSection{sensor, sensor}, "rdk:component:sensor is listed twice"},
		{"a malformed API", []gen.CompositeSection{sensor, {API: "button"}}, `"button" is not an API triplet`},
		{"arm and gantry", []gen.CompositeSection{componentSection("arm"), sensor, componentSection("gantry")}, oneKinematic},
		{"arm and gripper", []gen.CompositeSection{componentSection("arm"), componentSection("gripper")}, oneKinematic},
		{"gantry and gripper", []gen.CompositeSection{componentSection("gantry"), componentSection("gripper")}, oneKinematic},
		{
			"imports without the API package",
			[]gen.CompositeSection{sensor, {API: "rdk:component:button", Imports: `"time"`}},
			"rdk:component:button: imports do not include go.viam.com/rdk/components/button",
		},
		{
			"imports that do not parse",
			[]gen.CompositeSection{sensor, {API: "rdk:component:button", Imports: "not an import"}},
			"rdk:component:button: imports:",
		},
		{
			"methods that do not parse",
			[]gen.CompositeSection{sensor, componentSection("button", "func (s *"+comboDeviceReceiver+") Push( {")},
			"rdk:component:button: methods:",
		},
		{
			"a placeholder outside the receiver",
			[]gen.CompositeSection{sensor, componentSection("button", stubMethod("Push", "() ${inline_model_name_pascal}", "return nil"))},
			"rdk:component:button: methods:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := gen.RenderGoComposite(comboDevice, tc.sections, false)
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, tc.message)
		})
	}
}
