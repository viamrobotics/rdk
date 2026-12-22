package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/urfave/cli/v3"
	"go.uber.org/zap/zapcore"
	buildpb "go.viam.com/api/app/build/v1"
	datapb "go.viam.com/api/app/data/v1"
	apppb "go.viam.com/api/app/v1"
	commonpb "go.viam.com/api/common/v1"
	"go.viam.com/test"
	goutils "go.viam.com/utils"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.viam.com/rdk/cloud"
	robotconfig "go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/client"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/services/shell"
	_ "go.viam.com/rdk/services/shell/register"
	shelltestutils "go.viam.com/rdk/services/shell/testutils"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
	"go.viam.com/rdk/testutils/robottestutils/serverutils"
	"go.viam.com/rdk/utils"
)

var (
	testEmail     = "grogu@viam.com"
	testToken     = "thisistheway"
	testKeyID     = "testkeyid"
	testKeyCrypto = "testkeycrypto"
)

type testWriter struct {
	messages []string
}

// Write implements io.Writer.
func (tw *testWriter) Write(b []byte) (int, error) {
	tw.messages = append(tw.messages, string(b))
	return len(b), nil
}

// buildTestFlags converts a map of flag names/values into cli.Flag definitions.
func buildTestFlags(m map[string]any) []cli.Flag {
	var flags []cli.Flag
	for name, val := range m {
		switch v := val.(type) {
		case int:
			flags = append(flags, &cli.IntFlag{Name: name, Value: v})
		case uint:
			flags = append(flags, &cli.UintFlag{Name: name, Value: v})
		case string:
			flags = append(flags, &cli.StringFlag{Name: name, Value: v})
		case bool:
			flags = append(flags, &cli.BoolFlag{Name: name, Value: v})
		case []string:
			flags = append(flags, &cli.StringSliceFlag{Name: name, Value: v})
		default:
			// unsupported flag type, skip
			continue
		}
	}
	return flags
}

// buildTestCmd creates a *cli.Command with the given flags and positional args parsed.
func buildTestCmd(out, errOut io.Writer, flagDefs map[string]any, cliArgs ...string) *cli.Command {
	flags := buildTestFlags(flagDefs)
	cmd := &cli.Command{
		Name:      "test",
		Flags:     flags,
		Writer:    out,
		ErrWriter: errOut,
		Action: func(_ context.Context, _ *cli.Command) error {
			return nil
		},
	}
	// Build os args: command name + flag values + positional args.
	// Skip empty string values; the flag default handles them.
	osArgs := []string{"test"}
	for name, val := range flagDefs {
		switch v := val.(type) {
		case bool:
			if v {
				osArgs = append(osArgs, fmt.Sprintf("--%s", name))
			}
		case string:
			if v != "" {
				osArgs = append(osArgs, fmt.Sprintf("--%s=%s", name, v))
			}
		case int:
			osArgs = append(osArgs, fmt.Sprintf("--%s=%d", name, v))
		case []string:
			for _, s := range v {
				osArgs = append(osArgs, fmt.Sprintf("--%s=%s", name, s))
			}
		default:
			osArgs = append(osArgs, fmt.Sprintf("--%s=%v", name, val))
		}
	}
	osArgs = append(osArgs, cliArgs...)
	if err := cmd.Run(context.Background(), osArgs); err != nil {
		panic(fmt.Sprintf("buildTestCmd: failed to parse flags: %v", err))
	}
	return cmd
}

func newTestContext(t *testing.T, flags map[string]any) *cli.Command {
	t.Helper()
	out := &testWriter{}
	errOut := &testWriter{}
	return buildTestCmd(out, errOut, flags)
}

// setup creates a new cli.Command and viamClient with fake auth and the passed
// in AppServiceClient and DataServiceClient. It also returns testWriters that capture Stdout and
// Stdin.
func setup(asc apppb.AppServiceClient, dataClient datapb.DataServiceClient,
	buildClient buildpb.BuildServiceClient, defaultFlags map[string]any,
	authMethod string, cliArgs ...string,
) (*cli.Command, *viamClient, *testWriter, *testWriter) {
	out := &testWriter{}
	errOut := &testWriter{}

	if defaultFlags == nil {
		defaultFlags = make(map[string]any)
	}
	if dataClient != nil {
		// these flags are only relevant when testing a dataClient
		defaultFlags[generalFlagDestination] = utils.ResolveFile("")
	}

	cCtx := buildTestCmd(out, errOut, defaultFlags, cliArgs...)
	conf := &Config{}
	if authMethod == "token" {
		conf.Auth = &token{
			AccessToken: testToken,
			ExpiresAt:   time.Now().Add(time.Hour),
			User: userData{
				Email: testEmail,
			},
		}
	} else if authMethod == "apiKey" {
		conf.Auth = &apiKey{
			KeyID:     testKeyID,
			KeyCrypto: testKeyCrypto,
		}
	}

	ac := &viamClient{
		client:      asc,
		conf:        conf,
		c:           cCtx,
		dataClient:  dataClient,
		buildClient: buildClient,
		selectedOrg: &apppb.Organization{},
		selectedLoc: &apppb.Location{},
	}
	return cCtx, ac, out, errOut
}

//nolint:unparam
func setupWithRunningPart(
	t *testing.T,
	asc apppb.AppServiceClient,
	dataClient datapb.DataServiceClient,
	buildClient buildpb.BuildServiceClient,
	defaultFlags map[string]any,
	authMethod string,
	partFQDN string,
	cliArgs ...string,
) (*cli.Command, *viamClient, *testWriter, *testWriter) {
	t.Helper()

	cfg := &robotconfig.Config{
		// the shell service lookup refuses a part that cannot report its own part ID
		Cloud: &robotconfig.Cloud{ID: "part-main"},
		Services: []resource.Config{
			{
				Name:  "shell1",
				API:   shell.API,
				Model: resource.DefaultServiceModel,
			},
		},
	}
	cCtx, ac, _, out, errOut := setupWithRunningPartConfig(
		t, asc, dataClient, buildClient, defaultFlags, authMethod, partFQDN, cfg, cliArgs...,
	)
	return cCtx, ac, out, errOut
}

// setupWithRunningPartConfig starts an in-process machine part from cfg and points the CLI
// client's dialer at it. It also returns the part so tests can observe its state directly.
func setupWithRunningPartConfig(
	t *testing.T,
	asc apppb.AppServiceClient,
	dataClient datapb.DataServiceClient,
	buildClient buildpb.BuildServiceClient,
	defaultFlags map[string]any,
	authMethod string,
	partFQDN string,
	cfg *robotconfig.Config,
	cliArgs ...string,
) (*cli.Command, *viamClient, robot.LocalRobot, *testWriter, *testWriter) {
	t.Helper()

	cCtx, ac, out, errOut := setup(asc, dataClient, buildClient, defaultFlags, authMethod, cliArgs...)

	r, err := robotimpl.New(context.Background(), cfg, nil, logging.NewInMemoryLogger(t))
	test.That(t, err, test.ShouldBeNil)

	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	options.FQDN = partFQDN
	err = r.StartWeb(context.Background(), options)
	test.That(t, err, test.ShouldBeNil)

	// this will be the URL we use to make new clients. In a backwards way, this
	// lets the robot be the one with external auth handling (if auth were being used)
	ac.conf.BaseURL = fmt.Sprintf("http://%s", addr)
	ac.baseURL, _, err = utils.ParseBaseURL(ac.conf.BaseURL, false)
	test.That(t, err, test.ShouldBeNil)

	ac.dialOverride = func(ctx context.Context, fqdn string, rpcOpts []rpc.DialOption, logger logging.Logger) (*client.RobotClient, error) {
		return client.New(ctx, addr, logger,
			client.WithDialOptions(append(rpcOpts, rpc.WithForceDirectGRPC())...),
		)
	}

	t.Cleanup(func() {
		test.That(t, r.Close(context.Background()), test.ShouldBeNil)
	})
	return cCtx, ac, r, out, errOut
}

func TestListOrganizationsAction(t *testing.T) {
	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		orgs := []*apppb.Organization{{Name: "jedi", PublicNamespace: "anakin"}, {Name: "mandalorians"}}
		return &apppb.ListOrganizationsResponse{Organizations: orgs}, nil
	}
	asc := &inject.AppServiceClient{
		ListOrganizationsFunc: listOrganizationsFunc,
	}
	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.listOrganizationsAction(context.Background(), cCtx, false), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 3)
	test.That(t, out.messages[0], test.ShouldEqual, fmt.Sprintf("Organizations for %q:\n", testEmail))
	test.That(t, out.messages[1], test.ShouldContainSubstring, "jedi")
	test.That(t, out.messages[1], test.ShouldContainSubstring, "anakin")
	test.That(t, out.messages[2], test.ShouldContainSubstring, "mandalorians")
}

func TestSetSupportEmailAction(t *testing.T) {
	setSupportEmailFunc := func(ctx context.Context, in *apppb.OrganizationSetSupportEmailRequest,
		opts ...grpc.CallOption,
	) (*apppb.OrganizationSetSupportEmailResponse, error) {
		return &apppb.OrganizationSetSupportEmailResponse{}, nil
	}
	asc := &inject.AppServiceClient{
		OrganizationSetSupportEmailFunc: setSupportEmailFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.organizationsSupportEmailSetAction(context.Background(), cCtx, "test-org", "test-email"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
}

func TestGetSupportEmailAction(t *testing.T) {
	getSupportEmailFunc := func(ctx context.Context, in *apppb.OrganizationGetSupportEmailRequest,
		opts ...grpc.CallOption,
	) (*apppb.OrganizationGetSupportEmailResponse, error) {
		return &apppb.OrganizationGetSupportEmailResponse{Email: "test-email"}, nil
	}
	asc := &inject.AppServiceClient{
		OrganizationGetSupportEmailFunc: getSupportEmailFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.organizationsSupportEmailGetAction(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "test-email")
}

func TestBillingServiceDisableAction(t *testing.T) {
	disableBillingFunc := func(ctx context.Context, in *apppb.DisableBillingServiceRequest, opts ...grpc.CallOption) (
		*apppb.DisableBillingServiceResponse, error,
	) {
		return &apppb.DisableBillingServiceResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		DisableBillingServiceFunc: disableBillingFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	test.That(t, ac.organizationDisableBillingServiceAction(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)

	test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully disabled billing service for organization: ")
}

func TestGetBillingConfigAction(t *testing.T) {
	getConfigEmailFunc := func(ctx context.Context, in *apppb.GetBillingServiceConfigRequest, opts ...grpc.CallOption) (
		*apppb.GetBillingServiceConfigResponse, error,
	) {
		address2 := "Apt 123"
		return &apppb.GetBillingServiceConfigResponse{
			SupportEmail: "test-email@mail.com",
			BillingAddress: &apppb.BillingAddress{
				AddressLine_1: "1234 Main St",
				AddressLine_2: &address2,
				City:          "San Francisco",
				State:         "CA",
				Zipcode:       "94105",
				Country:       "United States",
			},
			LogoUrl:             "https://logo.com",
			BillingDashboardUrl: "https://app.viam.dev/my-dashboard",
		}, nil
	}

	asc := &inject.AppServiceClient{
		GetBillingServiceConfigFunc: getConfigEmailFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	test.That(t, ac.getBillingConfig(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 12)

	test.That(t, out.messages[0], test.ShouldContainSubstring, "Billing config for organization")
	test.That(t, out.messages[1], test.ShouldContainSubstring, "Support Email: test-email@mail.com")
	test.That(t, out.messages[2], test.ShouldContainSubstring, "Billing Dashboard URL: https://app.viam.dev/my-dashboard")
	test.That(t, out.messages[3], test.ShouldContainSubstring, "Logo URL: https://logo.com")
	test.That(t, out.messages[5], test.ShouldContainSubstring, "--- Billing Address --- ")
	test.That(t, out.messages[6], test.ShouldContainSubstring, "1234 Main St")
	test.That(t, out.messages[7], test.ShouldContainSubstring, "Apt 123")
	test.That(t, out.messages[8], test.ShouldContainSubstring, "San Francisco")
	test.That(t, out.messages[9], test.ShouldContainSubstring, "CA")
	test.That(t, out.messages[10], test.ShouldContainSubstring, "94105")
	test.That(t, out.messages[11], test.ShouldContainSubstring, "United States")
}

func TestOrganizationSetLogoAction(t *testing.T) {
	organizationSetLogoFunc := func(ctx context.Context, in *apppb.OrganizationSetLogoRequest, opts ...grpc.CallOption) (
		*apppb.OrganizationSetLogoResponse, error,
	) {
		return &apppb.OrganizationSetLogoResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		OrganizationSetLogoFunc: organizationSetLogoFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	// Create a temporary file for testing
	fileName := "test-logo-*.png"
	//nolint:usetesting
	tmpFile, err := os.CreateTemp("", fileName)
	test.That(t, err, test.ShouldBeNil)
	defer os.Remove(tmpFile.Name()) // Clean up temp file after test
	test.That(t, ac.organizationLogoSetAction(context.Background(), cCtx, "test-org", tmpFile.Name()), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully set the logo for organization")

	cCtx, ac, out, errOut = setup(asc, nil, nil, nil, "token")

	logoFileName2 := "test-logo-2-*.PNG"
	//nolint:usetesting
	tmpFile2, err := os.CreateTemp("", logoFileName2)
	test.That(t, err, test.ShouldBeNil)
	defer os.Remove(tmpFile2.Name()) // Clean up temp file after test

	test.That(t, ac.organizationLogoSetAction(context.Background(), cCtx, "test-org", tmpFile.Name()), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully set the logo for organization")
}

func TestGetLogoAction(t *testing.T) {
	getLogoFunc := func(ctx context.Context, in *apppb.OrganizationGetLogoRequest, opts ...grpc.CallOption) (
		*apppb.OrganizationGetLogoResponse, error,
	) {
		return &apppb.OrganizationGetLogoResponse{Url: "https://logo.com"}, nil
	}

	asc := &inject.AppServiceClient{
		OrganizationGetLogoFunc: getLogoFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.organizationsLogoGetAction(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "https://logo.com")
}

func TestEnableAuthServiceAction(t *testing.T) {
	enableAuthServiceFunc := func(ctx context.Context, in *apppb.EnableAuthServiceRequest, opts ...grpc.CallOption) (
		*apppb.EnableAuthServiceResponse, error,
	) {
		return &apppb.EnableAuthServiceResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		EnableAuthServiceFunc: enableAuthServiceFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.enableAuthServiceAction(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "enabled auth")
}

func TestDisableAuthServiceAction(t *testing.T) {
	disableAuthServiceFunc := func(ctx context.Context, in *apppb.DisableAuthServiceRequest, opts ...grpc.CallOption) (
		*apppb.DisableAuthServiceResponse, error,
	) {
		return &apppb.DisableAuthServiceResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		DisableAuthServiceFunc: disableAuthServiceFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.disableAuthServiceAction(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "disabled auth")

	err := ac.disableAuthServiceAction(context.Background(), cCtx, "")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "cannot disable")
}

func TestListOAuthAppsAction(t *testing.T) {
	listOAuthAppFunc := func(ctx context.Context, in *apppb.ListOAuthAppsRequest, opts ...grpc.CallOption) (
		*apppb.ListOAuthAppsResponse, error,
	) {
		return &apppb.ListOAuthAppsResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		ListOAuthAppsFunc: listOAuthAppFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	test.That(t, ac.listOAuthAppsAction(context.Background(), cCtx, "test-org"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "No OAuth apps found for organization")
}

func TestDeleteOAuthAppAction(t *testing.T) {
	deleteOAuthAppFunc := func(ctx context.Context, in *apppb.DeleteOAuthAppRequest, opts ...grpc.CallOption) (
		*apppb.DeleteOAuthAppResponse, error,
	) {
		return &apppb.DeleteOAuthAppResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		DeleteOAuthAppFunc: deleteOAuthAppFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	test.That(t, ac.deleteOAuthAppAction(context.Background(), cCtx, "test-org", "client-id"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully deleted OAuth application")
}

func TestUpdateBillingServiceAction(t *testing.T) {
	updateConfigFunc := func(ctx context.Context, in *apppb.UpdateBillingServiceRequest, opts ...grpc.CallOption) (
		*apppb.UpdateBillingServiceResponse, error,
	) {
		return &apppb.UpdateBillingServiceResponse{}, nil
	}
	asc := &inject.AppServiceClient{
		UpdateBillingServiceFunc: updateConfigFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	address := "123 Main St, Suite 100, San Francisco, CA, 94105, United States"
	test.That(t, ac.updateBillingServiceAction(context.Background(), cCtx, "test-org", address), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 8)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully updated billing service for organization")
	test.That(t, out.messages[1], test.ShouldContainSubstring, " --- Billing Address --- ")
	test.That(t, out.messages[2], test.ShouldContainSubstring, "123 Main St")
	test.That(t, out.messages[3], test.ShouldContainSubstring, "Suite 100")
	test.That(t, out.messages[4], test.ShouldContainSubstring, "San Francisco")
	test.That(t, out.messages[5], test.ShouldContainSubstring, "CA")
	test.That(t, out.messages[6], test.ShouldContainSubstring, "94105")
	test.That(t, out.messages[7], test.ShouldContainSubstring, "United States")
}

func TestOrganizationEnableBillingServiceAction(t *testing.T) {
	enableBillingFunc := func(ctx context.Context, in *apppb.EnableBillingServiceRequest, opts ...grpc.CallOption) (
		*apppb.EnableBillingServiceResponse, error,
	) {
		return &apppb.EnableBillingServiceResponse{}, nil
	}

	asc := &inject.AppServiceClient{
		EnableBillingServiceFunc: enableBillingFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
	test.That(t, ac.organizationEnableBillingServiceAction(context.Background(), cCtx, "test-org",
		"123 Main St, Suite 100, San Francisco, CA, 94105"), test.ShouldBeNil)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, len(out.messages), test.ShouldEqual, 1)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully enabled billing service for organization")
}

type mockDataServiceClient struct {
	grpc.ClientStream
	responses []*datapb.ExportTabularDataResponse
	index     int
	err       error
}

func (m *mockDataServiceClient) Recv() (*datapb.ExportTabularDataResponse, error) {
	if m.err != nil {
		return nil, m.err
	}

	if m.index >= len(m.responses) {
		return nil, io.EOF
	}

	resp := m.responses[m.index]
	m.index++

	return resp, nil
}

func newMockExportStream(responses []*datapb.ExportTabularDataResponse, err error) *mockDataServiceClient {
	return &mockDataServiceClient{
		responses: responses,
		err:       err,
	}
}

func TestDataExportTabularAction(t *testing.T) {
	t.Run("successful case", func(t *testing.T) {
		pbStructPayload1, err := protoutils.StructToStructPb(map[string]interface{}{"bool": true, "string": "true", "float": float64(1)})
		test.That(t, err, test.ShouldBeNil)

		pbStructPayload2, err := protoutils.StructToStructPb(map[string]interface{}{"booly": false, "string": "true", "float": float64(1)})
		test.That(t, err, test.ShouldBeNil)

		exportTabularDataFunc := func(ctx context.Context, in *datapb.ExportTabularDataRequest, opts ...grpc.CallOption,
		) (datapb.DataService_ExportTabularDataClient, error) {
			return newMockExportStream([]*datapb.ExportTabularDataResponse{
				{LocationId: "loc-id", Payload: pbStructPayload1},
				{LocationId: "loc-id", Payload: pbStructPayload2},
			}, nil), nil
		}

		dsc := &inject.DataServiceClient{
			ExportTabularDataFunc: exportTabularDataFunc,
		}

		cCtx, ac, out, errOut := setup(&inject.AppServiceClient{}, dsc, nil, nil, "token")

		test.That(t, ac.dataExportTabularAction(context.Background(), cCtx, parseStructFromCtx[dataExportTabularArgs](cCtx)), test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 3)
		test.That(t, strings.Join(out.messages, ""), test.ShouldEqual, "Downloading...\n")

		filePath := utils.ResolveFile(dataFileName)

		data, err := os.ReadFile(filePath)
		test.That(t, err, test.ShouldBeNil)

		// Output is unstable, so parse back into maps before comparing to expected.
		var actual []map[string]interface{}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		for decoder.More() {
			var item map[string]interface{}
			err = decoder.Decode(&item)
			test.That(t, err, test.ShouldBeNil)
			actual = append(actual, item)
		}

		expectedData := []map[string]interface{}{
			{
				"locationId": "loc-id",
				"payload": map[string]interface{}{
					"bool":   true,
					"float":  float64(1),
					"string": "true",
				},
			},
			{
				"locationId": "loc-id",
				"payload": map[string]interface{}{
					"booly":  false,
					"float":  float64(1),
					"string": "true",
				},
			},
		}

		test.That(t, actual, test.ShouldResemble, expectedData)
	})

	t.Run("error case", func(t *testing.T) {
		exportTabularDataFunc := func(ctx context.Context, in *datapb.ExportTabularDataRequest, opts ...grpc.CallOption,
		) (datapb.DataService_ExportTabularDataClient, error) {
			return newMockExportStream([]*datapb.ExportTabularDataResponse{}, errors.New("whoops")), nil
		}

		dsc := &inject.DataServiceClient{
			ExportTabularDataFunc: exportTabularDataFunc,
		}

		cCtx, ac, out, errOut := setup(&inject.AppServiceClient{}, dsc, nil, nil, "token")

		err := ac.dataExportTabularAction(context.Background(), cCtx, parseStructFromCtx[dataExportTabularArgs](cCtx))
		test.That(t, err, test.ShouldBeError, errors.New("error receiving tabular data: whoops"))
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)

		// Test that export was retried (total of 5 tries).
		test.That(t, len(out.messages), test.ShouldEqual, 7)
		test.That(t, strings.Join(out.messages, ""), test.ShouldEqual, "Downloading.......\n")

		// Test that the data.ndjson file was removed.
		filePath := utils.ResolveFile(dataFileName)
		_, err = os.ReadFile(filePath)
		test.That(t, errors.Is(err, fs.ErrNotExist), test.ShouldBeTrue)
	})
}

func TestBaseURLParsing(t *testing.T) {
	// Test basic parsing
	url, rpcOpts, err := utils.ParseBaseURL("https://app.viam.com:443", false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, url.Port(), test.ShouldEqual, "443")
	test.That(t, url.Scheme, test.ShouldEqual, "https")
	test.That(t, url.Hostname(), test.ShouldEqual, "app.viam.com")
	test.That(t, rpcOpts, test.ShouldBeNil)

	// Test parsing without a port
	url, _, err = utils.ParseBaseURL("https://app.viam.com", false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, url.Port(), test.ShouldEqual, "443")
	test.That(t, url.Hostname(), test.ShouldEqual, "app.viam.com")

	// Test parsing locally
	url, rpcOpts, err = utils.ParseBaseURL("http://127.0.0.1:8081", false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, url.Scheme, test.ShouldEqual, "http")
	test.That(t, url.Port(), test.ShouldEqual, "8081")
	test.That(t, url.Hostname(), test.ShouldEqual, "127.0.0.1")
	test.That(t, rpcOpts, test.ShouldHaveLength, 2)

	// Test localhost:8080
	url, _, err = utils.ParseBaseURL("http://localhost:8080", false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, url.Port(), test.ShouldEqual, "8080")
	test.That(t, url.Hostname(), test.ShouldEqual, "localhost")
	test.That(t, rpcOpts, test.ShouldHaveLength, 2)

	// Test no scheme remote
	url, _, err = utils.ParseBaseURL("app.viam.com", false)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, url.Scheme, test.ShouldEqual, "https")
	test.That(t, url.Hostname(), test.ShouldEqual, "app.viam.com")

	// Test invalid url
	_, _, err = utils.ParseBaseURL(":5", false)
	test.That(t, fmt.Sprint(err), test.ShouldContainSubstring, "missing protocol scheme")
}

func TestLogEntryFieldsToString(t *testing.T) {
	t.Run("normal case", func(t *testing.T) {
		f1, err := logging.FieldToProto(zapcore.Field{
			Key:    "key1",
			Type:   zapcore.StringType,
			String: "value1",
		})
		test.That(t, err, test.ShouldBeNil)
		f2, err := logging.FieldToProto(zapcore.Field{
			Key:     "key2",
			Type:    zapcore.Int32Type,
			Integer: 123,
		})
		test.That(t, err, test.ShouldBeNil)
		f3, err := logging.FieldToProto(zapcore.Field{
			Key:       "facts",
			Type:      zapcore.ReflectType,
			Interface: map[string]string{"app.viam": "cool", "cli": "cooler"},
		})
		test.That(t, err, test.ShouldBeNil)
		fields := []*structpb.Struct{
			f1, f2, f3,
		}

		expected := `{"key1": "value1", "key2": 123, "facts": map[app.viam:cool cli:cooler]}`
		result, err := logEntryFieldsToString(fields)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, result, test.ShouldEqual, expected)
	})

	t.Run("empty fields", func(t *testing.T) {
		result, err := logEntryFieldsToString([]*structpb.Struct{})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, result, test.ShouldBeEmpty)
	})
}

func TestGetRobotPartLogs(t *testing.T) {
	const testTotalLogs = 10000

	// Create fake logs of "0"->"9999".
	logs := make([]*commonpb.LogEntry, 0, testTotalLogs)
	for i := 0; i < testTotalLogs; i++ {
		logs = append(logs, &commonpb.LogEntry{Message: fmt.Sprintf("%d", i)})
	}

	getRobotPartLogsFunc := func(ctx context.Context, in *apppb.GetRobotPartLogsRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartLogsResponse, error) {
		// Accept fake page tokens of "2"-"100" and release logs in batches of 100.
		// The first page token will be "", which should be interpreted as "1".
		pt := 1
		if receivedPt := in.PageToken; receivedPt != nil && *receivedPt != "" {
			var err error
			pt, err = strconv.Atoi(*receivedPt)
			test.That(t, err, test.ShouldBeNil)
		}
		batchStart := (pt - 1) * 100
		if batchStart >= testTotalLogs {
			return &apppb.GetRobotPartLogsResponse{}, nil
		}
		batchEnd := min(pt*100, testTotalLogs)

		resp := &apppb.GetRobotPartLogsResponse{Logs: logs[batchStart:batchEnd]}
		// An empty next page token marks the last page, as app does when logs are exhausted.
		if batchEnd < testTotalLogs {
			resp.NextPageToken = fmt.Sprintf("%d", pt+1)
		}
		return resp, nil
	}

	loc := apppb.Location{Name: "naboo"}

	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		orgs := []*apppb.Organization{{Name: "jedi", Id: "123"}}
		return &apppb.ListOrganizationsResponse{Organizations: orgs}, nil
	}
	getOrganizationsWithAccessToLocationFunc := func(ctx context.Context, in *apppb.GetOrganizationsWithAccessToLocationRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetOrganizationsWithAccessToLocationResponse, error) {
		orgIdentities := []*apppb.OrganizationIdentity{{Name: "jedi", Id: "123"}}
		return &apppb.GetOrganizationsWithAccessToLocationResponse{OrganizationIdentities: orgIdentities}, nil
	}
	getLocationFunc := func(ctx context.Context, in *apppb.GetLocationRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetLocationResponse, error) {
		return &apppb.GetLocationResponse{Location: &loc}, nil
	}
	listLocationsFunc := func(ctx context.Context, in *apppb.ListLocationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListLocationsResponse, error) {
		return &apppb.ListLocationsResponse{Locations: []*apppb.Location{&loc}}, nil
	}
	listRobotsFunc := func(ctx context.Context, in *apppb.ListRobotsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListRobotsResponse, error) {
		robots := []*apppb.Robot{{Name: "r2d2"}}
		return &apppb.ListRobotsResponse{Robots: robots}, nil
	}
	getRobotPartsFunc := func(ctx context.Context, in *apppb.GetRobotPartsRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartsResponse, error) {
		parts := []*apppb.RobotPart{{Name: "main"}}
		return &apppb.GetRobotPartsResponse{Parts: parts}, nil
	}

	asc := &inject.AppServiceClient{
		GetRobotPartLogsFunc: getRobotPartLogsFunc,
		// Supply some injected functions to avoid a panic when loading
		// organizations, locations, robots and parts.
		ListOrganizationsFunc:                    listOrganizationsFunc,
		ListLocationsFunc:                        listLocationsFunc,
		ListRobotsFunc:                           listRobotsFunc,
		GetRobotPartsFunc:                        getRobotPartsFunc,
		GetLocationFunc:                          getLocationFunc,
		GetOrganizationsWithAccessToLocationFunc: getOrganizationsWithAccessToLocationFunc,
	}

	t.Run("no count fetches every log", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "")

		test.That(t, ac.robotsPartLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsPartLogsArgs](cCtx)), test.ShouldBeNil)

		// No warnings.
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)

		// There should be a message for "organization -> location -> robot"
		// followed by every log, since omitting count no longer caps the fetch.
		test.That(t, len(out.messages), test.ShouldEqual, testTotalLogs+1)
		test.That(t, out.messages[0], test.ShouldEqual, "jedi -> naboo -> r2d2\n")
		// Logs should be printed in order oldest->newest ("9999"->"0").
		expectedLogNum := testTotalLogs - 1
		for i := 1; i <= testTotalLogs; i++ {
			test.That(t, out.messages[i], test.ShouldContainSubstring,
				fmt.Sprintf("%d", expectedLogNum))
			expectedLogNum--
		}
	})
	t.Run("178 count", func(t *testing.T) {
		flags := map[string]any{"count": 178}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "")

		test.That(t, ac.robotsPartLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsPartLogsArgs](cCtx)), test.ShouldBeNil)

		// No warnings.
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)

		// There should be a message for "organization -> location -> robot"
		// followed by 178 messages.
		test.That(t, len(out.messages), test.ShouldEqual, 179)
		test.That(t, out.messages[0], test.ShouldEqual, "jedi -> naboo -> r2d2\n")
		// Logs should be printed in order oldest->newest ("177"->"0").
		expectedLogNum := 177
		for i := 1; i <= 178; i++ {
			test.That(t, out.messages[i], test.ShouldContainSubstring,
				fmt.Sprintf("%d", expectedLogNum))
			expectedLogNum--
		}
	})
	t.Run("large count", func(t *testing.T) {
		flags := map[string]any{generalFlagCount: testTotalLogs}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "")

		test.That(t, ac.robotsPartLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsPartLogsArgs](cCtx)), test.ShouldBeNil)

		// No warnings.
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)

		// There should be a message for "organization -> location -> robot"
		// followed by testTotalLogs messages.
		test.That(t, len(out.messages), test.ShouldEqual, testTotalLogs+1)
		test.That(t, out.messages[0], test.ShouldEqual, "jedi -> naboo -> r2d2\n")

		// Logs should be printed in order oldest->newest ("9999"->"0").
		expectedLogNum := testTotalLogs - 1
		for i := 1; i <= testTotalLogs; i++ {
			test.That(t, out.messages[i], test.ShouldContainSubstring,
				fmt.Sprintf("%d", expectedLogNum))
			expectedLogNum--
		}
	})
	t.Run("negative count errors before fetching", func(t *testing.T) {
		flags := map[string]any{"count": -1}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "")

		err := ac.robotsPartLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsPartLogsArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `"count" cannot be negative`)

		// Validation runs before the header lookup, so nothing is emitted on either stream.
		test.That(t, len(out.messages), test.ShouldEqual, 0)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	})
	t.Run("count stopping mid-batch does not over-fetch", func(t *testing.T) {
		// 250 lands mid-batch on the third page, exercising the truncation path.
		flags := map[string]any{generalFlagCount: 250}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "")

		test.That(t, ac.robotsPartLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsPartLogsArgs](cCtx)), test.ShouldBeNil)

		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 251)
		test.That(t, out.messages[0], test.ShouldEqual, "jedi -> naboo -> r2d2\n")
		test.That(t, out.messages[1], test.ShouldContainSubstring, "249")
		test.That(t, out.messages[250], test.ShouldContainSubstring, "0")
	})
}

// TestStreamLogsForPart covers the `machines logs` fetch loop, which pages independently of the
// `machines part logs` path exercised by TestGetRobotPartLogs.
func TestStreamLogsForPart(t *testing.T) {
	const testTotalLogs = 450

	logs := make([]*commonpb.LogEntry, 0, testTotalLogs)
	for i := 0; i < testTotalLogs; i++ {
		logs = append(logs, &commonpb.LogEntry{Message: fmt.Sprintf("%d", i)})
	}

	var requests int
	var firstRequest *apppb.GetRobotPartLogsRequest
	getRobotPartLogsFunc := func(ctx context.Context, in *apppb.GetRobotPartLogsRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartLogsResponse, error) {
		requests++
		if requests == 1 {
			firstRequest = in
		}
		pt := 1
		if receivedPt := in.PageToken; receivedPt != nil && *receivedPt != "" {
			var err error
			pt, err = strconv.Atoi(*receivedPt)
			test.That(t, err, test.ShouldBeNil)
		}
		batchStart := (pt - 1) * 100
		if batchStart >= testTotalLogs {
			return &apppb.GetRobotPartLogsResponse{}, nil
		}
		batchEnd := min(pt*100, testTotalLogs)

		resp := &apppb.GetRobotPartLogsResponse{Logs: logs[batchStart:batchEnd]}
		if batchEnd < testTotalLogs {
			resp.NextPageToken = fmt.Sprintf("%d", pt+1)
		}
		return resp, nil
	}

	asc := &inject.AppServiceClient{GetRobotPartLogsFunc: getRobotPartLogsFunc}
	part := &apppb.RobotPart{Id: "part-id", Name: "main"}

	countLines := func(s string) int {
		return len(strings.Split(strings.TrimSuffix(s, "\n"), "\n"))
	}

	t.Run("no count drains every page", func(t *testing.T) {
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "")
		requests = 0

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		// All logs, including the final short page, which the old page-token handling dropped.
		test.That(t, countLines(buf.String()), test.ShouldEqual, testTotalLogs)
		test.That(t, buf.String(), test.ShouldContainSubstring, "449")
		test.That(t, requests, test.ShouldEqual, 5)
	})
	t.Run("count caps the fetch and stops paging early", func(t *testing.T) {
		flags := map[string]any{generalFlagCount: 150}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests = 0

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		test.That(t, countLines(buf.String()), test.ShouldEqual, 150)
		// Two pages are enough for 150 logs; a third request would be wasted work.
		test.That(t, requests, test.ShouldEqual, 2)
	})
	t.Run("negative count errors before fetching", func(t *testing.T) {
		flags := map[string]any{generalFlagCount: -1}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests = 0

		err := ac.robotsLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsLogsArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `"count" cannot be negative`)
		test.That(t, requests, test.ShouldEqual, 0)
	})
	t.Run("no range defaults start to 24 hours ago and leaves range and order unset", func(t *testing.T) {
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "")
		requests, firstRequest = 0, nil

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		test.That(t, firstRequest, test.ShouldNotBeNil)
		test.That(t, firstRequest.Range, test.ShouldBeNil)
		test.That(t, firstRequest.Order, test.ShouldBeNil)
		test.That(t, firstRequest.Start, test.ShouldNotBeNil)
		test.That(t, firstRequest.Start.AsTime(), test.ShouldHappenBetween,
			time.Now().Add(defaultLogStartTime).Add(-time.Minute), time.Now().Add(defaultLogStartTime).Add(time.Minute))
	})
	t.Run("range is passed through and suppresses the default start", func(t *testing.T) {
		flags := map[string]any{logsFlagRange: "10h"}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests, firstRequest = 0, nil

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		test.That(t, firstRequest, test.ShouldNotBeNil)
		test.That(t, firstRequest.Range, test.ShouldNotBeNil)
		test.That(t, *firstRequest.Range, test.ShouldEqual, "10h")
		// Defaulting start here would turn `--range` alone into a no-op window of the last 24 hours.
		test.That(t, firstRequest.Start, test.ShouldBeNil)
	})
	t.Run("range is passed through alongside an explicit start", func(t *testing.T) {
		start := "2025-01-15T14:00:00Z"
		flags := map[string]any{logsFlagRange: "30m", generalFlagStart: start}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests, firstRequest = 0, nil

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		test.That(t, firstRequest, test.ShouldNotBeNil)
		test.That(t, *firstRequest.Range, test.ShouldEqual, "30m")
		test.That(t, firstRequest.Start, test.ShouldNotBeNil)
		test.That(t, firstRequest.Start.AsTime().Format(time.RFC3339), test.ShouldEqual, start)
	})
	t.Run("order is mapped onto the proto enum", func(t *testing.T) {
		for flagValue, expected := range map[string]apppb.LogOrder{
			logOrderAscending:  apppb.LogOrder_LOG_ORDER_ASCENDING,
			logOrderDescending: apppb.LogOrder_LOG_ORDER_DESCENDING,
		} {
			flags := map[string]any{logsFlagOrder: flagValue}
			cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
			requests, firstRequest = 0, nil

			var buf bytes.Buffer
			args := parseStructFromCtx[robotsLogsArgs](cCtx)
			test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

			test.That(t, firstRequest, test.ShouldNotBeNil)
			test.That(t, firstRequest.Order, test.ShouldNotBeNil)
			test.That(t, *firstRequest.Order, test.ShouldEqual, expected)
		}
	})
	t.Run("invalid order errors before fetching", func(t *testing.T) {
		flags := map[string]any{logsFlagOrder: "sideways"}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests = 0

		err := ac.robotsLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsLogsArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `invalid "order" value "sideways"`)
		test.That(t, requests, test.ShouldEqual, 0)
	})
	t.Run("start with a count and no end is allowed", func(t *testing.T) {
		// App now supports this combination, so the CLI no longer rejects it up front.
		flags := map[string]any{generalFlagStart: "2025-01-15T14:00:00Z", generalFlagCount: 5}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests, firstRequest = 0, nil

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		test.That(t, countLines(buf.String()), test.ShouldEqual, 5)
		test.That(t, firstRequest.End, test.ShouldBeNil)
	})
	t.Run("end without start anchors the default window to end", func(t *testing.T) {
		end := "2026-02-06T00:54:43Z"
		flags := map[string]any{generalFlagEnd: end}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		requests, firstRequest = 0, nil

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		endTime, err := time.Parse(time.RFC3339, end)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, firstRequest, test.ShouldNotBeNil)
		test.That(t, firstRequest.End.AsTime(), test.ShouldEqual, endTime)
		// Defaulting start to 24 hours before *now* would describe an empty window for any end
		// older than a day.
		test.That(t, firstRequest.Start, test.ShouldNotBeNil)
		test.That(t, firstRequest.Start.AsTime(), test.ShouldEqual, endTime.Add(defaultLogStartTime))
	})
	t.Run("transient fetch failures are retried", func(t *testing.T) {
		var failures int
		flaky := &inject.AppServiceClient{
			GetRobotPartLogsFunc: func(ctx context.Context, in *apppb.GetRobotPartLogsRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartLogsResponse, error) {
				if failures == 0 && in.PageToken != nil && *in.PageToken == "2" {
					failures++
					return nil, status.Error(codes.Unavailable, "connection termination")
				}
				return getRobotPartLogsFunc(ctx, in, opts...)
			},
		}
		cCtx, ac, _, errOut := setup(flaky, nil, nil, nil, "")
		requests = 0

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		test.That(t, ac.streamLogsForPart(context.Background(), part, args, &buf), test.ShouldBeNil)

		// A dropped page mid-export costs a retry, not the remaining logs.
		test.That(t, failures, test.ShouldEqual, 1)
		test.That(t, countLines(buf.String()), test.ShouldEqual, testTotalLogs)
		test.That(t, strings.Join(errOut.messages, ""), test.ShouldContainSubstring, "Retrying log fetch")
	})
	t.Run("non-transient fetch failures are not retried", func(t *testing.T) {
		var attempts int
		broken := &inject.AppServiceClient{
			GetRobotPartLogsFunc: func(ctx context.Context, in *apppb.GetRobotPartLogsRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartLogsResponse, error) {
				attempts++
				return nil, status.Error(codes.InvalidArgument, "bad range")
			},
		}
		cCtx, ac, _, _ := setup(broken, nil, nil, nil, "")

		var buf bytes.Buffer
		args := parseStructFromCtx[robotsLogsArgs](cCtx)
		err := ac.streamLogsForPart(context.Background(), part, args, &buf)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "bad range")
		test.That(t, attempts, test.ShouldEqual, 1)
	})
}

// TestRobotsLogsAction covers `machines logs` from the action entrypoint, where flag validation
// happens before any lookup or output.
func TestRobotsLogsAction(t *testing.T) {
	var lastRequest *apppb.GetRobotPartLogsRequest
	loc := apppb.Location{Name: "naboo"}
	asc := &inject.AppServiceClient{
		GetRobotPartLogsFunc: func(ctx context.Context, in *apppb.GetRobotPartLogsRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartLogsResponse, error) {
			lastRequest = in
			return &apppb.GetRobotPartLogsResponse{Logs: []*commonpb.LogEntry{{Message: "hello"}}}, nil
		},
		ListOrganizationsFunc: func(ctx context.Context, in *apppb.ListOrganizationsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListOrganizationsResponse, error) {
			return &apppb.ListOrganizationsResponse{Organizations: []*apppb.Organization{{Name: "jedi", Id: "123"}}}, nil
		},
		ListLocationsFunc: func(ctx context.Context, in *apppb.ListLocationsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListLocationsResponse, error) {
			return &apppb.ListLocationsResponse{Locations: []*apppb.Location{&loc}}, nil
		},
		GetLocationFunc: func(ctx context.Context, in *apppb.GetLocationRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetLocationResponse, error) {
			return &apppb.GetLocationResponse{Location: &loc}, nil
		},
		ListRobotsFunc: func(ctx context.Context, in *apppb.ListRobotsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListRobotsResponse, error) {
			return &apppb.ListRobotsResponse{Robots: []*apppb.Robot{{Name: "r2d2"}}}, nil
		},
		GetRobotPartsFunc: func(ctx context.Context, in *apppb.GetRobotPartsRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartsResponse, error) {
			return &apppb.GetRobotPartsResponse{Parts: []*apppb.RobotPart{{Name: "main"}}}, nil
		},
	}

	t.Run("start with a count and no end is no longer rejected", func(t *testing.T) {
		flags := map[string]any{generalFlagStart: "2025-01-15T14:00:00Z", generalFlagCount: 5}
		cCtx, ac, out, _ := setup(asc, nil, nil, flags, "")
		lastRequest = nil

		test.That(t, ac.robotsLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsLogsArgs](cCtx)), test.ShouldBeNil)
		test.That(t, lastRequest, test.ShouldNotBeNil)
		test.That(t, lastRequest.End, test.ShouldBeNil)
		test.That(t, len(out.messages), test.ShouldBeGreaterThan, 0)
	})
	t.Run("range and order reach app", func(t *testing.T) {
		flags := map[string]any{logsFlagRange: "10d", logsFlagOrder: logOrderAscending}
		cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")
		lastRequest = nil

		test.That(t, ac.robotsLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsLogsArgs](cCtx)), test.ShouldBeNil)
		test.That(t, lastRequest, test.ShouldNotBeNil)
		test.That(t, *lastRequest.Range, test.ShouldEqual, "10d")
		test.That(t, *lastRequest.Order, test.ShouldEqual, apppb.LogOrder_LOG_ORDER_ASCENDING)
	})
	t.Run("invalid order errors before any output", func(t *testing.T) {
		flags := map[string]any{logsFlagOrder: "ASCENDING"}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "")
		lastRequest = nil

		err := ac.robotsLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsLogsArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `must be one of "asc" or "desc"`)
		test.That(t, lastRequest, test.ShouldBeNil)
		test.That(t, len(out.messages), test.ShouldEqual, 0)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	})
}

// TestRobotsLogsActionLargeExport covers the export reported in RSDK-13345: a keyword over an
// explicit [start, end] window written to a file, with a `--count` well above the 10000-log cap
// the CLI used to reject and above app's page size.
func TestRobotsLogsActionLargeExport(t *testing.T) {
	const (
		availableLogs = 25000
		pageSize      = 1000
		requestedLogs = 20000
		keyword       = "Upload sending"
	)

	logs := make([]*commonpb.LogEntry, 0, availableLogs)
	for i := 0; i < availableLogs; i++ {
		logs = append(logs, &commonpb.LogEntry{Message: fmt.Sprintf("%s %d", keyword, i)})
	}

	var firstRequest *apppb.GetRobotPartLogsRequest
	loc := apppb.Location{Name: "naboo"}
	asc := &inject.AppServiceClient{
		GetRobotPartLogsFunc: func(ctx context.Context, in *apppb.GetRobotPartLogsRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartLogsResponse, error) {
			if firstRequest == nil {
				firstRequest = in
			}
			page := 1
			if pt := in.PageToken; pt != nil && *pt != "" {
				var err error
				page, err = strconv.Atoi(*pt)
				test.That(t, err, test.ShouldBeNil)
			}
			batchStart := (page - 1) * pageSize
			if batchStart >= availableLogs {
				return &apppb.GetRobotPartLogsResponse{}, nil
			}
			return &apppb.GetRobotPartLogsResponse{
				Logs:          logs[batchStart:min(page*pageSize, availableLogs)],
				NextPageToken: fmt.Sprintf("%d", page+1),
			}, nil
		},
		ListOrganizationsFunc: func(ctx context.Context, in *apppb.ListOrganizationsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListOrganizationsResponse, error) {
			return &apppb.ListOrganizationsResponse{Organizations: []*apppb.Organization{{Name: "jedi", Id: "123"}}}, nil
		},
		ListLocationsFunc: func(ctx context.Context, in *apppb.ListLocationsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListLocationsResponse, error) {
			return &apppb.ListLocationsResponse{Locations: []*apppb.Location{&loc}}, nil
		},
		GetLocationFunc: func(ctx context.Context, in *apppb.GetLocationRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetLocationResponse, error) {
			return &apppb.GetLocationResponse{Location: &loc}, nil
		},
		ListRobotsFunc: func(ctx context.Context, in *apppb.ListRobotsRequest,
			opts ...grpc.CallOption,
		) (*apppb.ListRobotsResponse, error) {
			return &apppb.ListRobotsResponse{Robots: []*apppb.Robot{{Name: "r2d2"}}}, nil
		},
		GetRobotPartsFunc: func(ctx context.Context, in *apppb.GetRobotPartsRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartsResponse, error) {
			return &apppb.GetRobotPartsResponse{Parts: []*apppb.RobotPart{{Name: "main"}}}, nil
		},
	}

	start, end := "2026-02-05T00:54:43Z", "2026-02-06T00:54:43Z"
	outputFile := filepath.Join(t.TempDir(), "logs")
	flags := map[string]any{
		logsFlagKeyword:    keyword,
		generalFlagStart:   start,
		generalFlagEnd:     end,
		logsFlagOutputFile: outputFile,
		generalFlagFormat:  "text",
		generalFlagCount:   requestedLogs,
	}
	cCtx, ac, _, _ := setup(asc, nil, nil, flags, "")

	test.That(t, ac.robotsLogsAction(context.Background(), cCtx, parseStructFromCtx[robotsLogsArgs](cCtx)), test.ShouldBeNil)

	test.That(t, firstRequest, test.ShouldNotBeNil)
	test.That(t, *firstRequest.Filter, test.ShouldEqual, keyword)
	test.That(t, firstRequest.Start.AsTime().Format(time.RFC3339), test.ShouldEqual, start)
	test.That(t, firstRequest.End.AsTime().Format(time.RFC3339), test.ShouldEqual, end)

	contents, err := os.ReadFile(outputFile)
	test.That(t, err, test.ShouldBeNil)
	// The export stops at `--count`, not at app's page size.
	test.That(t, strings.Count(string(contents), keyword), test.ShouldEqual, requestedLogs)
}

func TestMachinesPartHistoryAction(t *testing.T) {
	partID := "test-part-id"
	partName := "test-part"

	ts1 := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	ts2 := time.Date(2026, 1, 14, 9, 0, 0, 0, time.UTC)

	getRobotPartFunc := func(ctx context.Context, in *apppb.GetRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartResponse, error) {
		return &apppb.GetRobotPartResponse{Part: &apppb.RobotPart{Id: partID, Name: partName}}, nil
	}

	var lastReq *apppb.GetRobotPartHistoryRequest
	getRobotPartHistoryFunc := func(ctx context.Context, in *apppb.GetRobotPartHistoryRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartHistoryResponse, error) {
		test.That(t, in.Id, test.ShouldEqual, partID)
		lastReq = in
		return &apppb.GetRobotPartHistoryResponse{
			History: []*apppb.RobotPartHistoryEntry{
				{
					Part:     partID,
					When:     timestamppb.New(ts1),
					EditedBy: &apppb.AuthenticatorInfo{Value: "alice@viam.com"},
				},
				{
					Part:     partID,
					When:     timestamppb.New(ts2),
					EditedBy: &apppb.AuthenticatorInfo{Value: "bob@viam.com"},
				},
			},
		}, nil
	}

	// ListOrganizationsFunc returns an error so robotPartInner fails gracefully
	// and robotPart falls back to direct ID lookup via GetRobotPartFunc.
	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		return nil, errors.New("not used in this test")
	}

	asc := &inject.AppServiceClient{
		ListOrganizationsFunc:   listOrganizationsFunc,
		GetRobotPartFunc:        getRobotPartFunc,
		GetRobotPartHistoryFunc: getRobotPartHistoryFunc,
	}

	t.Run("all entries", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{Part: partID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 2)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "[1]")
		test.That(t, out.messages[0], test.ShouldContainSubstring, "alice@viam.com")
		test.That(t, out.messages[1], test.ShouldContainSubstring, "[2]")
		test.That(t, out.messages[1], test.ShouldContainSubstring, "bob@viam.com")
	})

	t.Run("filter by email", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{Part: partID, FilterByEmail: "alice@viam.com"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "alice@viam.com")
	})

	t.Run("empty history", func(t *testing.T) {
		emptyAsc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			GetRobotPartHistoryFunc: func(ctx context.Context, in *apppb.GetRobotPartHistoryRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartHistoryResponse, error) {
				return &apppb.GetRobotPartHistoryResponse{}, nil
			},
		}
		cCtx, ac, out, errOut := setup(emptyAsc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{Part: partID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "no history found")
	})

	t.Run("time range is forwarded and the page size is fixed", func(t *testing.T) {
		cCtx, ac, _, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{
			Part:  partID,
			Start: "2026-01-14T00:00:00Z",
			End:   "2026-01-15T23:59:59Z",
			Count: 25,
		})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, lastReq.Start.AsTime().Format(time.RFC3339), test.ShouldEqual, "2026-01-14T00:00:00Z")
		test.That(t, lastReq.End.AsTime().Format(time.RFC3339), test.ShouldEqual, "2026-01-15T23:59:59Z")
		// --count caps the listing; the wire page size stays fixed so no single response can
		// outgrow the gRPC max message size.
		test.That(t, lastReq.PageLimit, test.ShouldNotBeNil)
		test.That(t, *lastReq.PageLimit, test.ShouldEqual, int64(historyFetchPageSize))
	})

	t.Run("an unset range is omitted from the request", func(t *testing.T) {
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{Part: partID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, lastReq.Start, test.ShouldBeNil)
		test.That(t, lastReq.End, test.ShouldBeNil)
	})

	t.Run("unparseable timestamp errors", func(t *testing.T) {
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx,
			machinesPartHistoryArgs{Part: partID, Start: "yesterday"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "could not parse time string")
	})

	t.Run("negative count errors before fetching", func(t *testing.T) {
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		lastReq = nil
		err := ac.machinesPartHistoryAction(context.Background(), cCtx,
			machinesPartHistoryArgs{Part: partID, Count: -1})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, `"count" cannot be negative`)
		test.That(t, lastReq, test.ShouldBeNil)
	})

	// A two-page history: alice on the first page, bob behind the token.
	var tokensSeen []string
	pagedAsc := &inject.AppServiceClient{
		ListOrganizationsFunc: listOrganizationsFunc,
		GetRobotPartFunc:      getRobotPartFunc,
		GetRobotPartHistoryFunc: func(ctx context.Context, in *apppb.GetRobotPartHistoryRequest,
			opts ...grpc.CallOption,
		) (*apppb.GetRobotPartHistoryResponse, error) {
			tokensSeen = append(tokensSeen, in.GetPageToken())
			if in.GetPageToken() == "" {
				return &apppb.GetRobotPartHistoryResponse{
					History: []*apppb.RobotPartHistoryEntry{
						{Part: partID, When: timestamppb.New(ts1), EditedBy: &apppb.AuthenticatorInfo{Value: "alice@viam.com"}},
					},
					NextPageToken: "page-2",
				}, nil
			}
			return &apppb.GetRobotPartHistoryResponse{
				History: []*apppb.RobotPartHistoryEntry{
					{Part: partID, When: timestamppb.New(ts2), EditedBy: &apppb.AuthenticatorInfo{Value: "bob@viam.com"}},
				},
			}, nil
		},
	}

	t.Run("pages are followed until the token is empty", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(pagedAsc, nil, nil, nil, "token")
		tokensSeen = nil
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{Part: partID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, tokensSeen, test.ShouldResemble, []string{"", "page-2"})
		test.That(t, len(out.messages), test.ShouldEqual, 2)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "alice@viam.com")
		test.That(t, out.messages[1], test.ShouldContainSubstring, "bob@viam.com")
	})

	t.Run("a filtered listing keeps paging and numbers matches contiguously", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(pagedAsc, nil, nil, nil, "token")
		tokensSeen = nil
		err := ac.machinesPartHistoryAction(context.Background(), cCtx,
			machinesPartHistoryArgs{Part: partID, FilterByEmail: "bob@viam.com"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, tokensSeen, test.ShouldResemble, []string{"", "page-2"})
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "[1]")
		test.That(t, out.messages[0], test.ShouldContainSubstring, "bob@viam.com")
	})

	t.Run("an empty page ends the walk even with a token", func(t *testing.T) {
		spinAsc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			GetRobotPartHistoryFunc: func(ctx context.Context, in *apppb.GetRobotPartHistoryRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartHistoryResponse, error) {
				return &apppb.GetRobotPartHistoryResponse{NextPageToken: "never-ends"}, nil
			},
		}
		cCtx, ac, out, errOut := setup(spinAsc, nil, nil, nil, "token")
		err := ac.machinesPartHistoryAction(context.Background(), cCtx, machinesPartHistoryArgs{Part: partID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "no history found")
	})

	t.Run("count stops the listing and says so", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(pagedAsc, nil, nil, nil, "token")
		tokensSeen = nil
		err := ac.machinesPartHistoryAction(context.Background(), cCtx,
			machinesPartHistoryArgs{Part: partID, Count: 1})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, tokensSeen, test.ShouldResemble, []string{""})
		test.That(t, len(out.messages), test.ShouldEqual, 2)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "alice@viam.com")
		test.That(t, out.messages[1], test.ShouldContainSubstring, "stopped at --count=1")
	})
}

func TestMachinesPartConfigAction(t *testing.T) {
	partID := "test-part-id"
	partName := "test-part"

	currentConf, err := structpb.NewStruct(map[string]any{"components": []any{}, "marker": "current"})
	test.That(t, err, test.ShouldBeNil)
	oldConf, err := structpb.NewStruct(map[string]any{"components": []any{}, "marker": "old"})
	test.That(t, err, test.ShouldBeNil)

	getRobotPartFunc := func(ctx context.Context, in *apppb.GetRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartResponse, error) {
		test.That(t, in.Id, test.ShouldEqual, partID)
		return &apppb.GetRobotPartResponse{
			Part: &apppb.RobotPart{Id: partID, Name: partName, RobotConfig: currentConf},
		}, nil
	}

	// A single edit at editTime: its Old is the config that was live *before* editTime.
	editTime := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	var lastHistReq *apppb.GetRobotPartHistoryRequest
	getRobotPartHistoryFunc := func(ctx context.Context, in *apppb.GetRobotPartHistoryRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartHistoryResponse, error) {
		lastHistReq = in
		return &apppb.GetRobotPartHistoryResponse{
			History: []*apppb.RobotPartHistoryEntry{
				{Part: partID, When: timestamppb.New(editTime), Old: &apppb.RobotPart{Id: partID, RobotConfig: oldConf}},
			},
		}, nil
	}

	// ListOrganizations errors so robotPart falls back to a direct ID lookup via GetRobotPartFunc,
	// mirroring TestMachinesPartHistoryAction.
	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		return nil, errors.New("not used in this test")
	}

	asc := &inject.AppServiceClient{
		ListOrganizationsFunc:   listOrganizationsFunc,
		GetRobotPartFunc:        getRobotPartFunc,
		GetRobotPartHistoryFunc: getRobotPartHistoryFunc,
	}

	t.Run("current config prints to stdout", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartConfigAction(context.Background(), cCtx, machinesPartConfigArgs{Part: partID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, `"marker": "current"`)
	})

	t.Run("--at before the edit resolves forward to the config that was live then", func(t *testing.T) {
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartConfigAction(context.Background(), cCtx,
			machinesPartConfigArgs{Part: partID, At: "2026-01-15T09:00:00Z"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		// The edit is after `at`, so its Old config is what applied at `at`.
		test.That(t, out.messages[0], test.ShouldContainSubstring, `"marker": "old"`)
		test.That(t, lastHistReq.Start.AsTime().Equal(time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)), test.ShouldBeTrue)
	})

	t.Run("--at after the last edit falls back to the current config", func(t *testing.T) {
		cCtx, ac, out, _ := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartConfigAction(context.Background(), cCtx,
			machinesPartConfigArgs{Part: partID, At: "2026-01-15T18:00:00Z"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, `"marker": "current"`)
	})

	t.Run("unparseable --at errors", func(t *testing.T) {
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		err := ac.machinesPartConfigAction(context.Background(), cCtx,
			machinesPartConfigArgs{Part: partID, At: "yesterday"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "could not parse time string")
	})

	t.Run("--at picks the earliest edit after the timestamp from a newest-first list", func(t *testing.T) {
		// Three edits, returned newest-first as the server sorts them. `at` predates all of them,
		// so the config live at `at` is the Old of the oldest edit (the last entry in the list).
		e3 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		e2 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		e1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		conf := func(marker string) *structpb.Struct {
			s, cerr := structpb.NewStruct(map[string]any{"marker": marker})
			test.That(t, cerr, test.ShouldBeNil)
			return s
		}
		multiAsc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			GetRobotPartHistoryFunc: func(ctx context.Context, in *apppb.GetRobotPartHistoryRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetRobotPartHistoryResponse, error) {
				return &apppb.GetRobotPartHistoryResponse{
					History: []*apppb.RobotPartHistoryEntry{
						{Part: partID, When: timestamppb.New(e3), Old: &apppb.RobotPart{RobotConfig: conf("before-e3")}},
						{Part: partID, When: timestamppb.New(e2), Old: &apppb.RobotPart{RobotConfig: conf("before-e2")}},
						{Part: partID, When: timestamppb.New(e1), Old: &apppb.RobotPart{RobotConfig: conf("before-e1")}},
					},
				}, nil
			},
		}
		cCtx, ac, out, _ := setup(multiAsc, nil, nil, nil, "token")
		err := ac.machinesPartConfigAction(context.Background(), cCtx,
			machinesPartConfigArgs{Part: partID, At: "2025-12-01T00:00:00Z"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, `"marker": "before-e1"`)
	})
}

func TestFragmentActions(t *testing.T) {
	fragmentID := "test-fragment-id"
	fragmentName := "test-fragment"
	orgID := "11111111-1111-1111-1111-111111111111"
	orgName := "test-org"

	fragConf, err := structpb.NewStruct(map[string]any{"components": []any{}, "marker": "frag"})
	test.That(t, err, test.ShouldBeNil)

	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		return &apppb.ListOrganizationsResponse{
			Organizations: []*apppb.Organization{{Id: orgID, Name: orgName}},
		}, nil
	}

	t.Run("list prints a table of fragments for an org", func(t *testing.T) {
		var lastReq *apppb.ListFragmentsRequest
		asc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			ListFragmentsFunc: func(ctx context.Context, in *apppb.ListFragmentsRequest,
				opts ...grpc.CallOption,
			) (*apppb.ListFragmentsResponse, error) {
				lastReq = in
				return &apppb.ListFragmentsResponse{
					Fragments: []*apppb.Fragment{
						{Id: fragmentID, Name: fragmentName, Revision: "rev-1", LastUpdated: timestamppb.New(time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC))},
						// A fragment that has never been updated comes back as the zero time.
						{Id: "second-id", Name: "never-updated", Revision: "rev-9"},
					},
				}, nil
			},
		}
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentListAction(context.Background(), cCtx, fragmentListArgs{Organization: orgName})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, lastReq.OrganizationId, test.ShouldEqual, orgID)
		joined := strings.Join(out.messages, "")
		test.That(t, joined, test.ShouldContainSubstring, "ID")
		test.That(t, joined, test.ShouldContainSubstring, "NAME")
		test.That(t, joined, test.ShouldContainSubstring, "REVISION")
		test.That(t, joined, test.ShouldContainSubstring, fragmentID)
		test.That(t, joined, test.ShouldContainSubstring, "rev-1")
		test.That(t, joined, test.ShouldContainSubstring, "2026-01-15T10:00:00Z")
		// The zero-time fragment renders as unknown, not year 0001.
		test.That(t, joined, test.ShouldContainSubstring, "<unknown>")
		test.That(t, joined, test.ShouldNotContainSubstring, "0001")
	})

	t.Run("list with no --organization falls back to the default org", func(t *testing.T) {
		var lastReq *apppb.ListFragmentsRequest
		asc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			ListFragmentsFunc: func(ctx context.Context, in *apppb.ListFragmentsRequest,
				opts ...grpc.CallOption,
			) (*apppb.ListFragmentsResponse, error) {
				lastReq = in
				return &apppb.ListFragmentsResponse{
					Fragments: []*apppb.Fragment{{Id: fragmentID, Name: fragmentName, Revision: "rev-1"}},
				}, nil
			},
		}
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentListAction(context.Background(), cCtx, fragmentListArgs{})
		test.That(t, err, test.ShouldBeNil)
		// With no org specified, the first organization is used.
		test.That(t, lastReq.OrganizationId, test.ShouldEqual, orgID)
	})

	t.Run("get prints the fragment config and forwards the version", func(t *testing.T) {
		var lastReq *apppb.GetFragmentRequest
		asc := &inject.AppServiceClient{
			GetFragmentFunc: func(ctx context.Context, in *apppb.GetFragmentRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetFragmentResponse, error) {
				lastReq = in
				return &apppb.GetFragmentResponse{
					Fragment: &apppb.Fragment{Id: fragmentID, Name: fragmentName, Fragment: fragConf},
				}, nil
			},
		}
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentGetAction(context.Background(), cCtx,
			fragmentGetArgs{Fragment: fragmentID, Version: "rev-2"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, lastReq.Id, test.ShouldEqual, fragmentID)
		test.That(t, lastReq.Version, test.ShouldNotBeNil)
		test.That(t, *lastReq.Version, test.ShouldEqual, "rev-2")
		test.That(t, len(out.messages), test.ShouldEqual, 1)
		test.That(t, out.messages[0], test.ShouldContainSubstring, `"marker": "frag"`)
	})

	t.Run("get omits an unset version", func(t *testing.T) {
		var lastReq *apppb.GetFragmentRequest
		asc := &inject.AppServiceClient{
			GetFragmentFunc: func(ctx context.Context, in *apppb.GetFragmentRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetFragmentResponse, error) {
				lastReq = in
				return &apppb.GetFragmentResponse{
					Fragment: &apppb.Fragment{Id: fragmentID, Fragment: fragConf},
				}, nil
			},
		}
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentGetAction(context.Background(), cCtx, fragmentGetArgs{Fragment: fragmentID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, lastReq.Version, test.ShouldBeNil)
	})

	t.Run("history lists revisions as a table without a redundant counter", func(t *testing.T) {
		ts := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		asc := &inject.AppServiceClient{
			GetFragmentHistoryFunc: func(ctx context.Context, in *apppb.GetFragmentHistoryRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetFragmentHistoryResponse, error) {
				test.That(t, in.Id, test.ShouldEqual, fragmentID)
				return &apppb.GetFragmentHistoryResponse{
					History: []*apppb.FragmentHistoryEntry{
						{Revision: "3", EditedOn: timestamppb.New(ts), EditedBy: &apppb.AuthenticatorInfo{Value: "alice@viam.com"}},
						{Revision: "2", EditedOn: timestamppb.New(ts.Add(-time.Hour)), EditedBy: &apppb.AuthenticatorInfo{Value: "bob@viam.com"}},
					},
				}, nil
			},
		}
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentHistoryAction(context.Background(), cCtx, fragmentHistoryArgs{Fragment: fragmentID})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		joined := strings.Join(out.messages, "")
		test.That(t, joined, test.ShouldContainSubstring, "REVISION")
		test.That(t, joined, test.ShouldContainSubstring, "EDITED BY")
		test.That(t, joined, test.ShouldContainSubstring, "alice@viam.com")
		test.That(t, joined, test.ShouldContainSubstring, "2026-01-15T10:00:00Z")
		// The confusing "[1] revision 3" counter is gone; the revision number stands on its own.
		test.That(t, joined, test.ShouldNotContainSubstring, "[1]")
	})

	t.Run("history --count caps rows and warns on stderr", func(t *testing.T) {
		ts := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		asc := &inject.AppServiceClient{
			GetFragmentHistoryFunc: func(ctx context.Context, in *apppb.GetFragmentHistoryRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetFragmentHistoryResponse, error) {
				return &apppb.GetFragmentHistoryResponse{
					History: []*apppb.FragmentHistoryEntry{
						{Revision: "3", EditedOn: timestamppb.New(ts)},
						{Revision: "2", EditedOn: timestamppb.New(ts.Add(-time.Hour))},
					},
				}, nil
			},
		}
		cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentHistoryAction(context.Background(), cCtx, fragmentHistoryArgs{Fragment: fragmentID, Count: 1})
		test.That(t, err, test.ShouldBeNil)
		// tabwriter turns the column tabs into spaces on Flush, so assert on the rendered row count
		// rather than a tab-delimited substring: header + exactly one data row means --count capped it.
		lines := strings.Split(strings.TrimRight(strings.Join(out.messages, ""), "\n"), "\n")
		test.That(t, len(lines), test.ShouldEqual, 2)
		test.That(t, lines[0], test.ShouldContainSubstring, "REVISION")
		test.That(t, lines[1], test.ShouldContainSubstring, "3")
		test.That(t, strings.Join(errOut.messages, ""), test.ShouldContainSubstring, "stopped at --count=1")
	})

	t.Run("history reports an empty fragment", func(t *testing.T) {
		asc := &inject.AppServiceClient{
			GetFragmentHistoryFunc: func(ctx context.Context, in *apppb.GetFragmentHistoryRequest,
				opts ...grpc.CallOption,
			) (*apppb.GetFragmentHistoryResponse, error) {
				return &apppb.GetFragmentHistoryResponse{}, nil
			},
		}
		cCtx, ac, out, _ := setup(asc, nil, nil, nil, "token")
		err := ac.fragmentHistoryAction(context.Background(), cCtx, fragmentHistoryArgs{Fragment: fragmentID})
		test.That(t, err, test.ShouldBeNil)
		joined := strings.Join(out.messages, "")
		test.That(t, joined, test.ShouldContainSubstring, "no history found")
		// With no rows the table has no header.
		test.That(t, joined, test.ShouldNotContainSubstring, "REVISION")
	})
}

// TestMachinesPartHistoryCountDefault pins the flag default: without one, printing every revision
// of a frequently-edited part takes minutes and buries anything useful.
func TestMachinesPartHistoryCountDefault(t *testing.T) {
	app := NewApp(&testWriter{}, &testWriter{})

	findCommand := func(cmds []*cli.Command, name string) *cli.Command {
		for _, cmd := range cmds {
			if cmd.Name == name {
				return cmd
			}
		}
		return nil
	}

	machines := findCommand(app.Commands, "machines")
	test.That(t, machines, test.ShouldNotBeNil)
	part := findCommand(machines.Commands, "part")
	test.That(t, part, test.ShouldNotBeNil)
	history := findCommand(part.Commands, "history")
	test.That(t, history, test.ShouldNotBeNil)

	var count *cli.IntFlag
	for _, flag := range history.Flags {
		if intFlag, ok := flag.(*cli.IntFlag); ok && intFlag.Name == generalFlagCount {
			count = intFlag
		}
	}
	test.That(t, count, test.ShouldNotBeNil)
	test.That(t, count.Value, test.ShouldEqual, defaultHistoryCount)
}

func TestShellFileCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("RSDK-11617")
	}
	logger := logging.NewTestLogger(t)

	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		orgs := []*apppb.Organization{{Name: "jedi", Id: uuid.NewString(), PublicNamespace: "anakin"}, {Name: "mandalorians"}}
		return &apppb.ListOrganizationsResponse{Organizations: orgs}, nil
	}
	listLocationsFunc := func(ctx context.Context, in *apppb.ListLocationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListLocationsResponse, error) {
		locs := []*apppb.Location{{Name: "naboo"}}
		return &apppb.ListLocationsResponse{Locations: locs}, nil
	}
	listRobotsFunc := func(ctx context.Context, in *apppb.ListRobotsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListRobotsResponse, error) {
		robots := []*apppb.Robot{{Name: "r2d2"}}
		return &apppb.ListRobotsResponse{Robots: robots}, nil
	}

	partFqdn := uuid.NewString()
	getRobotPartsFunc := func(ctx context.Context, in *apppb.GetRobotPartsRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartsResponse, error) {
		parts := []*apppb.RobotPart{{Name: "main", Fqdn: partFqdn}}
		return &apppb.GetRobotPartsResponse{Parts: parts}, nil
	}

	asc := &inject.AppServiceClient{
		ListOrganizationsFunc: listOrganizationsFunc,
		ListLocationsFunc:     listLocationsFunc,
		ListRobotsFunc:        listRobotsFunc,
		GetRobotPartsFunc:     getRobotPartsFunc,
	}

	partFlags := map[string]any{
		"organization": "jedi",
		"location":     "naboo",
		"robot":        "r2d2",
		"part":         "main",
	}

	t.Run("no arguments or files", func(t *testing.T) {
		cCtx, viamClient, _, _ := setup(asc, nil, nil, partFlags, "token")
		test.That(t,
			viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
			test.ShouldEqual, errNoFiles)
	})

	t.Run("one file path is insufficient", func(t *testing.T) {
		args := []string{"machine:path"}
		cCtx, viamClient, _, _ := setup(asc, nil, nil, partFlags, "token", args...)
		test.That(t,
			viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
			test.ShouldEqual, errLastArgOfFromMissing)

		args = []string{"path"}
		cCtx, viamClient, _, _ = setup(asc, nil, nil, partFlags, "token", args...)
		test.That(t,
			viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
			test.ShouldEqual, errLastArgOfToMissing)
	})

	t.Run("from has wrong path prefixes", func(t *testing.T) {
		args := []string{"machine:path", "path2", "machine:path3", "destination"}
		cCtx, viamClient, _, _ := setup(asc, nil, nil, partFlags, "token", args...)
		test.That(t,
			viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
			test.ShouldHaveSameTypeAs, copyFromPathInvalidError{})
	})

	tfs := shelltestutils.SetupTestFileSystem(t)

	t.Run("unreachable part is retried, not blamed on the destination", func(t *testing.T) {
		originalRetryBaseDelay := copyRetryBaseDelay
		copyRetryBaseDelay = time.Millisecond
		defer func() {
			copyRetryBaseDelay = originalRetryBaseDelay
		}()

		tempDir := t.TempDir()
		args := []string{tfs.SingleFileNested, fmt.Sprintf("machine:%s", tempDir)}
		cCtx, viamClient, _, errOut := setupWithRunningPart(
			t, asc, nil, nil, partFlags, "token", partFqdn, args...,
		)

		var dials int
		viamClient.dialOverride = func(
			ctx context.Context, fqdn string, rpcOpts []rpc.DialOption, logger logging.Logger,
		) (*client.RobotClient, error) {
			dials++
			return nil, status.Error(codes.NotFound, "host appears to be offline; ensure machine is online and try again")
		}

		err := viamClient.machinesPartCopyFilesAction(context.Background(), cCtx,
			parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring,
			fmt.Sprintf("all %d copy attempts failed", maxCopyAttempts))
		test.That(t, dials, test.ShouldEqual, maxCopyAttempts)
		test.That(t, strings.Join(errOut.messages, ""), test.ShouldNotContainSubstring, "destination path does not exist")
	})

	t.Run("a logout during refresh is surfaced, not retried or blamed on the copy", func(t *testing.T) {
		useTempCLICache(t)

		// A refresh that the identity provider rejects logs the CLI out. The copy must abort
		// and report the logout, not exhaust its retries and return "all N copy attempts failed".
		refreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"invalid_grant","error_description":"refresh token revoked"}`, http.StatusBadRequest)
		}))
		t.Cleanup(refreshSrv.Close)

		tempDir := t.TempDir()
		args := []string{tfs.SingleFileNested, fmt.Sprintf("machine:%s", tempDir)}
		cCtx, viamClient, _, _ := setupWithRunningPart(
			t, asc, nil, nil, partFlags, "token", partFqdn, args...,
		)
		viamClient.authFlow = newCLIAuthFlow(io.Discard, true)
		viamClient.conf.Auth = expiredToken(refreshSrv.URL)

		var dials int
		viamClient.dialOverride = func(
			ctx context.Context, fqdn string, rpcOpts []rpc.DialOption, logger logging.Logger,
		) (*client.RobotClient, error) {
			dials++
			return nil, errors.New("should not dial after a logout")
		}

		err := viamClient.machinesPartCopyFilesAction(context.Background(), cCtx,
			parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, errors.Is(err, errLoggedOut), test.ShouldBeTrue)
		test.That(t, err.Error(), test.ShouldNotContainSubstring, "copy attempts failed")
		// The refresh fails before any machine dial, so the copy is never attempted.
		test.That(t, dials, test.ShouldEqual, 0)
	})

	t.Run("from", func(t *testing.T) {
		t.Run("single file", func(t *testing.T) {
			tempDir := t.TempDir()

			args := []string{fmt.Sprintf("machine:%s", tfs.SingleFileNested), tempDir}
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)

			rd, err := os.ReadFile(filepath.Join(tempDir, filepath.Base(tfs.SingleFileNested)))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, rd, test.ShouldResemble, tfs.SingleFileNestedData)
		})

		t.Run("single file relative", func(t *testing.T) {
			tempDir := t.TempDir()
			t.Chdir(tempDir)

			args := []string{fmt.Sprintf("machine:%s", tfs.SingleFileNested), "foo"}
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)

			rd, err := os.ReadFile(filepath.Join(tempDir, "foo"))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, rd, test.ShouldResemble, tfs.SingleFileNestedData)
		})

		t.Run("single directory", func(t *testing.T) {
			tempDir := t.TempDir()

			args := []string{fmt.Sprintf("machine:%s", tfs.Root), tempDir}

			t.Log("without recursion set")
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			err := viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger)
			test.That(t, errors.Is(err, errDirectoryCopyRequestNoRecursion), test.ShouldBeTrue)
			_, err = os.ReadFile(filepath.Join(tempDir, filepath.Base(tfs.SingleFileNested)))
			test.That(t, errors.Is(err, fs.ErrNotExist), test.ShouldBeTrue)

			t.Log("with recursion set")
			partFlagsCopy := make(map[string]any, len(partFlags))
			maps.Copy(partFlagsCopy, partFlags)
			partFlagsCopy["recursive"] = true
			cCtx, viamClient, _, _ = setupWithRunningPart(
				t, asc, nil, nil, partFlagsCopy, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)
			test.That(t, shelltestutils.DirectoryContentsEqual(tfs.Root, filepath.Join(tempDir, filepath.Base(tfs.Root))), test.ShouldBeNil)
		})

		t.Run("multiple files", func(t *testing.T) {
			tempDir := t.TempDir()

			args := []string{
				fmt.Sprintf("machine:%s", tfs.SingleFileNested),
				fmt.Sprintf("machine:%s", tfs.InnerDir),
				tempDir,
			}
			partFlagsCopy := make(map[string]any, len(partFlags))
			maps.Copy(partFlagsCopy, partFlags)
			partFlagsCopy["recursive"] = true
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlagsCopy, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)

			rd, err := os.ReadFile(filepath.Join(tempDir, filepath.Base(tfs.SingleFileNested)))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, rd, test.ShouldResemble, tfs.SingleFileNestedData)

			test.That(t, shelltestutils.DirectoryContentsEqual(tfs.InnerDir, filepath.Join(tempDir, filepath.Base(tfs.InnerDir))), test.ShouldBeNil)
		})

		t.Run("preserve permissions on a nested file", func(t *testing.T) {
			tfs := shelltestutils.SetupTestFileSystem(t)

			beforeInfo, err := os.Stat(tfs.SingleFileNested)
			test.That(t, err, test.ShouldBeNil)
			t.Log("start with mode", beforeInfo.Mode())
			newMode := os.FileMode(0o444)
			test.That(t, beforeInfo.Mode(), test.ShouldNotEqual, newMode)
			test.That(t, os.Chmod(tfs.SingleFileNested, newMode), test.ShouldBeNil)
			modTime := time.Date(1988, 1, 2, 3, 0, 0, 0, time.UTC)
			test.That(t, os.Chtimes(tfs.SingleFileNested, time.Time{}, modTime), test.ShouldBeNil)
			relNestedPath := strings.TrimPrefix(tfs.SingleFileNested, tfs.Root)

			for _, preserve := range []bool{false, true} {
				t.Run(fmt.Sprintf("preserve=%t", preserve), func(t *testing.T) {
					tempDir := t.TempDir()

					args := []string{fmt.Sprintf("machine:%s", tfs.Root), tempDir}

					partFlagsCopy := make(map[string]any, len(partFlags))
					maps.Copy(partFlagsCopy, partFlags)
					partFlagsCopy["recursive"] = true
					partFlagsCopy["preserve"] = preserve
					cCtx, viamClient, _, _ := setupWithRunningPart(
						t, asc, nil, nil, partFlagsCopy, "token", partFqdn, args...,
					)
					test.That(t,
						viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
						test.ShouldBeNil)
					test.That(t, shelltestutils.DirectoryContentsEqual(tfs.Root, filepath.Join(tempDir, filepath.Base(tfs.Root))), test.ShouldBeNil)

					nestedCopy := filepath.Join(tempDir, filepath.Base(tfs.Root), relNestedPath)
					test.That(t, shelltestutils.DirectoryContentsEqual(tfs.Root, filepath.Join(tempDir, filepath.Base(tfs.Root))), test.ShouldBeNil)
					afterInfo, err := os.Stat(nestedCopy)
					test.That(t, err, test.ShouldBeNil)
					// mode follows the source with or without preserve (umask applies without)
					test.That(t, afterInfo.Mode(), test.ShouldEqual, newMode)
					if preserve {
						test.That(t, afterInfo.ModTime().UTC().String(), test.ShouldEqual, modTime.String())
					} else {
						test.That(t, afterInfo.ModTime().UTC().String(), test.ShouldNotEqual, modTime.String())
					}
				})
			}
		})
	})

	t.Run("to", func(t *testing.T) {
		t.Run("single file", func(t *testing.T) {
			tempDir := t.TempDir()

			args := []string{tfs.SingleFileNested, fmt.Sprintf("machine:%s", tempDir)}
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)

			rd, err := os.ReadFile(filepath.Join(tempDir, filepath.Base(tfs.SingleFileNested)))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, rd, test.ShouldResemble, tfs.SingleFileNestedData)
		})

		t.Run("single file relative", func(t *testing.T) {
			homeDir, err := os.UserHomeDir()
			test.That(t, err, test.ShouldBeNil)
			randomName := uuid.NewString()
			randomPath := filepath.Join(homeDir, randomName)
			defer os.Remove(randomPath)
			args := []string{tfs.SingleFileNested, fmt.Sprintf("machine:%s", randomName)}
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)

			rd, err := os.ReadFile(randomPath)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, rd, test.ShouldResemble, tfs.SingleFileNestedData)
		})

		t.Run("single directory", func(t *testing.T) {
			tempDir := t.TempDir()

			args := []string{tfs.Root, fmt.Sprintf("machine:%s", tempDir)}

			t.Log("without recursion set")
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			err := viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger)
			test.That(t, errors.Is(err, errDirectoryCopyRequestNoRecursion), test.ShouldBeTrue)
			_, err = os.ReadFile(filepath.Join(tempDir, filepath.Base(tfs.SingleFileNested)))
			test.That(t, errors.Is(err, fs.ErrNotExist), test.ShouldBeTrue)

			t.Log("with recursion set")
			partFlagsCopy := make(map[string]any, len(partFlags))
			maps.Copy(partFlagsCopy, partFlags)
			partFlagsCopy["recursive"] = true
			cCtx, viamClient, _, _ = setupWithRunningPart(
				t, asc, nil, nil, partFlagsCopy, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)
			test.That(t, shelltestutils.DirectoryContentsEqual(tfs.Root, filepath.Join(tempDir, filepath.Base(tfs.Root))), test.ShouldBeNil)
		})

		t.Run("multiple files", func(t *testing.T) {
			tempDir := t.TempDir()

			args := []string{
				tfs.SingleFileNested,
				tfs.InnerDir,
				fmt.Sprintf("machine:%s", tempDir),
			}
			partFlagsCopy := make(map[string]any, len(partFlags))
			maps.Copy(partFlagsCopy, partFlags)
			partFlagsCopy["recursive"] = true
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlagsCopy, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
				test.ShouldBeNil)

			rd, err := os.ReadFile(filepath.Join(tempDir, filepath.Base(tfs.SingleFileNested)))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, rd, test.ShouldResemble, tfs.SingleFileNestedData)

			test.That(t, shelltestutils.DirectoryContentsEqual(tfs.InnerDir, filepath.Join(tempDir, filepath.Base(tfs.InnerDir))), test.ShouldBeNil)
		})

		t.Run("preserve permissions on a nested file", func(t *testing.T) {
			tfs := shelltestutils.SetupTestFileSystem(t)

			beforeInfo, err := os.Stat(tfs.SingleFileNested)
			test.That(t, err, test.ShouldBeNil)
			t.Log("start with mode", beforeInfo.Mode())
			newMode := os.FileMode(0o444)
			test.That(t, beforeInfo.Mode(), test.ShouldNotEqual, newMode)
			test.That(t, os.Chmod(tfs.SingleFileNested, newMode), test.ShouldBeNil)
			modTime := time.Date(1988, 1, 2, 3, 0, 0, 0, time.UTC)
			test.That(t, os.Chtimes(tfs.SingleFileNested, time.Time{}, modTime), test.ShouldBeNil)
			relNestedPath := strings.TrimPrefix(tfs.SingleFileNested, tfs.Root)

			for _, preserve := range []bool{false, true} {
				t.Run(fmt.Sprintf("preserve=%t", preserve), func(t *testing.T) {
					tempDir := t.TempDir()

					args := []string{tfs.Root, fmt.Sprintf("machine:%s", tempDir)}

					partFlagsCopy := make(map[string]any, len(partFlags))
					maps.Copy(partFlagsCopy, partFlags)
					partFlagsCopy["recursive"] = true
					partFlagsCopy["preserve"] = preserve
					cCtx, viamClient, _, _ := setupWithRunningPart(
						t, asc, nil, nil, partFlagsCopy, "token", partFqdn, args...,
					)
					test.That(t,
						viamClient.machinesPartCopyFilesAction(context.Background(), cCtx, parseStructFromCtx[machinesPartCopyFilesArgs](cCtx), logger),
						test.ShouldBeNil)
					test.That(t, shelltestutils.DirectoryContentsEqual(tfs.Root, filepath.Join(tempDir, filepath.Base(tfs.Root))), test.ShouldBeNil)

					nestedCopy := filepath.Join(tempDir, filepath.Base(tfs.Root), relNestedPath)
					test.That(t, shelltestutils.DirectoryContentsEqual(tfs.Root, filepath.Join(tempDir, filepath.Base(tfs.Root))), test.ShouldBeNil)
					afterInfo, err := os.Stat(nestedCopy)
					test.That(t, err, test.ShouldBeNil)
					// mode follows the source with or without preserve (umask applies without)
					test.That(t, afterInfo.Mode(), test.ShouldEqual, newMode)
					if preserve {
						test.That(t, afterInfo.ModTime().UTC().String(), test.ShouldEqual, modTime.String())
					} else {
						test.That(t, afterInfo.ModTime().UTC().String(), test.ShouldNotEqual, modTime.String())
					}
				})
			}
		})
	})
}

func TestShellGetFTDC(t *testing.T) {
	logger := logging.NewTestLogger(t)

	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		orgs := []*apppb.Organization{{Name: "jedi", Id: uuid.NewString(), PublicNamespace: "anakin"}, {Name: "mandalorians"}}
		return &apppb.ListOrganizationsResponse{Organizations: orgs}, nil
	}
	listLocationsFunc := func(ctx context.Context, in *apppb.ListLocationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListLocationsResponse, error) {
		locs := []*apppb.Location{{Name: "naboo"}}
		return &apppb.ListLocationsResponse{Locations: locs}, nil
	}
	listRobotsFunc := func(ctx context.Context, in *apppb.ListRobotsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListRobotsResponse, error) {
		robots := []*apppb.Robot{{Name: "r2d2"}}
		return &apppb.ListRobotsResponse{Robots: robots}, nil
	}

	partFqdn := uuid.NewString()
	partID := uuid.NewString()
	getRobotPartsFunc := func(ctx context.Context, in *apppb.GetRobotPartsRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartsResponse, error) {
		parts := []*apppb.RobotPart{{Name: "main", Fqdn: partFqdn, Id: partID}}
		return &apppb.GetRobotPartsResponse{Parts: parts}, nil
	}

	asc := &inject.AppServiceClient{
		ListOrganizationsFunc: listOrganizationsFunc,
		ListLocationsFunc:     listLocationsFunc,
		ListRobotsFunc:        listRobotsFunc,
		GetRobotPartsFunc:     getRobotPartsFunc,
	}

	partFlags := map[string]any{
		"organization": "jedi",
		"location":     "naboo",
		"robot":        "r2d2",
		"part":         "main",
	}

	t.Run("too many arguments", func(t *testing.T) {
		args := []string{"foo", "bar"}
		cCtx, viamClient, _, _ := setup(asc, nil, nil, partFlags, "token", args...)
		test.That(t,
			viamClient.machinesPartGetFTDCAction(context.Background(), cCtx, parseStructFromCtx[machinesPartGetFTDCArgs](cCtx), true, logger),
			test.ShouldBeError, wrongNumArgsError{2, 0, 1})
	})

	tfs := shelltestutils.SetupTestFileSystem(t)

	t.Run("ftdc data does not exist", func(t *testing.T) {
		tempDir := t.TempDir()

		originalFTDCPath := ftdcPath
		ftdcPath = filepath.Join(tfs.Root, "FAKEDIR")
		t.Cleanup(func() {
			ftdcPath = originalFTDCPath
		})

		args := []string{tempDir}
		cCtx, viamClient, _, _ := setupWithRunningPart(
			t, asc, nil, nil, partFlags, "token", partFqdn, args...,
		)
		test.That(t,
			viamClient.machinesPartGetFTDCAction(context.Background(), cCtx, parseStructFromCtx[machinesPartGetFTDCArgs](cCtx), true, logger),
			test.ShouldNotBeNil)

		entries, err := os.ReadDir(tempDir)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, entries, test.ShouldHaveLength, 0)
	})

	t.Run("ftdc data exists", func(t *testing.T) {
		tmpPartFtdcPath := filepath.Join(tfs.Root, partID)
		err := os.Mkdir(tmpPartFtdcPath, 0o750)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() {
			err = os.RemoveAll(tmpPartFtdcPath)
			test.That(t, err, test.ShouldBeNil)
		})
		err = os.WriteFile(filepath.Join(tfs.Root, partID, "foo"), nil, 0o640)
		test.That(t, err, test.ShouldBeNil)
		originalFTDCPath := ftdcPath
		ftdcPath = tfs.Root
		t.Cleanup(func() {
			ftdcPath = originalFTDCPath
		})

		testDownload := func(t *testing.T, targetPath string) {
			args := []string{}
			if targetPath != "" {
				args = append(args, targetPath)
			} else {
				targetPath = "."
			}
			cCtx, viamClient, _, _ := setupWithRunningPart(
				t, asc, nil, nil, partFlags, "token", partFqdn, args...,
			)
			test.That(t,
				viamClient.machinesPartGetFTDCAction(context.Background(), cCtx, parseStructFromCtx[machinesPartGetFTDCArgs](cCtx), true, logger),
				test.ShouldBeNil)

			entries, err := os.ReadDir(filepath.Join(targetPath, partID))
			test.That(t, err, test.ShouldBeNil)
			test.That(t, entries, test.ShouldHaveLength, 1)
			ftdcFile := entries[0]
			test.That(t, ftdcFile.Name(), test.ShouldEqual, "foo")
			test.That(t, ftdcFile.IsDir(), test.ShouldBeFalse)
		}

		t.Run("download to cwd", func(t *testing.T) {
			t.Chdir(t.TempDir())

			testDownload(t, "")
		})
		t.Run("download to specified path", func(t *testing.T) {
			testDownload(t, t.TempDir())
		})
	})

	// The CLI cannot know where the machine keeps VIAM_HOME, so by default it asks the
	// machine to resolve it. Leaving ftdcPath at its real default and pointing this
	// process's VIAM_HOME at a directory outside any user's home stands in for an agent
	// install, where the two diverge.
	t.Run("ftdc data lives outside the home directory", func(t *testing.T) {
		// Use a short temp dir (not t.TempDir, whose Windows path is long) because
		// redirecting ViamDotDir also relocates the module socket dir on Windows, and the
		// unix socket path has a 103-char OS limit (see module.CreateSocketAddress).
		//nolint: usetesting
		viamHome, err := os.MkdirTemp("", "vds")
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { goutils.UncheckedError(os.RemoveAll(viamHome)) })

		partFtdcPath := filepath.Join(viamHome, ftdcRelativePath, partID)
		test.That(t, os.MkdirAll(partFtdcPath, 0o750), test.ShouldBeNil)
		test.That(t, os.WriteFile(filepath.Join(partFtdcPath, "foo"), nil, 0o640), test.ShouldBeNil)

		origViamDotDir := utils.ViamDotDir
		utils.ViamDotDir = viamHome
		t.Cleanup(func() { utils.ViamDotDir = origViamDotDir })

		targetPath := t.TempDir()
		cCtx, viamClient, _, _ := setupWithRunningPart(
			t, asc, nil, nil, partFlags, "token", partFqdn, targetPath,
		)
		test.That(t,
			viamClient.machinesPartGetFTDCAction(context.Background(), cCtx, parseStructFromCtx[machinesPartGetFTDCArgs](cCtx), true, logger),
			test.ShouldBeNil)

		entries, err := os.ReadDir(filepath.Join(targetPath, partID))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, entries, test.ShouldHaveLength, 1)
		test.That(t, entries[0].Name(), test.ShouldEqual, "foo")
	})
}

func TestLegacyViamHomePath(t *testing.T) {
	// paths rooted at the prefix get a legacy candidate for machines whose
	// viam-server is too old to expand it
	legacy, ok := legacyViamHomePath("$VIAM_HOME/diagnostics.data/abc123")
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, legacy, test.ShouldEqual, "~/.viam/diagnostics.data/abc123")

	// an explicit --viam-home-dir, or a path a test has redirected, has no legacy form
	_, ok = legacyViamHomePath("/opt/viam/trace/abc123")
	test.That(t, ok, test.ShouldBeFalse)
}

func TestMachineViamHome(t *testing.T) {
	logger := logging.NewTestLogger(t)
	partFqdn := uuid.NewString()
	asc := &inject.AppServiceClient{}

	t.Run("machine reports its VIAM_HOME", func(t *testing.T) {
		// the "machine" is in-process, so its shell service reports this process's ViamDotDir
		cCtx, vc, _, _ := setupWithRunningPart(t, asc, nil, nil, nil, "token", partFqdn)
		shellSvc, robotClient, err := vc.connectToShellServiceFqdn(context.Background(), partFqdn, false, logger)
		test.That(t, err, test.ShouldBeNil)
		defer func() {
			test.That(t, robotClient.Close(context.Background()), test.ShouldBeNil)
		}()
		test.That(t, vc.machineViamHome(context.Background(), cCtx, shellSvc),
			test.ShouldEqual, utils.ViamDotDir)
	})

	t.Run("--home override skips asking the machine", func(t *testing.T) {
		cCtx, vc, _, _ := setup(asc, nil, nil, map[string]any{moduleFlagHomeDir: "/home/pi"}, "token")
		// a nil shellSvc proves the override resolves without consulting the machine
		test.That(t, vc.machineViamHome(context.Background(), cCtx, nil),
			test.ShouldEqual, "/home/pi/.viam")
	})

	t.Run("unreachable machine falls back to the legacy home with a warning", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(asc, nil, nil, nil, "token")
		test.That(t, vc.machineViamHome(context.Background(), cCtx, nil),
			test.ShouldEqual, legacyViamHomeDir)
		test.That(t, strings.Join(errOut.messages, ""), test.ShouldContainSubstring, "did not report its VIAM_HOME")
	})
}

func TestPartShellServiceName(t *testing.T) {
	ctx := context.Background()
	partMD := cloud.Metadata{MachinePartID: "part-main"}
	remoteMD := cloud.Metadata{MachinePartID: "part-remote"}
	remoteShell := resource.Status{NodeStatus: resource.NodeStatus{Name: shell.Named("shell-remote")}, CloudMetadata: remoteMD}
	partShell := resource.Status{NodeStatus: resource.NodeStatus{Name: shell.Named("shell1")}, CloudMetadata: partMD}

	newRobot := func(md cloud.Metadata, mdErr error, statuses []resource.Status, statusErr error) *inject.Robot {
		r := &inject.Robot{}
		r.CloudMetadataFunc = func(context.Context) (cloud.Metadata, error) { return md, mdErr }
		r.MachineStatusFunc = func(context.Context) (robot.MachineStatus, error) {
			return robot.MachineStatus{Resources: statuses}, statusErr
		}
		// the resource list alone cannot tell a remote's shell from the part's own, so a
		// lookup that consults it would pick this lone remote shell
		r.ResourceNamesFunc = func() []resource.Name { return []resource.Name{shell.Named("shell-remote")} }
		return r
	}

	t.Run("matches the part ID", func(t *testing.T) {
		name, err := partShellServiceName(ctx, newRobot(partMD, nil, []resource.Status{remoteShell, partShell}, nil))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, name, test.ShouldResemble, shell.Named("shell1"))
	})

	t.Run("only a remote's shell service is no shell service", func(t *testing.T) {
		_, err := partShellServiceName(ctx, newRobot(partMD, nil, []resource.Status{remoteShell}, nil))
		test.That(t, errors.Is(err, errNoShellService), test.ShouldBeTrue)
	})

	t.Run("a part without cloud metadata is refused", func(t *testing.T) {
		noCloud := status.Error(codes.Unknown, "cloud metadata not available")
		_, err := partShellServiceName(ctx, newRobot(cloud.Metadata{}, noCloud, []resource.Status{remoteShell}, nil))
		test.That(t, errors.Is(err, errShellRequiresCloud), test.ShouldBeTrue)
	})

	t.Run("a part with an empty part ID is refused", func(t *testing.T) {
		_, err := partShellServiceName(ctx, newRobot(cloud.Metadata{}, nil, []resource.Status{remoteShell}, nil))
		test.That(t, errors.Is(err, errShellRequiresCloud), test.ShouldBeTrue)
	})

	t.Run("machine status failures propagate", func(t *testing.T) {
		for _, code := range []codes.Code{codes.Unimplemented, codes.Unavailable} {
			_, err := partShellServiceName(ctx, newRobot(partMD, nil, nil, status.Error(code, "gone")))
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, errors.Is(err, errShellRequiresCloud), test.ShouldBeFalse)
			test.That(t, errors.Is(err, errNoShellService), test.ShouldBeFalse)
			test.That(t, err.Error(), test.ShouldContainSubstring, "gone")
		}
	})
}

func TestConnectToShellServiceSelectsPartShell(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewTestLogger(t)
	asc := &inject.AppServiceClient{}

	shellCfg := func(name string) resource.Config {
		return resource.Config{Name: name, API: shell.API, Model: resource.DefaultServiceModel}
	}

	// startRemote runs a second machine part, with its own part ID and shell service, and
	// returns the address a main part connects to it at.
	startRemote := func(t *testing.T) string {
		t.Helper()
		remote, err := robotimpl.New(ctx, &robotconfig.Config{
			Cloud:    &robotconfig.Cloud{ID: "part-remote"},
			Services: []resource.Config{shellCfg("shell-remote")},
		}, nil, logging.NewInMemoryLogger(t))
		test.That(t, err, test.ShouldBeNil)
		options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		test.That(t, remote.StartWeb(ctx, options), test.ShouldBeNil)
		t.Cleanup(func() { test.That(t, remote.Close(ctx), test.ShouldBeNil) })
		return addr
	}

	// waitForRemoteShell blocks until the main part has imported the remote's shell service.
	waitForRemoteShell := func(t *testing.T, r robot.LocalRobot) {
		t.Helper()
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			var seen bool
			for _, name := range r.ResourceNames() {
				if name.API == shell.API && name.Name == "shell-remote" {
					seen = true
				}
			}
			test.That(tb, seen, test.ShouldBeTrue)
		})
	}

	t.Run("the part's own shell service wins over a remote's", func(t *testing.T) {
		partFqdn := uuid.NewString()
		_, vc, r, _, _ := setupWithRunningPartConfig(t, asc, nil, nil, nil, "token", partFqdn, &robotconfig.Config{
			Cloud:    &robotconfig.Cloud{ID: "part-main"},
			Services: []resource.Config{shellCfg("shell1")},
			Remotes:  []robotconfig.Remote{{Name: "r", Address: startRemote(t)}},
		})
		waitForRemoteShell(t, r)

		// the machine enumerates resources in map order, so a wrong pick is intermittent
		for range 10 {
			shellSvc, robotClient, err := vc.connectToShellServiceFqdn(ctx, partFqdn, false, logger)
			test.That(t, err, test.ShouldBeNil)
			test.That(t, shellSvc.Name().Name, test.ShouldEqual, "shell1")
			test.That(t, robotClient.Close(ctx), test.ShouldBeNil)
		}
	})

	t.Run("a remote's shell service does not stand in for the part's missing one", func(t *testing.T) {
		partFqdn := uuid.NewString()
		_, vc, r, _, _ := setupWithRunningPartConfig(t, asc, nil, nil, nil, "token", partFqdn, &robotconfig.Config{
			Cloud:   &robotconfig.Cloud{ID: "part-main"},
			Remotes: []robotconfig.Remote{{Name: "r", Address: startRemote(t)}},
		})
		waitForRemoteShell(t, r)

		_, _, err := vc.connectToShellServiceFqdn(ctx, partFqdn, false, logger)
		test.That(t, errors.Is(err, errNoShellService), test.ShouldBeTrue)
	})

	t.Run("a part without a cloud config is refused even when one shell service is visible", func(t *testing.T) {
		// without a part ID the lone shell service in the list cannot be told apart from the
		// part's own, and here it belongs to the remote
		partFqdn := uuid.NewString()
		_, vc, r, _, _ := setupWithRunningPartConfig(t, asc, nil, nil, nil, "token", partFqdn, &robotconfig.Config{
			Remotes: []robotconfig.Remote{{Name: "r", Address: startRemote(t)}},
		})
		waitForRemoteShell(t, r)

		_, _, err := vc.connectToShellServiceFqdn(ctx, partFqdn, false, logger)
		test.That(t, errors.Is(err, errShellRequiresCloud), test.ShouldBeTrue)
	})
}

func TestCreateOAuthAppAction(t *testing.T) {
	createOAuthAppFunc := func(ctx context.Context, in *apppb.CreateOAuthAppRequest,
		opts ...grpc.CallOption,
	) (*apppb.CreateOAuthAppResponse, error) {
		return &apppb.CreateOAuthAppResponse{ClientId: "client-id", ClientSecret: "client-secret"}, nil
	}
	asc := &inject.AppServiceClient{
		CreateOAuthAppFunc: createOAuthAppFunc,
	}
	t.Run("valid inputs", func(t *testing.T) {
		flags := make(map[string]any)
		flags[generalFlagOrgID] = "org-id"
		flags[oauthAppFlagClientName] = "client-name"
		flags[oauthAppFlagClientAuthentication] = "required"
		flags[oauthAppFlagURLValidation] = "allow_wildcards"
		flags[oauthAppFlagPKCE] = "not_required"
		flags[oauthAppFlagOriginURIs] = []string{"https://woof.com/login", "https://arf.com/"}
		flags[oauthAppFlagRedirectURIs] = []string{"https://woof.com/home", "https://arf.com/home"}
		flags[oauthAppFlagInviteRedirectURI] = "https://woof.com/home"
		flags[oauthAppFlagLogoutURI] = "https://woof.com/logout"
		flags[oauthAppFlagEnabledGrants] = []string{"implicit", "password"}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "token")
		test.That(t, ac.createOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[createOAuthAppArgs](cCtx)), test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, out.messages[0], test.ShouldContainSubstring,
			"Successfully created OAuth app client-name with client ID client-id and client secret client-secret")
	})

	t.Run("should error if pkce is not a valid enum value", func(t *testing.T) {
		flags := map[string]any{
			oauthAppFlagClientAuthentication: unspecified,
			oauthAppFlagPKCE:                 "not_one_of_the_allowed_values",
			generalFlagOrgID:                 "some-org-id",
		}
		cCtx, ac, out, _ := setup(asc, nil, nil, flags, "token")
		err := ac.updateOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[updateOAuthAppArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "pkce must be a valid PKCE")
		test.That(t, len(out.messages), test.ShouldEqual, 0)
	})

	t.Run("should error if url-validation is not a valid enum value", func(t *testing.T) {
		flags := map[string]any{
			oauthAppFlagClientAuthentication: unspecified, oauthAppFlagPKCE: unspecified,
			oauthAppFlagURLValidation: "not_one_of_the_allowed_values",
			generalFlagOrgID:          "some-org-id",
		}
		cCtx, ac, out, _ := setup(asc, nil, nil, flags, "token")
		err := ac.updateOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[updateOAuthAppArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "url-validation must be a valid UrlValidation")
		test.That(t, len(out.messages), test.ShouldEqual, 0)
	})
}

func TestReadOAuthApp(t *testing.T) {
	readOAuthAppFunc := func(ctx context.Context, in *apppb.ReadOAuthAppRequest, opts ...grpc.CallOption) (
		*apppb.ReadOAuthAppResponse, error,
	) {
		return &apppb.ReadOAuthAppResponse{
			ClientName:   "clientname",
			ClientSecret: "fakesecret",
			OauthConfig: &apppb.OAuthConfig{
				ClientAuthentication: apppb.ClientAuthentication_CLIENT_AUTHENTICATION_REQUIRED,
				Pkce:                 apppb.PKCE_PKCE_REQUIRED,
				UrlValidation:        apppb.URLValidation_URL_VALIDATION_ALLOW_WILDCARDS,
				InviteRedirectUri:    "https://my-invite-redirect-uri.com",
				LogoutUri:            "https://my-logout-uri.com",
				OriginUris:           []string{"https://my-origin-uri.com", "https://second-origin-uri.com"},
				RedirectUris:         []string{"https://my-redirect-uri.com"},
				EnabledGrants:        []apppb.EnabledGrant{apppb.EnabledGrant_ENABLED_GRANT_IMPLICIT, apppb.EnabledGrant_ENABLED_GRANT_PASSWORD},
			},
		}, nil
	}

	asc := &inject.AppServiceClient{
		ReadOAuthAppFunc: readOAuthAppFunc,
	}

	cCtx, ac, out, errOut := setup(asc, nil, nil, nil, "token")

	test.That(t, ac.readOAuthAppAction(context.Background(), cCtx, "test-org-id", "test-client-id"), test.ShouldBeNil)
	test.That(t, len(out.messages), test.ShouldEqual, 11)
	test.That(t, len(errOut.messages), test.ShouldEqual, 0)
	test.That(t, out.messages[0], test.ShouldContainSubstring, "OAuth config for client ID test-client-id")
	test.That(t, out.messages[2], test.ShouldContainSubstring, "Client Name: clientname")
	test.That(t, out.messages[3], test.ShouldContainSubstring, "Client Authentication: required")
	test.That(t, out.messages[4], test.ShouldContainSubstring, "PKCE (Proof Key for Code Exchange): required")
	test.That(t, out.messages[5], test.ShouldContainSubstring, "URL Validation Policy: allow_wildcards")
	test.That(t, out.messages[6], test.ShouldContainSubstring, "Logout URL: https://my-logout-uri.com")
	test.That(t, out.messages[7], test.ShouldContainSubstring, "Invite Redirect URL: https://my-invite-redirect-uri.com")
	test.That(t, out.messages[8], test.ShouldContainSubstring, "Redirect URLs: https://my-redirect-uri.com")
	test.That(t, out.messages[9], test.ShouldContainSubstring, "Origin URLs: https://my-origin-uri.com, https://second-origin-uri.com")
	test.That(t, out.messages[10], test.ShouldContainSubstring, "Enabled Grants: implicit, password")
}

func TestUpdateOAuthAppAction(t *testing.T) {
	updateOAuthAppFunc := func(ctx context.Context, in *apppb.UpdateOAuthAppRequest,
		opts ...grpc.CallOption,
	) (*apppb.UpdateOAuthAppResponse, error) {
		return &apppb.UpdateOAuthAppResponse{}, nil
	}
	asc := &inject.AppServiceClient{
		UpdateOAuthAppFunc: updateOAuthAppFunc,
	}

	t.Run("valid inputs", func(t *testing.T) {
		flags := make(map[string]any)
		flags[generalFlagOrgID] = "org-id"
		flags[oauthAppFlagClientID] = "client-id"
		flags[oauthAppFlagClientName] = "client-name"
		flags[oauthAppFlagClientAuthentication] = "required"
		flags[oauthAppFlagURLValidation] = "allow_wildcards"
		flags[oauthAppFlagPKCE] = "not_required"
		flags[oauthAppFlagOriginURIs] = []string{"https://woof.com/login", "https://arf.com/"}
		flags[oauthAppFlagRedirectURIs] = []string{"https://woof.com/home", "https://arf.com/home"}
		flags[oauthAppFlagInviteRedirectURI] = "https://woof.com/home"
		flags[oauthAppFlagLogoutURI] = "https://woof.com/logout"
		flags[oauthAppFlagEnabledGrants] = []string{"implicit", "password"}
		cCtx, ac, out, errOut := setup(asc, nil, nil, flags, "token")
		test.That(t, ac.updateOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[updateOAuthAppArgs](cCtx)), test.ShouldBeNil)
		test.That(t, len(errOut.messages), test.ShouldEqual, 0)
		test.That(t, out.messages[0], test.ShouldContainSubstring, "Successfully updated OAuth app")
	})

	t.Run("should error if client-authentication is not a valid enum value", func(t *testing.T) {
		flags := make(map[string]any)
		flags[generalFlagOrgID] = "org-id"
		flags[oauthAppFlagClientID] = "client-id"
		flags[oauthAppFlagClientAuthentication] = "not_one_of_the_allowed_values"
		cCtx, ac, out, _ := setup(asc, nil, nil, flags, "token")
		err := ac.updateOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[updateOAuthAppArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "client-authentication must be a valid ClientAuthentication")
		test.That(t, len(out.messages), test.ShouldEqual, 0)
	})

	t.Run("should error if pkce is not a valid enum value", func(t *testing.T) {
		flags := map[string]any{
			oauthAppFlagClientAuthentication: unspecified,
			oauthAppFlagPKCE:                 "not_one_of_the_allowed_values",
			generalFlagOrgID:                 "some-org-id",
		}
		cCtx, ac, out, _ := setup(asc, nil, nil, flags, "token")
		err := ac.updateOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[updateOAuthAppArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "pkce must be a valid PKCE")
		test.That(t, len(out.messages), test.ShouldEqual, 0)
	})

	t.Run("should error if url-validation is not a valid enum value", func(t *testing.T) {
		flags := map[string]any{
			oauthAppFlagClientAuthentication: unspecified, oauthAppFlagPKCE: unspecified,
			oauthAppFlagURLValidation: "not_one_of_the_allowed_values",
			generalFlagOrgID:          "some_org_id",
		}
		cCtx, ac, out, _ := setup(asc, nil, nil, flags, "token")
		err := ac.updateOAuthAppAction(context.Background(), cCtx, parseStructFromCtx[updateOAuthAppArgs](cCtx))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "url-validation must be a valid UrlValidation")
		test.That(t, len(out.messages), test.ShouldEqual, 0)
	})
}

func TestTunnelE2ECLI(t *testing.T) {
	t.Parallel()
	// `TestTunnelE2ECLI` attempts to send "Hello, World!" across a tunnel created by the
	// CLI. It is mostly identical to `TestTunnelE2E` in web/server/entrypoint_test.go.
	// The tunnel is:
	//
	// test-process <-> source-listener <-> machine <-> dest-listener
	//
	// Ports are reserved dynamically.

	tunnelMsg := "Hello, World!"

	destPort, destListener, err := goutils.ReserveRandomPort()
	test.That(t, err, test.ShouldBeNil)
	destListenerAddr := net.JoinHostPort("localhost", strconv.Itoa(destPort))
	defer func() {
		test.That(t, destListener.Close(), test.ShouldBeNil)
	}()

	// Bind the source listener here and hand it to serveTunnel (which closes it once ctx is
	// done). Reserving a port with TryReserveRandomPort and letting the tunnel bind it later
	// leaves a window for another server to claim the port; the test would then silently
	// talk to that server instead of the tunnel (RSDK-14479).
	sourcePort, sourceListener, err := goutils.ReserveRandomPort()
	test.That(t, err, test.ShouldBeNil)
	sourceListenerAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(sourcePort))

	logger := logging.NewTestLogger(t)
	ctx, ctxCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()

		logger.Infof("Listening on %s for tunnel message", destListenerAddr)
		conn, err := destListener.Accept()
		test.That(t, err, test.ShouldBeNil)
		defer func() {
			test.That(t, conn.Close(), test.ShouldBeNil)
		}()

		bytes := make([]byte, 1024)
		n, err := conn.Read(bytes)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, n, test.ShouldEqual, len(tunnelMsg))
		test.That(t, string(bytes), test.ShouldContainSubstring, tunnelMsg)
		logger.Info("Received expected tunnel message at", destListenerAddr)

		// Write the same message back.
		n, err = conn.Write([]byte(tunnelMsg))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, n, test.ShouldEqual, len(tunnelMsg))
	}()

	// Use robottestutils helpers to avoid the TOCTOU port-bind race (RSDK-13776).
	cfg := &robotconfig.Config{
		Network: robotconfig.NetworkConfig{
			NetworkConfigData: robotconfig.NetworkConfigData{
				TrafficTunnelEndpoints: []robotconfig.TrafficTunnelEndpoint{
					{
						Port: destPort, // allow tunneling to destination port
					},
				},
			},
		},
	}
	// Connect over direct gRPC with no TLS. Skipping the WebRTC signaling/ICE
	// handshake avoids its long worst-case retry tail on slow CI runners
	// (RSDK-14333). WithInsecure is required because the test server has no TLS
	// certs; without it the TLS downgrade probe races the server startup and the
	// client falls back to a TLS dial that hangs against the plaintext listener.
	rc, stopServer := serverutils.TryStartServerAndConnect(t, ctx, cfg, logger, nil,
		client.WithDialOptions(rpc.WithForceDirectGRPC(), rpc.WithInsecure()),
	)
	t.Cleanup(func() {
		test.That(t, rc.Close(ctx), test.ShouldBeNil)
		// stopServer will be called toward the end of the test so we can wait on the
		// background tunnel workers correctly.
	})

	// Start CLI tunneler.
	//nolint:dogsled
	cCtx, _, _, _ := setup(nil, nil, nil, nil, "token")

	wg.Add(1)
	go func() {
		defer wg.Done()
		test.That(t, serveTunnel(ctx, cCtx, rc, sourceListener, destPort), test.ShouldBeNil)
	}()

	// Write `tunnelMsg` to CLI tunneler over TCP from this test process. The listener is
	// already bound, so no dial retry is needed.
	//nolint: noctx
	conn, err := net.Dial("tcp", sourceListenerAddr)
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		test.That(t, conn.Close(), test.ShouldBeNil)
	}()
	n, err := conn.Write([]byte(tunnelMsg))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, len(tunnelMsg))

	// Expect `tunnelMsg` to be written back.
	bytes := make([]byte, 1024)
	n, err = conn.Read(bytes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, len(tunnelMsg))
	test.That(t, string(bytes), test.ShouldContainSubstring, tunnelMsg)

	// Cancel test's context once message has made it all the way across and has been echoed
	// back. This stops the RunServer goroutine and the tunnel itself.
	ctxCancel()
	test.That(t, stopServer(), test.ShouldBeNil)

	wg.Wait()
}

func TestTunnelTrafficLocalPortInUse(t *testing.T) {
	t.Parallel()
	// A local port that something else already owns must surface as an error instead of
	// leaving the caller tunneling traffic into whatever is listening there (RSDK-14479).
	//
	// Listen on "localhost" explicitly so the address matches what tunnelTraffic binds
	// (net.Listen("tcp", "localhost:PORT")). Using ReserveRandomPort (which binds to
	// 0.0.0.0) does not conflict on dual-stack macOS/Windows where localhost resolves
	// to the IPv6 loopback.
	//nolint:noctx
	li, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		test.That(t, li.Close(), test.ShouldBeNil)
	}()
	port := li.Addr().(*net.TCPAddr).Port

	//nolint:dogsled
	cCtx, _, _, _ := setup(nil, nil, nil, nil, "token")
	err = tunnelTraffic(context.Background(), cCtx, nil, port, port)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "failed to create listener")
}

// fakeTunnelLister is a tunnelLister test double. Before `reloadAfter` ListTunnels
// calls it reports no configured ports (simulating a machine that has not yet picked
// up a config change); after that it reports `ports`. If `err` is set, every call
// fails with it.
type fakeTunnelLister struct {
	calls       int
	reloadAfter int
	ports       []int
	err         error
}

func (f *fakeTunnelLister) ListTunnels(ctx context.Context) ([]robotconfig.TrafficTunnelEndpoint, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.calls <= f.reloadAfter {
		return nil, nil
	}
	var out []robotconfig.TrafficTunnelEndpoint
	for _, p := range f.ports {
		out = append(out, robotconfig.TrafficTunnelEndpoint{Port: p})
	}
	return out, nil
}

func (f *fakeTunnelLister) Connect(ctx context.Context) error {
	// This is a no-op
	return nil
}

func TestEnsureTunnelPortAllowed(t *testing.T) {
	const (
		partID       = "part-id"
		partName     = "part-name"
		existingPort = 9999
		destPort     = 2222
	)

	// robotConfig builds a part config with the given tunnel endpoint ports already set.
	robotConfig := func(ports ...int) *structpb.Struct {
		endpoints := make([]any, 0, len(ports))
		for _, p := range ports {
			endpoints = append(endpoints, map[string]any{"port": float64(p)})
		}
		s, err := structpb.NewStruct(map[string]any{
			"network": map[string]any{
				"traffic_tunnel_endpoints": endpoints,
			},
		})
		test.That(t, err, test.ShouldBeNil)
		return s
	}

	// tunnelArgs targets destPort by part ID. An erroring ListOrganizations forces
	// robotPart to fall back to a direct GetRobotPart lookup by ID.
	tunnelArgs := robotsPartTunnelArgs{Part: partID, DestinationPort: destPort}
	listOrganizationsFunc := func(ctx context.Context, in *apppb.ListOrganizationsRequest,
		opts ...grpc.CallOption,
	) (*apppb.ListOrganizationsResponse, error) {
		return nil, errors.New("not used in this test")
	}
	getRobotPartFunc := func(ctx context.Context, in *apppb.GetRobotPartRequest,
		opts ...grpc.CallOption,
	) (*apppb.GetRobotPartResponse, error) {
		return &apppb.GetRobotPartResponse{
			Part: &apppb.RobotPart{Id: partID, Name: partName, RobotConfig: robotConfig(existingPort)},
		}, nil
	}

	t.Run("port already allowed is a no-op", func(t *testing.T) {
		var updateCalled bool
		asc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			UpdateRobotPartFunc: func(ctx context.Context, in *apppb.UpdateRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.UpdateRobotPartResponse, error) {
				updateCalled = true
				return &apppb.UpdateRobotPartResponse{}, nil
			},
		}
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		lister := &fakeTunnelLister{ports: []int{destPort}}

		err := ac.ensureTunnelPortAllowed(context.Background(), cCtx, lister, tunnelArgs)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, updateCalled, test.ShouldBeFalse)
	})

	t.Run("ListTunnels error proceeds without editing config", func(t *testing.T) {
		var updateCalled bool
		asc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			UpdateRobotPartFunc: func(ctx context.Context, in *apppb.UpdateRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.UpdateRobotPartResponse, error) {
				updateCalled = true
				return &apppb.UpdateRobotPartResponse{}, nil
			},
		}
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		lister := &fakeTunnelLister{err: errors.New("unimplemented")}

		err := ac.ensureTunnelPortAllowed(context.Background(), cCtx, lister, tunnelArgs)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, updateCalled, test.ShouldBeFalse)
	})

	t.Run("auto-adds missing port and waits for reload", func(t *testing.T) {
		var capturedReq *apppb.UpdateRobotPartRequest
		asc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			UpdateRobotPartFunc: func(ctx context.Context, in *apppb.UpdateRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.UpdateRobotPartResponse, error) {
				capturedReq = in
				return &apppb.UpdateRobotPartResponse{}, nil
			},
		}
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		// Not allowed on the initial check; allowed once the machine "reloads".
		lister := &fakeTunnelLister{reloadAfter: 1, ports: []int{existingPort, destPort}}

		err := ac.ensureTunnelPortAllowed(context.Background(), cCtx, lister, tunnelArgs)
		test.That(t, err, test.ShouldBeNil)

		// The update should preserve the existing port and append the new one.
		test.That(t, capturedReq, test.ShouldNotBeNil)
		test.That(t, capturedReq.Id, test.ShouldEqual, partID)
		test.That(t, capturedReq.Name, test.ShouldEqual, partName)
		network, ok := capturedReq.RobotConfig.AsMap()["network"].(map[string]any)
		test.That(t, ok, test.ShouldBeTrue)
		endpoints, ok := network["traffic_tunnel_endpoints"].([]any)
		test.That(t, ok, test.ShouldBeTrue)
		var ports []int
		for _, e := range endpoints {
			ports = append(ports, int(e.(map[string]any)["port"].(float64)))
		}
		test.That(t, ports, test.ShouldContain, existingPort)
		test.That(t, ports, test.ShouldContain, destPort)
	})

	t.Run("permission denied surfaces a friendly error", func(t *testing.T) {
		asc := &inject.AppServiceClient{
			ListOrganizationsFunc: listOrganizationsFunc,
			GetRobotPartFunc:      getRobotPartFunc,
			UpdateRobotPartFunc: func(ctx context.Context, in *apppb.UpdateRobotPartRequest,
				opts ...grpc.CallOption,
			) (*apppb.UpdateRobotPartResponse, error) {
				return nil, status.Error(codes.PermissionDenied, "nope")
			},
		}
		cCtx, ac, _, _ := setup(asc, nil, nil, nil, "token")
		lister := &fakeTunnelLister{} // never reports the port

		err := ac.ensureTunnelPortAllowed(context.Background(), cCtx, lister, tunnelArgs)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "permission")
		test.That(t, err.Error(), test.ShouldContainSubstring, "not allowed")
	})
}

func TestAPIToGRPCServiceName(t *testing.T) {
	tests := []struct {
		name     string
		api      resource.API
		expected string
	}{
		{
			name:     "simple component camera",
			api:      resource.APINamespaceRDK.WithComponentType("camera"),
			expected: "viam.component.camera.v1.CameraService",
		},
		{
			name:     "simple component arm",
			api:      resource.APINamespaceRDK.WithComponentType("arm"),
			expected: "viam.component.arm.v1.ArmService",
		},
		{
			name:     "compound component movement_sensor",
			api:      resource.APINamespaceRDK.WithComponentType("movement_sensor"),
			expected: "viam.component.movementsensor.v1.MovementSensorService",
		},
		{
			name:     "compound component input_controller",
			api:      resource.APINamespaceRDK.WithComponentType("input_controller"),
			expected: "viam.component.inputcontroller.v1.InputControllerService",
		},
		{
			name:     "simple service vision",
			api:      resource.APINamespaceRDK.WithServiceType("vision"),
			expected: "viam.service.vision.v1.VisionService",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := apiToGRPCServiceName(tt.api)
			test.That(t, result, test.ShouldEqual, tt.expected)
		})
	}
}

func TestIsShortMethodName(t *testing.T) {
	tests := []struct {
		method   string
		expected bool
	}{
		{"DoCommand", true},
		{"GetPosition", true},
		{"viam.component.camera.v1.CameraService.DoCommand", false},
		{"CameraService.DoCommand", false},
		{"CameraService/DoCommand", false},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			result := isShortMethodName(tt.method)
			test.That(t, result, test.ShouldEqual, tt.expected)
		})
	}
}

func TestMergeComponentNameIntoData(t *testing.T) {
	tests := []struct {
		name          string
		data          string
		componentName string
		expected      string
		shouldErr     bool
	}{
		{
			name:          "empty data",
			data:          "",
			componentName: "my-camera",
			expected:      `{"name":"my-camera"}`,
			shouldErr:     false,
		},
		{
			name:          "existing data without name",
			data:          `{"foo":"bar"}`,
			componentName: "my-camera",
			expected:      `{"foo":"bar","name":"my-camera"}`,
			shouldErr:     false,
		},
		{
			name:          "existing data with name should not override",
			data:          `{"name":"existing","foo":"bar"}`,
			componentName: "my-camera",
			expected:      `{"foo":"bar","name":"existing"}`,
			shouldErr:     false,
		},
		{
			name:          "invalid json should error",
			data:          `{invalid`,
			componentName: "my-camera",
			expected:      "",
			shouldErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := mergeComponentNameIntoData(tt.data, tt.componentName)
			if tt.shouldErr {
				test.That(t, err, test.ShouldNotBeNil)
			} else {
				test.That(t, err, test.ShouldBeNil)
				// Parse both JSONs and compare as maps since key order may vary
				var expectedMap, resultMap map[string]interface{}
				test.That(t, json.Unmarshal([]byte(tt.expected), &expectedMap), test.ShouldBeNil)
				test.That(t, json.Unmarshal([]byte(result), &resultMap), test.ShouldBeNil)
				test.That(t, resultMap, test.ShouldResemble, expectedMap)
			}
		})
	}
}

func TestCLIUpdateAction(t *testing.T) {
	// Save original version to restore later
	originalVersion := robotconfig.Version
	defer func() {
		robotconfig.Version = originalVersion
	}()

	// Set up a mock latest version
	mockLatestVersion := "0.104.0"
	originalGetLatestReleaseVersion := getLatestReleaseVersionFunc
	getLatestReleaseVersionFunc = func() (string, error) {
		return mockLatestVersion, nil
	}
	defer func() {
		getLatestReleaseVersionFunc = originalGetLatestReleaseVersion
	}()

	testLatestVersion, err := latestVersion()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, testLatestVersion.Original(), test.ShouldEqual, mockLatestVersion)

	// Set local version to 0.100.0 (older than mockLatestVersion 0.104.0)
	robotconfig.Version = "0.100.0"
	testLocalVersion, err := localVersion()
	test.That(t, err, test.ShouldBeNil)
	test.That(t, testLocalVersion.Original(), test.ShouldEqual, "0.100.0")

	// Test that binaryURL returns a valid URL with correct OS/arch and .exe for Windows
	actualURL := binaryURL()
	test.That(t, actualURL, test.ShouldContainSubstring, "https://storage.googleapis.com/packages.viam.com/apps/viam-cli/viam-cli-stable-")
	test.That(t, actualURL, test.ShouldContainSubstring, runtime.GOOS)
	test.That(t, actualURL, test.ShouldContainSubstring, runtime.GOARCH)
	if runtime.GOOS == osWindows {
		test.That(t, strings.HasSuffix(actualURL, ".exe"), test.ShouldBeTrue)
	} else {
		test.That(t, actualURL, test.ShouldNotContainSubstring, ".exe")
	}

	// Test that downloadBinaryIntoDir succeeds
	// Create a test HTTP server that serves a mock binary
	newBinaryContent := []byte("new-binary-content")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(newBinaryContent)
	}))
	defer server.Close()

	// Create temp directory for download
	tempDir := t.TempDir()

	filename := "/viam-cli-stable"
	if runtime.GOOS == osWindows {
		filename += ".exe"
	}
	downloadURL := server.URL + filename
	downloadedPath, err := downloadBinaryIntoDir(downloadURL, tempDir)
	test.That(t, err, test.ShouldBeNil)

	// downloadBinaryIntoDir creates a file with a fixed name pattern, not the URL filename
	expectedFileName := "viam-cli-update"
	if runtime.GOOS == osWindows {
		expectedFileName += ".exe"
	}
	expectedFileName += ".new"
	expectedPath := filepath.Join(tempDir, expectedFileName)
	test.That(t, downloadedPath, test.ShouldEqual, expectedPath)

	// Verify file was created and has correct content
	downloadedContent, err := os.ReadFile(downloadedPath)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, downloadedContent, test.ShouldResemble, newBinaryContent)

	// Test that replaceBinary works (create two temp binaries and see if replaced)
	oldBinaryPath := filepath.Join(tempDir, "old-binary")
	newBinaryPath := downloadedPath // Use the downloaded file as the "new" binary

	// Create old binary file
	err = os.WriteFile(oldBinaryPath, []byte("old-binary-content"), 0o755)
	test.That(t, err, test.ShouldBeNil)

	// Replace old binary with new binary
	err = replaceBinary(oldBinaryPath, newBinaryPath)
	test.That(t, err, test.ShouldBeNil)

	// Verify that old binary location now contains the new binary content
	// (os.Rename moves the new binary to the old location, so newBinaryPath no longer exists)
	oldBinary, err := os.ReadFile(oldBinaryPath)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, oldBinary, test.ShouldResemble, newBinaryContent)
	// Verify that newBinaryPath no longer exists (it was moved to oldBinaryPath)
	_, err = os.ReadFile(newBinaryPath)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, os.IsNotExist(err), test.ShouldBeTrue)
}

func TestIsRunningAptBinary(t *testing.T) {
	originalDpkgQueryOwner := dpkgQueryOwnerFunc
	defer func() {
		dpkgQueryOwnerFunc = originalDpkgQueryOwner
	}()

	if runtime.GOOS != "linux" {
		// dpkg query must never run off linux
		dpkgQueryOwnerFunc = func(string) (string, error) {
			panic("dpkg query must not run off linux")
		}
		isApt, err := isRunningAptBinary()
		test.That(t, err, test.ShouldBeNil)
		test.That(t, isApt, test.ShouldBeFalse)
		return
	}

	// real ExitError, like dpkg returns for an unowned path
	//nolint: noctx
	exitErr := exec.Command("sh", "-c", "exit 1").Run()
	var asExitErr *exec.ExitError
	test.That(t, errors.As(exitErr, &asExitErr), test.ShouldBeTrue)

	for _, tc := range []struct {
		name      string
		out       string
		err       error
		wantIsApt bool
		wantErr   bool
	}{
		{name: "owned by viam-cli", out: "viam-cli: /usr/bin/viam\n", wantIsApt: true},
		{name: "owned by another package", out: "coreutils: /usr/bin/viam\n"},
		{name: "dpkg not installed", err: exec.ErrNotFound},
		{name: "path not owned by any package", err: exitErr},
		{name: "unexpected dpkg failure", err: errors.New("boom"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dpkgQueryOwnerFunc = func(string) (string, error) {
				return tc.out, tc.err
			}
			isApt, err := isRunningAptBinary()
			if tc.wantErr {
				test.That(t, err, test.ShouldNotBeNil)
			} else {
				test.That(t, err, test.ShouldBeNil)
			}
			test.That(t, isApt, test.ShouldEqual, tc.wantIsApt)
		})
	}
}

func TestClassifyCopyError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		isFrom    bool
		retryable bool
		hint      string
	}{
		{name: "plain error", err: errors.New("boom"), retryable: true},
		{name: "no shell service", err: errNoShellService, hint: "does not have the shell service enabled"},
		{name: "shell requires cloud", err: errShellRequiresCloud, hint: "no cloud configuration"},
		{name: "wrapped shell requires cloud", err: fmt.Errorf("%w: dial failed", errShellRequiresCloud), hint: "no cloud configuration"},
		{name: "logged out", err: fmt.Errorf("refresh failed: %w", errLoggedOut)},
		{name: "permission denied writing", err: status.Error(codes.PermissionDenied, "nope"), hint: "couldn't write"},
		{name: "permission denied reading", err: status.Error(codes.PermissionDenied, "nope"), isFrom: true, hint: "couldn't read"},
		{name: "invalid argument", err: status.Error(codes.InvalidArgument, "bad path"), hint: "invalid argument: rpc error"},
		{name: "destination not found", err: status.Error(codes.NotFound, "no such dir"), hint: "does not exist: no such dir"},
		{
			name:      "not found while connecting is transient",
			err:       fmt.Errorf("%w: %w", errConnectToPart, status.Error(codes.NotFound, "offline")),
			retryable: true,
		},
		{
			name:      "permission denied while connecting is transient",
			err:       fmt.Errorf("%w: %w", errConnectToPart, status.Error(codes.PermissionDenied, "handshake")),
			retryable: true,
		},
		{name: "unavailable", err: status.Error(codes.Unavailable, "down"), retryable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict := classifyCopyError(tc.err, tc.isFrom)
			test.That(t, verdict.retryable, test.ShouldEqual, tc.retryable)
			if tc.hint == "" {
				test.That(t, verdict.hint, test.ShouldBeEmpty)
			} else {
				test.That(t, verdict.hint, test.ShouldContainSubstring, tc.hint)
			}
		})
	}
}

func TestRetryableCopy(t *testing.T) {
	originalRetryBaseDelay := copyRetryBaseDelay
	copyRetryBaseDelay = time.Millisecond
	defer func() {
		copyRetryBaseDelay = originalRetryBaseDelay
	}()

	t.Run("SuccessOnFirstAttempt", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		mockCopyFunc := func() error {
			return nil // Success immediately
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		// Copy to part
		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, errOut.messages, test.ShouldHaveLength, 0)

		// Verify no retry steps were created
		retryStepFound := false
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepFound = true
				break
			}
		}
		test.That(t, retryStepFound, test.ShouldBeFalse)

		// Copy from part
		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			true,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, errOut.messages, test.ShouldHaveLength, 0)

		// Verify no retry steps were created for the second
		retryStepFound = false
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepFound = true
				break
			}
		}
		test.That(t, retryStepFound, test.ShouldBeFalse)
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepFound = true
				break
			}
		}
		test.That(t, retryStepFound, test.ShouldBeFalse)
	})

	t.Run("SuccessAfter2Retries", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			if attemptCount <= 2 {
				return errors.New("copy failed")
			}
			return nil // Success on 3rd attempt
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		// Copy to part
		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, attemptCount, test.ShouldEqual, 3)

		// Verify retry steps were created (attempt 1, 2, and 3)
		retryStepCount := 0
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepCount++
				// Verify IndentLevel is 2 for deeper nesting
				test.That(t, step.IndentLevel, test.ShouldEqual, 2)
			}
		}
		test.That(t, retryStepCount, test.ShouldEqual, 3) // Attempt-1, Attempt-2, and Attempt-3

		// Verify no duplicate warning messages in errOut (only permission denied warnings should appear)
		errMsg := strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "Attempt 1/6 failed:")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "Attempt 2/6 failed:")

		// Copy from part - reset attemptCount for the second call
		attemptCount = 0
		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			true,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, attemptCount, test.ShouldEqual, 3)

		// Verify retry steps were created (attempt 1, 2, and 3)
		retryStepCount = 0
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepCount++
				// Verify IndentLevel is 2 for deeper nesting
				test.That(t, step.IndentLevel, test.ShouldEqual, 2)
			}
		}
		// 3 from first call + 3 from second call
		test.That(t, retryStepCount, test.ShouldEqual, 6)

		// Verify no duplicate warning messages in errOut (only permission denied warnings should appear)
		errMsg = strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "Attempt 1/6 failed:")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "Attempt 2/6 failed:")
	})

	t.Run("SuccessAfter5Retries", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			if attemptCount <= 5 {
				return errors.New("copy failed")
			}
			return nil // Success on 6th attempt
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, attemptCount, test.ShouldEqual, 6)

		// Verify all retry steps were created (attempt 1 through 6)
		retryStepCount := 0
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepCount++
				test.That(t, step.IndentLevel, test.ShouldEqual, 2)
			}
		}
		test.That(t, retryStepCount, test.ShouldEqual, 6) // attempt-1 through attempt-6

		// No duplicate warning messages should appear (only permission denied warnings)
		errMsg := strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "Attempt")

		// Copy from part - reset attemptCount for the second call
		attemptCount = 0
		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			true,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, attemptCount, test.ShouldEqual, 6)

		// Verify all retry steps were created (attempt 1 through 6)
		retryStepCount = 0
		for _, step := range pm.steps {
			if strings.Contains(step.ID, "Attempt-") {
				retryStepCount++
				test.That(t, step.IndentLevel, test.ShouldEqual, 2)
			}
		}
		// 6 from first call + 6 from second call
		test.That(t, retryStepCount, test.ShouldEqual, 12)

		// No duplicate warning messages should appear (only permission denied warnings)
		errMsg = strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "copy attempt")
	})

	t.Run("AllAttemptsFail", func(t *testing.T) {
		cCtx, vc, _, _ := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			return errors.New("persistent copy failure")
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "persistent copy failure")
		test.That(t, attemptCount, test.ShouldEqual, 6)

		// Copy from part - reset attemptCount for the second call
		attemptCount = 0
		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			true,
		)

		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "persistent copy failure")
		test.That(t, attemptCount, test.ShouldEqual, 6)
	})

	t.Run("PermissionDeniedError", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		mockCopyFunc := func() error {
			return status.Error(codes.PermissionDenied, "permission denied")
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attemptCount, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, attemptCount, test.ShouldEqual, 1)

		// Verify permission denied specific warning appears
		errMsg := strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldContainSubstring, "RDK couldn't write to the default file copy destination")
		test.That(t, errMsg, test.ShouldContainSubstring, "--home")
		test.That(t, errMsg, test.ShouldContainSubstring, "run the RDK as root")

		// Copy from part
		attemptCount, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			true,
		)

		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, attemptCount, test.ShouldEqual, 1)

		// Verify permission denied specific warning appears
		errMsg = strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldContainSubstring, "RDK couldn't read the source files on the machine.")
	})

	t.Run("DestinationNotFoundError", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			return status.Error(codes.NotFound, `"/some/dir" does not exist or is not a directory`)
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attempts, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		// Verify the copy was aborted after the first attempt instead of retrying
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, attempts, test.ShouldEqual, 1)
		test.That(t, attemptCount, test.ShouldEqual, 1)

		// Verify destination not found specific warning appears
		errMsg := strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldContainSubstring, "destination path does not exist")
		test.That(t, errMsg, test.ShouldContainSubstring, `"/some/dir" does not exist or is not a directory`)
	})

	t.Run("ConnectNotFoundIsRetried", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		// An unreachable part answers with NotFound, the same code the shell service uses for
		// a path that isn't there.
		mockCopyFunc := func() error {
			attemptCount++
			return fmt.Errorf("%w: %w", errConnectToPart,
				status.Error(codes.NotFound, "host appears to be offline; ensure machine is online and try again"))
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attempts, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "host appears to be offline")
		test.That(t, attempts, test.ShouldEqual, maxCopyAttempts)
		test.That(t, attemptCount, test.ShouldEqual, maxCopyAttempts)

		// The user's destination was never in question here
		errMsg := strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldNotContainSubstring, "destination path does not exist")
	})

	t.Run("ConnectNotFoundRecoversOnRetry", func(t *testing.T) {
		cCtx, vc, _, _ := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			if attemptCount <= 2 {
				return fmt.Errorf("%w: %w", errConnectToPart,
					status.Error(codes.NotFound, "host appears to be offline; ensure machine is online and try again"))
			}
			return nil
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attempts, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldBeNil)
		test.That(t, attempts, test.ShouldEqual, 3)
	})

	t.Run("BacksOffBetweenAttempts", func(t *testing.T) {
		cCtx, vc, _, _ := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		originalRetryBaseDelay := copyRetryBaseDelay
		copyRetryBaseDelay = 20 * time.Millisecond
		defer func() {
			copyRetryBaseDelay = originalRetryBaseDelay
		}()

		var attemptTimes []time.Time
		mockCopyFunc := func() error {
			attemptTimes = append(attemptTimes, time.Now())
			return errors.New("transient connection failure")
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		_, err = vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, attemptTimes, test.ShouldHaveLength, maxCopyAttempts)
		// Each retry waits longer than the last, so a burst of attempts can't be spent inside
		// one transient failure.
		for i := 1; i < len(attemptTimes); i++ {
			test.That(t, attemptTimes[i].Sub(attemptTimes[i-1]), test.ShouldBeGreaterThanOrEqualTo,
				time.Duration(i)*copyRetryBaseDelay)
		}
	})

	t.Run("NoShellServiceError", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			return errNoShellService
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attempts, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		// Verify the copy was aborted after the first attempt instead of retrying
		test.That(t, errors.Is(err, errNoShellService), test.ShouldBeTrue)
		test.That(t, attempts, test.ShouldEqual, 1)
		test.That(t, attemptCount, test.ShouldEqual, 1)

		// Verify shell service specific warning appears
		errMsg := strings.Join(errOut.messages, "")
		test.That(t, errMsg, test.ShouldContainSubstring, "does not have the shell service enabled")
	})

	t.Run("ShellRequiresCloudError", func(t *testing.T) {
		cCtx, vc, _, errOut := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			return errShellRequiresCloud
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attempts, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		// A part without a cloud config will not gain one by retrying.
		test.That(t, errors.Is(err, errShellRequiresCloud), test.ShouldBeTrue)
		test.That(t, attempts, test.ShouldEqual, 1)
		test.That(t, attemptCount, test.ShouldEqual, 1)
		test.That(t, strings.Join(errOut.messages, ""), test.ShouldContainSubstring, "no cloud configuration")
	})

	t.Run("LoggedOutError", func(t *testing.T) {
		cCtx, vc, _, _ := setup(&inject.AppServiceClient{}, nil, &inject.BuildServiceClient{},
			map[string]any{}, "token")

		attemptCount := 0
		mockCopyFunc := func() error {
			attemptCount++
			return fmt.Errorf("token refresh failed — %w", errLoggedOut)
		}

		allSteps := []*Step{
			{ID: "copy", Message: "Copying package...", CompletedMsg: "Package copied", IndentLevel: 0},
		}
		pm := NewProgressManager(allSteps, WithProgressOutput(false))
		defer pm.Stop()

		err := pm.Start("copy")
		test.That(t, err, test.ShouldBeNil)

		attempts, err := vc.retryableCopy(
			cCtx,
			pm,
			mockCopyFunc,
			false,
		)

		// The copy must abort on the first attempt; retrying cannot recover from a logout.
		test.That(t, errors.Is(err, errLoggedOut), test.ShouldBeTrue)
		test.That(t, attempts, test.ShouldEqual, 1)
		test.That(t, attemptCount, test.ShouldEqual, 1)
	})
}

func TestPruneCopyCaptures(t *testing.T) {
	dir := t.TempDir()
	logger := logging.NewTestLogger(t)

	write := func(name string, age time.Duration) string {
		p := filepath.Join(dir, name)
		test.That(t, os.WriteFile(p, []byte("x"), 0o600), test.ShouldBeNil)
		modTime := time.Now().Add(-age)
		test.That(t, os.Chtimes(p, modTime, modTime), test.ShouldBeNil)
		return p
	}
	exists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}

	// Files that are not captures are never touched, however old.
	other := write("notes.txt", 100*time.Hour)
	otherExt := write("cp-stale.log", 100*time.Hour)

	// Oldest first, so the survivors are the tail of this slice.
	captures := make([]string, 0, copyCaptureRetention+3)
	for i := copyCaptureRetention + 3; i > 0; i-- {
		captures = append(captures, write(fmt.Sprintf("cp-target-%02d.ftdc", i), time.Duration(i)*time.Hour))
	}

	pruneCopyCaptures(dir, logger)

	// Room is left for the capture the caller is about to create.
	for _, p := range captures[:4] {
		test.That(t, exists(p), test.ShouldBeFalse)
	}
	for _, p := range captures[4:] {
		test.That(t, exists(p), test.ShouldBeTrue)
	}
	test.That(t, exists(other), test.ShouldBeTrue)
	test.That(t, exists(otherExt), test.ShouldBeTrue)

	// Under the retention limit nothing is removed, and a missing dir is not an error.
	pruneCopyCaptures(dir, logger)
	test.That(t, exists(captures[4]), test.ShouldBeTrue)
	pruneCopyCaptures(filepath.Join(dir, "nonexistent"), logger)
}
