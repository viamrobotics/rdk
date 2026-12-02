package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	packagespb "go.viam.com/api/app/packages/v1"
	apppb "go.viam.com/api/app/v1"
	"go.viam.com/test"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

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

	t.Run("run.sh on disk is replaced", func(t *testing.T) {
		manifestPath := writePythonModule(t)
		writeFile(t, filepath.Join(filepath.Dir(manifestPath), pythonReloadRunName), "old")
		archivePath, tmpDir, err := vc.packagePythonSourceReload(manifestPath)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { os.RemoveAll(tmpDir) })
		test.That(t, archiveEntries(t, archivePath)[pythonReloadRunName].content, test.ShouldEqual, string(pythonReloadRun))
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
		test.That(t, err.Error(), test.ShouldContainSubstring, "requirements.txt or pyproject.toml")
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

func TestPythonReloadPackageVersions(t *testing.T) {
	test.That(t, pythonReloadPackageVersions("part-1", 1710763200, "linux/arm64"), test.ShouldResemble,
		[]string{"reload-part-1-1710763200-linux-arm64"})
	test.That(t, pythonReloadPackageVersions("part-1", 1710763200, ""), test.ShouldResemble, []string{
		"reload-part-1-1710763200",
		"reload-part-1-1710763200-linux-amd64",
		"reload-part-1-1710763200-linux-arm64",
		"reload-part-1-1710763200-darwin-arm64",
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
