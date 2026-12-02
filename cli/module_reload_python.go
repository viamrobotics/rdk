package cli

import (
	"context"
	_ "embed"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/pkg/errors"
	"github.com/tidwall/pretty"
	"github.com/tidwall/sjson"
	"github.com/urfave/cli/v3"
	apppb "go.viam.com/api/app/v1"
)

//go:embed python_reload/run.sh
var pythonReloadRun []byte

const (
	pythonReloadRunName     = "run.sh"
	pythonReloadArchiveName = "python-source.tar.gz"
)

// pythonReloadIgnores keep local environments and build output out of the source archive even
// when the module's .gitignore doesn't list them.
var pythonReloadIgnores = []string{"venv/", ".venv/", "__pycache__/", "*.pyc", "dist/", "build/", "*.egg-info/"}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// reloadsFromSource reports whether the module opted in to running from source on reload.
func reloadsFromSource(manifest *ModuleManifest) bool {
	return manifest != nil && manifest.Build != nil &&
		manifest.Build.ReloadFromSource != nil && *manifest.Build.ReloadFromSource
}

// packagePythonSourceReload writes a tarball of the module's source to a new temp directory, with
// a run.sh that installs dependencies with uv and runs src/main.py, and a meta.json whose
// entrypoint is that run.sh. The caller removes the returned directory when done.
func (c *viamClient) packagePythonSourceReload(manifestPath string) (archivePath, tmpDir string, err error) {
	moduleDir := filepath.Dir(manifestPath)
	if !fileExists(filepath.Join(moduleDir, "src", "main.py")) {
		return "", "", errors.Errorf("reload_from_source requires src/main.py in %s", moduleDir)
	}
	if !fileExists(filepath.Join(moduleDir, "requirements.txt")) && !fileExists(filepath.Join(moduleDir, "pyproject.toml")) {
		return "", "", errors.Errorf("reload_from_source requires a requirements.txt or pyproject.toml in %s", moduleDir)
	}

	//nolint:gosec // manifestPath is the user's own meta.json
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", "", err
	}
	rawManifest, err = sjson.SetBytes(rawManifest, "entrypoint", pythonReloadRunName)
	if err != nil {
		return "", "", err
	}

	injected := []injectedFile{
		{name: defaultManifestFilename, content: rawManifest},
		{name: pythonReloadRunName, content: pythonReloadRun, mode: 0o755},
	}

	tmpDir, err = os.MkdirTemp("", "viam-python-reload-*")
	if err != nil {
		return "", "", err
	}
	archivePath = filepath.Join(tmpDir, pythonReloadArchiveName)
	if err := c.writeSourceArchive(moduleDir, archivePath, pythonReloadIgnores, injected); err != nil {
		_ = os.RemoveAll(tmpDir) //nolint:errcheck
		return "", "", err
	}
	return archivePath, tmpDir, nil
}

// looksLikePythonTemplateModule reports whether a module appears to come from the Python template
// of `viam module generate` and builds with PyInstaller, so reloading from source should work.
func looksLikePythonTemplateModule(manifestPath string, manifest *ModuleManifest) bool {
	if manifest == nil || manifest.Build == nil || manifest.Build.Build != "./build.sh" {
		return false
	}
	moduleDir := filepath.Dir(manifestPath)
	//nolint:gosec // reading the module's own build script
	buildScript, err := os.ReadFile(filepath.Join(moduleDir, "build.sh"))
	if err != nil || !strings.Contains(string(buildScript), "PyInstaller") {
		return false
	}
	return fileExists(filepath.Join(moduleDir, "src", "main.py"))
}

// offerReloadFromSource asks whether to enable reload_from_source for a module that looks like
// it could use it, and records the answer in meta.json so the question is asked only once.
// Returns whether reload_from_source is now enabled.
func offerReloadFromSource(cmd *cli.Command, manifestPath string, manifest *ModuleManifest) (bool, error) {
	const hint = `this module can reload faster by running from source instead of building with PyInstaller. ` +
		`Set "reload_from_source": true in the "build" section of meta.json to enable it`
	if !isInteractive() {
		infof(cmd.Root().ErrWriter, "%s", hint)
		return false, nil
	}

	enable := true
	form := huh.NewForm(huh.NewGroup(
		huh.NewConfirm().
			Title("Reload faster by running from source?").
			Description("Reloads currently build this module with PyInstaller. With reload_from_source,\n" +
				"the CLI uploads the source instead, and the machine installs dependencies\n" +
				"with uv, cached between reloads. Released versions still use PyInstaller.\n\n" +
				`This adds "reload_from_source" to the "build" section of meta.json.`).
			Affirmative("Enable").
			Negative("Not now").
			Value(&enable),
	))
	if err := form.Run(); err != nil {
		return false, errors.Wrap(err, "reload_from_source prompt")
	}
	if err := setReloadFromSource(manifestPath, enable); err != nil {
		return false, err
	}
	manifest.Build.ReloadFromSource = &enable
	if !enable {
		infof(cmd.Root().ErrWriter, `saved "reload_from_source": false to meta.json; set it to true to enable later`)
	}
	return enable, nil
}

// setReloadFromSource sets build.reload_from_source in meta.json without dropping fields the CLI
// doesn't model, re-indenting the file with two spaces.
func setReloadFromSource(manifestPath string, enable bool) error {
	//nolint:gosec // manifestPath is the user's own meta.json
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	raw, err = sjson.SetBytes(raw, "build.reload_from_source", enable)
	if err != nil {
		return err
	}
	raw = pretty.PrettyOptions(raw, &pretty.Options{Indent: "  "})
	info, err := os.Stat(manifestPath)
	if err != nil {
		return err
	}
	return os.WriteFile(manifestPath, raw, info.Mode().Perm())
}

// pythonSourcePlatforms are the platforms run.sh can run on.
var pythonSourcePlatforms = []string{"linux/amd64", "linux/arm64", "darwin/arm64"}

// pythonReloadPackageVersions returns the package versions the app resolves for a cloud reload
// whose reload_time is reloadUnixTS: reload-{partID}-{unix}-{os}-{arch}. A machine that has not
// reported its platform gets the bare version and one per Unix platform, so whichever the app
// resolves exists.
func pythonReloadPackageVersions(partID string, reloadUnixTS int64, platform string) []string {
	base := getReloadVersion(reloadVersionPrefix, partID, reloadUnixTS, "")
	platformVersion := func(p string) string { return base + "-" + strings.ReplaceAll(p, "/", "-") }
	if platform != "" {
		return []string{platformVersion(platform)}
	}
	versions := []string{base}
	for _, p := range pythonSourcePlatforms {
		versions = append(versions, platformVersion(p))
	}
	return versions
}

// uploadPythonSourceReload uploads the source archive as the module package the machine downloads
// for a cloud reload at reloadUnixTS, to the primary org of the part's location.
func (c *viamClient) uploadPythonSourceReload(
	ctx context.Context, part *apppb.RobotPart, partID string, manifest *ModuleManifest, platform, archivePath string, reloadUnixTS int64,
) error {
	orgID, err := c.getOrgIDForPart(ctx, part)
	if err != nil {
		return err
	}
	moduleID, err := parseModuleID(manifest.ModuleID)
	if err != nil {
		return err
	}
	for _, version := range pythonReloadPackageVersions(partID, reloadUnixTS, platform) {
		if _, err := c.uploadPackageWithProgress(
			ctx, orgID, moduleID.name, version, string(PackageTypeModule), archivePath, nil, io.Discard,
		); err != nil {
			return errors.Wrapf(err, "uploading package version %s", version)
		}
	}
	return nil
}
