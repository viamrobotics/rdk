package cli

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"go/format"
	"go/parser"
	gotoken "go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"

	semver "github.com/Masterminds/semver/v3"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/huh/spinner"
	"github.com/pkg/errors"
	"github.com/russross/blackfriday/v2"
	"github.com/urfave/cli/v3"
	"go.viam.com/utils"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/tools/go/ast/astutil"

	"go.viam.com/rdk/cli/module_generate/modulegen"
	gen "go.viam.com/rdk/cli/module_generate/scripts"
)

//go:embed module_generate/scripts
var scripts embed.FS

//go:embed all:module_generate/_templates/*
var templates embed.FS

const (
	version                        = "0.1.0"
	basePath                       = "module_generate"
	templatePrefix                 = "tmpl-"
	python                         = "python"
	cpp                            = "cpp"
	golang                         = "go"
	moduleVisibilityPrivate        = "private"
	moduleVisibilityPublic         = "public"
	moduleVisibilityPublicUnlisted = "public_unlisted"
	minPythonVersion               = "3.10"
	minGoVersion                   = "1.23"
)

var (
	supportedModuleGenLanguages = []string{python, golang, cpp}
	visibilityOption            = []string{moduleVisibilityPrivate, moduleVisibilityPublic, moduleVisibilityPublicUnlisted}
)

var (
	scriptsPath   = path.Join(basePath, "scripts")
	templatesPath = path.Join(basePath, "_templates")
)

var unauthenticatedMode = false

type generateModuleArgs struct {
	GenerateType    string
	Name            string
	Language        string
	Visibility      string
	PublicNamespace string
	ResourceSubtype string
	ModelName       string
	Register        bool
	DryRun          bool
	AppName         string
	AppType         string
}

type addModelArgs struct {
	ResourceSubtype string
	ModelName       string
	DryRun          bool
}

type addAppArgs struct {
	AppName string
	AppType string
	DryRun  bool
}

// GenerateModuleAction runs the module generate cli and generates necessary module templates based on user input.
func GenerateModuleAction(ctx context.Context, cmd *cli.Command, args generateModuleArgs) error {
	c, err := newViamClient(ctx, cmd)
	if err != nil {
		if !isInteractive() {
			return errors.New("authentication required; run `viam login` before using module generate non-interactively")
		}
		shouldContinueGeneration := promptUnauthenticated()
		if !shouldContinueGeneration {
			return err
		}
	}
	return c.generateModuleAction(ctx, cmd, args)
}

func promptUnauthenticated() bool {
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title("Unable to authenticate"),
			huh.NewConfirm().
				Title("Continue without authenticating?").
				Description("In order to register a module with Viam, you must be authenticated.\n"+
					"You can continue to generate a module, but you will be unable to\n"+
					"register the module with Viam.\n\n"+
					"Would you like to continue without authenticating?").
				Value(&unauthenticatedMode).
				Affirmative("Continue without authentication").
				Negative("Do not continue"),
		),
	).WithWidth(77)
	err := form.Run()
	if err != nil {
		return false
	}
	if !unauthenticatedMode {
		return false
	}

	return true
}

func promptGenerateType() (string, error) {
	var generateType string
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title("What would you like to generate?").
				DescriptionFunc(func() string {
					switch generateType {
					case "module":
						return "A modular resource to add custom components or services to your machine."
					case "app":
						return "A web application that connects to your machine via the Viam SDK."
					case "module+app":
						return "A Go modular resource and a web application together in the same module."
					default:
						return ""
					}
				}, &generateType).
				Options(
					huh.NewOption("Module", "module"),
					huh.NewOption("App", "app"),
					huh.NewOption("Module + App", "module+app"),
				).
				Value(&generateType),
		),
	).WithWidth(77)
	if err := form.Run(); err != nil {
		return "", err
	}
	return generateType, nil
}

func (c *viamClient) generateModuleAction(ctx context.Context, cmd *cli.Command, args generateModuleArgs) error {
	generateType := args.GenerateType
	if generateType == "" {
		var err error
		generateType, err = promptGenerateType()
		if err != nil {
			return err
		}
	}

	shared := &sharedInputs{
		Visibility:    args.Visibility,
		Namespace:     args.PublicNamespace,
		RegisterOnApp: args.Register,
	}
	if shared.Visibility == "" || shared.Namespace == "" {
		if err := promptSharedInputs(shared); err != nil {
			return err
		}
	}

	switch generateType {
	case "module", "":
		return c.generateModule(ctx, cmd, args, shared)
	case "app":
		return c.generateApp(ctx, cmd, args, shared)
	case "module+app":
		return c.generateModuleAndApp(ctx, cmd, args, shared)
	default:
		return fmt.Errorf("invalid generate type %q: must be module, app, or module+app", generateType)
	}
}

type appInputs struct {
	AppName string
	AppType string
}

// appTemplateData is the struct passed to app template rendering.
type appTemplateData struct {
	ModuleName      string
	ModuleLowercase string
	AppName         string
	AppType         string
	Namespace       string
	Visibility      string
	// ConfigName is the name used for the webapp Config struct and its references in the
	// generated file. It is "Config" for a standalone generated app (the only code in the
	// package) and "WebappConfig" when adding an app to an existing module (to avoid
	// colliding with the Config already declared there).
	ConfigName string
}

func (c *viamClient) generateApp(ctx context.Context, cmd *cli.Command, args generateModuleArgs, shared *sharedInputs) error {
	app := &appInputs{
		AppName: args.AppName,
		AppType: args.AppType,
	}

	if app.AppName == "" || app.AppType == "" {
		if err := promptAppUser(app); err != nil {
			return err
		}
	}

	gArgs, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	globalArgs := *gArgs

	// Use app name as the module name (the app module wraps the webapp)
	moduleName := app.AppName

	// Resolve org and optionally register with Viam
	moduleInputs := &modulegen.ModuleInputs{
		ModuleName:    moduleName,
		Namespace:     shared.Namespace,
		RegisterOnApp: shared.RegisterOnApp,
	}
	if !args.DryRun {
		if err := wrapResolveOrg(ctx, cmd, c, moduleInputs); err != nil {
			return err
		}
	}

	var registryURL string
	if shared.RegisterOnApp {
		debugf(cmd.Root().Writer, globalArgs.Debug, "Registering app with Viam")
		moduleResponse, err := c.createModule(ctx, moduleName, moduleInputs.OrgID)
		if err != nil {
			return errors.Wrap(err, "failed to register app")
		}
		registryURL = moduleResponse.GetUrl()
	}

	data := appTemplateData{
		ModuleName:      moduleName,
		ModuleLowercase: strings.ReplaceAll(strings.ToLower(moduleName), "-", ""),
		AppName:         app.AppName,
		AppType:         app.AppType,
		Namespace:       moduleInputs.Namespace,
		Visibility:      shared.Visibility,
		ConfigName:      "Config",
	}

	// Create root directory
	if err := setupDirectories(cmd, moduleName, globalArgs); err != nil {
		return err
	}

	// Generate meta.json using the shared manifest function with app fields
	var modID moduleID
	if shared.RegisterOnApp {
		parsedID, err := parseModuleID(fmt.Sprintf("%s:%s", moduleInputs.Namespace, moduleName))
		if err != nil {
			return errors.Wrap(err, "failed to parse module identifier")
		}
		modID = parsedID
	} else {
		modID.name = moduleName
		modID.prefix = moduleInputs.Namespace
	}
	appModuleInputs := modulegen.ModuleInputs{
		ModuleName: moduleName,
		Language:   golang,
		Visibility: shared.Visibility,
		Namespace:  moduleInputs.Namespace,
	}
	if err := renderManifest(cmd, modID.String(), appModuleInputs, globalArgs, app); err != nil {
		return err
	}

	// Copy non-template files and render template files (skip meta.json since we generated it above)
	if err := copyLanguageTemplate(cmd, "app", moduleName, globalArgs); err != nil {
		return err
	}
	if err := renderAppTemplate(cmd, moduleName, data, globalArgs); err != nil {
		return err
	}

	// Render README content into dist/index.html so the default page shows setup instructions
	readmeBytes, err := os.ReadFile(filepath.Join(moduleName, "README.md")) //nolint:gosec
	if err == nil {
		renderedHTML := blackfriday.Run(readmeBytes)
		indexHTML := fmt.Sprintf(`<!DOCTYPE html>
<html><head><meta charset="UTF-8"><title>%s</title>
<style>body{max-width:800px;margin:40px auto;padding:0 20px;}pre{background:#f4f4f4;padding:12px;border-radius:4px;overflow-x:auto;}</style>
</head><body>%s</body></html>`,
			data.AppName, string(renderedHTML))
		os.WriteFile(filepath.Join(moduleName, "dist", "index.html"), []byte(indexHTML), 0o644) //nolint:gosec,errcheck
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	appPath := filepath.Join(cwd, moduleName)
	printf(cmd.Root().Writer, "App module successfully generated at %s", appPath)
	if registryURL != "" {
		printf(cmd.Root().Writer, "You can view it here: %s", registryURL)
	}
	printAppBuildNextSteps(cmd.Root().Writer, filepath.Join(appPath, "README.md"))
	return nil
}

// printAppBuildNextSteps prints the standard "build your frontend" instructions after an app
// is created or added to a module. If readmePath is non-empty, a final line pointing to that
// README is also printed.
func printAppBuildNextSteps(w io.Writer, readmePath string) {
	printf(w, "\n--- Build your frontend ---")
	printf(w, "Replace dist/index.html with your own frontend built with any framework (e.g. Svelte, Vue, React).")
	printf(w, "\n1. Install the Viam SDK:")
	printf(w, "     npm install @viamrobotics/sdk typescript-cookie")
	printf(w, "\n2. Build your frontend into the dist/ directory.")
	printf(w, "\n3. Build the module:")
	printf(w, "     make setup")
	printf(w, "     make")
	if readmePath != "" {
		printf(w, "\nSee %s for full details, including how to test during development and upload to viamapplications.com.", readmePath)
	}
}

// renderAppTemplate renders tmpl- prefixed files from _templates/app/ with app-specific data.
func renderAppTemplate(cmd *cli.Command, moduleName string, data appTemplateData, globalArgs globalArgs) error {
	debugf(cmd.Root().Writer, globalArgs.Debug, "Rendering app template files")
	appPath := path.Join(templatesPath, "app")
	tempDir, err := fs.Sub(templates, appPath)
	if err != nil {
		return err
	}
	return fs.WalkDir(tempDir, ".", func(filePath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), templatePrefix) {
			destPath := filepath.Join(moduleName, strings.ReplaceAll(filePath, templatePrefix, ""))
			debugf(cmd.Root().Writer, globalArgs.Debug, "\tRendering file %s", destPath)

			tFile, err := templates.Open(path.Join(appPath, filePath))
			if err != nil {
				return err
			}
			defer utils.UncheckedErrorFunc(tFile.Close)
			tBytes, err := io.ReadAll(tFile)
			if err != nil {
				return err
			}

			tmpl, err := template.New(filePath).Parse(string(tBytes))
			if err != nil {
				return err
			}

			//nolint:gosec
			destFile, err := os.Create(destPath)
			if err != nil {
				return err
			}
			defer utils.UncheckedErrorFunc(destFile.Close)

			if err := tmpl.Execute(destFile, data); err != nil {
				return errors.Wrapf(err, "error rendering template %s", destPath)
			}
		}
		return nil
	})
}

func promptAppUser(app *appInputs) error {
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title("Generate a new Viam app").
				Description("This will generate a web app module that connects to your machine via the Viam SDK.\n"+
					"For more details, view the documentation at \nhttps://docs.viam.com/build-apps/hosting/overview/"),
			huh.NewInput().
				Title("Set an app name:").
				Description("The app name can contain only alphanumeric characters, dashes, and underscores.").
				Value(&app.AppName).
				Placeholder("my-app").
				Suggestions([]string{"my-app"}).
				Validate(func(s string) error {
					if s == "" {
						return errors.New("app name must not be empty")
					}
					match, err := regexp.MatchString("^[a-zA-Z]+(?:[_\\-a-zA-Z0-9]+)*$", s)
					if !match || err != nil {
						return errors.New("app names can only contain alphanumeric characters, dashes, and underscores,\nand must start with a letter")
					}
					if _, err := os.Stat(s); err == nil {
						return errors.New("this app directory already exists")
					}
					return nil
				}),
			huh.NewSelect[string]().
				Title("App type:").
				Description("Single machine apps connect to one machine.\n"+
					"Multi machine apps can connect to multiple machines in your fleet.").
				Options(
					huh.NewOption("Single Machine", "single_machine"),
					huh.NewOption("Multi Machine", "multi_machine"),
				).
				Value(&app.AppType),
		),
	).WithHeight(25).WithWidth(88)
	if err := form.Run(); err != nil {
		return errors.Wrap(err, "encountered an error generating app")
	}

	return nil
}

// promptAddAppInputs prompts for app name and type when adding an app to an existing module.
func promptAddAppInputs(app *appInputs) error {
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title("Add an app to this module").
				Description("This will add a web application to your existing module.\n"+
					"For more details, view the documentation at \nhttps://docs.viam.com/build-apps/hosting/overview/"),
			huh.NewInput().
				Title("Set an app name:").
				Description("The app name can contain only alphanumeric characters, dashes, and underscores.").
				Value(&app.AppName).
				Placeholder("my-app").
				Suggestions([]string{"my-app"}).
				Validate(func(s string) error {
					if s == "" {
						return errors.New("app name must not be empty")
					}
					match, err := regexp.MatchString("^[a-zA-Z]+(?:[_\\-a-zA-Z0-9]+)*$", s)
					if !match || err != nil {
						return errors.New("app names can only contain alphanumeric characters, dashes, and underscores,\nand must start with a letter")
					}
					return nil
				}),
			huh.NewSelect[string]().
				Title("App type:").
				Description("Single machine apps connect to one machine.\n"+
					"Multi machine apps can connect to multiple machines in your fleet.").
				Options(
					huh.NewOption("Single Machine", "single_machine"),
					huh.NewOption("Multi Machine", "multi_machine"),
				).
				Value(&app.AppType),
		),
	).WithHeight(25).WithWidth(88)
	if err := form.Run(); err != nil {
		return errors.Wrap(err, "encountered an error adding app")
	}
	return nil
}

func (c *viamClient) generateModule(ctx context.Context, cmd *cli.Command, args generateModuleArgs, shared *sharedInputs) error {
	var newModule *modulegen.ModuleInputs
	var err error

	newModule = &modulegen.ModuleInputs{
		ModuleName:      args.Name,
		Language:        args.Language,
		Visibility:      args.Visibility,
		Namespace:       args.PublicNamespace,
		ResourceSubtype: args.ResourceSubtype,
		ModelName:       args.ModelName,
		RegisterOnApp:   args.Register,
	}

	if err := newModule.CheckResourceAndSetType(); err != nil {
		return err
	}

	if newModule.HasEmptyInput() {
		if !isInteractive() {
			return errors.New("missing required flags for non-interactive mode; " +
				"provide --name, --language, --public-namespace, --resource-subtype, and --model-name")
		}
		if err := promptModuleInputs(newModule); err != nil {
			return err
		}
		newModule.Visibility = shared.Visibility
		newModule.Namespace = shared.Namespace
		newModule.RegisterOnApp = shared.RegisterOnApp
	}
	if err := checkLanguageVersion(newModule.Language); err != nil {
		return err
	}
	if !args.DryRun {
		if err := wrapResolveOrg(ctx, cmd, c, newModule); err != nil {
			return err
		}
	}
	populateAdditionalInfo(newModule)

	var s *spinner.Spinner
	var fatalError error
	var registryURL string
	nonFatalError := false
	gArgs, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	globalArgs := *gArgs

	// Avoid the live spinner when emitting debug logs; its redraws conflict with logged output.
	logTitle := func(msg string) { printf(cmd.Root().Writer, "%s", msg) }
	if isInteractive() && !globalArgs.Debug {
		s = spinner.New()
		logTitle = func(msg string) { s.Title(msg) }
	}

	action := func() {
		logTitle("Getting latest release...")
		version, err := getLatestSDKTag(ctx, cmd, newModule.Language, globalArgs)
		if err != nil {
			fatalError = err
			return
		}
		newModule.SDKVersion = version[1:]
		// C++ SDK tags are of the form "release/vx.y.z"; strip the prefix so SDKVersion is always "x.y.z".
		if idx := strings.LastIndex(newModule.SDKVersion, "/"); idx != -1 {
			newModule.SDKVersion = strings.TrimPrefix(newModule.SDKVersion[idx+1:], "v")
		}

		logTitle("Setting up module directory...")
		if err = setupDirectories(cmd, newModule.ModuleName, globalArgs); err != nil {
			fatalError = err
			return
		}

		logTitle("Creating module and generating manifest...")
		registryURL, err = createModuleAndManifest(ctx, cmd, c, *newModule, globalArgs)
		if err != nil {
			fatalError = err
			return
		}

		logTitle("Rendering common files...")
		if err = renderCommonFiles(cmd, *newModule, globalArgs); err != nil {
			fatalError = err
			return
		}

		logTitle(fmt.Sprintf("Copying %s files...", newModule.Language))
		if err = copyLanguageTemplate(cmd, newModule.Language, newModule.ModuleName, globalArgs); err != nil {
			fatalError = err
			return
		}

		logTitle("Rendering template...")
		if err = renderTemplate(cmd, *newModule, globalArgs); err != nil {
			fatalError = err
			return
		}

		logTitle(fmt.Sprintf("Generating %s stubs...", newModule.Language))
		if err = generateStubs(cmd, *newModule, globalArgs); err != nil {
			warningf(cmd.Root().ErrWriter, err.Error())
			nonFatalError = true
		}
	}

	if s != nil {
		s.Action(action)
		err := s.Run()
		if err != nil {
			return err
		}
	} else {
		action()
	}

	if fatalError != nil {
		err := os.RemoveAll(newModule.ModuleName)
		if err != nil {
			return errors.Wrap(fatalError, fmt.Sprintf("some steps of module generation failed, "+
				"incomplete module located at %s", newModule.ModuleName))
		}
		return errors.Wrap(fatalError, "unable to generate module")
	}

	if nonFatalError {
		return fmt.Errorf("some steps of module generation failed, incomplete module located at %s", newModule.ModuleName)
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	printf(cmd.Root().Writer, "Module successfully generated at %s%s%s", cwd, string(os.PathSeparator), newModule.ModuleName)
	if registryURL != "" {
		printf(cmd.Root().Writer, "You can view it here: %s", registryURL)
	}
	if runtime.GOOS == osWindows && newModule.Language == "python" {
		printf(cmd.Root().Writer, "Python modules generated for Windows do not have cloud build support yet\n"+
			"You can test locally and then use `viam module upload` to manually upload,\n"+
			"but the uploaded module will only work on Windows.\n"+
			"To access your module in app, make sure to add \"tcp_mode\": true to the module config json\n"+
			"and set your local module's executable path to run.bat")
	}
	return nil
}

// generateModuleAndApp generates a Go module and then immediately adds a web app to it.
// All inputs (module and app) are collected upfront so generation runs without interruption.
func (c *viamClient) generateModuleAndApp(ctx context.Context, cmd *cli.Command, args generateModuleArgs, shared *sharedInputs) error {
	// Collect module inputs. Language is always Go for module+app; the prompt skips the
	// language field when it is pre-set so the user is never asked to choose.
	newModule := &modulegen.ModuleInputs{
		ModuleName:      args.Name,
		Language:        golang,
		Namespace:       shared.Namespace,
		Visibility:      shared.Visibility,
		ResourceSubtype: args.ResourceSubtype,
		ModelName:       args.ModelName,
		RegisterOnApp:   args.Register,
	}
	if err := newModule.CheckResourceAndSetType(); err != nil {
		return err
	}
	if newModule.HasEmptyInput() {
		if err := promptModuleInputs(newModule); err != nil {
			return err
		}
		newModule.Namespace = shared.Namespace
		newModule.Visibility = shared.Visibility
		newModule.RegisterOnApp = shared.RegisterOnApp
	}

	// Collect app inputs.
	app := &appInputs{AppName: args.AppName, AppType: args.AppType}
	if app.AppName == "" || app.AppType == "" {
		if err := promptAddAppInputs(app); err != nil {
			return err
		}
	}

	// Generate the module. Pass pre-collected inputs through args so generateModule
	// sees HasEmptyInput() == false and skips re-prompting.
	// ResourceSubtype is derived from Resource (e.g. "arm component" → "arm") because
	// promptModuleInputs sets Resource but not ResourceSubtype; HasEmptyInput checks the latter.
	filledArgs := args
	filledArgs.Name = newModule.ModuleName
	filledArgs.Language = newModule.Language
	filledArgs.PublicNamespace = newModule.Namespace
	filledArgs.Visibility = newModule.Visibility
	filledArgs.Register = newModule.RegisterOnApp
	filledArgs.ResourceSubtype = resourceSubtypeArg(newModule.Resource)
	filledArgs.ModelName = newModule.ModelName
	if err := c.generateModule(ctx, cmd, filledArgs, shared); err != nil {
		return err
	}

	// Add the app to the newly generated module directory.
	moduleDir := newModule.ModuleName
	data := appTemplateData{
		ModuleName:      newModule.ModuleName,
		ModuleLowercase: strings.ReplaceAll(strings.ToLower(newModule.ModuleName), "-", ""),
		AppName:         app.AppName,
		AppType:         app.AppType,
		Namespace:       newModule.Namespace,
		Visibility:      newModule.Visibility,
		ConfigName:      "WebappConfig",
	}

	gArgs, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	globalArgs := *gArgs

	s := spinner.New()
	var fatalError error
	action := func() {
		s.Title("Generating webapp component file...")
		if err := addGoWebappFile(moduleDir, data); err != nil {
			fatalError = errors.Wrap(err, "failed to generate webapp.go")
			return
		}
		if err := addGoWebappToMain(filepath.Join(moduleDir, "cmd", "module", "main.go"), data); err != nil {
			fatalError = errors.Wrap(err, "failed to update cmd/module/main.go")
			return
		}

		s.Title("Setting up app directories and static files...")
		if err := addAppStaticFiles(moduleDir); err != nil {
			fatalError = errors.Wrap(err, "failed to set up app files")
			return
		}
		if err := updateMakefileForApp(filepath.Join(moduleDir, "Makefile")); err != nil {
			fatalError = errors.Wrap(err, "failed to update Makefile")
			return
		}

		s.Title("Updating meta.json...")
		if err := addAppToManifest(filepath.Join(moduleDir, defaultManifestFilename), app, data); err != nil {
			fatalError = errors.Wrap(err, "failed to update meta.json")
			return
		}
	}

	if globalArgs.Debug {
		action()
	} else {
		s.Action(action)
		if err := s.Run(); err != nil {
			return err
		}
	}

	if fatalError != nil {
		return fatalError
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	printAppBuildNextSteps(cmd.Root().Writer, filepath.Join(cwd, moduleDir, "README.md"))
	return nil
}

// returns model name based on chosen resource
func modelName(module *modulegen.ModuleInputs) string {
	resourceName := strings.Fields(module.Resource)[0]
	if resourceName == "generic" {
		resourceName = resourceName + "_" + strings.Fields(module.Resource)[1]
	}
	return "my_" + resourceName
}

// sharedInputs holds fields common to both module and app generation.
type sharedInputs struct {
	Visibility    string
	Namespace     string
	RegisterOnApp bool
}

// promptSharedInputs prompts for visibility, namespace, and registration — shared across module and app flows.
func promptSharedInputs(shared *sharedInputs) error {
	var registerWidget huh.Field
	if unauthenticatedMode {
		registerWidget = huh.NewSelect[bool]().
			Title("Register with Viam").
			Description("You are unauthenticated and cannot register with Viam.\n\nThis will be local-only.").
			Options(
				huh.NewOption("Continue", false),
			).
			Value(&shared.RegisterOnApp)
	} else {
		registerWidget = huh.NewConfirm().
			Title("Register with Viam").
			Description("Register with Viam.\nIf selected, " +
				"this will associate with your organization.\n" +
				"Otherwise, this will be local-only.",
			).
			Value(&shared.RegisterOnApp)
	}

	form := huh.NewForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title("Visibility:").
				Options(
					huh.NewOption("Public", moduleVisibilityPublic),
					huh.NewOption("Private", moduleVisibilityPrivate),
					huh.NewOption("Public Unlisted", moduleVisibilityPublicUnlisted),
				).
				Value(&shared.Visibility),
			huh.NewInput().
				Title("Namespace or Organization ID").
				Description("Find both on your organization's settings page.").
				Value(&shared.Namespace).
				Placeholder("my-namespace").
				Validate(func(s string) error {
					if s == "" {
						return errors.New("namespace or org ID must not be empty")
					}
					return nil
				}),
			registerWidget,
		),
	).WithHeight(25).WithWidth(88)
	if err := form.Run(); err != nil {
		return errors.Wrap(err, "encountered an error in shared prompts")
	}
	return nil
}

// cppResourceSubtypePascal maps subtypes whose C++ SDK class is not the PascalCase of the
// snake name. Keep in sync with pascalOverrides in cpp-gen/src/viam/generator/generator.cpp.
var cppResourceSubtypePascal = map[string]string{
	"framesystem": "FrameSystem",
	"mlmodel":     "MLModelService",
}

// resourceSubtypeArg converts a prompted resource (e.g. "arm component") into a value
// CheckResourceAndSetType accepts. Generic keeps its type because a bare "generic" is ambiguous.
func resourceSubtypeArg(resource string) string {
	subtype := strings.Split(resource, " ")[0]
	if subtype == "generic" {
		return resource
	}
	return subtype
}

// buildResourceOptions builds the huh select options list from the available resources.
func buildResourceOptions() []huh.Option[string] {
	titleCaser := cases.Title(language.Und)
	resourceOptions := []huh.Option[string]{}
	for _, resource := range modulegen.Resources {
		words := strings.Split(strings.ReplaceAll(resource, "_", " "), " ")
		for i, word := range words {
			switch word {
			case "mlmodel":
				words[i] = "MLModel"
			case "slam":
				words[i] = "SLAM"
			default:
				words[i] = titleCaser.String(word)
			}
		}
		// we differentiate generic-service and generic-component in `modulegen.Resources`
		// but they still have the type listed. This carveout prevents the user prompt from
		// suggesting `Generic Component Component` or `Generic Service Service` as an option,
		// either visually or under the hood
		var resType string
		if words[0] == "Generic" {
			resType = strings.Join(words[:2], " ")
			// specific carveout to ensure that the `resource` is either `generic service` or
			// `generic component`, as opposed to `generic_service service`
			resource = strings.ToLower(resType)
		} else {
			resType = strings.Join(words, " ")
		}
		resourceOptions = append(resourceOptions, huh.NewOption(resType, resource))
	}
	return resourceOptions
}

// resourceAndModelFields returns the huh form fields shared between module generation and
// add-model: the resource subtype select and the model name text input.
func resourceAndModelFields(module *modulegen.ModuleInputs) []huh.Field {
	resourceOptions := buildResourceOptions()
	return []huh.Field{
		huh.NewSelect[string]().
			Title("Select a resource to be added to the module:").
			Description("A resource is a component or service that provides functionality to your machine.\n" +
				"You can navigate and scroll this list with arrow keys and vim bindings,\n" +
				"and filter this list with `/`").
			Options(resourceOptions...).
			Value(&module.Resource).
			Height(len(resourceOptions)),
		huh.NewInput().
			Title("Set a model name of the resource:").
			Description("This is the name of the new resource model that your module will provide.\n"+
				"The model name can contain only alphanumeric characters, dashes, and underscores.").
			PlaceholderFunc(func() string {
				return modelName(module)
			}, &module.Resource).
			SuggestionsFunc(func() []string {
				return []string{modelName(module)}
			}, &module.Resource).
			Value(&module.ModelName).
			Validate(func(s string) error {
				if s == "" {
					return errors.New("model name must not be empty")
				}
				match, err := regexp.MatchString("^[a-zA-Z]+(?:[_\\-a-zA-Z0-9]+)*$", s)
				if !match || err != nil {
					return errors.New("model names can only contain alphanumeric characters, dashes, and underscores,\nand must start with a letter")
				}
				return nil
			}),
	}
}

// promptModuleInputs prompts for module-specific fields: name, language, resource subtype, model name.
func promptModuleInputs(module *modulegen.ModuleInputs) error {
	fields := []huh.Field{
		huh.NewNote().
			Title("Generate a new modular resource").
			Description("For more details about modular resources, view the documentation at \n" +
				"https://docs.viam.com/build-modules/use-registry-modules/"),
		huh.NewInput().
			Title("Set a module name:").
			Description("This can be the name of the piece of hardware, the challenge you are trying to solve,\n" +
				"the name of the project, etc.\n" +
				"The module name can contain only alphanumeric characters, dashes, and underscores.").
			Value(&module.ModuleName).
			Placeholder("my-module").
			Suggestions([]string{"my-module"}).
			Validate(func(s string) error {
				if s == "" {
					return errors.New("module name must not be empty")
				}
				match, err := regexp.MatchString("^[a-zA-Z]+(?:[_\\-a-zA-Z0-9]+)*$", s)
				if !match || err != nil {
					return errors.New("module names can only contain alphanumeric characters, dashes, and underscores,\nand must start with a letter")
				}
				if _, err := os.Stat(s); err == nil {
					return errors.New("this module directory already exists")
				}
				return nil
			}),
	}
	if module.Language == "" {
		fields = append(fields, huh.NewSelect[string]().
			Title("Specify the language for the module:").
			Options(
				huh.NewOption("Python", python),
				huh.NewOption("Go", golang),
				huh.NewOption("C++", cpp),
			).
			Value(&module.Language))
	}
	fields = append(fields, resourceAndModelFields(module)...)
	form := huh.NewForm(huh.NewGroup(fields...)).WithHeight(25).WithWidth(88)
	if err := form.Run(); err != nil {
		return errors.Wrap(err, "encountered an error generating module")
	}
	return nil
}

// promptAddModelInputs prompts for the resource subtype and model name when adding a model to an existing module.
func promptAddModelInputs(module *modulegen.ModuleInputs) error {
	fields := []huh.Field{
		huh.NewNote().
			Title(fmt.Sprintf("Add a new model to %s", module.ModuleName)).
			Description("This will add a new resource model to your existing module."),
	}
	fields = append(fields, resourceAndModelFields(module)...)
	form := huh.NewForm(huh.NewGroup(fields...)).WithHeight(25).WithWidth(88)
	if err := form.Run(); err != nil {
		return errors.Wrap(err, "encountered an error adding model")
	}
	return nil
}

func wrapResolveOrg(ctx context.Context, cmd *cli.Command, c *viamClient, newModule *modulegen.ModuleInputs) error {
	// If we're not registering on app, we don't need to resolve the org
	if !newModule.RegisterOnApp {
		nonAlphanumericRegex := regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
		cleanNamespace := nonAlphanumericRegex.ReplaceAllString(newModule.Namespace, "")
		newModule.Namespace = cleanNamespace
		newModule.OrgID = newModule.Namespace
		return nil
	}

	uuidMatch, err := regexp.MatchString("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", newModule.Namespace)
	if !uuidMatch || err != nil {
		// If newModule.Namespace is NOT a UUID
		org, err := resolveOrg(ctx, c, newModule.Namespace, "")
		if err != nil {
			return catchResolveOrgErr(ctx, cmd, c, newModule, err)
		}
		newModule.OrgID = org.GetId()
	} else {
		// If newModule.Namespace is a UUID/OrgID
		org, err := resolveOrg(ctx, c, "", newModule.Namespace)
		if err != nil {
			return catchResolveOrgErr(ctx, cmd, c, newModule, err)
		}
		newModule.OrgID = newModule.Namespace
		newModule.Namespace = org.GetPublicNamespace()
		if newModule.Namespace == "" {
			return errors.New("cannot create module in an organization with no public namespace. " +
				"Set a namespace on your organization's settings page")
		}
	}
	return nil
}

// TODO(RSDK-9758) - this logic will never be relevant currently because we're now checking if
// we're logged in at the first opportunity in `viam module generate`, and returning an error if
// not. However, I (ethan) am leaving this logic here because we will likely want to revisit if
// and how to use it more broadly (not just for `viam module generate` but for _all_ CLI commands),
// and because disentangling it immediately may be complicated and delay the current attempt to
// solve the problems this causes (see RSDK-9452).
func catchResolveOrgErr(ctx context.Context, cmd *cli.Command, c *viamClient, newModule *modulegen.ModuleInputs, caughtErr error) error {
	if strings.Contains(caughtErr.Error(), "not logged in") || strings.Contains(caughtErr.Error(), "error while refreshing token") {
		originalWriter := cmd.Root().Writer
		cmd.Root().Writer = io.Discard
		err := c.loginAction(ctx, cmd)
		cmd.Root().Writer = originalWriter
		if err != nil {
			return err
		}
		return wrapResolveOrg(ctx, cmd, c, newModule)
	}
	if strings.Contains(caughtErr.Error(), "none of your organizations have a public namespace") ||
		strings.Contains(caughtErr.Error(), "no organization found for") {
		return errors.Wrapf(caughtErr, "cannot create module for an organization of which you are not a member")
	}
	return caughtErr
}

// populateAdditionalInfo fills in additional info in newModule.
func populateAdditionalInfo(newModule *modulegen.ModuleInputs) {
	newModule.GeneratedOn = time.Now().UTC()
	newModule.GeneratorVersion = version
	// TODO(RSDK-9727) - this is a bit inefficient because `newModule.Resource` is set above in
	// `generateModuleAction` based on `ResourceType` and `ResourceSubtype`, which are then
	// overwritten based on `newModule.Resource`! Unfortunately fixing this is slightly complicated
	// due to cases where a user didn't pass a `ResourceSubtype`, and so it was set in the `promptUser`
	// call. We should look into simplifying though, such that all these values are only ever set once.
	newModule.ResourceSubtype = strings.Split(newModule.Resource, " ")[0]
	newModule.ResourceSubtypeSnake = strings.Split(newModule.Resource, " ")[0]
	newModule.ResourceType = strings.Split(newModule.Resource, " ")[1]

	titleCaser := cases.Title(language.Und)
	replacer := strings.NewReplacer("_", " ", "-", " ")
	snakeReplacer := strings.NewReplacer("-", "_", " ", "_")
	spaceReplacer := modulegen.SpaceReplacer
	newModule.ModulePascal = spaceReplacer.Replace(titleCaser.String(replacer.Replace(newModule.ModuleName)))
	newModule.ModuleCamel = strings.ToLower(string(newModule.ModulePascal[0])) + newModule.ModulePascal[1:]
	newModule.ModuleLowercase = strings.ToLower(newModule.ModulePascal)
	newModule.ModuleSnake = snakeReplacer.Replace(newModule.ModuleName)
	newModule.API = fmt.Sprintf("rdk:%s:%s", newModule.ResourceType, newModule.ResourceSubtype)
	newModule.ResourceSubtypePascal = spaceReplacer.Replace(titleCaser.String(replacer.Replace(newModule.ResourceSubtype)))
	if newModule.Language == cpp {
		if pascal, ok := cppResourceSubtypePascal[newModule.ResourceSubtype]; ok {
			newModule.ResourceSubtypePascal = pascal
		}
	}
	if newModule.Language == golang {
		newModule.ResourceSubtype = spaceReplacer.Replace(newModule.ResourceSubtype)
	}
	newModule.ResourceTypePascal = spaceReplacer.Replace(titleCaser.String(replacer.Replace(newModule.ResourceType)))
	newModule.ModelPascal = spaceReplacer.Replace(titleCaser.String(replacer.Replace(newModule.ModelName)))
	newModule.ModelCamel = strings.ToLower(string(newModule.ModelPascal[0])) + newModule.ModelPascal[1:]
	newModule.ModelSnake = snakeReplacer.Replace(newModule.ModelName)
	if newModule.ResourceSubtype == "switch" {
		newModule.ResourceSubtypeAlias = "sw"
	} else {
		newModule.ResourceSubtypeAlias = newModule.ResourceSubtype
	}

	modelTriple := fmt.Sprintf("%s:%s:%s", newModule.Namespace, newModule.ModuleName, newModule.ModelName)
	newModule.ModelTriple = modelTriple
	// Create separate model documentation file instead of README section
	modelDocFilename := fmt.Sprintf("%s_%s_%s.md", newModule.Namespace, newModule.ModuleName, newModule.ModelName)
	newModule.ModelReadmeLink = modelDocFilename
	newModule.ModuleReadmeLink = defaultReadmeFilename
}

// Creates a new directory with moduleName.
func setupDirectories(cmd *cli.Command, moduleName string, globalArgs globalArgs) error {
	debugf(cmd.Root().Writer, globalArgs.Debug, "Setting up directories")
	err := os.Mkdir(moduleName, 0o750)
	if err != nil {
		return err
	}
	return nil
}

func renderCommonFiles(cmd *cli.Command, module modulegen.ModuleInputs, globalArgs globalArgs) error {
	debugf(cmd.Root().Writer, globalArgs.Debug, module.ResourceSubtypePascal)
	debugf(cmd.Root().Writer, globalArgs.Debug, "Rendering common files")

	// Render .viam-gen-info
	infoBytes, err := json.MarshalIndent(module, "", "  ")
	if err != nil {
		return err
	}

	infoFilePath := filepath.Join(module.ModuleName, ".viam-gen-info")
	//nolint:gosec
	infoFile, err := os.Create(infoFilePath)
	if err != nil {
		return errors.Wrapf(err, "failed to create %s", infoFilePath)
	}
	defer utils.UncheckedErrorFunc(infoFile.Close)

	if _, err := infoFile.Write(infoBytes); err != nil {
		return errors.Wrapf(err, "failed to write generator info to %s", infoFilePath)
	}

	// Render README.md
	if err := renderReadme(module); err != nil {
		return errors.Wrap(err, "failed to render README.md")
	}

	// Render model documentation file
	if err := renderModelDoc(module); err != nil {
		return errors.Wrap(err, "failed to render model documentation")
	}

	// Render workflows for cloud build
	debugf(cmd.Root().Writer, globalArgs.Debug, "\tCreating cloud build workflow")
	destWorkflowPath := filepath.Join(module.ModuleName, ".github")
	if err = os.Mkdir(destWorkflowPath, 0o750); err != nil {
		return errors.Wrap(err, "failed to create cloud build workflow")
	}

	workflowPath := path.Join(templatesPath, ".github")
	workflowFS, err := fs.Sub(templates, workflowPath)
	if err != nil {
		return errors.Wrap(err, "failed to create cloud build workflow")
	}

	err = fs.WalkDir(workflowFS, ".", func(filePath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() != ".github" {
				debugf(cmd.Root().Writer, globalArgs.Debug, "\t\tCopying %s directory", d.Name())
				err = os.Mkdir(filepath.Join(destWorkflowPath, filePath), 0o750)
				if err != nil {
					return err
				}
			}
		} else if !strings.HasPrefix(d.Name(), templatePrefix) {
			debugf(cmd.Root().Writer, globalArgs.Debug, "\t\tCopying file %s", filePath)
			srcFile, err := templates.Open(path.Join(workflowPath, filePath))
			if err != nil {
				return errors.Wrapf(err, "error opening file %s", srcFile)
			}
			defer utils.UncheckedErrorFunc(srcFile.Close)

			destPath := filepath.Join(destWorkflowPath, filePath)
			//nolint:gosec
			destFile, err := os.Create(destPath)
			if err != nil {
				return errors.Wrapf(err, "failed to create file %s", destPath)
			}
			defer utils.UncheckedErrorFunc(destFile.Close)

			_, err = io.Copy(destFile, srcFile)
			if err != nil {
				return errors.Wrapf(err, "error executing template for %s", destPath)
			}
		}
		return nil
	})
	if err != nil {
		return errors.Wrap(err, "failed to render all common files")
	}
	return nil
}

// copyLanguageTemplate copies the files from templates/language directory into the moduleName root directory.
func copyLanguageTemplate(cmd *cli.Command, language, moduleName string, globalArgs globalArgs) error {
	// templates are stored elsewhere for C++
	if language == cpp {
		return nil
	}
	debugf(cmd.Root().Writer, globalArgs.Debug, "Creating %s template files", language)
	languagePath := path.Join(templatesPath, language)
	tempDir, err := fs.Sub(templates, languagePath)
	if err != nil {
		return err
	}
	err = fs.WalkDir(tempDir, ".", func(filePath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() != language {
				debugf(cmd.Root().Writer, globalArgs.Debug, "\tCopying %s directory", d.Name())
				err = os.MkdirAll(filepath.Join(moduleName, filePath), 0o750)
				if err != nil {
					return err
				}
			}
		} else if !strings.HasPrefix(d.Name(), templatePrefix) {
			// Copy .bat files for windows and .sh files for everything else
			if runtime.GOOS == osWindows && strings.HasSuffix(d.Name(), ".sh") {
				return nil
			}
			if runtime.GOOS != osWindows && strings.HasSuffix(d.Name(), ".bat") {
				return nil
			}
			debugf(cmd.Root().Writer, globalArgs.Debug, "\tCopying file %s", filePath)
			srcFile, err := templates.Open(path.Join(languagePath, filePath))
			if err != nil {
				return errors.Wrapf(err, "error opening file %s", srcFile)
			}
			defer utils.UncheckedErrorFunc(srcFile.Close)

			destPath := filepath.Join(moduleName, filePath)
			//nolint:gosec
			destFile, err := os.Create(destPath)
			if err != nil {
				return errors.Wrapf(err, "failed to create file %s", destPath)
			}
			defer utils.UncheckedErrorFunc(destFile.Close)

			_, err = io.Copy(destFile, srcFile)
			if err != nil {
				return errors.Wrapf(err, "error executing template for %s", destPath)
			}
			if filepath.Ext(destPath) == ".sh" && runtime.GOOS != osWindows {
				//nolint:gosec
				err = os.Chmod(destPath, 0o750)
				if err != nil {
					return errors.Wrapf(err, "error making file executable for %s", destPath)
				}
			}
		}
		return nil
	})
	if err != nil {
		return errors.Wrapf(err, "failed to render all %s files", language)
	}
	return nil
}

// Render all the files in the new directory.
func renderTemplate(cmd *cli.Command, module modulegen.ModuleInputs, globalArgs globalArgs) error {
	// templates are stored in separate repo for C++
	if module.Language == cpp {
		return nil
	}
	debugf(cmd.Root().Writer, globalArgs.Debug, "Rendering template files")
	languagePath := path.Join(templatesPath, module.Language)
	tempDir, err := fs.Sub(templates, languagePath)
	if err != nil {
		return err
	}
	err = fs.WalkDir(tempDir, ".", func(filePath string, d fs.DirEntry, err error) error {
		if !d.IsDir() && strings.HasPrefix(d.Name(), templatePrefix) {
			destPath := filepath.Join(module.ModuleName, renderedTemplatePath(filePath, module))
			debugf(cmd.Root().Writer, globalArgs.Debug, "\tRendering file %s", destPath)

			tFile, err := templates.Open(path.Join(languagePath, filePath))
			if err != nil {
				return err
			}
			defer utils.UncheckedErrorFunc(tFile.Close)
			tBytes, err := io.ReadAll(tFile)
			if err != nil {
				return err
			}

			tmpl, err := template.New(filePath).Parse(string(tBytes))
			if err != nil {
				return err
			}

			var rendered bytes.Buffer
			if err := tmpl.Execute(&rendered, module); err != nil {
				return err
			}
			out := rendered.Bytes()
			// Templates list imports in one order and leave sorting them to gofmt, since where an
			// import lands depends on the resource type and module name.
			if filepath.Ext(destPath) == ".go" {
				if out, err = format.Source(out); err != nil {
					return errors.Wrapf(err, "failed to format rendered %s", destPath)
				}
			}
			//nolint:gosec
			return os.WriteFile(destPath, out, 0o644)
		}
		return nil
	})
	return err
}

// pythonResourceTemplate is the fallback Python model, kept for when stub generation fails.
const pythonResourceTemplate = "src/models/tmpl-resource.py"

// renderedTemplatePath maps a template's path to the path it renders to, relative to the module root.
// The Python fallback model renders to the model's own filename so main.py's import resolves and
// successful stub generation overwrites it.
func renderedTemplatePath(filePath string, module modulegen.ModuleInputs) string {
	if module.Language == python && filePath == pythonResourceTemplate {
		return path.Join("src", "models", module.ModelSnake+".py")
	}
	return strings.ReplaceAll(filePath, templatePrefix, "")
}

// Generate stubs for the resource.
func generateStubs(cmd *cli.Command, module modulegen.ModuleInputs, globalArgs globalArgs) error {
	debugf(cmd.Root().Writer, globalArgs.Debug, "Generating %s stubs", module.Language)
	switch module.Language {
	case python:
		return generatePythonStubs(module)
	case golang:
		return generateGolangStubs(module)
	case cpp:
		return generateCppStubs(module)
	default:
		return errors.Errorf("cannot generate stubs for language %s", module.Language)
	}
}

func generateCppStubs(module modulegen.ModuleInputs) error {
	rendered, err := gen.RenderCppTemplates(module)
	if err != nil {
		return errors.Wrap(err, "cannot generate cpp stubs -- generator script encountered an error")
	}

	srcDir := filepath.Join(module.ModuleName, "src")
	if err = os.MkdirAll(srcDir, 0o750); err != nil {
		return errors.Wrap(err, "cannot generate cpp stubs -- unable to create src directory")
	}

	filesToWrite := []struct {
		path string
		data []byte
	}{
		{filepath.Join(module.ModuleName, "main.cpp"), rendered.Main},
		{filepath.Join(srcDir, fmt.Sprintf("%s.cpp", module.ModelSnake)), rendered.Type},
		{filepath.Join(srcDir, fmt.Sprintf("%s.hpp", module.ModelSnake)), rendered.Header},
		{filepath.Join(module.ModuleName, "CMakeLists.txt"), rendered.CMakeLists},
		{filepath.Join(module.ModuleName, "conanfile.py"), rendered.ConanFile},
		{filepath.Join(module.ModuleName, "conan.lock"), rendered.ConanLock},
	}
	for _, f := range filesToWrite {
		file, err := os.Create(f.path)
		if err != nil {
			return errors.Wrapf(err, "cannot generate cpp stubs -- unable to open %s", f.path)
		}
		defer utils.UncheckedErrorFunc(file.Close)
		if _, err = file.Write(f.data); err != nil {
			return errors.Wrapf(err, "cannot generate cpp stubs -- unable to write to %s", f.path)
		}
	}

	return nil
}

func generateGolangStubs(module modulegen.ModuleInputs) error {
	out, err := gen.RenderGoTemplates(module, false)
	if err != nil {
		return errors.Wrap(err, "cannot generate go stubs -- generator script encountered an error")
	}
	modulePath := filepath.Join(module.ModuleName, "module.go")
	//nolint:gosec
	moduleFile, err := os.Create(modulePath)
	if err != nil {
		return errors.Wrap(err, "cannot generate go stubs -- unable to open file")
	}
	defer utils.UncheckedErrorFunc(moduleFile.Close)
	_, err = moduleFile.Write(out)
	if err != nil {
		return errors.Wrap(err, "cannot generate go stubs -- unable to write to file")
	}

	// run goimports on module file out here
	err = runGoImports(moduleFile)
	if err != nil {
		return errors.Wrap(err, "cannot generate go stubs -- unable to sort imports")
	}

	// run go mod tidy
	if module.Language == golang {
		tidyArgs := []string{"mod", "tidy"}
		if goCmdTestTimeout > 0 {
			tidyArgs = append(tidyArgs, "-x")
		}
		if out, err := runGoWithRetry(module.ModuleName, tidyArgs...); err != nil {
			return fmt.Errorf("failed to run go mod tidy: %w\n%s", err, out)
		}
	}

	return nil
}

// goCmdTestTimeout, when nonzero, bounds each `go` invocation in runGoWithRetry and adds
// -x to the `go mod tidy` in generateGolangStubs. Used to diagnose CI failures caused by
// hung go commands during CLI tests.
var goCmdTestTimeout time.Duration

// goFetchAttempts bounds how many times runGoWithRetry re-runs a `go` subcommand that
// failed while talking to the module proxy or checksum database.
const goFetchAttempts = 3

// goFetchRetryDelay is the base backoff between attempts; attempt N waits N times this.
const goFetchRetryDelay = 2 * time.Second

// transientGoFetchMarkers are substrings the Go toolchain emits when proxy.golang.org or
// sum.golang.org drops a request mid-flight. They say nothing about the module being
// fetched, so the same command usually succeeds on a retry. Errors that describe the
// module itself -- a bad version, a missing package, a checksum mismatch -- are absent
// here on purpose, so a genuinely broken dependency still fails on the first attempt.
var transientGoFetchMarkers = []string{
	"INTERNAL_ERROR; received from peer",
	"connection reset by peer",
	"unexpected EOF",
	"TLS handshake timeout",
	"i/o timeout",
	"502 Bad Gateway",
	"503 Service Unavailable",
	"504 Gateway Timeout",
}

// transientGoFetchFailure reports whether combined `go` output looks like a retryable
// module-fetch failure rather than a real problem with the module graph.
func transientGoFetchFailure(output []byte) bool {
	out := string(output)
	for _, marker := range transientGoFetchMarkers {
		if strings.Contains(out, marker) {
			return true
		}
	}
	return false
}

// runGoWithRetry runs a `go` subcommand in dir, retrying transient module-proxy and
// checksum-database failures. It returns the combined output of the final attempt so
// callers can surface the toolchain's own diagnostics.
func runGoWithRetry(dir string, args ...string) ([]byte, error) {
	var out []byte
	var err error
	for attempt := 1; ; attempt++ {
		//nolint: gosec,noctx
		cmd := exec.Command(golang, args...)
		// Easier to make this a noop func here than perform a nil check later.
		cancel := context.CancelFunc(func() {})
		if goCmdTestTimeout > 0 {
			var ctx context.Context
			ctx, cancel = context.WithTimeout(context.Background(), goCmdTestTimeout)
			//nolint:gosec
			cmd = exec.CommandContext(ctx, golang, args...)
			// Children `go` spawned can keep the output pipe open after it is killed.
			cmd.WaitDelay = 5 * time.Second
		}
		cmd.Dir = dir
		out, err = cmd.CombinedOutput()
		cancel()
		if err == nil || attempt == goFetchAttempts || !transientGoFetchFailure(out) {
			return out, err
		}
		time.Sleep(time.Duration(attempt) * goFetchRetryDelay)
	}
}

// run goimports to remove unused imports and add necessary imports.
func runGoImports(moduleFile *os.File) error {
	// check if the gopath is set
	goPath, err := checkGoPath()
	if err != nil {
		return err
	}

	// check if goimports exists in the bin directory
	goImportsName := "goimports"
	if runtime.GOOS == osWindows {
		goImportsName = "goimports.exe"
	}
	goImportsPath := filepath.Join(goPath, "bin", goImportsName)
	if _, err := os.Stat(goImportsPath); os.IsNotExist(err) {
		// installing goimports
		if out, err := runGoWithRetry("", "install", "golang.org/x/tools/cmd/goimports@latest"); err != nil {
			return fmt.Errorf("failed to install goimports: %w\n%s", err, out)
		}
	}

	// goimports is installed. Run goimport on the module file
	//nolint: gosec,noctx
	formatCmd := exec.Command(goImportsPath, "-w", moduleFile.Name())
	_, err = formatCmd.Output()
	if err != nil {
		return fmt.Errorf("failed to run goimports: %w", err)
	}
	return err
}

func checkGoPath() (string, error) {
	//nolint: noctx
	goPathCmd := exec.Command("go", "env", "GOPATH")
	goPathBytes, err := goPathCmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to get GOPATH: %w", err)
	}
	goPath := strings.TrimSpace(string(goPathBytes))

	return goPath, err
}

func checkVersionCompatible(versionOutput, languageName, minVersion string) error {
	re := regexp.MustCompile(`(\d+\.\d+[\.\d]*)`)
	match := re.FindString(versionOutput)
	if match == "" {
		return fmt.Errorf("cannot parse %s version from output: %s", languageName, strings.TrimSpace(versionOutput))
	}
	detected, err := semver.NewVersion(match)
	if err != nil {
		return fmt.Errorf("cannot parse %s version from output: %s", languageName, strings.TrimSpace(versionOutput))
	}
	minimum := semver.MustParse(minVersion)
	if detected.LessThan(minimum) {
		return fmt.Errorf(
			"detected %s version %s, which is not supported by the module generator. Please upgrade to %s >= %s",
			languageName, detected, languageName, minVersion,
		)
	}
	return nil
}

// checkLanguageVersion checks that the system has a compatible version of the
// selected language runtime before proceeding with module generation.
func checkLanguageVersion(language string) error {
	var cmd, versionFlag, displayName, minVersion string
	switch language {
	case python:
		cmd = findPythonCommand()
		versionFlag = "--version"
		displayName = "Python"
		minVersion = minPythonVersion
	case golang:
		cmd = "go"
		versionFlag = "version"
		displayName = "Go"
		minVersion = minGoVersion
	default:
		return nil
	}
	if cmd == "" {
		return fmt.Errorf("%s runtime not found. Please install %s >= %s", displayName, displayName, minVersion)
	}
	//nolint: noctx
	versionOutput, err := exec.Command(cmd, versionFlag).Output() //nolint:gosec
	if err != nil {
		return errors.Wrapf(err, "%s runtime not found", displayName)
	}
	return checkVersionCompatible(string(versionOutput), displayName, minVersion)
}

// findPythonCommand returns the python command to use, checking "python3" then "python".
// On Windows, only "python" is checked.
func findPythonCommand() string {
	candidates := []string{"python3", "python"}
	if runtime.GOOS == osWindows {
		candidates = []string{"python"}
	}
	for _, cmd := range candidates {
		if _, err := exec.LookPath(cmd); err == nil {
			return cmd
		}
	}
	return ""
}

// createPythonVenv creates a Python virtual environment at venvName. Creating a venv
// bootstraps pip via ensurepip in a subprocess, which can fail intermittently under CI
// load, so we retry a few times and remove any partially-created environment between
// attempts. The returned error includes the subprocess's stderr, since a bare
// "exit status 1" is not actionable on its own.
func createPythonVenv(pythonCmd, venvName string) error {
	const maxAttempts = 3
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		//nolint: gosec,noctx
		cmd := exec.Command(pythonCmd, "-m", "venv", venvName)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err = cmd.Run(); err == nil {
			return nil
		}
		err = errorWithStderr(err, stderr.String())
		// Remove any partial environment so the next attempt starts clean.
		utils.UncheckedError(os.RemoveAll(venvName))
	}
	return err
}

// errorWithStderr augments err with the trimmed stderr of a failed command so callers
// surface why a subprocess failed instead of only its exit status.
func errorWithStderr(err error, stderr string) error {
	if trimmed := strings.TrimSpace(stderr); trimmed != "" {
		return errors.Errorf("%s: %s", err, trimmed)
	}
	return err
}

// errorWithCommandStderr augments the error of a command run with (*exec.Cmd).Output with
// the stderr that Output captured, so a failing subprocess reports why it failed rather
// than only "exit status 1".
func errorWithCommandStderr(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return errorWithStderr(err, string(exitErr.Stderr))
	}
	return err
}

// pythonGeneratorCommand writes the generator to a temp file and returns a command that runs it.
// python -c puts the script on the command line, and Windows CreateProcess rejects a command
// line longer than 32767 characters ("The filename or extension is too long.").
func pythonGeneratorCommand(pythonPath string, script []byte, args ...string) (*exec.Cmd, func() error, error) {
	f, err := os.CreateTemp("", "viam-generate-stubs-*.py")
	if err != nil {
		return nil, nil, err
	}
	scriptPath := f.Name()
	cleanup := func() error { return os.Remove(scriptPath) }
	if _, err := f.Write(script); err != nil {
		utils.UncheckedError(f.Close())
		utils.UncheckedError(cleanup())
		return nil, nil, err
	}
	if err := f.Close(); err != nil {
		utils.UncheckedError(cleanup())
		return nil, nil, err
	}
	cmdArgs := append([]string{scriptPath}, args...)
	//nolint:gosec,noctx
	return exec.Command(pythonPath, cmdArgs...), cleanup, nil
}

func generatePythonStubs(module modulegen.ModuleInputs) error {
	venvName := ".venv"
	pythonCmd := findPythonCommand()
	if pythonCmd == "" {
		return errors.New("cannot generate python stubs -- python runtime not found")
	}
	if err := createPythonVenv(pythonCmd, venvName); err != nil {
		return errors.Wrap(err, "cannot generate python stubs -- unable to create python virtual environment")
	}
	defer utils.UncheckedErrorFunc(func() error { return os.RemoveAll(venvName) })

	script, err := scripts.ReadFile(path.Join(scriptsPath, "generate_stubs.py"))
	if err != nil {
		return errors.Wrap(err, "cannot generate python stubs -- unable to open generator script")
	}

	pythonVenvPath := filepath.Join(venvName, "bin", "python3")
	if runtime.GOOS == osWindows {
		pythonVenvPath = filepath.Join(venvName, "Scripts", "python.exe")
	}
	cmd, cleanup, err := pythonGeneratorCommand(pythonVenvPath, script, module.ResourceType,
		module.ResourceSubtype, module.Namespace, module.ModuleName, module.ModelName)
	if err != nil {
		return errors.Wrap(err, "cannot generate python stubs -- unable to write generator script")
	}
	defer utils.UncheckedErrorFunc(cleanup)
	out, err := cmd.Output()
	if err != nil {
		return errors.Wrap(errorWithCommandStderr(err), "cannot generate python stubs -- generator script encountered an error")
	}

	resourcePath := filepath.Join(module.ModuleName, "src", "models", fmt.Sprintf("%s.py", module.ModelSnake))
	//nolint:gosec
	resourceFile, err := os.Create(resourcePath)
	if err != nil {
		return errors.Wrap(err, "cannot generate python stubs -- unable to open file")
	}
	defer utils.UncheckedErrorFunc(resourceFile.Close)
	_, err = resourceFile.Write(out)
	if err != nil {
		return errors.Wrap(err, "cannot generate python stubs -- unable to write to file")
	}

	// The rendered templates list imports in one order regardless of resource type.
	return errors.Wrap(sortPythonImports(pythonVenvPath, module.ModuleName, true, "src"),
		"cannot generate python stubs")
}

func getLatestSDKTag(ctx context.Context, cmd *cli.Command, language string, globalArgs globalArgs) (string, error) {
	var repo string
	switch language {
	case python:
		repo = "viam-python-sdk"
	case golang:
		repo = "rdk"
	case cpp:
		repo = "viam-cpp-sdk"
	default:
		return "", errors.New("cannot produce template -- unexpected language was selected")
	}
	debugf(cmd.Root().Writer, globalArgs.Debug, "Getting the latest release tag for %s", repo)
	url := fmt.Sprintf("https://api.github.com/repos/viamrobotics/%s/releases", repo)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", errors.Wrapf(err, "cannot get latest %s release", repo)
	}
	//nolint:bodyclose
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errors.Wrapf(err, "cannot get latest %s release", repo)
	}
	defer utils.UncheckedErrorFunc(resp.Body.Close)
	if resp.StatusCode != http.StatusOK {
		return "", errors.Errorf("unexpected http GET status: %s", resp.Status)
	}
	var result interface{}
	err = json.NewDecoder(resp.Body).Decode(&result)
	if err != nil {
		return "", errors.Wrap(err, "could not decode json")
	}
	releases := result.([]interface{})
	if len(releases) == 0 {
		return "", errors.Errorf("could not get latest %s release", repo)
	}
	latest := releases[0]
	version := latest.(map[string]interface{})["tag_name"].(string)
	debugf(cmd.Root().Writer, globalArgs.Debug, "\tLatest release for %s: %s", repo, version)
	return version, nil
}

func createModuleAndManifest(
	ctx context.Context, cmd *cli.Command, c *viamClient, module modulegen.ModuleInputs, globalArgs globalArgs,
) (string, error) {
	var moduleID moduleID
	var registryURL string
	if module.RegisterOnApp {
		debugf(cmd.Root().Writer, globalArgs.Debug, "Registering module with Viam")
		moduleResponse, err := c.createModule(ctx, module.ModuleName, module.OrgID)
		if err != nil {
			return "", errors.Wrap(err, "failed to register module")
		}
		moduleID, err = parseModuleID(moduleResponse.GetModuleId())
		if err != nil {
			return "", errors.Wrap(err, "failed to parse module identifier")
		}
		registryURL = moduleResponse.GetUrl()
	} else {
		debugf(cmd.Root().Writer, globalArgs.Debug, "Creating a local-only module")
		moduleID.name = module.ModuleName
		moduleID.prefix = module.Namespace
	}
	err := renderManifest(cmd, moduleID.String(), module, globalArgs, nil)
	if err != nil {
		return "", errors.Wrap(err, "failed to render manifest")
	}
	return registryURL, nil
}

// Create the README.md file.
func renderReadme(module modulegen.ModuleInputs) error {
	readmeTemplatePath, err := templates.Open(path.Join(templatesPath, defaultReadmeFilename))
	readmeDest := filepath.Join(module.ModuleName, defaultReadmeFilename)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(readmeTemplatePath.Close)
	tBytes, err := io.ReadAll(readmeTemplatePath)
	if err != nil {
		return err
	}

	tmpl, err := template.New(defaultReadmeFilename).Parse(string(tBytes))
	if err != nil {
		return err
	}

	//nolint:gosec
	destFile, err := os.Create(readmeDest)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(destFile.Close)

	err = tmpl.Execute(destFile, module)
	if err != nil {
		return err
	}
	return nil
}

// Create the model documentation file.
func renderModelDoc(module modulegen.ModuleInputs) error {
	const modelDocTemplate = "MODEL_DOC.md"
	modelDocTemplatePath, err := templates.Open(path.Join(templatesPath, modelDocTemplate))
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(modelDocTemplatePath.Close)

	tBytes, err := io.ReadAll(modelDocTemplatePath)
	if err != nil {
		return err
	}

	tmpl, err := template.New(modelDocTemplate).Parse(string(tBytes))
	if err != nil {
		return err
	}

	modelDocDest := filepath.Join(module.ModuleName, module.ModelReadmeLink)
	//nolint:gosec
	destFile, err := os.Create(modelDocDest)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(destFile.Close)

	err = tmpl.Execute(destFile, module)
	if err != nil {
		return err
	}
	return nil
}

// Create the meta.json manifest. If appInfo is non-nil, app-specific fields are added.
func renderManifest(
	cmd *cli.Command, moduleID string, module modulegen.ModuleInputs, globalArgs globalArgs, appInfo *appInputs,
) error {
	debugf(cmd.Root().Writer, globalArgs.Debug, "Rendering module manifest")

	visibility := module.Visibility
	if !slices.Contains(visibilityOption, visibility) {
		visibility = moduleVisibilityPrivate
		warningf(cmd.Root().Writer, "Defaulting to private due to invalid visibility '%q' - You can change this later", visibility)
	}

	manifest := ModuleManifest{
		Schema:       "https://dl.viam.dev/module.schema.json",
		ModuleID:     moduleID,
		Visibility:   visibility,
		Description:  fmt.Sprintf("Modular %s %s: %s", module.ResourceSubtype, module.ResourceType, module.ModelName),
		MarkdownLink: &module.ModuleReadmeLink,
	}

	if appInfo != nil {
		manifest.Description = fmt.Sprintf("%s app", appInfo.AppName)
		manifest.MarkdownLink = nil
		manifest.Models = []ModuleComponent{
			{
				API:   "rdk:component:generic",
				Model: fmt.Sprintf("%s:%s:webapp", module.Namespace, module.ModuleName),
			},
		}
		manifest.Apps = []AppComponent{
			{
				Name:       appInfo.AppName,
				Type:       appInfo.AppType,
				Entrypoint: "dist/index.html",
			},
		}
	}

	switch module.Language {
	case python:
		pythonEntrypoint := "dist/main"
		if runtime.GOOS == osWindows {
			pythonEntrypoint += ".exe"
			manifest.Build = &manifestBuildInfo{
				Setup: "setup.bat",
				Build: "build.bat",
				Path:  "dist/archive.tar.gz",
				Arch:  []string{"windows/amd64"},
			}
		} else {
			reloadFromSource := true
			manifest.Build = &manifestBuildInfo{
				Setup:            "./setup.sh",
				Build:            "./build.sh",
				Path:             "dist/archive.tar.gz",
				Arch:             []string{"linux/amd64", "linux/arm64", "darwin/arm64"},
				ReloadFromSource: &reloadFromSource,
			}
		}
		manifest.Entrypoint = pythonEntrypoint
	case golang:
		moduleBinary := module.ModuleName
		if runtime.GOOS == osWindows {
			moduleBinary += ".exe"
			manifest.Build = &manifestBuildInfo{
				Setup: "go mod tidy",
				Build: "go build -tags no_cgo -o bin/" + moduleBinary +
					" cmd/module/main.go && tar czf module.tar.gz meta.json bin/" +
					moduleBinary,
				Path: "module.tar.gz",
				Arch: []string{"windows/amd64"},
			}
		} else {
			manifest.Build = &manifestBuildInfo{
				Setup: "make setup",
				Build: "make module.tar.gz",
				Path:  "module.tar.gz",
				Arch:  []string{"linux/amd64", "linux/arm64", "darwin/arm64"},
			}
		}
		manifest.Entrypoint = fmt.Sprintf("bin/%s", moduleBinary)
	case cpp:
		manifest.Build = &manifestBuildInfo{
			Build: "conan build . --build missing -s:a compiler.cppstd=20 --lockfile-partial",
			Path:  "build/Release/module.tar.gz",
			Arch:  []string{"linux/amd64", "linux/arm64"},
		}
		manifest.Entrypoint = fmt.Sprintf("bin/%s", module.ModuleName)
	}

	if err := writeManifest(filepath.Join(module.ModuleName, defaultManifestFilename), manifest); err != nil {
		return err
	}

	return nil
}

// readViamGenInfo reads and parses the .viam-gen-info file from the given directory.
func readViamGenInfo(dir string) (*modulegen.ModuleInputs, error) {
	infoPath := filepath.Join(dir, ".viam-gen-info")
	//nolint:gosec
	data, err := os.ReadFile(infoPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New(".viam-gen-info not found; run this command from within a module directory created with `viam module generate`")
		}
		return nil, errors.Wrap(err, "cannot read .viam-gen-info")
	}
	var info modulegen.ModuleInputs
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, errors.Wrap(err, "cannot parse .viam-gen-info")
	}
	return &info, nil
}

// goModelFileName returns the Go file name for a model. The _model suffix keeps the name from
// ending in a Go OS or architecture name, or in _test, which Go reads as a build constraint or a test
// file: my_arm.go would only compile for GOARCH=arm. Every model gets it, so file names stay uniform.
func goModelFileName(modelSnake string) string {
	return modelSnake + "_model.go"
}

// addGolangModelFile generates a Go source file with method stubs for the new model.
// It writes to the file goModelFileName picks, in dir (the module root).
func addGolangModelFile(dir string, module modulegen.ModuleInputs) error {
	out, err := gen.RenderGoTemplates(module, true)
	if err != nil {
		return errors.Wrap(err, "generator script encountered an error")
	}
	modelFilePath := filepath.Join(dir, goModelFileName(module.ModelSnake))
	// Never overwrite a file already in the module, such as one the user wrote by hand.
	//nolint:gosec
	modelFile, err := os.OpenFile(modelFilePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return errors.Wrap(err, "unable to create model file")
	}
	defer utils.UncheckedErrorFunc(modelFile.Close)
	if _, err = modelFile.Write(out); err != nil {
		return errors.Wrap(err, "unable to write model file")
	}
	if err = runGoImports(modelFile); err != nil {
		return errors.Wrap(err, "unable to sort imports")
	}
	return nil
}

// addGoModelToMain updates cmd/module/main.go to register the new model in module.ModularMain.
// It inserts a resource.APIModel entry for the new model and adds the subtype import if needed.
func addGoModelToMain(mainGoPath string, module modulegen.ModuleInputs) error {
	//nolint:gosec
	data, err := os.ReadFile(mainGoPath)
	if err != nil {
		return errors.Wrap(err, "unable to read main.go")
	}
	content := string(data)

	importPath := fmt.Sprintf("go.viam.com/rdk/%ss/%s", module.ResourceType, module.ResourceSubtype)
	content, err = addGoImport(content, module.ResourceSubtypeAlias, importPath)
	if err != nil {
		return err
	}

	// Insert the new APIModel entry into the module.ModularMain(...) call.
	const mmFunc = "module.ModularMain("
	mmIdx := strings.Index(content, mmFunc)
	if mmIdx == -1 {
		return errors.New("cannot find module.ModularMain call in main.go; file may have been manually edited")
	}
	afterMM := content[mmIdx+len(mmFunc):]
	closingIdx := strings.Index(afterMM, ")")
	if closingIdx == -1 {
		return errors.New("cannot find closing ) of module.ModularMain in main.go")
	}
	newAPIModel := fmt.Sprintf(", resource.APIModel{API: %s.API, Model: %s.%s}",
		module.ResourceSubtypeAlias, module.ModuleLowercase, module.ModelPascal)
	insertAt := mmIdx + len(mmFunc) + closingIdx
	content = content[:insertAt] + newAPIModel + content[insertAt:]

	//nolint:gosec
	return os.WriteFile(mainGoPath, []byte(content), 0o644)
}

// addGoImport adds an import to Go source unless it is already there. The import goes in the group
// whose paths best match it, so an rdk import joins the other rdk imports.
func addGoImport(src, name, importPath string) (string, error) {
	fset := gotoken.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		return "", errors.Wrap(err, "unable to parse main.go")
	}
	astutil.AddNamedImport(fset, file, name, importPath)
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// addPythonModelFiles generates a Python stub file for the new model in src/models/ and
// updates src/main.py to import it. Paths are relative to the current directory (the module root).
func addPythonModelFiles(module modulegen.ModuleInputs) error {
	venvName := ".venv"
	pythonCmd := findPythonCommand()
	if pythonCmd == "" {
		return errors.New("python runtime not found")
	}
	if err := createPythonVenv(pythonCmd, venvName); err != nil {
		return errors.Wrap(err, "unable to create python virtual environment")
	}
	defer utils.UncheckedErrorFunc(func() error { return os.RemoveAll(venvName) })

	script, err := scripts.ReadFile(path.Join(scriptsPath, "generate_stubs.py"))
	if err != nil {
		return errors.Wrap(err, "unable to open generator script")
	}

	pythonVenvPath := filepath.Join(venvName, "bin", "python3")
	if runtime.GOOS == osWindows {
		pythonVenvPath = filepath.Join(venvName, "Scripts", "python.exe")
	}
	stubCmd, cleanup, err := pythonGeneratorCommand(pythonVenvPath, script, module.ResourceType,
		module.ResourceSubtype, module.Namespace, module.ModuleName, module.ModelName)
	if err != nil {
		return errors.Wrap(err, "unable to write generator script")
	}
	defer utils.UncheckedErrorFunc(cleanup)
	out, err := stubCmd.Output()
	if err != nil {
		return errors.Wrap(errorWithCommandStderr(err), "generator script encountered an error")
	}

	resourcePath := filepath.Join("src", "models", fmt.Sprintf("%s.py", module.ModelSnake))
	//nolint:gosec
	resourceFile, err := os.Create(resourcePath)
	if err != nil {
		return errors.Wrap(err, "unable to create model file")
	}
	defer utils.UncheckedErrorFunc(resourceFile.Close)
	if _, err = resourceFile.Write(out); err != nil {
		return errors.Wrap(err, "unable to write model file")
	}

	mainPyPath := filepath.Join("src", "main.py")
	if err := addPythonModelImport(mainPyPath, module.ModelSnake, module.ModelPascal); err != nil {
		return errors.Wrap(err, "unable to update main.py")
	}
	return sortPythonImports(pythonVenvPath, ".", false, mainPyPath)
}

// addPythonModelImport inserts an import line for the new model into src/main.py,
// placing it just before the `if __name__` guard so existing imports are undisturbed.
func addPythonModelImport(mainPyPath, modelSnake, modelPascal string) error {
	//nolint:gosec
	data, err := os.ReadFile(mainPyPath)
	if err != nil {
		return err
	}
	content := string(data)
	// The import only registers the model, so it carries a noqa for ruff's unused-import rule.
	importLine := fmt.Sprintf("from models.%s import %s as %sModel  # noqa: F401\n", modelSnake, modelPascal, modelPascal)

	const mainGuard = "if __name__"
	if idx := strings.Index(content, mainGuard); idx != -1 {
		content = content[:idx] + importLine + "\n" + content[idx:]
	} else {
		content = strings.TrimRight(content, "\n") + "\n" + importLine + "\n"
	}
	//nolint:gosec
	return os.WriteFile(mainPyPath, []byte(content), 0o644)
}

// sortPythonImports runs ruff's import sorter on paths, relative to moduleDir, using the ruff that
// generate_stubs.py installs into the venv. Ruff runs from the module root, which puts src/models in
// the first-party section as the module's own lint does. isolated ignores every ruff config, for a
// freshly generated module whose only config is the template's; without it, ruff follows the
// module's own config, so a model added to an existing module matches that module's lint.
func sortPythonImports(pythonPath, moduleDir string, isolated bool, paths ...string) error {
	python, err := filepath.Abs(pythonPath)
	if err != nil {
		return err
	}
	args := []string{"-m", "ruff", "check", "--select", "I", "--fix", "--quiet"}
	if isolated {
		args = append(args, "--isolated")
	}
	args = append(args, paths...)
	//nolint: gosec,noctx
	cmd := exec.Command(python, args...)
	cmd.Dir = moduleDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to sort python imports: %w\n%s", err, out)
	}
	return nil
}

// addCppModelFiles generates the per-model C++ source and header files in src/ and
// updates main.cpp and CMakeLists.txt to register and build the new model.
func addCppModelFiles(module modulegen.ModuleInputs) error {
	rendered, err := gen.RenderCppTemplates(module)
	if err != nil {
		return errors.Wrap(err, "generator script encountered an error")
	}

	srcDir := "src"
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		return errors.Wrap(err, "unable to create src directory")
	}

	filesToWrite := []struct {
		path string
		data []byte
	}{
		{filepath.Join(srcDir, fmt.Sprintf("%s.cpp", module.ModelSnake)), rendered.Type},
		{filepath.Join(srcDir, fmt.Sprintf("%s.hpp", module.ModelSnake)), rendered.Header},
	}
	for _, f := range filesToWrite {
		file, err := os.Create(f.path)
		if err != nil {
			return errors.Wrapf(err, "unable to create %s", f.path)
		}
		defer utils.UncheckedErrorFunc(file.Close)
		if _, err = file.Write(f.data); err != nil {
			return errors.Wrapf(err, "unable to write to %s", f.path)
		}
	}

	if err := addCppModelToMainCpp("main.cpp", module); err != nil {
		return errors.Wrap(err, "unable to update main.cpp")
	}
	if err := addCppModelToCMakeLists("CMakeLists.txt", module); err != nil {
		return errors.Wrap(err, "unable to update CMakeLists.txt")
	}
	return nil
}

// addCppModelToMainCpp inserts the include, model registration, and push_back for the new
// model into the existing main.cpp. It mirrors the structure emitted by main.cpp.in:
//
//	#include "<model>.hpp"                              ← after last local header include
//	viam::sdk::Model <model>_model(ns, module, model); ← before the mrs vector
//	auto <model>_mr = make_shared<ModelRegistration>(…);
//	mrs.push_back(<model>_mr);                         ← after mrs = {…};
func addCppModelToMainCpp(mainCppPath string, module modulegen.ModuleInputs) error {
	//nolint:gosec
	data, err := os.ReadFile(mainCppPath)
	if err != nil {
		return err
	}
	content := string(data)

	// 1. Add #include "<model>.hpp" after the last local (double-quoted) header include.
	newInclude := fmt.Sprintf("#include \"%s.hpp\"\n", module.ModelSnake)
	lastInclude := strings.LastIndex(content, "#include \"")
	if lastInclude == -1 {
		return errors.New("cannot find #include section in main.cpp")
	}
	endOfLine := strings.Index(content[lastInclude:], "\n")
	if endOfLine == -1 {
		return errors.New("malformed #include in main.cpp")
	}
	content = content[:lastInclude+endOfLine+1] + newInclude + content[lastInclude+endOfLine+1:]

	// 2. Insert model declaration + registration block just before the mrs vector.
	//    Variable names are prefixed with <model_snake> to avoid collisions across models.
	const mrsAnchor = "\n    std::vector<std::shared_ptr<viam::sdk::ModelRegistration>> mrs = {"
	mrsIdx := strings.Index(content, mrsAnchor)
	if mrsIdx == -1 {
		return errors.New("cannot find model registrations vector in main.cpp")
	}
	// %[1]s = ModelSnake  (underscores, for C++ variable names)
	// %[2]s = Namespace   (namespace string in model triple)
	// %[3]s = ModuleName  (original name with dashes, for model triple string)
	// %[4]s = ResourceSubtypePascal
	// %[5]s = ModelPascal (C++ class name)
	// %[6]s = ModuleSnake (underscores, for C++ namespace)
	// %[7]s = ModelName   (original name with dashes, for model triple string)
	registrationBlock := fmt.Sprintf(
		"\n    viam::sdk::Model %[1]s_model(\"%[2]s\", \"%[3]s\", \"%[7]s\");"+
			"\n\n    auto %[1]s_mr = std::make_shared<viam::sdk::ModelRegistration>("+
			"\n        viam::sdk::API::get<viam::sdk::%[4]s>(),"+
			"\n        %[1]s_model,"+
			"\n        [](viam::sdk::Dependencies deps, viam::sdk::ResourceConfig cfg) {"+
			"\n            return std::make_unique<%[6]s::%[5]s>(deps, cfg);"+
			"\n        },"+
			"\n        &%[6]s::%[5]s::validate);",
		module.ModelSnake, module.Namespace, module.ModuleName,
		module.ResourceSubtypePascal, module.ModelPascal, module.ModuleSnake, module.ModelName,
	)
	content = content[:mrsIdx] + registrationBlock + content[mrsIdx:]

	// 3. Append mrs.push_back(<model>_mr) right after the mrs = {…}; closing brace.
	//    Re-search after the insertion above shifted the index.
	mrsIdx = strings.Index(content, mrsAnchor)
	endOfMrs := strings.Index(content[mrsIdx:], "};\n")
	if endOfMrs == -1 {
		return errors.New("cannot find end of model registrations vector in main.cpp")
	}
	insertAt := mrsIdx + endOfMrs + len("};\n")
	content = content[:insertAt] +
		fmt.Sprintf("    mrs.push_back(%s_mr);\n", module.ModelSnake) +
		content[insertAt:]

	//nolint:gosec
	return os.WriteFile(mainCppPath, []byte(content), 0o644)
}

// addCppModelToCMakeLists adds the new model's source file to the add_executable target in
// CMakeLists.txt. The generated file always ends the add_executable block with:
//
//	    src/<model>.cpp
//	)
//
//	target_include_directories(…)
//
// so we locate that transition and insert before the closing paren.
func addCppModelToCMakeLists(cMakeListsPath string, module modulegen.ModuleInputs) error {
	//nolint:gosec
	data, err := os.ReadFile(cMakeListsPath)
	if err != nil {
		return err
	}
	content := string(data)

	const anchor = ")\n\ntarget_include_directories"
	idx := strings.Index(content, anchor)
	if idx == -1 {
		return errors.New("cannot find add_executable block in CMakeLists.txt")
	}
	content = content[:idx] + fmt.Sprintf("    src/%s.cpp\n", module.ModelSnake) + content[idx:]

	//nolint:gosec
	return os.WriteFile(cMakeListsPath, []byte(content), 0o644)
}

// renderModelDocToDir creates the per-model documentation file in dir.
func renderModelDocToDir(dir string, module modulegen.ModuleInputs) error {
	const modelDocTemplate = "MODEL_DOC.md"
	modelDocTemplatePath, err := templates.Open(path.Join(templatesPath, modelDocTemplate))
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(modelDocTemplatePath.Close)

	tBytes, err := io.ReadAll(modelDocTemplatePath)
	if err != nil {
		return err
	}
	tmpl, err := template.New(modelDocTemplate).Parse(string(tBytes))
	if err != nil {
		return err
	}

	modelDocDest := filepath.Join(dir, module.ModelReadmeLink)
	//nolint:gosec
	destFile, err := os.Create(modelDocDest)
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(destFile.Close)
	return tmpl.Execute(destFile, module)
}

// addModelToManifest appends a new model entry to the meta.json at manifestPath.
func addModelToManifest(manifestPath string, newModel modulegen.ModuleInputs) error {
	manifest, err := loadManifest(manifestPath)
	if err != nil {
		return err
	}
	markdownLink := newModel.ModelReadmeLink
	manifest.Models = append(manifest.Models, ModuleComponent{
		API:          newModel.API,
		Model:        newModel.ModelTriple,
		MarkdownLink: &markdownLink,
	})
	return writeManifest(manifestPath, manifest)
}

// AddModelAction adds a new model to an existing module created by `viam module generate`.
// Run this command from within the module directory.
func AddModelAction(ctx context.Context, cmd *cli.Command, args addModelArgs) error {
	// Read module-level info (language, namespace, name) from .viam-gen-info.
	genInfo, err := readViamGenInfo(".")
	if err != nil {
		return err
	}

	newModel := &modulegen.ModuleInputs{
		ModuleName:      genInfo.ModuleName,
		Language:        genInfo.Language,
		Namespace:       genInfo.Namespace,
		Visibility:      genInfo.Visibility,
		ResourceSubtype: args.ResourceSubtype,
		ModelName:       args.ModelName,
	}

	// If a resource subtype was provided via flag, validate it and set Resource/ResourceType.
	if err := newModel.CheckResourceAndSetType(); err != nil {
		return err
	}

	// Prompt for any fields that are still unset.
	if newModel.Resource == "" || newModel.ModelName == "" {
		if err := promptAddModelInputs(newModel); err != nil {
			return err
		}
	}

	populateAdditionalInfo(newModel)

	if args.DryRun {
		printf(cmd.Root().Writer, "Dry run: would add model %s to module %s", newModel.ModelTriple, newModel.ModuleName)
		return nil
	}

	gArgs, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	globalArgs := *gArgs

	sdkVersion, err := getLatestSDKTag(ctx, cmd, newModel.Language, globalArgs)
	if err != nil {
		return err
	}
	newModel.SDKVersion = sdkVersion[1:]
	// C++ SDK tags are of the form "release/vx.y.z"; strip the prefix so SDKVersion is always "x.y.z".
	if idx := strings.LastIndex(newModel.SDKVersion, "/"); idx != -1 {
		newModel.SDKVersion = strings.TrimPrefix(newModel.SDKVersion[idx+1:], "v")
	}

	// Guard against adding a model that already exists in meta.json.
	manifest, err := loadManifest(defaultManifestFilename)
	if err != nil {
		return errors.Wrap(err, "failed to read meta.json")
	}
	for _, model := range manifest.Models {
		if model.Model == newModel.ModelTriple {
			return fmt.Errorf("model %q already exists in meta.json", newModel.ModelTriple)
		}
	}

	s := spinner.New()
	var fatalError error
	action := func() {
		s.Title(fmt.Sprintf("Generating %s model stubs...", newModel.Language))
		switch newModel.Language {
		case golang:
			if err := addGolangModelFile(".", *newModel); err != nil {
				fatalError = errors.Wrap(err, "failed to generate Go model file")
				return
			}
			if err := addGoModelToMain(filepath.Join("cmd", "module", "main.go"), *newModel); err != nil {
				fatalError = errors.Wrap(err, "failed to update cmd/module/main.go")
				return
			}
			// A model of another subtype can import packages the module did not depend on yet.
			if out, err := runGoWithRetry(".", "mod", "tidy"); err != nil {
				fatalError = fmt.Errorf("failed to run go mod tidy: %w\n%s", err, out)
				return
			}
		case python:
			if err := addPythonModelFiles(*newModel); err != nil {
				fatalError = errors.Wrap(err, "failed to generate Python model files")
				return
			}
		case cpp:
			if err := addCppModelFiles(*newModel); err != nil {
				fatalError = errors.Wrap(err, "failed to generate C++ model files")
				return
			}
		}

		s.Title("Generating model documentation...")
		if err := renderModelDocToDir(".", *newModel); err != nil {
			fatalError = errors.Wrap(err, "failed to generate model documentation")
			return
		}

		s.Title("Updating meta.json...")
		if err := addModelToManifest(defaultManifestFilename, *newModel); err != nil {
			fatalError = errors.Wrap(err, "failed to update meta.json")
			return
		}
	}

	if globalArgs.Debug {
		action()
	} else {
		s.Action(action)
		if err := s.Run(); err != nil {
			return err
		}
	}

	if fatalError != nil {
		return fatalError
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	printf(cmd.Root().Writer, "Model %s successfully added to module at %s", newModel.ModelTriple, cwd)
	return nil
}

// addGoWebappFile renders the app module.go template into webapp.go in dir.
// It uses appTemplateData (ModuleLowercase, Namespace, ModuleName) to fill the template.
func addGoWebappFile(dir string, data appTemplateData) error {
	const tmplName = "tmpl-module.go"
	appPath := path.Join(templatesPath, "app")
	tFile, err := templates.Open(path.Join(appPath, tmplName))
	if err != nil {
		return err
	}
	defer utils.UncheckedErrorFunc(tFile.Close)
	tBytes, err := io.ReadAll(tFile)
	if err != nil {
		return err
	}
	tmpl, err := template.New(tmplName).Parse(string(tBytes))
	if err != nil {
		return err
	}

	destPath := filepath.Join(dir, "webapp.go")
	//nolint:gosec
	destFile, err := os.Create(destPath)
	if err != nil {
		return errors.Wrap(err, "unable to create webapp.go")
	}
	defer utils.UncheckedErrorFunc(destFile.Close)
	if err := tmpl.Execute(destFile, data); err != nil {
		return errors.Wrap(err, "error rendering webapp template")
	}
	if err := runGoImports(destFile); err != nil {
		return errors.Wrap(err, "unable to sort imports")
	}
	return nil
}

// addGoWebappToMain updates cmd/module/main.go to register the webapp generic component model.
// It adds the generic import if absent and appends the webapp APIModel to ModularMain.
func addGoWebappToMain(mainGoPath string, data appTemplateData) error {
	//nolint:gosec
	rawData, err := os.ReadFile(mainGoPath)
	if err != nil {
		return errors.Wrap(err, "unable to read main.go")
	}
	content := string(rawData)

	content, err = addGoImport(content, "", "go.viam.com/rdk/components/generic")
	if err != nil {
		return err
	}

	// Append the webapp APIModel entry to the module.ModularMain call.
	const mmFunc = "module.ModularMain("
	mmIdx := strings.Index(content, mmFunc)
	if mmIdx == -1 {
		return errors.New("cannot find module.ModularMain call in main.go; file may have been manually edited")
	}
	afterMM := content[mmIdx+len(mmFunc):]
	closingIdx := strings.Index(afterMM, ")")
	if closingIdx == -1 {
		return errors.New("cannot find closing ) of module.ModularMain in main.go")
	}
	newAPIModel := fmt.Sprintf(", resource.APIModel{API: generic.API, Model: %s.Model}", data.ModuleLowercase)
	insertAt := mmIdx + len(mmFunc) + closingIdx
	content = content[:insertAt] + newAPIModel + content[insertAt:]

	//nolint:gosec
	return os.WriteFile(mainGoPath, []byte(content), 0o644)
}

// addAppStaticFiles copies the static app files (auth.js, dist/index.html) into dir.
// Existing files are not overwritten so that user-created frontends are preserved.
func addAppStaticFiles(dir string) error {
	appTemplatePath := path.Join(templatesPath, "app")

	// Ensure the dist/ directory exists.
	distDir := filepath.Join(dir, "dist")
	if err := os.MkdirAll(distDir, 0o750); err != nil {
		return errors.Wrap(err, "unable to create dist directory")
	}

	// Copy static files only if they don't already exist.
	for _, f := range []struct{ src, dst string }{
		{"auth.js", filepath.Join(dir, "auth.js")},
		{path.Join("dist", "index.html"), filepath.Join(distDir, "index.html")},
	} {
		if _, err := os.Stat(f.dst); err == nil {
			// File already exists; leave it untouched.
			continue
		}
		srcFile, err := templates.Open(path.Join(appTemplatePath, f.src))
		if err != nil {
			return errors.Wrapf(err, "unable to open template %s", f.src)
		}
		defer utils.UncheckedErrorFunc(srcFile.Close)
		srcBytes, err := io.ReadAll(srcFile)
		if err != nil {
			return errors.Wrapf(err, "unable to read template %s", f.src)
		}
		//nolint:gosec
		if err := os.WriteFile(f.dst, srcBytes, 0o644); err != nil {
			return errors.Wrapf(err, "unable to write %s", f.dst)
		}
	}
	return nil
}

// updateMakefileForApp patches the Makefile of an existing Go module so that dist/ is included
// in the archive and vmodutils is fetched in the setup target. The function requires that
// MODULE_BINARY and module.tar.gz exist in the Makefile; it is otherwise tolerant of
// customizations to their values and prerequisites. The function is idempotent.
func updateMakefileForApp(makefilePath string) error {
	//nolint:gosec
	data, err := os.ReadFile(makefilePath)
	if err != nil {
		return errors.Wrap(err, "unable to read Makefile")
	}
	content := string(data)

	// Idempotency guard: if ENTRYPOINT is already declared (any value), nothing to do.
	const entrypointDecl = "ENTRYPOINT := dist/index.html"
	if strings.Contains(content, "ENTRYPOINT :=") {
		return nil
	}

	// 1. Declare ENTRYPOINT immediately after the MODULE_BINARY := line (any value).
	const moduleBinaryAssign = "MODULE_BINARY :="
	mbIdx := strings.Index(content, moduleBinaryAssign)
	if mbIdx == -1 {
		return errors.New("cannot locate MODULE_BINARY in Makefile")
	}
	eolIdx := strings.Index(content[mbIdx:], "\n")
	if eolIdx == -1 {
		return errors.New("malformed Makefile: MODULE_BINARY line has no newline")
	}
	content = content[:mbIdx+eolIdx+1] + entrypointDecl + "\n.DEFAULT_GOAL := all\n" + content[mbIdx+eolIdx+1:]

	// 2. Add dist to the TAR_FILES declaration line (any existing value).
	const tarFilesAssign = "TAR_FILES :="
	if tfIdx := strings.Index(content, tarFilesAssign); tfIdx != -1 {
		eol := strings.Index(content[tfIdx:], "\n")
		if eol != -1 {
			lineEnd := tfIdx + eol
			content = content[:lineEnd] + " dist" + content[lineEnd:]
		}
	}

	// 3. Add $(ENTRYPOINT) to the binary build target prerequisites (any existing deps).
	const binaryTarget = "$(MODULE_BINARY):"
	if bIdx := strings.Index(content, binaryTarget); bIdx != -1 {
		eol := strings.Index(content[bIdx:], "\n")
		if eol != -1 {
			lineEnd := bIdx + eol
			content = content[:lineEnd] + " $(ENTRYPOINT)" + content[lineEnd:]
		}
	}

	// 4. Add $(ENTRYPOINT) to module.tar.gz prerequisites (any existing deps).
	const tarTarget = "module.tar.gz:"
	if tIdx := strings.Index(content, tarTarget); tIdx != -1 {
		eol := strings.Index(content[tIdx:], "\n")
		if eol != -1 {
			lineEnd := tIdx + eol
			content = content[:lineEnd] + " $(ENTRYPOINT)" + content[lineEnd:]
		}
	} else {
		return errors.New("cannot locate module.tar.gz target in Makefile")
	}

	// 5. Add vmodutils to the setup target if not already present.
	const setupTarget = "\nsetup:\n"
	if strings.Contains(content, setupTarget) && !strings.Contains(content, "vmodutils") {
		content = strings.Replace(content, setupTarget,
			setupTarget+"\tgo get github.com/erh/vmodutils@latest\n", 1)
	}

	//nolint:gosec
	return os.WriteFile(makefilePath, []byte(content), 0o644)
}

// addAppToManifest appends a new application entry (and its webapp model if absent) to meta.json.
func addAppToManifest(manifestPath string, app *appInputs, data appTemplateData) error {
	manifest, err := loadManifest(manifestPath)
	if err != nil {
		return err
	}

	// Register the webapp generic component model if it isn't already listed.
	webappModel := fmt.Sprintf("%s:%s:webapp", data.Namespace, data.ModuleName)
	hasWebappModel := false
	for _, m := range manifest.Models {
		if m.Model == webappModel {
			hasWebappModel = true
			break
		}
	}
	if !hasWebappModel {
		manifest.Models = append(manifest.Models, ModuleComponent{
			API:   "rdk:component:generic",
			Model: webappModel,
		})
	}

	manifest.Apps = append(manifest.Apps, AppComponent{
		Name:       app.AppName,
		Type:       app.AppType,
		Entrypoint: "dist/index.html",
	})

	return writeManifest(manifestPath, manifest)
}

// AddAppAction adds a web application to an existing Go module created by `viam module generate`.
// Run this command from within the module directory.
func AddAppAction(_ context.Context, cmd *cli.Command, args addAppArgs) error {
	// Read module-level info (language, namespace, name) from .viam-gen-info.
	genInfo, err := readViamGenInfo(".")
	if err != nil {
		return err
	}

	if genInfo.Language != golang {
		return fmt.Errorf("add-app currently only supports Go modules (this module uses %s); "+
			"build-system integration for other languages is not yet implemented", genInfo.Language)
	}

	app := &appInputs{
		AppName: args.AppName,
		AppType: args.AppType,
	}

	// Prompt for any fields that are still unset.
	if app.AppName == "" || app.AppType == "" {
		if err := promptAddAppInputs(app); err != nil {
			return err
		}
	}

	gArgs, err := getGlobalArgs(cmd)
	if err != nil {
		return err
	}
	globalArgs := *gArgs

	if args.DryRun {
		printf(cmd.Root().Writer, "Dry run: would add app %q to module %s", app.AppName, genInfo.ModuleName)
		return nil
	}

	// Guard against adding an app that already exists in meta.json.
	manifest, err := loadManifest(defaultManifestFilename)
	if err != nil {
		return errors.Wrap(err, "failed to read meta.json")
	}
	for _, existingApp := range manifest.Apps {
		if existingApp.Name == app.AppName {
			return fmt.Errorf("app %q already exists in meta.json", app.AppName)
		}
	}

	data := appTemplateData{
		ModuleName:      genInfo.ModuleName,
		ModuleLowercase: strings.ReplaceAll(strings.ToLower(genInfo.ModuleName), "-", ""),
		AppName:         app.AppName,
		AppType:         app.AppType,
		Namespace:       genInfo.Namespace,
		Visibility:      genInfo.Visibility,
		ConfigName:      "WebappConfig",
	}

	s := spinner.New()
	var fatalError error
	action := func() {
		s.Title("Generating webapp component file...")
		if err := addGoWebappFile(".", data); err != nil {
			fatalError = errors.Wrap(err, "failed to generate webapp.go")
			return
		}
		if err := addGoWebappToMain(filepath.Join("cmd", "module", "main.go"), data); err != nil {
			fatalError = errors.Wrap(err, "failed to update cmd/module/main.go")
			return
		}

		s.Title("Setting up app directories and static files...")
		if err := addAppStaticFiles("."); err != nil {
			fatalError = errors.Wrap(err, "failed to set up app files")
			return
		}
		if err := updateMakefileForApp("Makefile"); err != nil {
			fatalError = errors.Wrap(err, "failed to update Makefile")
			return
		}

		s.Title("Updating meta.json...")
		if err := addAppToManifest(defaultManifestFilename, app, data); err != nil {
			fatalError = errors.Wrap(err, "failed to update meta.json")
			return
		}
	}

	if globalArgs.Debug {
		action()
	} else {
		s.Action(action)
		if err := s.Run(); err != nil {
			return err
		}
	}

	if fatalError != nil {
		return fatalError
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	printf(cmd.Root().Writer, "App %q successfully added to module at %s", app.AppName, cwd)
	printAppBuildNextSteps(cmd.Root().Writer, "")
	return nil
}
