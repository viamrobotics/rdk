package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/urfave/cli/v3"
	"go.uber.org/multierr"
	packagespb "go.viam.com/api/app/packages/v1"
	apppb "go.viam.com/api/app/v1"
	vutils "go.viam.com/utils"

	modconfig "go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/module"
	"go.viam.com/rdk/module/modmanager"
	modmanageroptions "go.viam.com/rdk/module/modmanager/options"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/utils"
)

// moduleUploadChunkSize sets the number of bytes included in each chunk of the upload stream.
var (
	moduleUploadChunkSize = 32 * 1024
	rdkAPITypes           = []string{resource.APITypeServiceName, resource.APITypeComponentName}
)

type unknownRdkAPITypeError struct {
	APIType string
}

func (err unknownRdkAPITypeError) Error() string {
	return fmt.Sprintf("API with unknown type '%s', expected one of %s", err.APIType, strings.Join(rdkAPITypes, ", "))
}

// ModuleComponent represents a model and the APIs it serves. APIs holds the full set; API is always
// one of them, retained as a back-compat pointer that new code should not rely on.
type ModuleComponent struct {
	API          string   `json:"api"`
	APIs         []string `json:"apis,omitempty"`
	Model        string   `json:"model"`
	Description  *string  `json:"short_description,omitempty"`
	MarkdownLink *string  `json:"markdown_link,omitempty"`
}

// modelAPIs returns the full set of APIs a model serves, sorted for deterministic output. A
// single-API model yields one.
func modelAPIs(mc ModuleComponent) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(mc.APIs)+1)
	for _, a := range append([]string{mc.API}, mc.APIs...) {
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

// moduleID represents a prefix:name pair where prefix can be either an org id or a namespace.
type moduleID struct {
	prefix string
	name   string
}

// MachinePickerCustomizations holds custom branding text for the machine picker UI.
type MachinePickerCustomizations struct {
	Heading    string `json:"heading,omitempty"`
	Subheading string `json:"subheading,omitempty"`
}

// AppCustomizations holds customizations for different app UI components.
type AppCustomizations struct {
	MachinePicker *MachinePickerCustomizations `json:"machinePicker,omitempty"`
}

// AppComponent represents metadata used to distinguish and describe an app.
type AppComponent struct {
	Name           string             `json:"name"`
	Type           string             `json:"type"`
	Entrypoint     string             `json:"entrypoint"`
	FragmentIDs    []string           `json:"fragmentIds,omitempty"`
	AllowedOrgIDs  []string           `json:"allowedOrgIds,omitempty"`
	LogoPath       string             `json:"logoPath,omitempty"`
	Customizations *AppCustomizations `json:"customizations,omitempty"`
}

// manifestBuildInfo is the "build" section of meta.json.
type manifestBuildInfo struct {
	Build      string   `json:"build"`
	Setup      string   `json:"setup"`
	Path       string   `json:"path"`
	Arch       []string `json:"arch"`
	Distro     string   `json:"distro,omitempty"`
	DarwinDeps []string `json:"darwin_deps,omitempty"`
	// ReloadFromSource makes reloads ship Python source instead of building. Nil means unset;
	// false records that the user declined the offer to enable it.
	ReloadFromSource *bool `json:"reload_from_source,omitempty"`
}

// defaultBuildInfo has defaults for unset fields in "build".
var defaultBuildInfo = manifestBuildInfo{
	Build: "make module.tar.gz",
	Path:  "module.tar.gz",
	Arch:  []string{"linux/amd64", "linux/arm64"},
}

// ModuleManifest is used to create & parse manifest.json.
// Detailed user-facing docs for this are in module.schema.json.
type ModuleManifest struct {
	Schema       string            `json:"$schema"`
	ModuleID     string            `json:"module_id"`
	Visibility   string            `json:"visibility"`
	URL          string            `json:"url"`
	Description  string            `json:"description"`
	Models       []ModuleComponent `json:"models,omitempty"`
	Apps         []AppComponent    `json:"applications,omitempty"`
	MarkdownLink *string           `json:"markdown_link,omitempty"`
	// JsonManifest provides fields shared with RDK proper.
	modconfig.JSONManifest
	Build *manifestBuildInfo `json:"build,omitempty"`
}

const (
	defaultManifestFilename = "meta.json"
	defaultReadmeFilename   = "README.md"
)

type createModuleActionArgs struct {
	Name            string
	PublicNamespace string
	OrgID           string
	LocalOnly       bool
}

// CreateModuleAction is the corresponding Action for 'module create'. It runs
// the command to create a module. This includes both a gRPC call to register
// the module on app.viam.com and creating the manifest file.
func CreateModuleAction(ctx context.Context, cmd *cli.Command, args createModuleActionArgs) error {
	moduleNameArg := args.Name
	publicNamespaceArg := args.PublicNamespace
	orgIDArg := args.OrgID
	localOnly := args.LocalOnly

	var client *viamClient
	var err error
	var org *apppb.Organization
	if localOnly {
		org = &apppb.Organization{Id: orgIDArg, PublicNamespace: publicNamespaceArg}
	} else {
		client, err = newViamClient(ctx, cmd)
		if err != nil {
			return err
		}
		org, err = resolveOrg(ctx, client, publicNamespaceArg, orgIDArg)
		if err != nil {
			return err
		}
	}

	shouldWriteNewEmptyManifest := true

	// If a meta.json exists in the current directory, we have a slightly different creation flow
	// in order to minimize user frustration. We will continue the creation if the args passed to create
	// match the values in the meta.json
	if _, err := os.Stat(defaultManifestFilename); err == nil {
		modManifest, err := loadManifest(defaultManifestFilename)
		if err != nil {
			return errors.New("another meta.json already exists in the current directory. Delete it and try again")
		}
		manifestModuleID, err := parseModuleID(modManifest.ModuleID)
		if err != nil ||
			manifestModuleID.name != moduleNameArg ||
			(manifestModuleID.prefix != org.GetId() && manifestModuleID.prefix != org.GetPublicNamespace()) {
			return errors.Errorf("a different module's meta.json already exists in the current directory. "+
				"Either delete that meta.json, or edit its module_id (%q) to match the args passed to this command",
				modManifest.ModuleID)
		}
		shouldWriteNewEmptyManifest = false
	}

	var returnedModuleID moduleID
	if localOnly {
		returnedModuleID.name = moduleNameArg
		if org.PublicNamespace != "" {
			returnedModuleID.prefix = org.PublicNamespace
		} else {
			returnedModuleID.prefix = org.Id
		}
	} else {
		response, err := client.createModule(ctx, moduleNameArg, org.GetId())
		if err != nil {
			return errors.Wrap(err, "failed to register the module on app.viam.com")
		}
		returnedModuleID, err = parseModuleID(response.GetModuleId())
		if err != nil {
			return err
		}
		printf(cmd.Root().Writer, "Successfully created '%s'", returnedModuleID.String())
		if response.GetUrl() != "" {
			printf(cmd.Root().Writer, "You can view it here: %s", response.GetUrl())
		}
	}

	if shouldWriteNewEmptyManifest {
		emptyManifest := ModuleManifest{
			Schema:     "https://dl.viam.dev/module.schema.json",
			ModuleID:   returnedModuleID.String(),
			Visibility: moduleVisibilityPrivate,
		}
		if err := writeManifest(defaultManifestFilename, emptyManifest); err != nil {
			return err
		}

		printf(cmd.Root().Writer, "Configuration for the module has been written to meta.json")
	}
	return nil
}

type updateModuleArgs struct {
	Module string
}

// UpdateModuleAction is the corresponding Action for 'module update'. It runs
// the command to update a module. This includes updating the meta.json to
// include the public namespace (if set on the org).
func UpdateModuleAction(ctx context.Context, cmd *cli.Command, args updateModuleArgs) error {
	manifestPath := args.Module

	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	manifest, err := loadManifest(manifestPath)
	if err != nil {
		return err
	}

	moduleID, err := parseModuleID(manifest.ModuleID)
	if err != nil {
		return err
	}

	validateModels(cmd.Root().ErrWriter, &manifest)
	if err := validateManifestLimits(&manifest); err != nil {
		return err
	}

	response, err := client.updateModule(ctx, moduleID, manifest)
	if err != nil {
		return err
	}
	printf(cmd.Root().Writer, "Module successfully updated! You can view your changes online here: %s", response.GetUrl())

	// if the module id prefix is an org id, check to see if a public namespace has been set and update the manifest if it has
	if isValidOrgID(moduleID.prefix) {
		org, err := client.getOrg(ctx, moduleID.prefix)
		if err != nil {
			return errors.Wrap(err, "failed to update meta.json with new information from Viam")
		}
		if org.PublicNamespace != "" {
			moduleID.prefix = org.PublicNamespace
			manifest.ModuleID = moduleID.String()
			if err := writeManifest(manifestPath, manifest); err != nil {
				return errors.Wrap(err, "failed to update meta.json with new information from Viam")
			}
		}
	}
	return nil
}

type uploadModuleArgs struct {
	Module          string
	PublicNamespace string
	OrgID           string
	Name            string
	Version         string
	Platform        string
	Tags            []string
	Force           bool
	Upload          string
}

// UploadModuleAction is the corresponding action for 'module upload'.
func UploadModuleAction(ctx context.Context, cmd *cli.Command, args uploadModuleArgs) error {
	manifestPath := args.Module
	publicNamespaceArg := args.PublicNamespace
	orgIDArg := args.OrgID
	nameArg := args.Name
	versionArg := args.Version
	platformArg := args.Platform
	forceUploadArg := args.Force
	constraints := args.Tags
	moduleUploadPath := args.Upload
	if moduleUploadPath == "" {
		moduleUploadPath = cmd.Args().First()
	}
	if moduleUploadPath == "" {
		return errors.New("nothing to upload -- please provide a path to your module. Use --help for more information")
	}

	// Clean the version argument to ensure compatibility with github tag standards
	versionArg = strings.TrimPrefix(versionArg, "v")

	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}

	var moduleID moduleID
	// if the manifest cant be found, use passed in arguments to determine the module id
	if _, err = os.Stat(manifestPath); err != nil {
		if nameArg == "" || (publicNamespaceArg == "" && orgIDArg == "") {
			return errors.New("unable to find the meta.json. " +
				"If you want to upload a version without a meta.json, you must supply a module name and namespace (or module name and org-id)",
			)
		}
		moduleID.name = nameArg
		if publicNamespaceArg != "" {
			moduleID.prefix = publicNamespaceArg
		} else {
			moduleID.prefix = orgIDArg
		}
	} else {
		// if we can find a manifest, use that
		manifest, err := loadManifest(manifestPath)
		if err != nil {
			return err
		}
		moduleID, err = parseModuleID(manifest.ModuleID)
		if err != nil {
			return err
		}
		if nameArg != "" && (nameArg != moduleID.name) {
			// This is almost certainly a mistake we want to catch
			return errors.Errorf("module name %q was supplied on the command line but the meta.json has a module ID of %q", nameArg,
				moduleID.name)
		}

		moduleID, err = validateModuleID(ctx, client, moduleID.String(), publicNamespaceArg, orgIDArg)
		if err != nil {
			return err
		}

		validateModels(cmd.Root().ErrWriter, &manifest)
		if err := validateManifestLimits(&manifest); err != nil {
			return err
		}

		_, err = client.updateModule(ctx, moduleID, manifest)
		if err != nil {
			return errors.Wrap(err, "Module update failed. Please correct the following issues in your meta.json")
		}
	}

	tarballPath := moduleUploadPath
	if !isTarball(tarballPath) {
		tarballPath, err = createTarballForUpload(moduleUploadPath, cmd.Root().Writer)
		if err != nil {
			return err
		}
		defer utils.RemoveFileNoError(tarballPath)
	}

	if !forceUploadArg {
		if err := validateModuleFile(ctx, client, cmd, moduleID, tarballPath, versionArg, platformArg, moduleUploadPath); err != nil {
			return fmt.Errorf(
				"error validating module: %w. For more details, please visit: https://docs.viam.com/cli/reference/#module ",
				err,
			)
		}
	}

	response, err := client.uploadModuleFile(ctx, moduleID, versionArg, platformArg, constraints, tarballPath)
	if err != nil {
		return err
	}

	printf(cmd.Root().Writer, "Version successfully uploaded! you can view your changes online here: %s", response.GetUrl())

	return nil
}

// call validateModelAPI on all models in manifest and warn if violations.
func validateModels(errWriter io.Writer, manifest *ModuleManifest) {
	for _, model := range manifest.Models {
		if err := validateModelAPI(model.API); err != nil {
			warningf(errWriter, "error validating API string %s: %s", model.API, err)
		}
		for _, api := range model.APIs {
			if err := validateModelAPI(api); err != nil {
				warningf(errWriter, "error validating API string %s: %s", api, err)
			}
		}
		// A composite declares its full co-equal set in apis; the primary api must be one of them.
		if len(model.APIs) > 0 && !slices.Contains(model.APIs, model.API) {
			warningf(errWriter, "model %s: api %q must be one of apis %v", model.Model, model.API, model.APIs)
		}
	}
}

// Longest values, in bytes, that app.viam.com accepts for these manifest fields.
const (
	maxModelDescriptionLength        = 100
	maxMachinePickerHeadingLength    = 60
	maxMachinePickerSubheadingLength = 256
)

// validateManifestLimits mirrors the length limits app.viam.com enforces on a manifest, so they fail
// locally (and in CI via 'module lint-manifest') instead of only when a release publishes the module.
func validateManifestLimits(manifest *ModuleManifest) error {
	var errs error
	for _, model := range manifest.Models {
		if model.Description != nil && len(*model.Description) > maxModelDescriptionLength {
			errs = multierr.Append(errs, errors.Errorf(
				"short_description for model %s is %d characters, exceeds maximum length of %d",
				model.Model, len(*model.Description), maxModelDescriptionLength,
			))
		}
	}
	for _, app := range manifest.Apps {
		if app.Customizations == nil || app.Customizations.MachinePicker == nil {
			continue
		}
		picker := app.Customizations.MachinePicker
		if len(picker.Heading) > maxMachinePickerHeadingLength {
			errs = multierr.Append(errs, errors.Errorf(
				"machinePicker heading for application %s is %d characters, exceeds maximum length of %d",
				app.Name, len(picker.Heading), maxMachinePickerHeadingLength,
			))
		}
		if len(picker.Subheading) > maxMachinePickerSubheadingLength {
			errs = multierr.Append(errs, errors.Errorf(
				"machinePicker subheading for application %s is %d characters, exceeds maximum length of %d",
				app.Name, len(picker.Subheading), maxMachinePickerSubheadingLength,
			))
		}
	}
	return errs
}

type lintManifestArgs struct {
	Module string
}

// LintManifestAction is the corresponding Action for 'module lint-manifest'. It checks meta.json
// offline, without credentials, so CI can catch manifest errors before a release publishes it.
func LintManifestAction(ctx context.Context, cmd *cli.Command, args lintManifestArgs) error {
	manifest, err := loadManifest(args.Module)
	if err != nil {
		return err
	}
	if _, err := parseModuleID(manifest.ModuleID); err != nil {
		return err
	}
	validateModels(cmd.Root().ErrWriter, &manifest)
	if err := validateManifestLimits(&manifest); err != nil {
		return err
	}
	printf(cmd.Root().Writer, "no problems found in %s", args.Module)
	return nil
}

// return a useful error if the model string looks wrong.
func validateModelAPI(modelAPI string) error {
	api, err := resource.ParseAPIString(modelAPI)
	if err != nil {
		return errors.Wrap(err, "unparseable model string")
	}
	if err := api.Validate(); err != nil {
		return errors.Wrap(err, "failed to validate API")
	}
	if !slices.Contains(rdkAPITypes, api.Type.Name) {
		return unknownRdkAPITypeError{APIType: api.Type.Name}
	}
	return nil
}

type updateModelsArgs struct {
	Module string
	Binary string
}

// UpdateModelsAction figures out the models that a module supports and updates it's metadata file.
func UpdateModelsAction(ctx context.Context, cmd *cli.Command, args updateModelsArgs) error {
	logger := logging.NewLogger("x")

	manifest, err := loadManifest(args.Module)
	if err != nil {
		return err
	}

	binary := args.Binary
	if binary == "" {
		binary = manifest.Entrypoint
	}
	if binary == "" {
		return errors.New("no binary specified: use --binary or set entrypoint in meta.json")
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return err
	}

	// if the path is a directory or doesn't exist, fall back to looking for a
	// meta.json in the parent directory — matches legacy behavior where users
	// passed a module directory path rather than the exact binary
	if info, statErr := os.Stat(binary); statErr != nil || info.IsDir() {
		innerManifest, loadErr := loadManifest(filepath.Join(filepath.Dir(binary), "meta.json"))
		if loadErr != nil || innerManifest.Entrypoint == "" {
			return errors.Errorf("could not find binary or meta.json at %s", binary)
		}
		binary = filepath.Join(filepath.Dir(binary), innerManifest.Entrypoint)
	}

	newModels, err := readModels(binary, logger)
	if err != nil {
		return err
	}

	// Get the directory containing the meta.json file
	manifestDir := filepath.Dir(args.Module)

	// For each model, check if a corresponding markdown file exists
	for i := range newModels {
		markdownFilename := modelTripleToMarkdownFilename(newModels[i].Model)
		markdownPath := filepath.Join(manifestDir, markdownFilename)

		// Check if the markdown file exists
		if _, err := os.Stat(markdownPath); err == nil {
			// File exists, set the markdown link
			newModels[i].MarkdownLink = &markdownFilename
		}
	}

	if sameModels(newModels, manifest.Models) {
		return nil
	}

	manifest.Models = newModels
	return writeManifest(args.Module, manifest)
}

func (c *viamClient) createModule(ctx context.Context, moduleName, organizationID string) (*apppb.CreateModuleResponse, error) {
	req := apppb.CreateModuleRequest{
		Name:           moduleName,
		OrganizationId: organizationID,
	}
	return c.client.CreateModule(ctx, &req)
}

func (c *viamClient) getModule(ctx context.Context, moduleID moduleID) (*apppb.GetModuleResponse, error) {
	req := apppb.GetModuleRequest{
		ModuleId: moduleID.String(),
	}
	return c.client.GetModule(ctx, &req)
}

func (c *viamClient) updateModule(ctx context.Context, moduleID moduleID, manifest ModuleManifest) (*apppb.UpdateModuleResponse, error) {
	var models []*apppb.Model
	for _, moduleComponent := range manifest.Models {
		models = append(models, moduleComponentToProto(moduleComponent))
	}
	var apps []*apppb.App
	for _, appComponent := range manifest.Apps {
		apps = append(apps, appComponentToProto(appComponent))
	}
	visibility, err := visibilityToProto(manifest.Visibility)
	if err != nil {
		return nil, err
	}

	var markdownDocs *string
	// Try to read markdown content from the specified link or default README
	markdownPath := defaultReadmeFilename
	if manifest.MarkdownLink != nil {
		markdownPath = *manifest.MarkdownLink
	}

	if content, err := getMarkdownContent(markdownPath); err == nil {
		markdownDocs = &content
	} else {
		warningf(os.Stderr, "Failed to read markdown content from %s: %v", markdownPath, err)
		warningf(os.Stderr, "Please document your module with a README.md. You can configure meta.json to read "+
			"documentation from a file path with the 'markdown_link' field.")
	}
	req := apppb.UpdateModuleRequest{
		ModuleId:            moduleID.String(),
		Visibility:          visibility,
		Url:                 manifest.URL,
		Description:         manifest.Description,
		Models:              models,
		Apps:                apps,
		Entrypoint:          manifest.Entrypoint,
		MarkdownDescription: markdownDocs,
	}
	if manifest.FirstRun != "" {
		req.FirstRun = &manifest.FirstRun
	}
	return c.client.UpdateModule(ctx, &req)
}

func (c *viamClient) uploadModuleFile(
	ctx context.Context,
	moduleID moduleID,
	version,
	platform string,
	constraints []string,
	tarballPath string,
) (*apppb.UploadModuleFileResponse, error) {
	//nolint:gosec
	file, err := os.Open(tarballPath)
	if err != nil {
		return nil, err
	}
	defer vutils.UncheckedErrorFunc(file.Close)
	stream, err := c.client.UploadModuleFile(ctx)
	if err != nil {
		return nil, err
	}
	moduleFileInfo := apppb.ModuleFileInfo{
		ModuleId:     moduleID.String(),
		Version:      version,
		Platform:     platform,
		PlatformTags: constraints,
	}
	req := &apppb.UploadModuleFileRequest{
		ModuleFile: &apppb.UploadModuleFileRequest_ModuleFileInfo{ModuleFileInfo: &moduleFileInfo},
	}
	if err := stream.Send(req); err != nil {
		return nil, err
	}

	var errs error
	// We do not add the EOF as an error because all server-side errors trigger an EOF on the stream
	// This results in extra clutter to the error msg
	if err := sendUploadRequests(ctx, stream, file, c.c.Root().Writer, getNextModuleUploadRequest); err != nil && !errors.Is(err, io.EOF) {
		errs = multierr.Combine(errs, errors.Wrapf(err, "could not upload %s", file.Name()))
	}

	resp, closeErr := stream.CloseAndRecv()
	errs = multierr.Combine(errs, closeErr)
	return resp, errs
}

func validateModuleFile(
	ctx context.Context, client *viamClient, cmd *cli.Command, moduleID moduleID, tarballPath, version, platform, uploadPath string,
) error {
	getModuleResp, err := client.getModule(ctx, moduleID)
	if err != nil {
		return err
	}

	if versionHasOnlyApps(getModuleResp.Module, version) {
		return nil // no need to validate the module file for a module with only apps associated with
	}

	entrypoint, err := getEntrypointForVersion(getModuleResp.Module, version)
	if err != nil {
		return err
	}
	//nolint:gosec
	file, err := os.Open(tarballPath)
	if err != nil {
		return err
	}
	defer vutils.UncheckedErrorFunc(file.Close)
	archive, err := gzip.NewReader(file)
	if err != nil {
		return err
	}

	tarReader := tar.NewReader(archive)
	// stores all names of alternative entrypoints if the user has a path error
	filesWithSameNameAsEntrypoint := []string{}
	// stores all symlinks that leave the module root
	badSymlinks := map[string]string{}
	foundEntrypoint := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.Wrapf(err, "error reading %s", file.Name())
		}
		if header.Typeflag == tar.TypeLink || header.Typeflag == tar.TypeSymlink {
			base := filepath.Base(tarballPath)
			if filepath.IsAbs(header.Linkname) ||
				//nolint:gosec
				!strings.HasPrefix(filepath.Join(base, header.Linkname), base) {
				badSymlinks[header.Name] = header.Linkname
			}
		}
		path := header.Name

		// If path equals entrypoint, we have found the right file. On Windows, allow for an
		// optional ".exe" at the end, because Windows can automatically resolve the entrypoint
		// "foo" to the executable "foo.exe" when needed.
		if filepath.Clean(path) == filepath.Clean(entrypoint) ||
			(strings.HasPrefix(strings.ToLower(platform), osWindows) &&
				filepath.Clean(path) == filepath.Clean(entrypoint)+".exe") {
			info := header.FileInfo()
			if info.IsDir() {
				return errors.Errorf(
					"the module archive contains a directory at the entrypoint %q instead of an executable file",
					entrypoint,
				)
			}

			if info.Mode().Perm()&0o100 == 0 {
				return errors.Errorf(
					"the module archive contains a file at the entrypoint %q, but that file is not marked as executable",
					entrypoint,
				)
			}
			// executable file at entrypoint. validation succeeded.
			// continue looping to find symlinks
			foundEntrypoint = true
			if parsed := getExecutableArch(tarReader); parsed != "" && parsed != platform {
				warningf(cmd.Root().ErrWriter,
					"You've tagged %s but your binary has platform %s. (This warning is experimental, ignore if it doesn't make sense).",
					platform, parsed)
			}
		}
		if filepath.Base(path) == filepath.Base(entrypoint) {
			filesWithSameNameAsEntrypoint = append(filesWithSameNameAsEntrypoint, path)
		}
	}
	if len(badSymlinks) > 0 {
		warningf(client.c.Root().ErrWriter, "Module contains symlinks to files outside the package."+
			" This might cause issues on other smart machines:")
		numPrinted := 0
		for name := range badSymlinks {
			printf(client.c.Root().ErrWriter, "\t%s -> %s", name, badSymlinks[name])
			// only print at most 10 links (virtual environments can have thousands of links)
			if numPrinted++; numPrinted == 10 {
				printf(client.c.Root().ErrWriter, "\t...")
				break
			}
		}
	}
	if !foundEntrypoint {
		extraErrInfo := ""
		if len(filesWithSameNameAsEntrypoint) > 0 {
			extraErrInfo = fmt.Sprintf(". Did you mean to set your entrypoint to %v?", filesWithSameNameAsEntrypoint)
		}
		if !isTarball(uploadPath) {
			return fmt.Errorf("archive for uploading must be a *.tar.gz file, provided %s%s", uploadPath, extraErrInfo)
		}
		return errors.Errorf("the archive does not contain a file at the desired entrypoint %q%s",
			entrypoint, extraErrInfo)
	}
	// success
	return nil
}

// runs ParseFileType on the output of running `file` on whatever is in the tarball. Returns empty string if anything went wrong.
func getExecutableArch(reader *tar.Reader) string {
	if _, err := exec.LookPath("file"); err != nil {
		return ""
	}
	//nolint: noctx
	cmd := exec.Command("file", "-")
	cmd.Stdin = reader
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return ParseFileType(string(output))
}

func visibilityToProto(visibility string) (apppb.Visibility, error) {
	switch visibility {
	case moduleVisibilityPrivate:
		return apppb.Visibility_VISIBILITY_PRIVATE, nil
	case moduleVisibilityPublic:
		return apppb.Visibility_VISIBILITY_PUBLIC, nil
	case moduleVisibilityPublicUnlisted:
		return apppb.Visibility_VISIBILITY_PUBLIC_UNLISTED, nil
	default:
		return apppb.Visibility_VISIBILITY_UNSPECIFIED,
			errors.Errorf("invalid module visibility. must be either %q, %q, or %q",
				moduleVisibilityPublic, moduleVisibilityPrivate, moduleVisibilityPublicUnlisted)
	}
}

func moduleComponentToProto(moduleComponent ModuleComponent) *apppb.Model {
	model := &apppb.Model{
		Api:         moduleComponent.API,
		Model:       moduleComponent.Model,
		Description: moduleComponent.Description,
	}

	// Always record the full API set so consumers can read apis as the single source of truth; api
	// stays set as a back-compat pointer to one of them.
	model.Apis = modelAPIs(moduleComponent)

	// If a markdown link is provided, read the content
	if moduleComponent.MarkdownLink != nil {
		if content, err := getMarkdownContent(*moduleComponent.MarkdownLink); err == nil {
			model.MarkdownDocumentation = &content
		} else {
			warningf(os.Stderr, "Failed to read markdown content from %s: %v", *moduleComponent.MarkdownLink, err)
		}
	}

	return model
}

func appComponentToProto(appComponent AppComponent) *apppb.App {
	var allowedOrgIDs *apppb.AllowedOrgIDs
	if len(appComponent.AllowedOrgIDs) > 0 {
		allowedOrgIDs = &apppb.AllowedOrgIDs{Ids: appComponent.AllowedOrgIDs}
	}
	app := &apppb.App{
		Name:          appComponent.Name,
		Type:          appComponent.Type,
		Entrypoint:    appComponent.Entrypoint,
		FragmentIds:   appComponent.FragmentIDs,
		AllowedOrgIds: allowedOrgIDs,
	}

	if appComponent.LogoPath != "" {
		app.LogoPath = &appComponent.LogoPath
	}

	if appComponent.Customizations != nil && appComponent.Customizations.MachinePicker != nil {
		machinePicker := &apppb.MachinePickerCustomizations{}
		if appComponent.Customizations.MachinePicker.Heading != "" {
			machinePicker.Heading = &appComponent.Customizations.MachinePicker.Heading
		}
		if appComponent.Customizations.MachinePicker.Subheading != "" {
			machinePicker.Subheading = &appComponent.Customizations.MachinePicker.Subheading
		}
		app.Customizations = &apppb.AppCustomizations{
			MachinePicker: machinePicker,
		}
	}

	return app
}

func parseModuleID(id string) (moduleID, error) {
	// This parsing is intentionally lenient so that the backend does the real validation
	splitModuleName := strings.Split(id, ":")
	if len(splitModuleName) != 2 {
		return moduleID{}, errors.Errorf("invalid module name '%s'."+
			" Module name must be in the form 'public-namespace:module-name' for public modules"+
			" or 'org-id:module-name' for private modules in organizations without a public namespace", id)
	}
	return moduleID{prefix: splitModuleName[0], name: splitModuleName[1]}, nil
}

func (m *moduleID) String() string {
	return fmt.Sprintf("%s:%s", m.prefix, m.name)
}

// validateModuleID tries to parse the manifestModuleID and checks that it matches the publicNamespaceArg and orgIDArg if they are provided.
func validateModuleID(
	ctx context.Context,
	client *viamClient,
	manifestModuleID,
	publicNamespaceArg,
	orgIDArg string,
) (moduleID, error) {
	modID, err := parseModuleID(manifestModuleID)
	if err != nil {
		return moduleID{}, err
	}

	// if either publicNamespaceArg or orgIDArg are set, check that they match the passed moduleID
	if publicNamespaceArg != "" || orgIDArg != "" {
		org, err := resolveOrg(ctx, client, publicNamespaceArg, orgIDArg)
		if err != nil {
			return moduleID{}, err
		}
		expectedOrg, err := getOrgByModuleIDPrefix(ctx, client, modID.prefix)
		if err != nil {
			return moduleID{}, err
		}
		if org.GetId() != expectedOrg.GetId() {
			// This is almost certainly a user mistake
			// Preferring org name rather than orgid here because the manifest probably has it specified in terms of
			// public_namespace so returning the ids would be frustrating
			return moduleID{}, errors.Errorf("the meta.json specifies a different org %q than the one provided via args %q",
				expectedOrg.GetName(), org.GetName())
		}
	}
	return modID, nil
}

// resolveOrg accepts either an orgID or a publicNamespace (one must be an empty string).
// If orgID is an empty string, it will use the publicNamespace to resolve it.
func resolveOrg(ctx context.Context, client *viamClient, publicNamespace, orgID string) (*apppb.Organization, error) {
	if orgID != "" {
		if publicNamespace != "" {
			return nil, errors.New("cannot specify both org-id and public-namespace")
		}
		if !isValidOrgID(orgID) {
			return nil, errors.Errorf("provided org-id %q is not a valid org-id", orgID)
		}
		org, err := client.getOrg(ctx, orgID)
		if err != nil {
			return nil, err
		}
		return org, nil
	}
	// Use publicNamespace to back-derive what the org is
	if publicNamespace == "" {
		return nil, errors.New("must provide either org-id or public-namespace")
	}
	org, err := client.getUserOrgByPublicNamespace(ctx, publicNamespace)
	if err != nil {
		return nil, err
	}
	return org, nil
}

func getOrgByModuleIDPrefix(ctx context.Context, client *viamClient, moduleIDPrefix string) (*apppb.Organization, error) {
	if isValidOrgID(moduleIDPrefix) {
		return client.getOrg(ctx, moduleIDPrefix)
	}
	return client.getUserOrgByPublicNamespace(ctx, moduleIDPrefix)
}

// isValidOrgID checks if the str is a valid uuid.
func isValidOrgID(str string) bool {
	_, err := uuid.Parse(str)
	return err == nil
}

func loadManifest(manifestPath string) (ModuleManifest, error) {
	//nolint:gosec
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ModuleManifest{}, errors.Wrapf(err, "cannot find %s", manifestPath)
		}
		return ModuleManifest{}, err
	}
	return parseManifest(manifestBytes)
}

// parseManifest unmarshals raw meta.json bytes into a ModuleManifest. It is
// shared by loadManifest (local file) and the remote-manifest fetch used to
// validate a cloud build against the repo it will actually build.
func parseManifest(manifestBytes []byte) (ModuleManifest, error) {
	var manifest ModuleManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return ModuleManifest{}, err
	}
	return manifest, nil
}

// loadManifestOrNil doesn't throw error on missing.
func loadManifestOrNil(path string) (*ModuleManifest, error) {
	manifest, err := loadManifest(path)
	if err == nil {
		return &manifest, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		//nolint:nilnil
		return nil, nil
	}
	return nil, err
}

func writeManifest(manifestPath string, manifest ModuleManifest) error {
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	//nolint:gosec
	manifestFile, err := os.Create(manifestPath)
	if err != nil {
		return errors.Wrapf(err, "failed to create %s", manifestPath)
	}
	defer func() { vutils.UncheckedError(manifestFile.Close()) }()
	if _, err := manifestFile.Write(manifestBytes); err != nil {
		return errors.Wrapf(err, "failed to write manifest to %s", manifestPath)
	}

	return nil
}

// versionHasOnlyApps returns true if the provided version has apps associated with it.
func versionHasOnlyApps(mod *apppb.Module, version string) bool {
	for _, ver := range mod.Versions {
		if ver.Version == version {
			return len(ver.Apps) > 0 && len(ver.Models) == 0
		}
	}
	return len(mod.Apps) > 0 && len(mod.Models) == 0
}

// getEntrypointForVersion returns the entrypoint associated with the provided version, or the last updated entrypoint if it doesnt exit.
func getEntrypointForVersion(mod *apppb.Module, version string) (string, error) {
	for _, ver := range mod.Versions {
		if ver.Version == version {
			return ver.Entrypoint, nil
		}
	}
	if mod.Entrypoint == "" {
		return "", errors.New("no entrypoint has been set for your module. add one to your meta.json and then update your module")
	}
	// if there is no entrypoint set yet, use the last uploaded entrypoint
	return mod.Entrypoint, nil
}

func createTarballForUpload(moduleUploadPath string, stdout io.Writer) (string, error) {
	tmpFile, err := os.CreateTemp("", "module-upload-*.tar.gz")
	if err != nil {
		return "", errors.Wrap(err, "failed to create temporary archive file")
	}
	defer func() {
		if err := tmpFile.Close(); err != nil {
			Errorf(stdout, "failed to close temporary archive file %q", tmpFile.Name())
		}
	}()

	tmpFileWriter := bufio.NewWriter(tmpFile)
	archiveFiles, err := getArchiveFilePaths([]string{moduleUploadPath})
	if err != nil {
		return "", errors.Wrapf(err, "failed to find files to compress in %q", moduleUploadPath)
	}
	if len(archiveFiles) == 0 {
		return "", errors.Errorf("failed to find any files in %q", moduleUploadPath)
	}
	if err := createArchive(archiveFiles, tmpFileWriter, stdout); err != nil {
		return "", errors.Wrap(err, "failed to create temp archive")
	}
	if err := tmpFileWriter.Flush(); err != nil {
		return "", errors.Wrap(err, "failed to flush buffer while creating temp archive")
	}
	return tmpFile.Name(), nil
}

func readModels(path string, logger logging.Logger) ([]ModuleComponent, error) {
	tmpdir, err := os.MkdirTemp("", "viam-cli-test-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := os.RemoveAll(tmpdir); err != nil {
			logger.Warnw("failed to delete temp directory", "path", tmpdir, "error", err)
		}
	}()
	parentAddr := tmpdir + "/parent.sock"

	// allows a module to start without connecting to a parent
	if err := os.Setenv(module.NoModuleParentEnvVar, "true"); err != nil {
		return nil, err
	}
	//nolint:errcheck
	defer os.Unsetenv(module.NoModuleParentEnvVar)

	cfg := modconfig.Module{
		Name:    "xxxx",
		ExePath: path,
		Type:    modconfig.ModuleTypeLocal,
	}

	parentAddrs := modconfig.ParentSockAddrs{UnixAddr: parentAddr}
	if runtime.GOOS == osWindows {
		// tcp mode needs to be true on windows python
		parentAddrs = modconfig.ParentSockAddrs{TCPAddr: "127.0.0.1:0"}
		cfg.TCPMode = true
	}
	mgr, err := modmanager.NewManager(context.Background(), parentAddrs, logger, modmanageroptions.Options{
		UntrustedEnv:            false,
		HandleOrphanedResources: func(_ context.Context, _ []resource.Name) {},
	})
	if err != nil {
		return nil, err
	}
	defer vutils.UncheckedErrorFunc(func() error { return mgr.Close(context.Background()) })

	err = mgr.Add(context.TODO(), cfg)
	if err != nil {
		return nil, err
	}

	// A composite model is registered once per API it serves, so the handles report the same model
	// under several API keys. Group by model and emit a single entry carrying the full API set rather
	// than a duplicate entry per API.
	apisByModel := map[string][]string{}
	h := mgr.Handles()
	for k, v := range h[cfg.Name] {
		for _, m := range v {
			apisByModel[m.String()] = append(apisByModel[m.String()], k.API.String())
		}
	}
	res := make([]ModuleComponent, 0, len(apisByModel))
	for model, apis := range apisByModel {
		slices.Sort(apis)
		res = append(res, ModuleComponent{API: apis[0], APIs: apis, Model: model})
	}
	slices.SortFunc(res, func(a, b ModuleComponent) int { return strings.Compare(a.Model, b.Model) })

	return res, nil
}

func sameModels(a, b []ModuleComponent) bool {
	if len(a) != len(b) {
		return false
	}

	for _, x := range a {
		found := false

		for _, y := range b {
			if x.Model == y.Model && slices.Equal(modelAPIs(x), modelAPIs(y)) {
				found = true
				break
			}
		}

		if !found {
			return false
		}
	}

	return true
}

// modelTripleToMarkdownFilename converts a model triple (namespace:module_name:model_name)
// to the corresponding markdown filename (namespace_module_name_model_name.md).
func modelTripleToMarkdownFilename(modelTriple string) string {
	// Replace colons with underscores
	filename := strings.ReplaceAll(modelTriple, ":", "_")
	return filename + ".md"
}

type sender[RequestT any] interface {
	Send(*RequestT) error
	CloseSend() error
}

// archiveBuildStream is a client-streaming RPC stream that sends N header
// requests followed by chunked archive bytes and returns a single response on
// close. Both StartReloadBuild and StartSourceUploadBuild satisfy this shape.
type archiveBuildStream[ReqT any, RespT any] interface {
	Send(*ReqT) error
	CloseSend() error
	CloseAndRecv() (*RespT, error)
}

// streamArchiveBuild opens archivePath, sends each header request in order,
// streams the file contents through chunkReq, and returns the typed response.
// Used by both reload (StartReloadBuild) and source-upload (StartSourceUploadBuild)
// flows; their differences are confined to the header/chunk constructors the
// callers pass in.
func streamArchiveBuild[ReqT, RespT any, StreamT archiveBuildStream[ReqT, RespT]](
	ctx context.Context,
	stream StreamT,
	archivePath string,
	headers []*ReqT,
	chunkReq func(*os.File) (*ReqT, int, error),
) (*RespT, error) {
	//nolint:gosec // archivePath is constructed by createGitArchive / createTarballForUpload
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer vutils.UncheckedErrorFunc(file.Close)

	for _, header := range headers {
		if err := stream.Send(header); err != nil {
			return nil, err
		}
	}

	var errs error
	// Suppress the "Uploading... X%" progress bar from sendUploadRequests; callers
	// drive their own progress UI (e.g. ProgressManager) around this helper.
	if err := sendUploadRequests(ctx, stream, file, io.Discard, chunkReq); err != nil && !errors.Is(err, io.EOF) {
		errs = multierr.Combine(errs, errors.Wrapf(err, "could not upload %s", file.Name()))
	}

	resp, closeErr := stream.CloseAndRecv()
	if closeErr != nil && !errors.Is(closeErr, io.EOF) {
		errs = multierr.Combine(errs, closeErr)
	}
	return resp, errs
}

func sendUploadRequests[RequestT any, StreamT sender[RequestT]](
	ctx context.Context,
	stream StreamT,
	file *os.File,
	stdout io.Writer,
	getRequest func(file *os.File) (*RequestT, int, error),
) error {
	stat, err := file.Stat()
	if err != nil {
		return err
	}
	fileSize := stat.Size()
	uploadedBytes := 0
	// Close the line with the progress reading
	defer printf(stdout, "")

	defer vutils.UncheckedErrorFunc(stream.CloseSend)
	// Loop until there is no more content to be read from file or the context expires.
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Get the next UploadRequest from the file.
		uploadReq, bytesCount, err := getRequest(file)

		// EOF means we've completed successfully.
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return errors.Wrap(err, "could not read file")
		}

		if err = stream.Send(uploadReq); err != nil {
			return err
		}

		uploadedBytes += bytesCount

		// Simple progress reading until we have a proper tui library
		uploadPercent := int(math.Ceil(100 * float64(uploadedBytes) / float64(fileSize)))
		fmt.Fprintf(stdout, "\rUploading... %d%% (%d/%d bytes)", uploadPercent, uploadedBytes, fileSize) //nolint:errcheck // no newline
	}
}

func getNextModuleUploadRequest(file *os.File) (*apppb.UploadModuleFileRequest, int, error) {
	byteArr, err := getBytesFromFile(file)
	if err != nil {
		return nil, 0, err
	}
	return &apppb.UploadModuleFileRequest{
		ModuleFile: &apppb.UploadModuleFileRequest_File{
			File: byteArr,
		},
	}, len(byteArr), nil
}

type downloadModuleFlags struct {
	Destination string
	ID          string
	OrgID       string
	Version     string
	Platform    string
}

// resolveModule resolves a module ID (falling back to meta.json when id is empty) and fetches the module.
func (c *viamClient) resolveModule(ctx context.Context, id string) (string, *apppb.GetModuleResponse, error) {
	moduleID := id
	if moduleID == "" {
		manifest, err := loadManifest(defaultManifestFilename)
		if err != nil {
			return "", nil, errors.Wrap(err, "trying to get module ID from meta.json")
		}
		moduleID = manifest.ModuleID
	}
	res, err := c.client.GetModule(ctx, &apppb.GetModuleRequest{ModuleId: moduleID})
	if err != nil {
		return "", nil, err
	}
	return moduleID, res, nil
}

func (c *viamClient) downloadModuleAction(ctx context.Context, cmd *cli.Command, flags downloadModuleFlags) (string, error) {
	moduleID, res, err := c.resolveModule(ctx, flags.ID)
	if err != nil {
		return "", err
	}

	requestedVersion := flags.Version
	platform := flags.Platform

	// if not reload version, validate module versions
	var fullVersion string
	var packageID string
	if !IsReloadVersion(requestedVersion) {
		if len(res.Module.Versions) == 0 {
			return "", errors.New("module has 0 uploaded versions, nothing to download")
		}

		var ver *apppb.VersionHistory
		if requestedVersion == "latest" {
			ver = res.Module.Versions[len(res.Module.Versions)-1]
		} else {
			for _, iVer := range res.Module.Versions {
				if iVer.Version == requestedVersion {
					ver = iVer
					break
				}
			}
			if ver == nil {
				return "", fmt.Errorf("version %s not found in versions for module", requestedVersion)
			}
		}
		if len(ver.Files) == 0 {
			return "", fmt.Errorf("version %s has 0 files uploaded", ver.Version)
		}

		if platform == "" {
			platform = fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)
			infof(cmd.Root().ErrWriter, "using default platform %s", platform)
		}
		if !slices.ContainsFunc(ver.Files, func(file *apppb.Uploads) bool { return file.Platform == platform }) {
			return "", fmt.Errorf("platform %s not present for version %s", platform, ver.Version)
		}
		fullVersion = fmt.Sprintf("%s-%s", ver.Version, strings.ReplaceAll(platform, "/", "-"))
		packageID = strings.ReplaceAll(moduleID, ":", "/")
	} else {
		fullVersion = fmt.Sprintf("%s-%s", requestedVersion, strings.ReplaceAll(platform, "/", "-"))
		packageID = fmt.Sprintf("%s/%s", flags.OrgID, res.Module.Name)
	}
	include := true
	packageType := packagespb.PackageType_PACKAGE_TYPE_MODULE
	// note: this is working around a GetPackage quirk where platform messes with version
	pkg, err := c.packageClient.GetPackage(ctx, &packagespb.GetPackageRequest{
		Id:         packageID,
		Version:    fullVersion,
		IncludeUrl: &include,
		Type:       &packageType,
	})
	if err != nil {
		return "", err
	}
	destName := strings.ReplaceAll(moduleID, ":", "-")
	return downloadPackageFromURL(ctx, c.authFlow.httpClient,
		flags.Destination, destName,
		fullVersion, pkg.Package.Url, c.conf.Auth,
	)
}

// DownloadModuleAction downloads a module.
func DownloadModuleAction(ctx context.Context, cmd *cli.Command, flags downloadModuleFlags) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	_, err = client.downloadModuleAction(ctx, cmd, flags)
	return err
}

type moduleVersionsFlags struct {
	ID     string
	Latest bool
	Count  int
}

// ModuleVersionsAction lists a module's uploaded versions, or the latest per platform with --latest.
func ModuleVersionsAction(ctx context.Context, cmd *cli.Command, flags moduleVersionsFlags) error {
	client, err := newViamClient(ctx, cmd)
	if err != nil {
		return err
	}
	return client.moduleVersionsAction(ctx, cmd, flags)
}

func (c *viamClient) moduleVersionsAction(ctx context.Context, cmd *cli.Command, flags moduleVersionsFlags) error {
	moduleID, res, err := c.resolveModule(ctx, flags.ID)
	if err != nil {
		return err
	}

	// only official released versions, excluding reload pseudo-versions and prereleases
	// exclude reload pseudo-versions; prereleases (e.g. -rc) are kept
	versions := make([]*apppb.VersionHistory, 0, len(res.Module.Versions))
	for _, ver := range res.Module.Versions {
		if !IsReloadVersion(ver.Version) {
			versions = append(versions, ver)
		}
	}
	if len(versions) == 0 {
		printf(cmd.Root().Writer, "module %s has 0 uploaded versions", moduleID)
		return nil
	}

	if flags.Latest {
		// versions arrive sorted ascending by semver (server-side), matching app's "latest" selection.
		// walk in order and overwrite per platform so the last (highest) version wins.
		latestByPlatform := make(map[string]string)
		for _, ver := range versions {
			for _, file := range ver.Files {
				latestByPlatform[file.Platform] = ver.Version
			}
		}
		platforms := make([]string, 0, len(latestByPlatform))
		for platform := range latestByPlatform {
			platforms = append(platforms, platform)
		}
		slices.Sort(platforms)
		for _, platform := range platforms {
			printf(cmd.Root().Writer, "%s\t%s", platform, latestByPlatform[platform])
		}
		return nil
	}

	// versions stored oldest->newest; print newest first, capped at flags.Count (0 = all)
	total := len(versions)
	shown := 0
	for i := total - 1; i >= 0; i-- {
		if flags.Count > 0 && shown >= flags.Count {
			break
		}
		ver := versions[i]
		platforms := make([]string, 0, len(ver.Files))
		for _, file := range ver.Files {
			entry := file.Platform
			if file.UploadedAt != nil {
				entry = fmt.Sprintf("%s (%s)", entry, file.UploadedAt.AsTime().Format("2006-01-02"))
			}
			platforms = append(platforms, entry)
		}
		// entries start with the platform, so sort for a stable order across rows
		slices.Sort(platforms)
		printf(cmd.Root().Writer, "%s\t%s", ver.Version, strings.Join(platforms, ", "))
		shown++
	}
	if shown < total {
		printf(cmd.Root().Writer, "showing %d of %d versions (omit --%s for all)", shown, total, generalFlagCount)
	}
	return nil
}

// getMarkdownContent reads and returns the content from a markdown file path.
// The path may include an anchor tag (e.g., "docs/api.md#section-name").
// The anchor tag is used to get the content of the section with the given anchor.
// In the case of a nested section, the anchor tag is used to get the content of the section with the given anchor.
// And the end of the section is determined by the next heading of the same or higher level.
func getMarkdownContent(markdownPath string) (string, error) {
	parts := strings.Split(markdownPath, "#")
	filePath := parts[0]
	var anchor string
	if len(parts) > 1 {
		anchor = parts[1]
	}

	//nolint:gosec
	content, err := os.ReadFile(filePath)
	if err != nil {
		return "", errors.Wrapf(err, "failed to read markdown file at %s", filePath)
	}

	if anchor == "" {
		return string(content), nil
	}

	lines := strings.Split(string(content), "\n")
	sectionStart := -1
	startHeaderLevel := 0

	// Look for heading matching anchor and get its level
	possibleAnchors := []string{}
	anchorCounts := make(map[string]int)
	for i, line := range lines {
		if strings.HasPrefix(line, "#") {
			// Count actual # characters at start of line
			headerLevel := 0
			for _, char := range line {
				if char == '#' {
					headerLevel++
				} else {
					break
				}
			}

			headingAnchor := generateAnchor(line)

			// Check if this anchor already exists
			// If it does, add a numerical suffix to the anchor to make it unique
			// This makes the anchor unique and avoids conflicts with other anchors in the same file
			if count, exists := anchorCounts[headingAnchor]; exists {
				anchorCounts[headingAnchor]++
				headingAnchor = fmt.Sprintf("%s-%d", headingAnchor, count)
			} else {
				anchorCounts[headingAnchor] = 1
			}

			possibleAnchors = append(possibleAnchors, headingAnchor)
			if headingAnchor == anchor {
				// Skip the header line to not include the header in the model docs, only the body of the section.
				sectionStart = i + 1
				startHeaderLevel = headerLevel
				break
			}
		}
	}

	// If the section matching the anchor is not found, return an error
	if sectionStart == -1 {
		return "", errors.Errorf(
			"section #%s not found in %s. Check the format of your markdown_link and ensure the anchor is correct. "+
				"You can anchor to the following headings: %v", anchor, filePath, possibleAnchors,
		)
	}

	// Find end of section (next heading of same or higher level)
	sectionEnd := len(lines)
	for i := sectionStart; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "#") {
			// Count actual # characters at start of line
			headerLevel := 0
			for _, char := range lines[i] {
				if char == '#' {
					headerLevel++
				} else {
					break
				}
			}

			if headerLevel <= startHeaderLevel {
				sectionEnd = i
				break
			}
		}
	}

	return strings.Join(lines[sectionStart:sectionEnd], "\n"), nil
}

func generateAnchor(header string) string {
	// Convert to lowercase
	anchor := strings.ToLower(header)

	// Remove special characters except spaces and hyphens
	re := regexp.MustCompile(`[^\w\s-]`)
	anchor = re.ReplaceAllString(anchor, "")

	// Replace spaces with hyphens
	anchor = strings.ReplaceAll(anchor, " ", "-")

	// Remove leading and trailing hyphens
	anchor = strings.Trim(anchor, "-")

	// Collapse consecutive hyphens into a single hyphen
	reHyphen := regexp.MustCompile(`-+`)
	anchor = reHyphen.ReplaceAllString(anchor, "-")

	return anchor
}
