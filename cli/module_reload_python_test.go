package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	packagespb "go.viam.com/api/app/packages/v1"
	apppb "go.viam.com/api/app/v1"
	"go.viam.com/test"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

	"go.viam.com/rdk/cli/module_generate/modulegen"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/testutils/inject"
)

const pythonTemplateManifest = `{
  "module_id": "ns:mod",
  "entrypoint": "dist/main",
  "first_run": "setup_once.sh",
  "custom_field": "kept",
  "build": {
    "setup": "./setup.sh",
    "build": "./build.sh",
    "path": "dist/archive.tar.gz",
    "arch": ["linux/amd64"]
  }
}
`

// lintOnlyPyproject is the pyproject.toml the Python template generated before it declared
// dependencies: ruff settings and no [project] table.
const lintOnlyPyproject = `[tool.ruff.lint]
select = ["E4", "E7", "E9", "F", "I"]
`

// writePythonModule lays out a module like the Python template generates and returns its meta.json path.
func writePythonModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "meta.json"), pythonTemplateManifest)
	writeFile(t, filepath.Join(dir, "build.sh"), "python -m PyInstaller --onefile src/main.py")
	writeFile(t, filepath.Join(dir, "src", "main.py"), "print('hi')")
	writeFile(t, filepath.Join(dir, "src", "__pycache__", "main.cpython-313.pyc"), "bytecode")
	writeFile(t, filepath.Join(dir, "requirements.txt"), "viam-sdk")
	writeFile(t, filepath.Join(dir, "setup_once.sh"), "echo once")
	writeFile(t, filepath.Join(dir, "venv", "bin", "python"), "binary")
	return filepath.Join(dir, "meta.json")
}

func TestPackagePythonSourceReload(t *testing.T) {
	//nolint:dogsled
	_, vc, _, _ := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{}, map[string]any{}, "token")

	t.Run("packages source with run.sh and rewritten manifest", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		archivePath, tmpDir, err := vc.packagePythonSourceReload(manifestPath)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { os.RemoveAll(tmpDir) })
		test.That(t, filepath.Base(archivePath), test.ShouldEqual, pythonReloadArchiveName)

		entries := archiveEntries(t, archivePath)
		test.That(t, sortedKeys(entries), test.ShouldResemble, []string{
			"build.sh", "meta.json", "requirements.txt", pythonReloadRunName, "setup_once.sh", "src/main.py",
		})
		test.That(t, entries[pythonReloadRunName].content, test.ShouldEqual, string(pythonReloadRun))
		test.That(t, entries[pythonReloadRunName].mode, test.ShouldEqual, int64(0o755))

		meta := entries["meta.json"].content
		test.That(t, gjson.Get(meta, "entrypoint").String(), test.ShouldEqual, pythonReloadRunName)
		test.That(t, gjson.Get(meta, "first_run").String(), test.ShouldEqual, "setup_once.sh")
		test.That(t, gjson.Get(meta, "custom_field").String(), test.ShouldEqual, "kept")

		raw, err := os.ReadFile(manifestPath)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, string(raw), test.ShouldEqual, pythonTemplateManifest)
	})

	t.Run("pyproject.toml satisfies the dependency requirement", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		dir := filepath.Dir(manifestPath)
		test.That(t, os.Remove(filepath.Join(dir, "requirements.txt")), test.ShouldBeNil)
		writeFile(t, filepath.Join(dir, "pyproject.toml"), "[project]\nname = \"mod\"\n")
		_, tmpDir, err := vc.packagePythonSourceReload(manifestPath)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { os.RemoveAll(tmpDir) })
	})

	t.Run("requires dependencies file", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		test.That(t, os.Remove(filepath.Join(filepath.Dir(manifestPath), "requirements.txt")), test.ShouldBeNil)
		_, _, err := vc.packagePythonSourceReload(manifestPath)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "[project] table in pyproject.toml, or in a requirements.txt")
	})

	t.Run("a pyproject.toml that only configures tools declares no dependencies", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		dir := filepath.Dir(manifestPath)
		test.That(t, os.Remove(filepath.Join(dir, "requirements.txt")), test.ShouldBeNil)
		writeFile(t, filepath.Join(dir, "pyproject.toml"), lintOnlyPyproject)
		_, _, err := vc.packagePythonSourceReload(manifestPath)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "[project] table in pyproject.toml")
	})

	t.Run("requires src/main.py", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		test.That(t, os.Remove(filepath.Join(filepath.Dir(manifestPath), "src", "main.py")), test.ShouldBeNil)
		_, _, err := vc.packagePythonSourceReload(manifestPath)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "src/main.py")
	})
}

func TestLooksLikePythonTemplateModule(t *testing.T) {
	load := func(t *testing.T, manifestPath string) *ModuleManifest {
		t.Helper()
		manifest, err := loadManifestOrNil(manifestPath)
		test.That(t, err, test.ShouldBeNil)
		return manifest
	}

	t.Run("template module", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		test.That(t, looksLikePythonTemplateModule(manifestPath, load(t, manifestPath)), test.ShouldBeTrue)
	})

	t.Run("build script without PyInstaller", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		writeFile(t, filepath.Join(filepath.Dir(manifestPath), "build.sh"), "go build ./...")
		test.That(t, looksLikePythonTemplateModule(manifestPath, load(t, manifestPath)), test.ShouldBeFalse)
	})

	t.Run("different build command", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		manifest := load(t, manifestPath)
		manifest.Build.Build = "make module.tar.gz"
		test.That(t, looksLikePythonTemplateModule(manifestPath, manifest), test.ShouldBeFalse)
	})

	t.Run("no manifest", func(t *testing.T) {
		test.That(t, looksLikePythonTemplateModule("meta.json", nil), test.ShouldBeFalse)
	})
}

func TestSetReloadFromSource(t *testing.T) {
	manifestPath := writePythonModule(t)

	test.That(t, setReloadFromSource(manifestPath, false), test.ShouldBeNil)
	test.That(t, setReloadFromSource(manifestPath, true), test.ShouldBeNil)

	raw, err := os.ReadFile(manifestPath)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, json.Valid(raw), test.ShouldBeTrue)
	test.That(t, gjson.GetBytes(raw, "build.reload_from_source").Bool(), test.ShouldBeTrue)
	test.That(t, gjson.GetBytes(raw, "custom_field").String(), test.ShouldEqual, "kept")
	test.That(t, gjson.GetBytes(raw, "build.path").String(), test.ShouldEqual, "dist/archive.tar.gz")

	manifest, err := loadManifestOrNil(manifestPath)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, reloadsFromSource(manifest), test.ShouldBeTrue)
}

func TestOfferReloadFromSourceNonInteractive(t *testing.T) {
	//nolint:dogsled
	cCtx, _, _, _ := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{}, map[string]any{}, "token")
	manifestPath := writePythonModule(t)
	manifest, err := loadManifestOrNil(manifestPath)
	test.That(t, err, test.ShouldBeNil)

	enabled, err := offerReloadFromSource(cCtx, manifestPath, manifest)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, enabled, test.ShouldBeFalse)

	raw, err := os.ReadFile(manifestPath)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, string(raw), test.ShouldEqual, pythonTemplateManifest)
}

func TestHasOwnRunScript(t *testing.T) {
	manifestPath := writePythonModule(t)
	test.That(t, hasOwnRunScript(manifestPath), test.ShouldBeFalse)
	writeFile(t, filepath.Join(filepath.Dir(manifestPath), pythonReloadRunName), "exec python src/main.py")
	test.That(t, hasOwnRunScript(manifestPath), test.ShouldBeTrue)
}

// sh on the machine can't run a script with CRLF line endings, which a Windows checkout gives
// any file that .gitattributes doesn't keep LF. A CLI built from that checkout would ship it.
func TestPythonReloadScriptHasLFLineEndings(t *testing.T) {
	test.That(t, strings.Contains(string(pythonReloadRun), "\r"), test.ShouldBeFalse)
}

// pinnedUVVersion is the uv version run.sh installs.
func pinnedUVVersion(t *testing.T) string {
	t.Helper()
	match := regexp.MustCompile(`(?m)^UV_VERSION="([^"]+)"$`).FindSubmatch(pythonReloadRun)
	test.That(t, match, test.ShouldNotBeNil)
	return string(match[1])
}

// fakeUV stands in for uv in run.sh tests. It appends its arguments to $UV_LOG, reports version,
// and for `uv venv` creates a python that logs how it was run.
func fakeUV(version string) string {
	return strings.ReplaceAll(`#!/bin/sh
echo "$*" >> "$UV_LOG"
case "$1" in
--version) echo "uv FAKE_VERSION (fake 2026-01-01)" ;;
venv)
    for arg; do dir="$arg"; done
    mkdir -p "$dir/bin"
    printf '#!/bin/sh\necho "python $*" >> "$UV_LOG"\n' > "$dir/bin/python"
    chmod +x "$dir/bin/python"
    ;;
esac
`, "FAKE_VERSION", version)
}

// reloadScriptRun runs run.sh from a module directory. VIAM_MODULE_DATA, a bin directory that
// comes first on PATH, and the fake tools' logs all live in one temp directory.
type reloadScriptRun struct {
	root string
}

func newReloadScriptRun(t *testing.T, moduleFiles map[string]string) *reloadScriptRun {
	t.Helper()
	if runtime.GOOS == osWindows {
		t.Skip("run.sh does not run on Windows")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not installed")
	}
	r := &reloadScriptRun{root: t.TempDir()}
	for name, content := range moduleFiles {
		writeFile(t, r.path("module", name), content)
	}
	r.writeExecutable(t, r.path("module", pythonReloadRunName), string(pythonReloadRun))
	test.That(t, os.MkdirAll(r.path("bin"), 0o755), test.ShouldBeNil)
	return r
}

func (r *reloadScriptRun) path(elem ...string) string {
	return filepath.Join(append([]string{r.root}, elem...)...)
}

func (r *reloadScriptRun) writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	writeFile(t, path, content)
	test.That(t, os.Chmod(path, 0o755), test.ShouldBeNil)
}

// run runs run.sh and fails the test if it fails.
func (r *reloadScriptRun) run(t *testing.T) string {
	t.Helper()
	out, err := r.tryRun(t)
	if err != nil {
		t.Fatalf("run.sh failed: %v\n%s", err, out)
	}
	return out
}

// tryRun runs run.sh and returns its combined output.
func (r *reloadScriptRun) tryRun(t *testing.T) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", r.path("module", pythonReloadRunName))
	cmd.Env = append(os.Environ(),
		"VIAM_MODULE_DATA="+r.path("data"),
		"UV_LOG="+r.path("uv.log"),
		"PATH_UV_LOG="+r.path("path-uv.log"),
		"CURL_LOG="+r.path("curl.log"),
		"PINNED_UV="+r.path("pinned-uv"),
		"PATH="+r.path("bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// log returns a fake tool's log, or "" when that tool never ran.
func (r *reloadScriptRun) log(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(r.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	test.That(t, err, test.ShouldBeNil)
	return string(data)
}

// fakeCurl serves an installer that copies the pinned fake uv to where run.sh asked for it.
const fakeCurl = `#!/bin/sh
echo "$*" >> "$CURL_LOG"
echo 'mkdir -p "$UV_UNMANAGED_INSTALL" && cp "$PINNED_UV" "$UV_UNMANAGED_INSTALL/uv" && chmod +x "$UV_UNMANAGED_INSTALL/uv"'
`

func TestPythonReloadScriptUsesPinnedUV(t *testing.T) {
	pinned := pinnedUVVersion(t)
	moduleFiles := map[string]string{
		"src/main.py":      "print('hi')",
		"requirements.txt": "viam-sdk",
	}

	t.Run("ignores a uv on PATH", func(t *testing.T) {
		r := newReloadScriptRun(t, moduleFiles)
		r.writeExecutable(t, r.path("data", "bin", "uv"), fakeUV(pinned))
		r.writeExecutable(t, r.path("bin", "uv"), "#!/bin/sh\necho \"$*\" >> \"$PATH_UV_LOG\"\n")
		r.writeExecutable(t, r.path("bin", "curl"), fakeCurl)

		r.run(t)
		test.That(t, r.log(t, "path-uv.log"), test.ShouldBeEmpty)
		test.That(t, r.log(t, "curl.log"), test.ShouldBeEmpty)
		test.That(t, r.log(t, "uv.log"), test.ShouldContainSubstring, "python src/main.py")
	})

	for _, tc := range []struct {
		name      string
		installed string
	}{
		{name: "installs uv when there is none"},
		{name: "reinstalls a uv whose version only starts with the pin", installed: pinned + "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReloadScriptRun(t, moduleFiles)
			if tc.installed != "" {
				r.writeExecutable(t, r.path("data", "bin", "uv"), fakeUV(tc.installed))
			}
			r.writeExecutable(t, r.path("pinned-uv"), fakeUV(pinned))
			r.writeExecutable(t, r.path("bin", "curl"), fakeCurl)

			r.run(t)
			test.That(t, r.log(t, "curl.log"), test.ShouldContainSubstring, "https://astral.sh/uv/"+pinned+"/install.sh")
			test.That(t, r.log(t, "uv.log"), test.ShouldContainSubstring, "python src/main.py")
		})
	}

	t.Run("fails when the install does not produce the pinned uv", func(t *testing.T) {
		r := newReloadScriptRun(t, moduleFiles)
		r.writeExecutable(t, r.path("bin", "curl"), "#!/bin/sh\nexit 0\n")

		out, err := r.tryRun(t)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, out, test.ShouldContainSubstring, "Failed to install uv "+pinned)
	})
}

func TestPythonReloadScriptInstallsDependencies(t *testing.T) {
	pinned := pinnedUVVersion(t)
	generated, err := renderLanguageFiles(modulegen.ModuleInputs{
		Language: python, ResourceSubtype: "generic", ModelSnake: "my_model", SDKVersion: "0.80.0",
	})
	test.That(t, err, test.ShouldBeNil)

	const (
		projectWithoutDependencies = "[project]\nname = \"my-module\"\nversion = \"0.1.0\"\n"
		requirements               = "viam-sdk==0.80.0\n"
		locked                     = "version = 1\n"
	)
	for _, tc := range []struct {
		name    string
		files   map[string]string
		want    []string
		notWant []string
	}{
		{
			name:    "the generated pyproject.toml",
			files:   map[string]string{"pyproject.toml": generated["pyproject.toml"]},
			want:    []string{"pip install --python", "-r pyproject.toml -U --refresh"},
			notWant: []string{"requirements.txt", "sync"},
		},
		{
			name:    "a pyproject.toml that only configures tools, with requirements.txt",
			files:   map[string]string{"pyproject.toml": lintOnlyPyproject, "requirements.txt": requirements},
			want:    []string{"-r requirements.txt -U --refresh"},
			notWant: []string{"-r pyproject.toml", "sync"},
		},
		{
			name:    "a [project] table without dependencies, with requirements.txt",
			files:   map[string]string{"pyproject.toml": projectWithoutDependencies, "requirements.txt": requirements},
			want:    []string{"-r pyproject.toml -r requirements.txt -U --refresh"},
			notWant: []string{"sync"},
		},
		{
			name:    "dependencies in both files resolve together",
			files:   map[string]string{"pyproject.toml": generated["pyproject.toml"], "requirements.txt": requirements},
			want:    []string{"-r pyproject.toml -r requirements.txt -U --refresh"},
			notWant: []string{"sync"},
		},
		{
			name:    "uv.lock installs with uv sync",
			files:   map[string]string{"pyproject.toml": generated["pyproject.toml"], "uv.lock": locked},
			want:    []string{"sync --managed-python --no-dev --no-install-project --refresh"},
			notWant: []string{"pip install", "export"},
		},
		{
			name:  "uv.lock with requirements.txt installs it constrained to the lock",
			files: map[string]string{"pyproject.toml": generated["pyproject.toml"], "uv.lock": locked, "requirements.txt": requirements},
			want: []string{
				"sync --managed-python --no-dev --no-install-project --refresh",
				"export --frozen --no-dev --no-emit-project --no-hashes",
				"-r requirements.txt -c",
			},
			notWant: []string{"-r pyproject.toml"},
		},
		{
			name:    "uv.lock without a [project] table is ignored",
			files:   map[string]string{"pyproject.toml": lintOnlyPyproject, "uv.lock": locked, "requirements.txt": requirements},
			want:    []string{"-r requirements.txt -U --refresh"},
			notWant: []string{"sync"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["src/main.py"] = generated["src/main.py"]
			r := newReloadScriptRun(t, tc.files)
			r.writeExecutable(t, r.path("data", "bin", "uv"), fakeUV(pinned))

			r.run(t)
			uvLog := r.log(t, "uv.log")
			for _, want := range tc.want {
				test.That(t, uvLog, test.ShouldContainSubstring, want)
			}
			for _, notWant := range tc.notWant {
				test.That(t, uvLog, test.ShouldNotContainSubstring, notWant)
			}
			test.That(t, uvLog, test.ShouldContainSubstring, "python src/main.py")
		})
	}

	t.Run("reinstalls only when a dependency file changes", func(t *testing.T) {
		r := newReloadScriptRun(t, map[string]string{
			"src/main.py": generated["src/main.py"], "pyproject.toml": generated["pyproject.toml"], "requirements.txt": requirements,
		})
		r.writeExecutable(t, r.path("data", "bin", "uv"), fakeUV(pinned))
		installs := func() int { return strings.Count(r.log(t, "uv.log"), "pip install") }

		r.run(t)
		test.That(t, installs(), test.ShouldEqual, 1)
		r.run(t)
		test.That(t, installs(), test.ShouldEqual, 1)
		writeFile(t, r.path("module", "requirements.txt"), requirements+"numpy\n")
		r.run(t)
		test.That(t, installs(), test.ShouldEqual, 2)
	})

	t.Run("fails when nothing declares dependencies", func(t *testing.T) {
		r := newReloadScriptRun(t, map[string]string{"src/main.py": generated["src/main.py"], "pyproject.toml": lintOnlyPyproject})
		r.writeExecutable(t, r.path("data", "bin", "uv"), fakeUV(pinned))

		out, err := r.tryRun(t)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, out, test.ShouldContainSubstring, "[project] table in pyproject.toml")
	})
}

// fakePackageClient records CreatePackage uploads.
type fakePackageClient struct {
	packagespb.PackageServiceClient
	uploads  []*packagespb.PackageInfo
	contents map[string][]byte
}

func (f *fakePackageClient) CreatePackage(
	ctx context.Context, _ ...grpc.CallOption,
) (packagespb.PackageService_CreatePackageClient, error) {
	return &fakeCreatePackageStream{ctx: ctx, parent: f}, nil
}

type fakeCreatePackageStream struct {
	grpc.ClientStream
	ctx    context.Context
	parent *fakePackageClient
	info   *packagespb.PackageInfo
	buf    []byte
}

func (s *fakeCreatePackageStream) Context() context.Context { return s.ctx }
func (s *fakeCreatePackageStream) CloseSend() error         { return nil }

func (s *fakeCreatePackageStream) Send(req *packagespb.CreatePackageRequest) error {
	if info := req.GetInfo(); info != nil {
		s.info = info
	}
	s.buf = append(s.buf, req.GetContents()...)
	return nil
}

func (s *fakeCreatePackageStream) CloseAndRecv() (*packagespb.CreatePackageResponse, error) {
	s.parent.uploads = append(s.parent.uploads, s.info)
	if s.parent.contents == nil {
		s.parent.contents = map[string][]byte{}
	}
	s.parent.contents[s.info.GetVersion()] = s.buf
	return &packagespb.CreatePackageResponse{Id: s.info.GetName(), Version: s.info.GetVersion()}, nil
}

func TestReloadFromSourceUploadsPackage(t *testing.T) {
	stubModuleReloadWait(t)
	logger := logging.NewTestLogger(t)

	manifestPath := writePythonModule(t)
	test.That(t, setReloadFromSource(manifestPath, true), test.ShouldBeNil)

	confStruct, err := structpb.NewStruct(map[string]any{"modules": []any{}})
	test.That(t, err, test.ShouldBeNil)
	userInfo, err := structpb.NewStruct(map[string]any{"version": "0.90.0", "platform": "linux/arm64"})
	test.That(t, err, test.ShouldBeNil)

	var capturedConfig string
	client := mockAppServiceClientWithRobotPart(confStruct, userInfo)
	client.UpdateRobotPartFunc = func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.UpdateRobotPartResponse, error) {
		capturedConfig = req.GetRobotConfigJson()
		return &apppb.UpdateRobotPartResponse{Part: &apppb.RobotPart{}}, nil
	}
	client.GetRobotFunc = func(ctx context.Context, req *apppb.GetRobotRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotResponse, error) {
		return &apppb.GetRobotResponse{Robot: &apppb.Robot{Location: "loc-1"}}, nil
	}
	client.GetLocationFunc = func(ctx context.Context, req *apppb.GetLocationRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetLocationResponse, error) {
		return &apppb.GetLocationResponse{Location: &apppb.Location{
			PrimaryOrgIdentity: &apppb.OrganizationIdentity{Id: "org-1"},
		}}, nil
	}

	cmd, vc, _, _ := setup(client, nil, &inject.BuildServiceClient{}, map[string]any{
		moduleFlagPath:        manifestPath,
		generalFlagPartID:     "part-123",
		generalFlagNoProgress: true,
	}, "token")
	pkgs := &fakePackageClient{}
	vc.packageClient = pkgs

	err = reloadModuleActionInner(context.Background(), cmd, vc, parseStructFromCtx[reloadModuleArgs](cmd), logger, true)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, pkgs.uploads, test.ShouldHaveLength, 1)
	info := pkgs.uploads[0]
	test.That(t, info.GetOrganizationId(), test.ShouldEqual, "org-1")
	test.That(t, info.GetName(), test.ShouldEqual, "mod")
	test.That(t, info.GetType(), test.ShouldEqual, packagespb.PackageType_PACKAGE_TYPE_MODULE)

	modules := gjson.Get(capturedConfig, "modules").Array()
	test.That(t, modules, test.ShouldHaveLength, 1)
	test.That(t, modules[0].Get("reload_enabled").Bool(), test.ShouldBeTrue)
	test.That(t, modules[0].Get("reload_path").Exists(), test.ShouldBeFalse)
	reloadTime, err := time.Parse(time.RFC3339, modules[0].Get("reload_time").String())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, info.GetVersion(), test.ShouldEqual,
		fmt.Sprintf("reload-part-123-%d-linux-arm64", reloadTime.Unix()))

	archivePath := filepath.Join(t.TempDir(), "uploaded.tar.gz")
	test.That(t, os.WriteFile(archivePath, pkgs.contents[info.GetVersion()], 0o600), test.ShouldBeNil)
	meta := archiveEntries(t, archivePath)["meta.json"].content
	test.That(t, gjson.Get(meta, "entrypoint").String(), test.ShouldEqual, pythonReloadRunName)
}
