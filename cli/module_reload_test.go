package cli

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/tidwall/gjson"
	"github.com/urfave/cli/v3"
	v1 "go.viam.com/api/app/build/v1"
	apppb "go.viam.com/api/app/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	rdkConfig "go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	modulestatus "go.viam.com/rdk/module/status"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
)

func TestConfigureModule(t *testing.T) {
	origGitHub := githubRefExists
	githubRefExists = func(ctx context.Context, owner, repo, ref, token string) (bool, error) {
		return true, nil
	}
	t.Cleanup(func() { githubRefExists = origGitHub })

	manifestPath := createTestManifest(t, "", nil)
	cCtx, ac, out, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{
		StartBuildFunc: func(ctx context.Context, in *v1.StartBuildRequest, opts ...grpc.CallOption) (*v1.StartBuildResponse, error) {
			return &v1.StartBuildResponse{BuildId: "xyz123"}, nil
		},
	}, map[string]any{moduleFlagPath: manifestPath, generalFlagVersion: "1.2.3"}, "token")
	path, err := ac.moduleBuildStartAction(context.Background(), cCtx, parseStructFromCtx[moduleBuildStartArgs](cCtx))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, path, test.ShouldEqual, "xyz123")
	test.That(t, out.messages, test.ShouldHaveLength, 1)
	test.That(t, out.messages[0], test.ShouldEqual, "xyz123\n")
	test.That(t, errOut.messages, test.ShouldHaveLength, 2)
	test.That(t, errOut.messages[0], test.ShouldEqual, "Build started, follow the logs with:\n")
	test.That(t, errOut.messages[1], test.ShouldEqual, "\tviam module build logs --id xyz123\n")
}

// Helper function to create a mock AppServiceClient with robot part.
func mockAppServiceClientWithRobotPart(
	robotConfig, userSuppliedInfo *structpb.Struct,
) *inject.AppServiceClient {
	configJSON := ""
	if robotConfig != nil {
		if raw, err := robotConfig.MarshalJSON(); err == nil {
			configJSON = string(raw)
		}
	}
	return &inject.AppServiceClient{
		GetRobotPartFunc: func(ctx context.Context, req *apppb.GetRobotPartRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartResponse, error) {
			return &apppb.GetRobotPartResponse{Part: &apppb.RobotPart{
				RobotConfig:      robotConfig,
				RobotConfigJson:  &configJSON,
				Fqdn:             "test-robot.local",
				UserSuppliedInfo: userSuppliedInfo,
				LastUpdated:      timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			}, ConfigJson: configJSON}, nil
		},
	}
}

// Helper function to create full mock AppServiceClient with update and API keys.
func mockFullAppServiceClient(robotConfig, userSuppliedInfo *structpb.Struct, updateCount *int) *inject.AppServiceClient {
	client := mockAppServiceClientWithRobotPart(robotConfig, userSuppliedInfo)
	client.UpdateRobotPartFunc = func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.UpdateRobotPartResponse, error) {
		if updateCount != nil {
			(*updateCount)++
		}
		return &apppb.UpdateRobotPartResponse{Part: &apppb.RobotPart{}}, nil
	}
	client.GetRobotAPIKeysFunc = func(ctx context.Context, in *apppb.GetRobotAPIKeysRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotAPIKeysResponse, error) {
		return &apppb.GetRobotAPIKeysResponse{ApiKeys: []*apppb.APIKeyWithAuthorizations{
			{ApiKey: &apppb.APIKey{}},
		}}, nil
	}
	return client
}

// mockFullAppServiceClientWithLastKnownUpdate is like mockFullAppServiceClient but also
// captures the last_known_update sent in UpdateRobotPart requests.
func mockFullAppServiceClientWithLastKnownUpdate(
	robotConfig, userSuppliedInfo *structpb.Struct,
	updateCount *int,
	capturedLastKnownUpdate **timestamppb.Timestamp,
) *inject.AppServiceClient {
	client := mockAppServiceClientWithRobotPart(robotConfig, userSuppliedInfo)
	client.UpdateRobotPartFunc = func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.UpdateRobotPartResponse, error) {
		if updateCount != nil {
			(*updateCount)++
		}
		if capturedLastKnownUpdate != nil {
			*capturedLastKnownUpdate = req.LastKnownUpdate
		}
		return &apppb.UpdateRobotPartResponse{Part: &apppb.RobotPart{}}, nil
	}
	client.GetRobotAPIKeysFunc = func(ctx context.Context, in *apppb.GetRobotAPIKeysRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotAPIKeysResponse, error) {
		return &apppb.GetRobotAPIKeysResponse{ApiKeys: []*apppb.APIKeyWithAuthorizations{
			{ApiKey: &apppb.APIKey{}},
		}}, nil
	}
	return client
}

func stubModuleReloadWait(t *testing.T) {
	t.Helper()
	waitForModuleReloadHook = func(
		_ *viamClient,
		_ context.Context,
		_ *cli.Command,
		_ *apppb.RobotPart,
		_ string,
		_ time.Time,
		_ logging.Logger,
	) (modulestatus.Status, error) {
		return modulestatus.Status{State: modulestatus.ModuleStateReady}, nil
	}
	t.Cleanup(func() { waitForModuleReloadHook = nil })
}

func TestFullReloadFlow(t *testing.T) {
	stubModuleReloadWait(t)
	logger := logging.NewTestLogger(t)

	manifestPath := createTestManifest(t, "", nil)
	confStruct, err := structpb.NewStruct(map[string]any{
		"modules": []any{},
	})
	test.That(t, err, test.ShouldBeNil)

	updateCount := 0
	cCtx, vc, _, _ := setup(
		mockFullAppServiceClient(confStruct, nil, &updateCount),
		nil,
		&inject.BuildServiceClient{},
		map[string]any{
			moduleFlagPath: manifestPath, generalFlagPartID: "part-123",
			moduleBuildFlagNoBuild: true, moduleFlagLocal: true,
			generalFlagNoProgress: true, // Disable progress spinner to avoid race conditions in tests
		},
		"token",
	)
	test.That(t, vc.loginAction(context.Background(), cCtx), test.ShouldBeNil)
	err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, updateCount, test.ShouldEqual, 1)

	t.Run("addShellService", func(t *testing.T) {
		t.Run("addsServiceWhenMissing", func(t *testing.T) {
			part, _ := vc.getRobotPart(context.Background(), "id")
			_, err := addShellService(context.Background(), cCtx, vc, logging.NewTestLogger(t), part.Part, false)
			test.That(t, err, test.ShouldBeNil)
			services := gjson.Get(part.Part.GetRobotConfigJson(), "services").Array()
			test.That(t, len(services), test.ShouldEqual, 1)
			test.That(t, services[0].Get("name").String(), test.ShouldEqual, "shell")
			test.That(t, services[0].Get("api").String(), test.ShouldEqual, "rdk:service:shell")
		})

		// Helper function to test detection of existing shell service
		testExistingShellService := func(t *testing.T, serviceConfig map[string]any) {
			t.Helper()
			confWithService, err := structpb.NewStruct(map[string]any{
				"modules":  []any{},
				"services": []any{serviceConfig},
			})
			test.That(t, err, test.ShouldBeNil)

			cCtx2, vc2, _, _ := setup(
				mockAppServiceClientWithRobotPart(confWithService, nil),
				nil,
				&inject.BuildServiceClient{},
				map[string]any{moduleFlagPath: manifestPath},
				"token",
			)

			part, _ := vc2.getRobotPart(context.Background(), "id")
			_, err = addShellService(context.Background(), cCtx2, vc2, logging.NewTestLogger(t), part.Part, false)
			test.That(t, err, test.ShouldBeNil)
			services := gjson.Get(part.Part.GetRobotConfigJson(), "services").Array()
			// Should still have only 1 service (not added again)
			test.That(t, len(services), test.ShouldEqual, 1)
		}

		t.Run("detectsExistingServiceWithTypeField", func(t *testing.T) {
			testExistingShellService(t, map[string]any{
				"type": "shell",
				"name": "existing-shell",
			})
		})

		t.Run("detectsExistingServiceWithApiField", func(t *testing.T) {
			testExistingShellService(t, map[string]any{
				"api":  "rdk:service:shell",
				"name": "existing-shell",
			})
		})

		t.Run("detectsShellServiceFromFragment", func(t *testing.T) {
			confWithFragment, err := structpb.NewStruct(map[string]any{
				"modules":   []any{},
				"services":  []any{},
				"fragments": []any{map[string]any{"id": "frag-with-shell"}},
			})
			test.That(t, err, test.ShouldBeNil)

			fragmentBody, err := structpb.NewStruct(map[string]any{
				"services": []any{map[string]any{
					"name": "fragment-shell",
					"api":  "rdk:service:shell",
				}},
			})
			test.That(t, err, test.ShouldBeNil)

			mockClient := mockAppServiceClientWithRobotPart(confWithFragment, nil)
			mockClient.GetFragmentFunc = func(ctx context.Context, in *apppb.GetFragmentRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetFragmentResponse, error) {
				test.That(t, in.Id, test.ShouldEqual, "frag-with-shell")
				return &apppb.GetFragmentResponse{Fragment: &apppb.Fragment{
					Id:       in.Id,
					Fragment: fragmentBody,
				}}, nil
			}

			cCtx2, vc2, _, _ := setup(
				mockClient,
				nil,
				&inject.BuildServiceClient{},
				map[string]any{moduleFlagPath: manifestPath},
				"token",
			)

			part, _ := vc2.getRobotPart(context.Background(), "id")
			added, err := addShellService(context.Background(), cCtx2, vc2, logging.NewTestLogger(t), part.Part, false)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, added, test.ShouldBeFalse)
			services := gjson.Get(part.Part.GetRobotConfigJson(), "services").Array()
			test.That(t, len(services), test.ShouldEqual, 0)
		})
	})

	t.Run("versionCheck", func(t *testing.T) {
		// Test with unsupported version (too old)
		t.Run("unsupportedVersion", func(t *testing.T) {
			userInfo, err := structpb.NewStruct(map[string]any{
				"version":  "0.89.0",
				"platform": "linux/amd64",
			})
			test.That(t, err, test.ShouldBeNil)

			cCtx, vc, _, _ := setup(
				mockAppServiceClientWithRobotPart(confStruct, userInfo),
				nil,
				&inject.BuildServiceClient{},
				map[string]any{
					moduleFlagPath: manifestPath, generalFlagPartID: "part-123",
					moduleBuildFlagNoBuild: true, moduleFlagLocal: true,
					generalFlagNoProgress: true, // Disable progress spinner to avoid race conditions in tests
				},
				"token",
			)

			err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, err.Error(), test.ShouldContainSubstring, "not supported for hot reloading")
		})

		// Test with supported version
		t.Run("supportedVersion", func(t *testing.T) {
			userInfo, err := structpb.NewStruct(map[string]any{
				"version":  "0.90.0",
				"platform": "linux/amd64",
			})
			test.That(t, err, test.ShouldBeNil)

			updateCount := 0
			cCtx, vc, _, _ := setup(
				mockFullAppServiceClient(confStruct, userInfo, &updateCount),
				nil,
				&inject.BuildServiceClient{},
				map[string]any{
					moduleFlagPath: manifestPath, generalFlagPartID: "part-123",
					moduleBuildFlagNoBuild: true, moduleFlagLocal: true,
					generalFlagNoProgress: true, // Disable progress spinner to avoid race conditions in tests
				},
				"token",
			)

			err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, updateCount, test.ShouldEqual, 1)
		})
	})
}

func TestReloadWithCloudConfig(t *testing.T) {
	stubModuleReloadWait(t)
	logger := logging.NewTestLogger(t)

	manifestPath := createTestManifest(t, "", nil)
	confStruct, err := structpb.NewStruct(map[string]any{
		"modules": []any{},
	})
	test.That(t, err, test.ShouldBeNil)

	// Create a temporary cloud config file
	cloudConfigPath := filepath.Join(t.TempDir(), "viam.json")
	cloudConfigFile, err := os.Create(cloudConfigPath)
	test.That(t, err, test.ShouldBeNil)
	_, err = cloudConfigFile.WriteString(`{"cloud":{"app_address":"https://app.viam.com:443","id":"cloud-config-part-id","secret":"SECRET"}}`)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, cloudConfigFile.Close(), test.ShouldBeNil)

	t.Run("reloadWithCloudConfigLocal", func(t *testing.T) {
		updateCount := 0
		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, nil, &updateCount),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:             manifestPath,
				moduleBuildFlagCloudConfig: cloudConfigPath,
				moduleBuildFlagNoBuild:     true,
				moduleFlagLocal:            true,
				generalFlagNoProgress:      true, // Disable progress spinner to avoid race conditions in tests
			},
			"token",
		)
		test.That(t, vc.loginAction(context.Background(), cCtx), test.ShouldBeNil)

		// Test that reloadModuleActionInner correctly uses cloud-config to resolve part ID
		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, updateCount, test.ShouldEqual, 1)
	})

	t.Run("verifyPartIDResolution", func(t *testing.T) {
		// Test that the part ID is correctly resolved from cloud-config
		// and that args.PartID remains empty when only cloud-config is provided
		cCtx, _, _, _ := setup(
			mockFullAppServiceClient(confStruct, nil, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:             manifestPath,
				moduleBuildFlagCloudConfig: cloudConfigPath,
				moduleBuildFlagNoBuild:     true,
				moduleFlagLocal:            true,
			},
			"token",
		)

		args := parseStructFromCtx[reloadModuleArgs](cCtx)
		// Verify that args.PartID is empty (not set via --part-id flag) and CloudConfig is set
		test.That(t, args.PartID, test.ShouldBeEmpty)
		test.That(t, args.CloudConfig, test.ShouldEqual, cloudConfigPath)

		// Verify that resolvePartID correctly extracts the part ID from the cloud config
		partID, err := resolvePartID(args.PartID, args.CloudConfig)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, partID, test.ShouldEqual, "cloud-config-part-id")
	})
}

func TestRestartModule(t *testing.T) {
	t.Skip("restartModule test requires fake robot client")
}

func TestResolvePartId(t *testing.T) {
	c := newTestContext(t, map[string]any{})
	// empty flag, no path
	partID, err := resolvePartID(c.String(generalFlagPartID), "")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, partID, test.ShouldBeEmpty)

	// empty flag, fake path
	missingPath := filepath.Join(t.TempDir(), "MISSING.json")
	_, err = resolvePartID(c.String(generalFlagPartID), missingPath)
	test.That(t, err, test.ShouldNotBeNil)

	// empty flag, valid path
	path := filepath.Join(t.TempDir(), "viam.json")
	fi, err := os.Create(path)
	test.That(t, err, test.ShouldBeNil)
	_, err = fi.WriteString(`{"cloud":{"app_address":"https://app.viam.com:443","id":"JSON-PART","secret":"SECRET"}}`)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, fi.Close(), test.ShouldBeNil)
	partID, err = resolvePartID(c.String(generalFlagPartID), path)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, partID, test.ShouldEqual, "JSON-PART")

	// given flag, valid path
	c = newTestContext(t, map[string]any{generalFlagPartID: "FLAG-PART"})
	partID, err = resolvePartID(c.String(generalFlagPartID), path)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, partID, test.ShouldEqual, "FLAG-PART")
}

// cfgWithModules builds a robot config JSON string containing the given modules array.
func cfgWithModules(t *testing.T, modules []map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"modules": modules})
	test.That(t, err, test.ShouldBeNil)
	return string(raw)
}

func TestMutateModuleConfig(t *testing.T) {
	c := newTestContext(t, map[string]any{"local": true})
	manifest := ModuleManifest{
		ModuleID:     "viam-labs:test-module",
		JSONManifest: rdkConfig.JSONManifest{Entrypoint: "/bin/mod"},
		Build:        &manifestBuildInfo{Path: "module.tar.gz"},
	}
	expectedName := "viam-labs_test-module"
	expectedVersion := "latest-with-prerelease"
	expectedEntrypoint, err := filepath.Abs(manifest.Entrypoint)
	test.That(t, err, test.ShouldBeNil)
	remoteReloadPath := "/opt/viam/packages-local/viam-labs_test-module-module.tar.gz"
	testUser := "test@viam.com"
	testReloadUnixTS := time.Date(2024, 3, 18, 12, 0, 0, 0, time.UTC).Unix()

	// mod is a shorthand to read modules.<i> from a returned config JSON string.
	mod := func(cfgJSON string, i int) gjson.Result {
		return gjson.Get(cfgJSON, fmt.Sprintf("modules.%d", i))
	}

	// assertInsertedModule checks the fields of a freshly inserted registry module at modules.<i>.
	assertInsertedModule := func(t *testing.T, cfgJSON string, i int, expectedReloadPath string) {
		t.Helper()
		test.That(t, mod(cfgJSON, i).Get("module_id").String(), test.ShouldEqual, manifest.ModuleID)
		test.That(t, mod(cfgJSON, i).Get("name").String(), test.ShouldEqual, expectedName)
		test.That(t, mod(cfgJSON, i).Get("reload_path").String(), test.ShouldEqual, expectedReloadPath)
		test.That(t, mod(cfgJSON, i).Get("reload_enabled").Bool(), test.ShouldBeTrue)
		test.That(t, mod(cfgJSON, i).Get("version").String(), test.ShouldEqual, expectedVersion)
		test.That(t, mod(cfgJSON, i).Get("reload_user").String(), test.ShouldEqual, testUser)
		test.That(t, mod(cfgJSON, i).Get("reload_time").String(), test.ShouldNotBeEmpty)
	}

	t.Run("correct_reload_path_and_enabled", func(t *testing.T) {
		// correct ReloadPath and ReloadEnabled -- user/time are still updated, and needsRestart is set
		cfg := cfgWithModules(t, []map[string]any{{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"reload_path":    manifest.Entrypoint,
			"reload_enabled": true,
		}})
		cfg, needsRestart, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeTrue)
		test.That(t, mod(cfg, 0).Get("reload_user").String(), test.ShouldEqual, testUser)
		test.That(t, mod(cfg, 0).Get("reload_time").String(), test.ShouldNotBeEmpty)
	})

	t.Run("correct_reload_path_and_disabled", func(t *testing.T) {
		// correct ReloadPath, but ReloadEnabled is false in registry module
		cfg := cfgWithModules(t, []map[string]any{{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"reload_path":    manifest.Entrypoint,
			"reload_enabled": false,
		}})
		cfg, needsRestart, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeFalse)
		test.That(t, mod(cfg, 0).Get("reload_enabled").Bool(), test.ShouldBeTrue)
		test.That(t, mod(cfg, 0).Get("reload_user").String(), test.ShouldEqual, testUser)
		test.That(t, mod(cfg, 0).Get("reload_time").String(), test.ShouldNotBeEmpty)
	})

	t.Run("incorrect_reload_path_and_disabled", func(t *testing.T) {
		// incorrect ReloadPath and ReloadEnabled is false in registry module
		cfg := cfgWithModules(t, []map[string]any{{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"reload_path":    "incorrect/path",
			"reload_enabled": false,
		}})
		cfg, needsRestart, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeFalse)
		test.That(t, mod(cfg, 0).Get("reload_path").String(), test.ShouldEqual, expectedEntrypoint)
		test.That(t, mod(cfg, 0).Get("reload_enabled").Bool(), test.ShouldBeTrue)
		test.That(t, mod(cfg, 0).Get("reload_user").String(), test.ShouldEqual, testUser)
		test.That(t, mod(cfg, 0).Get("reload_time").String(), test.ShouldNotBeEmpty)
	})

	t.Run("reload_fields_missing", func(t *testing.T) {
		// ReloadPath and ReloadEnabled are both missing from the module map in registry module
		cfg := cfgWithModules(t, []map[string]any{{
			"type":      string(rdkConfig.ModuleTypeRegistry),
			"module_id": manifest.ModuleID,
		}})
		cfg, needsRestart, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeFalse)
		test.That(t, mod(cfg, 0).Get("reload_path").String(), test.ShouldEqual, expectedEntrypoint)
		test.That(t, mod(cfg, 0).Get("reload_enabled").Bool(), test.ShouldBeTrue)
		test.That(t, mod(cfg, 0).Get("reload_user").String(), test.ShouldEqual, testUser)
		test.That(t, mod(cfg, 0).Get("reload_time").String(), test.ShouldNotBeEmpty)
	})

	t.Run("insert_when_missing", func(t *testing.T) {
		cfg := cfgWithModules(t, []map[string]any{})
		cfg, _, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		assertInsertedModule(t, cfg, 0, expectedEntrypoint)
	})

	t.Run("insert_when_local_module_found", func(t *testing.T) {
		// A local module with the same ID exists; a new registry module should be appended.
		cfg := cfgWithModules(t, []map[string]any{{
			"type":      string(rdkConfig.ModuleTypeLocal),
			"module_id": manifest.ModuleID,
		}})
		cfg, _, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(gjson.Get(cfg, "modules").Array()), test.ShouldEqual, 2)
		assertInsertedModule(t, cfg, 1, expectedEntrypoint)
	})

	c = newTestContext(t, map[string]any{})
	t.Run("remote_insert", func(t *testing.T) {
		// remote reload: the destination was resolved against the machine's VIAM_HOME
		// by the caller and must be stored verbatim.
		cfg := cfgWithModules(t, []map[string]any{})
		cfg, _, err := mutateModuleConfig(c, cfg, manifest, false, false, testUser, "", testReloadUnixTS, remoteReloadPath)
		test.That(t, err, test.ShouldBeNil)
		assertInsertedModule(t, cfg, 0, remoteReloadPath)
	})

	t.Run("remote_no_dest_assumes_legacy_home", func(t *testing.T) {
		// remote reload with no resolved destination falls back to the legacy ~/.viam path.
		cfg := cfgWithModules(t, []map[string]any{{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"reload_path":    "~/.viam/packages-local/viam-labs_test-module-module.tar.gz",
			"reload_enabled": true,
		}})
		cfg, needsRestart, err := mutateModuleConfig(c, cfg, manifest, false, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeTrue)
		test.That(t, mod(cfg, 0).Get("reload_path").String(), test.ShouldEqual,
			"~/.viam/packages-local/viam-labs_test-module-module.tar.gz")
	})

	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("cloud_removes_stale_reload_path_enabled_%v", enabled), func(t *testing.T) {
			// RSDK-14666: a reload_path left by reload-local must be removed so the machine runs the
			// cloud build, and no explicit restart is requested since the cloud flow has no restart step.
			cfg := cfgWithModules(t, []map[string]any{{
				"type":           string(rdkConfig.ModuleTypeRegistry),
				"module_id":      manifest.ModuleID,
				"reload_path":    "~/.viam/packages-local/viam-labs_test-module-module.tar.gz",
				"reload_enabled": enabled,
			}})
			cfg, needsRestart, err := mutateModuleConfig(c, cfg, manifest, false, true, testUser, "", testReloadUnixTS, "")
			test.That(t, err, test.ShouldBeNil)
			test.That(t, needsRestart, test.ShouldBeFalse)
			test.That(t, mod(cfg, 0).Get("reload_path").Exists(), test.ShouldBeFalse)
			test.That(t, mod(cfg, 0).Get("reload_enabled").Bool(), test.ShouldBeTrue)
			test.That(t, mod(cfg, 0).Get("reload_user").String(), test.ShouldEqual, testUser)
			test.That(t, mod(cfg, 0).Get("reload_time").String(), test.ShouldNotBeEmpty)
		})
	}

	t.Run("preserves_field_order", func(t *testing.T) {
		// A reload must only touch the reload_* keys and leave every other key (and its position)
		// intact. Start from a config whose keys are in a deliberately non-alphabetical order.
		cfg := `{"network":{"fqdn":"x"},"components":[{"name":"c1"}],` +
			`"modules":[{"type":"registry","module_id":"viam-labs:test-module",` +
			`"name":"viam-labs_test-module","version":"1.2.3","reload_path":"/bin/mod","reload_enabled":true}]}`
		got, _, err := mutateModuleConfig(c, cfg, manifest, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		// Top-level key order is unchanged.
		var topKeys []string
		gjson.Parse(got).ForEach(func(key, _ gjson.Result) bool {
			topKeys = append(topKeys, key.String())
			return true
		})
		test.That(t, topKeys, test.ShouldResemble, []string{"network", "components", "modules"})
		// Pre-existing module keys keep their order; reload_user/reload_time are appended after.
		var modKeys []string
		mod(got, 0).ForEach(func(key, _ gjson.Result) bool {
			modKeys = append(modKeys, key.String())
			return true
		})
		test.That(t, modKeys, test.ShouldResemble, []string{
			"type", "module_id", "name", "version", "reload_path", "reload_enabled", "reload_user", "reload_time",
		})
		// Untouched values are preserved.
		test.That(t, gjson.Get(got, "network.fqdn").String(), test.ShouldEqual, "x")
		test.That(t, gjson.Get(got, "components.0.name").String(), test.ShouldEqual, "c1")
	})
}

func TestConfiguredModuleName(t *testing.T) {
	partWithConfig := func(cfg string) *apppb.RobotPart {
		return &apppb.RobotPart{RobotConfigJson: &cfg}
	}

	legacy := `{"modules":[{"name":"viam_mymod_from_reload","module_id":"viam:mymod","type":"registry"}]}`
	test.That(t, configuredModuleName(partWithConfig(legacy), "viam:mymod"), test.ShouldEqual, "viam_mymod_from_reload")

	current := `{"modules":[{"name":"viam_mymod","module_id":"viam:mymod","type":"registry"}]}`
	test.That(t, configuredModuleName(partWithConfig(current), "viam:mymod"), test.ShouldEqual, "viam_mymod")

	test.That(t, configuredModuleName(partWithConfig(`{}`), "viam:mymod"), test.ShouldEqual, "viam_mymod")
}

func TestReloadRestartRequestUsesManifestID(t *testing.T) {
	manifest := &ModuleManifest{ModuleID: "acme:rssi-triangulation"}
	// Config names are derived from the module ID. Older CLIs appended "_from_reload".
	configured := []rdkConfig.Module{
		{Name: "acme_rssi-triangulation", ModuleID: manifest.ModuleID},
		{Name: "acme_rssi-triangulation_from_reload", ModuleID: manifest.ModuleID},
	}

	req, err := reloadRestartRequest(manifest)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, req.ModuleID, test.ShouldEqual, manifest.ModuleID)
	test.That(t, req.ModuleName, test.ShouldBeEmpty)
	for _, mod := range configured {
		test.That(t, req.MatchesModule(mod), test.ShouldBeTrue)
	}
	// A request built from the short name does not match either config name.
	byName := &robot.RestartModuleRequest{ModuleName: "rssi-triangulation"}
	for _, mod := range configured {
		test.That(t, byName.MatchesModule(mod), test.ShouldBeFalse)
	}

	_, err = reloadRestartRequest(nil)
	test.That(t, err, test.ShouldNotBeNil)
}

// Standalone `module restart` still prefers --name over the manifest module ID.
func TestResolveTargetModuleKeepsNameForRestartCommand(t *testing.T) {
	manifest := &ModuleManifest{ModuleID: "acme:rssi-triangulation"}

	cmd := newTestContext(t, map[string]any{generalFlagName: "rssi-triangulation"})
	req, err := resolveTargetModule(cmd, manifest)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, req.ModuleName, test.ShouldEqual, "rssi-triangulation")
	test.That(t, req.ModuleID, test.ShouldBeEmpty)

	cmd = newTestContext(t, map[string]any{})
	req, err = resolveTargetModule(cmd, manifest)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, req.ModuleID, test.ShouldEqual, manifest.ModuleID)
	test.That(t, req.ModuleName, test.ShouldBeEmpty)
}

func TestReloadHelpUsesResourceName(t *testing.T) {
	app := NewApp(&testWriter{}, &testWriter{})
	moduleCmd := commandByName(t, app.Commands, "module")
	for _, name := range []string{"reload-local", "reload"} {
		cmd := commandByName(t, moduleCmd.Commands, name)
		test.That(t, cmd.Description, test.ShouldContainSubstring, "--resource-name my-resource")
		test.That(t, cmd.Description, test.ShouldNotContainSubstring, "--name my-resource")
		test.That(t, hasStringFlag(cmd, generalFlagName), test.ShouldBeFalse)
		test.That(t, hasStringFlag(cmd, generalFlagID), test.ShouldBeFalse)
	}

	reloadLocal := commandByName(t, moduleCmd.Commands, "reload-local")
	test.That(t, stringFlagUsage(t, reloadLocal, moduleFlagPath), test.ShouldNotContainSubstring, "overridden with --id or --name")

	// `module restart` is where --name still selects the module.
	restart := commandByName(t, moduleCmd.Commands, "restart")
	test.That(t, stringFlagUsage(t, restart, generalFlagName), test.ShouldContainSubstring, "name of module to restart")
	test.That(t, hasStringFlag(restart, generalFlagID), test.ShouldBeTrue)
}

func commandByName(t *testing.T, cmds []*cli.Command, name string) *cli.Command {
	t.Helper()
	for _, cmd := range cmds {
		if cmd.Name == name {
			return cmd
		}
	}
	t.Fatalf("command %q not found", name)
	return nil
}

func stringFlagUsage(t *testing.T, cmd *cli.Command, name string) string {
	t.Helper()
	for _, flag := range cmd.Flags {
		stringFlag, ok := flag.(*cli.StringFlag)
		if ok && stringFlag.Name == name {
			return stringFlag.Usage
		}
	}
	t.Fatalf("flag %q not found on %s", name, cmd.Name)
	return ""
}

func hasStringFlag(cmd *cli.Command, name string) bool {
	for _, flag := range cmd.Flags {
		stringFlag, ok := flag.(*cli.StringFlag)
		if ok && stringFlag.Name == name {
			return true
		}
	}
	return false
}

func TestReloadWithMissingBuildSection(t *testing.T) {
	logger := logging.NewTestLogger(t)

	t.Run("reload-local with missing build section", func(t *testing.T) {
		// Create manifest without build section (nil value deletes the key)
		manifestPath := createTestManifest(t, "", map[string]any{
			"build": nil,
		})

		confStruct, err := structpb.NewStruct(map[string]any{
			"modules": []any{},
		})
		test.That(t, err, test.ShouldBeNil)

		userInfo, err := structpb.NewStruct(map[string]any{
			"version":  "0.90.0",
			"platform": "linux/amd64",
		})
		test.That(t, err, test.ShouldBeNil)

		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, userInfo, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:        manifestPath,
				generalFlagPartID:     "part-123",
				moduleFlagLocal:       true,
				generalFlagNoProgress: true,
			},
			"token",
		)

		// Test reload-local (cloudBuild=false)
		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "cannot have an empty build step")
		test.That(t, err.Error(), test.ShouldContainSubstring, "required for 'reload' and 'reload-local' commands")
	})

	t.Run("reload (cloud) with missing build section", func(t *testing.T) {
		// Create manifest without build section (nil value deletes the key)
		manifestPath := createTestManifest(t, "", map[string]any{
			"build": nil,
		})

		confStruct, err := structpb.NewStruct(map[string]any{
			"modules": []any{},
		})
		test.That(t, err, test.ShouldBeNil)

		userInfo, err := structpb.NewStruct(map[string]any{
			"version":  "0.90.0",
			"platform": "linux/amd64",
		})
		test.That(t, err, test.ShouldBeNil)

		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, userInfo, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:        manifestPath,
				generalFlagPartID:     "part-123",
				generalFlagNoProgress: true,
			},
			"token",
		)

		// Test reload with cloud build (cloudBuild=true)
		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, true)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "cannot have an empty build step")
		test.That(t, err.Error(), test.ShouldContainSubstring, "required for 'reload' and 'reload-local' commands")
	})

	t.Run("reload-local with empty build command", func(t *testing.T) {
		// Create manifest with build section but empty build command
		manifestPath := createTestManifest(t, "", map[string]any{
			"build": map[string]any{
				"path": "module",
				"arch": []any{"linux/amd64"},
				// "build" field is missing or empty
			},
		})

		confStruct, err := structpb.NewStruct(map[string]any{
			"modules": []any{},
		})
		test.That(t, err, test.ShouldBeNil)

		userInfo, err := structpb.NewStruct(map[string]any{
			"version":  "0.90.0",
			"platform": "linux/amd64",
		})
		test.That(t, err, test.ShouldBeNil)

		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, userInfo, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:        manifestPath,
				generalFlagPartID:     "part-123",
				moduleFlagLocal:       true,
				generalFlagNoProgress: true,
			},
			"token",
		)

		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "cannot have an empty build step")
	})

	t.Run("reload-local with --no-build flag still requires manifest", func(t *testing.T) {
		// Create manifest without build section (nil value deletes the key)
		manifestPath := createTestManifest(t, "", map[string]any{
			"build": nil,
		})

		confStruct, err := structpb.NewStruct(map[string]any{
			"modules": []any{},
		})
		test.That(t, err, test.ShouldBeNil)

		userInfo, err := structpb.NewStruct(map[string]any{
			"version":  "0.90.0",
			"platform": "linux/amd64",
		})
		test.That(t, err, test.ShouldBeNil)

		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, userInfo, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:         manifestPath,
				generalFlagPartID:      "part-123",
				moduleBuildFlagNoBuild: true, // --no-build flag
				moduleFlagLocal:        true,
				generalFlagNoProgress:  true,
			},
			"token",
		)

		// Even with --no-build flag, manifest with build section is still required
		// because it needs to know where to find the already-built artifact
		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "manifest required for reload")
	})

	t.Run("reload-local with --file bypasses missing build section", func(t *testing.T) {
		manifestPath := createTestManifest(t, "", map[string]any{
			"build": nil,
		})

		// Point at a missing archive so we fail at open (after build.path checks), not on shell upload.
		archivePath := filepath.Join(t.TempDir(), "custom-module.tar.gz")

		confStruct, err := structpb.NewStruct(map[string]any{
			"modules": []any{},
		})
		test.That(t, err, test.ShouldBeNil)

		userInfo, err := structpb.NewStruct(map[string]any{
			"version":  "0.90.0",
			"platform": "linux/amd64",
		})
		test.That(t, err, test.ShouldBeNil)

		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, userInfo, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:        manifestPath,
				generalFlagPartID:     "part-123",
				moduleFlagFile:        archivePath,
				generalFlagNoProgress: true,
			},
			"token",
		)

		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "error opening module archive")
		test.That(t, err.Error(), test.ShouldNotContainSubstring, "empty build step")
		test.That(t, err.Error(), test.ShouldNotContainSubstring, "build.path")
		test.That(t, err.Error(), test.ShouldNotContainSubstring, "manifest required for reload")
	})

	t.Run("reload-local with --file and --local errors", func(t *testing.T) {
		manifestPath := createTestManifest(t, "", map[string]any{
			"build": nil,
		})

		confStruct, err := structpb.NewStruct(map[string]any{
			"modules": []any{},
		})
		test.That(t, err, test.ShouldBeNil)

		userInfo, err := structpb.NewStruct(map[string]any{
			"version":  "0.90.0",
			"platform": "linux/amd64",
		})
		test.That(t, err, test.ShouldBeNil)

		cCtx, vc, _, _ := setup(
			mockFullAppServiceClient(confStruct, userInfo, nil),
			nil,
			&inject.BuildServiceClient{},
			map[string]any{
				moduleFlagPath:        manifestPath,
				generalFlagPartID:     "part-123",
				moduleFlagFile:        "module.tar.gz",
				moduleFlagLocal:       true,
				generalFlagNoProgress: true,
			},
			"token",
		)

		err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "--file cannot be used with --local")
	})
}

func TestValidateReloadableArchiveWithFile(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "custom-module.tar.gz")
	createTestModuleArchive(t, archivePath)

	cCtx := newTestContext(t, map[string]any{})
	err := validateReloadableArchive(cCtx, archivePath, "")
	test.That(t, err, test.ShouldBeNil)
}

// createTestModuleArchive writes a minimal valid module.tar.gz containing a meta.json.
func createTestModuleArchive(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, f.Close(), test.ShouldBeNil) }()

	gz := gzip.NewWriter(f)
	defer func() { test.That(t, gz.Close(), test.ShouldBeNil) }()

	tw := tar.NewWriter(gz)
	defer func() { test.That(t, tw.Close(), test.ShouldBeNil) }()

	content := []byte(`{"module_id":"test:test","entrypoint":"bin/module"}`)
	err = tw.WriteHeader(&tar.Header{
		Name: "meta.json",
		Mode: 0o644,
		Size: int64(len(content)),
	})
	test.That(t, err, test.ShouldBeNil)
	_, err = tw.Write(content)
	test.That(t, err, test.ShouldBeNil)
}

func TestUpdateRobotPartPassesLastKnownUpdate(t *testing.T) {
	stubModuleReloadWait(t)
	logger := logging.NewTestLogger(t)
	manifestPath := createTestManifest(t, "", nil)
	confStruct, err := structpb.NewStruct(map[string]any{
		"modules": []any{},
	})
	test.That(t, err, test.ShouldBeNil)

	updateCount := 0
	var capturedTimestamp *timestamppb.Timestamp
	expectedTimestamp := timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cCtx, vc, _, _ := setup(
		mockFullAppServiceClientWithLastKnownUpdate(confStruct, nil, &updateCount, &capturedTimestamp),
		nil,
		&inject.BuildServiceClient{},
		map[string]any{
			moduleFlagPath: manifestPath, generalFlagPartID: "part-123",
			moduleBuildFlagNoBuild: true, moduleFlagLocal: true,
			generalFlagNoProgress: true,
		},
		"token",
	)
	test.That(t, vc.loginAction(context.Background(), cCtx), test.ShouldBeNil)
	err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, updateCount, test.ShouldEqual, 1)
	test.That(t, capturedTimestamp, test.ShouldNotBeNil)
	test.That(t, capturedTimestamp.AsTime().Equal(expectedTimestamp.AsTime()), test.ShouldBeTrue)
}

func TestUpdateRobotPartRetryOnConflict(t *testing.T) {
	stubModuleReloadWait(t)
	manifestPath := createTestManifest(t, "", nil)
	confStruct, err := structpb.NewStruct(map[string]any{
		"modules": []any{},
	})
	test.That(t, err, test.ShouldBeNil)

	updateCount := 0
	client := mockAppServiceClientWithRobotPart(confStruct, nil)
	client.UpdateRobotPartFunc = func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.UpdateRobotPartResponse, error) {
		updateCount++
		if updateCount == 1 {
			return nil, errors.New("concurrent modification")
		}
		return &apppb.UpdateRobotPartResponse{Part: &apppb.RobotPart{}}, nil
	}
	client.GetRobotAPIKeysFunc = func(ctx context.Context, in *apppb.GetRobotAPIKeysRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotAPIKeysResponse, error) {
		return &apppb.GetRobotAPIKeysResponse{ApiKeys: []*apppb.APIKeyWithAuthorizations{
			{ApiKey: &apppb.APIKey{}},
		}}, nil
	}

	cCtx, vc, _, _ := setup(
		client,
		nil,
		&inject.BuildServiceClient{},
		map[string]any{
			moduleFlagPath: manifestPath, generalFlagPartID: "part-123",
			moduleBuildFlagNoBuild: true, moduleFlagLocal: true,
			generalFlagNoProgress: true,
		},
		"token",
	)
	test.That(t, vc.loginAction(context.Background(), cCtx), test.ShouldBeNil)
	logger := logging.NewTestLogger(t)
	err = reloadModuleActionInner(context.Background(), cCtx, vc, parseStructFromCtx[reloadModuleArgs](cCtx), logger, false)
	test.That(t, err, test.ShouldBeNil)
	// First call fails, triggers re-fetch + retry which succeeds
	test.That(t, updateCount, test.ShouldEqual, 2)
}

// TestConfigureModuleNeedsRestart verifies that configureModule returns the correct needsRestart
// signal. When the module path and reload_enabled are already correct, the caller must still
// restart the module binary even though we write reload_user/reload_time metadata.
// Regression test for: reload_user/reload_time always setting dirty=true caused needsRestart
// to be permanently false when it was derived as !dirty.
func TestConfigureModuleNeedsRestart(t *testing.T) {
	manifest := &ModuleManifest{
		ModuleID:     "viam-labs:test-module",
		JSONManifest: rdkConfig.JSONManifest{Entrypoint: "/bin/mod"},
		Build:        &manifestBuildInfo{Path: "module.tar.gz"},
	}
	testUser := "test@viam.com"
	testReloadUnixTS := time.Date(2024, 3, 18, 12, 0, 0, 0, time.UTC).Unix()
	localizedName := localizeModuleID(manifest.ModuleID)

	mockClient := func(t *testing.T, part *apppb.RobotPart) *inject.AppServiceClient {
		t.Helper()
		return &inject.AppServiceClient{
			GetRobotPartFunc: func(ctx context.Context, req *apppb.GetRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartResponse, error) {
				return &apppb.GetRobotPartResponse{Part: part}, nil
			},
			UpdateRobotPartFunc: func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.UpdateRobotPartResponse, error) {
				return &apppb.UpdateRobotPartResponse{Part: part}, nil
			},
		}
	}

	makePart := func(t *testing.T, modules []any) *apppb.RobotPart {
		t.Helper()
		confStruct, err := structpb.NewStruct(map[string]any{"modules": modules})
		test.That(t, err, test.ShouldBeNil)
		return &apppb.RobotPart{
			Id:          "part-123",
			Name:        "test-part",
			RobotConfig: confStruct,
			LastUpdated: timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		}
	}

	t.Run("already_configured_needs_restart", func(t *testing.T) {
		part := makePart(t, []any{map[string]any{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"name":           localizedName,
			"reload_path":    manifest.Entrypoint,
			"reload_enabled": true,
			"version":        "latest-with-prerelease",
		}})
		cmd, vc, _, _ := setup(mockClient(t, part), nil, &inject.BuildServiceClient{},
			map[string]any{moduleFlagLocal: true}, "token")
		_, needsRestart, err := configureModule(context.Background(), cmd, vc, manifest, part, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeTrue)
	})

	t.Run("first_time_config_no_restart", func(t *testing.T) {
		part := makePart(t, []any{})
		cmd, vc, _, _ := setup(mockClient(t, part), nil, &inject.BuildServiceClient{},
			map[string]any{moduleFlagLocal: true}, "token")
		_, needsRestart, err := configureModule(context.Background(), cmd, vc, manifest, part, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeFalse)
	})

	t.Run("path_changed_no_restart", func(t *testing.T) {
		part := makePart(t, []any{map[string]any{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"name":           localizedName,
			"reload_path":    "/old/path",
			"reload_enabled": true,
			"version":        "latest-with-prerelease",
		}})
		cmd, vc, _, _ := setup(mockClient(t, part), nil, &inject.BuildServiceClient{},
			map[string]any{moduleFlagLocal: true}, "token")
		_, needsRestart, err := configureModule(context.Background(), cmd, vc, manifest, part, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeFalse)
	})

	t.Run("disabled_to_enabled_no_restart", func(t *testing.T) {
		part := makePart(t, []any{map[string]any{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"name":           localizedName,
			"reload_path":    manifest.Entrypoint,
			"reload_enabled": false,
			"version":        "latest-with-prerelease",
		}})
		cmd, vc, _, _ := setup(mockClient(t, part), nil, &inject.BuildServiceClient{},
			map[string]any{moduleFlagLocal: true}, "token")
		_, needsRestart, err := configureModule(context.Background(), cmd, vc, manifest, part, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeFalse)
	})

	t.Run("already_configured_still_writes_update", func(t *testing.T) {
		updateCount := 0
		part := makePart(t, []any{map[string]any{
			"type":           string(rdkConfig.ModuleTypeRegistry),
			"module_id":      manifest.ModuleID,
			"name":           localizedName,
			"reload_path":    manifest.Entrypoint,
			"reload_enabled": true,
			"version":        "latest-with-prerelease",
		}})
		client := &inject.AppServiceClient{
			GetRobotPartFunc: func(ctx context.Context, req *apppb.GetRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartResponse, error) {
				return &apppb.GetRobotPartResponse{Part: part}, nil
			},
			UpdateRobotPartFunc: func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.UpdateRobotPartResponse, error) {
				updateCount++
				return &apppb.UpdateRobotPartResponse{Part: part}, nil
			},
		}
		cmd, vc, _, _ := setup(client, nil, &inject.BuildServiceClient{},
			map[string]any{moduleFlagLocal: true}, "token")
		_, needsRestart, err := configureModule(context.Background(), cmd, vc, manifest, part, true, false, testUser, "", testReloadUnixTS, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, needsRestart, test.ShouldBeTrue)
		test.That(t, updateCount, test.ShouldEqual, 1)
	})
}

// TestRepeatedReloadNeedsRestart is an integration-level test that simulates two consecutive
// reload cycles. The first reload adds the module (no restart needed because the config change
// itself triggers reconfiguration). The second reload finds the module already configured and
// must signal that a restart is needed.
func TestRepeatedReloadNeedsRestart(t *testing.T) {
	manifest := &ModuleManifest{
		ModuleID:     "viam-labs:test-module",
		JSONManifest: rdkConfig.JSONManifest{Entrypoint: "/bin/mod"},
		Build:        &manifestBuildInfo{Path: "module.tar.gz"},
	}
	testUser := "test@viam.com"
	testReloadUnixTS := time.Date(2024, 3, 18, 12, 0, 0, 0, time.UTC).Unix()

	// Track the latest config written by UpdateRobotPart so subsequent GetRobotPart
	// calls reflect the changes (simulating server persistence).
	latestConfig := `{"modules":[]}`
	latestTimestamp := timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	client := &inject.AppServiceClient{
		GetRobotPartFunc: func(ctx context.Context, req *apppb.GetRobotPartRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartResponse, error) {
			cfg := latestConfig
			return &apppb.GetRobotPartResponse{Part: &apppb.RobotPart{
				Id:              "part-123",
				Name:            "test-part",
				RobotConfigJson: &cfg,
				LastUpdated:     latestTimestamp,
			}}, nil
		},
		UpdateRobotPartFunc: func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
			opts ...grpc.CallOption,
		) (*apppb.UpdateRobotPartResponse, error) {
			latestConfig = req.GetRobotConfigJson()
			latestTimestamp = timestamppb.Now()
			cfg := latestConfig
			return &apppb.UpdateRobotPartResponse{Part: &apppb.RobotPart{
				RobotConfigJson: &cfg,
				LastUpdated:     latestTimestamp,
			}}, nil
		},
	}

	cmd, vc, _, _ := setup(client, nil, &inject.BuildServiceClient{},
		map[string]any{moduleFlagLocal: true}, "token")

	// First reload: module is new, so needsRestart should be false.
	part, err := vc.getRobotPart(context.Background(), "part-123")
	test.That(t, err, test.ShouldBeNil)
	_, needsRestart, err := configureModule(context.Background(),
		cmd, vc, manifest, part.Part, true, false, testUser, "", testReloadUnixTS, "")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, needsRestart, test.ShouldBeFalse)

	// Second reload: module is already configured with correct path and enabled.
	part, err = vc.getRobotPart(context.Background(), "part-123")
	test.That(t, err, test.ShouldBeNil)
	_, needsRestart, err = configureModule(context.Background(),
		cmd, vc, manifest, part.Part, true, false, testUser, "", testReloadUnixTS, "")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, needsRestart, test.ShouldBeTrue)
}

func TestReloadUserAndTimeInModuleConfig(t *testing.T) {
	stubModuleReloadWait(t)
	logger := logging.NewTestLogger(t)
	manifestPath := createTestManifest(t, "", nil)
	confStruct, err := structpb.NewStruct(map[string]any{
		"modules": []any{},
	})
	test.That(t, err, test.ShouldBeNil)

	var capturedConfig string
	updateCount := 0
	client := mockAppServiceClientWithRobotPart(confStruct, nil)
	client.UpdateRobotPartFunc = func(ctx context.Context, req *apppb.UpdateRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.UpdateRobotPartResponse, error) {
		updateCount++
		capturedConfig = req.GetRobotConfigJson()
		return &apppb.UpdateRobotPartResponse{Part: &apppb.RobotPart{}}, nil
	}
	client.GetRobotAPIKeysFunc = func(ctx context.Context, in *apppb.GetRobotAPIKeysRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotAPIKeysResponse, error) {
		return &apppb.GetRobotAPIKeysResponse{ApiKeys: []*apppb.APIKeyWithAuthorizations{
			{ApiKey: &apppb.APIKey{}},
		}}, nil
	}

	cmd, vc, _, _ := setup(
		client,
		nil,
		&inject.BuildServiceClient{},
		map[string]any{
			moduleFlagPath: manifestPath, generalFlagPartID: "part-123",
			moduleBuildFlagNoBuild: true, moduleFlagLocal: true,
			generalFlagNoProgress: true,
		},
		"token",
	)
	test.That(t, vc.loginAction(context.Background(), cmd), test.ShouldBeNil)
	err = reloadModuleActionInner(context.Background(), cmd, vc, parseStructFromCtx[reloadModuleArgs](cmd), logger, false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, updateCount, test.ShouldEqual, 1)
	test.That(t, capturedConfig, test.ShouldNotBeEmpty)

	modules := gjson.Get(capturedConfig, "modules").Array()
	test.That(t, len(modules), test.ShouldBeGreaterThan, 0)
	test.That(t, modules[0].Get("reload_user").String(), test.ShouldEqual, testEmail)
	test.That(t, modules[0].Get("reload_time").String(), test.ShouldNotBeEmpty)
}

func TestIsModuleReloadComplete(t *testing.T) {
	reloadTime := time.Date(2024, 3, 18, 12, 0, 0, 0, time.UTC)
	moduleName := "viam-labs_test-module"
	configUpdated := reloadTime.Add(time.Second)
	moduleUpdated := reloadTime.Add(2 * time.Second)

	t.Run("incompleteWhenConfigNotUpdated", func(t *testing.T) {
		complete, _ := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: reloadTime.Add(-time.Second)},
			Modules: []modulestatus.Status{{
				Name: moduleName, State: modulestatus.ModuleStateReady, LastUpdated: moduleUpdated,
			}},
		}, moduleName, reloadTime, true)
		test.That(t, complete, test.ShouldBeFalse)
	})

	t.Run("completeWithoutConfigWhenNotRequired", func(t *testing.T) {
		complete, modStatus := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: reloadTime.Add(-time.Second)},
			Modules: []modulestatus.Status{{
				Name: moduleName, State: modulestatus.ModuleStateReady, LastUpdated: moduleUpdated,
			}},
		}, moduleName, reloadTime, false)
		test.That(t, complete, test.ShouldBeTrue)
		test.That(t, modStatus.State, test.ShouldEqual, modulestatus.ModuleStateReady)
	})

	t.Run("incompleteWhenModuleMissing", func(t *testing.T) {
		complete, _ := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: configUpdated},
		}, moduleName, reloadTime, true)
		test.That(t, complete, test.ShouldBeFalse)
	})

	t.Run("incompleteWhenModulePending", func(t *testing.T) {
		complete, _ := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: configUpdated},
			Modules: []modulestatus.Status{{
				Name: moduleName, State: modulestatus.ModuleStatePending, LastUpdated: moduleUpdated,
			}},
		}, moduleName, reloadTime, true)
		test.That(t, complete, test.ShouldBeFalse)
	})

	t.Run("incompleteWhenModuleNotUpdatedSinceReload", func(t *testing.T) {
		complete, _ := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: configUpdated},
			Modules: []modulestatus.Status{{
				Name: moduleName, State: modulestatus.ModuleStateReady, LastUpdated: reloadTime.Add(-time.Second),
			}},
		}, moduleName, reloadTime, true)
		test.That(t, complete, test.ShouldBeFalse)
	})

	t.Run("completeWhenReady", func(t *testing.T) {
		complete, modStatus := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: configUpdated},
			Modules: []modulestatus.Status{{
				Name: moduleName, State: modulestatus.ModuleStateReady, LastUpdated: moduleUpdated,
			}},
		}, moduleName, reloadTime, true)
		test.That(t, complete, test.ShouldBeTrue)
		test.That(t, modStatus.State, test.ShouldEqual, modulestatus.ModuleStateReady)
	})

	t.Run("completeWhenUnhealthy", func(t *testing.T) {
		complete, modStatus := isModuleReloadComplete(robot.MachineStatus{
			Config: rdkConfig.Revision{LastUpdated: configUpdated},
			Modules: []modulestatus.Status{{
				Name: moduleName, State: modulestatus.ModuleStateUnhealthy, LastUpdated: moduleUpdated,
			}},
		}, moduleName, reloadTime, true)
		test.That(t, complete, test.ShouldBeTrue)
		test.That(t, modStatus.State, test.ShouldEqual, modulestatus.ModuleStateUnhealthy)
	})
}

func TestMachineOmitsModuleStatus(t *testing.T) {
	test.That(t, machineOmitsModuleStatus(robot.MachineStatus{}), test.ShouldBeTrue)
	test.That(t, machineOmitsModuleStatus(robot.MachineStatus{
		Modules: []modulestatus.Status{{Name: "mod"}},
	}), test.ShouldBeFalse)
}

func TestPartReportsModuleStatus(t *testing.T) {
	partWithVersion := func(version string) *apppb.RobotPart {
		info, err := structpb.NewStruct(map[string]any{"version": version})
		test.That(t, err, test.ShouldBeNil)
		return &apppb.RobotPart{UserSuppliedInfo: info}
	}
	test.That(t, partReportsModuleStatus(partWithVersion("1.0.0")), test.ShouldBeFalse)
	test.That(t, partReportsModuleStatus(partWithVersion("1.0.9")), test.ShouldBeFalse)
	test.That(t, partReportsModuleStatus(partWithVersion("1.1.0")), test.ShouldBeTrue)
	test.That(t, partReportsModuleStatus(partWithVersion("1.2.0")), test.ShouldBeTrue)
	test.That(t, partReportsModuleStatus(&apppb.RobotPart{}), test.ShouldBeTrue)
	test.That(t, partReportsModuleStatus(partWithVersion("dev-unknown")), test.ShouldBeTrue)
}

func TestMachineStatusUnsupported(t *testing.T) {
	test.That(t, machineStatusUnsupported(status.Error(codes.Unimplemented, "GetMachineStatus")), test.ShouldBeTrue)
	test.That(t, machineStatusUnsupported(status.Error(codes.Unavailable, "transient")), test.ShouldBeFalse)
	test.That(t, machineStatusUnsupported(errors.New("dial failed")), test.ShouldBeFalse)
}

// droppedMachineClient returns a client whose machine has gone away since it connected, as when the
// connection drops after the reload's copy. Like the CLI's own client, it doesn't reconnect.
func droppedMachineClient(t *testing.T) *client.RobotClient {
	t.Helper()
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	r, err := robotimpl.New(ctx, &rdkConfig.Config{}, nil, logger)
	test.That(t, err, test.ShouldBeNil)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, r.StartWeb(ctx, options), test.ShouldBeNil)

	machine, err := client.New(ctx, addr, logger,
		client.WithDialOptions(rpc.WithForceDirectGRPC()),
		client.WithCheckConnectedEvery(0),
	)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { machine.Close(ctx) })
	test.That(t, r.Close(ctx), test.ShouldBeNil)

	_, err = machine.MachineStatus(ctx)
	test.That(t, lostMachineConnection(err), test.ShouldBeTrue)
	return machine
}

func TestRestartModuleRedialsWhenTheMachineConnectionDrops(t *testing.T) {
	var keyRequests int
	asc := &inject.AppServiceClient{
		GetRobotAPIKeysFunc: func(
			ctx context.Context, in *apppb.GetRobotAPIKeysRequest, opts ...grpc.CallOption,
		) (*apppb.GetRobotAPIKeysResponse, error) {
			keyRequests++
			return &apppb.GetRobotAPIKeysResponse{}, nil
		},
	}
	cmd, vc, _, _ := setup(asc, nil, nil, map[string]any{}, "token")

	err := restartModule(context.Background(), cmd, vc, &apppb.RobotPart{Robot: "robot-id"},
		&robot.RestartModuleRequest{ModuleID: "ns:mod"}, droppedMachineClient(t), logging.NewTestLogger(t))
	// Reaching the API key lookup means the restart moved on to a new connection.
	test.That(t, keyRequests, test.ShouldEqual, 1)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "API keys list for this machine is empty")
}

func TestWaitForModuleReloadRedialsWhenTheMachineConnectionDrops(t *testing.T) {
	cmd, vc, _, _ := setup(&inject.AppServiceClient{}, nil, nil, map[string]any{}, "token")
	errRedialed := errors.New("redialed")
	var dials int
	vc.dialOverride = func(context.Context, string, []rpc.DialOption, logging.Logger) (*client.RobotClient, error) {
		dials++
		return nil, errRedialed
	}

	_, err := vc.waitForModuleReload(context.Background(), cmd, &apppb.RobotPart{Fqdn: "part.example"}, "mod",
		time.Now(), true, droppedMachineClient(t), logging.NewTestLogger(t))
	test.That(t, dials, test.ShouldEqual, 1)
	test.That(t, errors.Is(err, errRedialed), test.ShouldBeTrue)
}
