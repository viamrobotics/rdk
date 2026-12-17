package robotimpl

import (
	"context"
	"testing"

	"github.com/google/uuid"
	camerapb "go.viam.com/api/component/camera/v1"
	robotpb "go.viam.com/api/robot/v1"
	streampb "go.viam.com/api/stream/v1"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/camera"
	fakecamera "go.viam.com/rdk/components/camera/fake"
	"go.viam.com/rdk/config"
	rgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

// TestProxyCallerVideoGate asserts that on a machine with user_permissions, video of a camera on a
// forward_caller remote is limited to callers with full access (owners and operators), while
// Members may still watch local cameras and cameras on remotes without forward_caller.
func TestProxyCallerVideoGate(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.Background()

	keys := func(pairs ...string) config.AuthHandlerConfig {
		attrs := rutils.AttributeMap{}
		var ids []string
		for i := 0; i < len(pairs); i += 2 {
			attrs[pairs[i]] = pairs[i+1]
			ids = append(ids, pairs[i])
		}
		attrs["keys"] = ids
		return config.AuthHandlerConfig{Type: rpc.CredentialsTypeAPIKey, Config: attrs}
	}
	apiKeyUser := func(id string) config.User { return config.User{Type: config.UserTypeAPIKeyID, ID: id} }
	newKey := func() (string, string) { return uuid.NewString(), utils.RandomAlphaString(32) }
	machineKeyID, machineKey := newKey()
	ownerKeyID, ownerKey := newKey()
	memberKeyID, memberKey := newKey()

	addStreamMethod := "/proto.stream.v1.StreamService/AddStream"
	camConf := func(name string) resource.Config {
		return resource.Config{Name: name, API: camera.API, Model: fakecamera.Model, ConvertedAttributes: &fakecamera.Config{}}
	}
	machinePerm := config.Permission{Resources: []string{"_machine"}, AllowedMethods: serviceMethods(robotpb.RobotService_ServiceDesc)}

	// The main machine's key is a Member on the remote, allowed to stream its camera.
	remoteOpts, _, remoteAddr := robottestutils.CreateBaseOptionsAndListener(t)
	remoteOpts.FQDN = "video-gate-remote"
	remoteOpts.Auth.Handlers = []config.AuthHandlerConfig{keys(machineKeyID, machineKey)}
	remoteOpts.Auth.UserPermissions = []config.UserPermission{
		{User: apiKeyUser(machineKeyID), Permissions: []config.Permission{
			machinePerm,
			{Resources: []string{"cam"}, AllowedMethods: append(serviceMethods(camerapb.CameraService_ServiceDesc), addStreamMethod)},
		}},
	}
	remote := setupLocalRobot(t, ctx, &config.Config{Components: []resource.Config{camConf("cam")}}, logger.Sublogger("remote"))
	test.That(t, remote.StartWeb(ctx, remoteOpts), test.ShouldBeNil)

	mainCfg := func(forwardCaller bool) *config.Config {
		cfg := &config.Config{
			AllowInsecureCreds: true,
			Components:         []resource.Config{camConf("localcam")},
			Remotes: []config.Remote{{
				Name: "remote", Address: remoteAddr, ForwardCaller: forwardCaller,
				Auth: config.RemoteAuth{
					Entity:      machineKeyID,
					Credentials: &rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: machineKey},
				},
			}},
		}
		test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
		return cfg
	}
	main := setupLocalRobot(t, ctx, mainCfg(true), logger.Sublogger("main"))
	mainOpts, _, mainAddr := robottestutils.CreateBaseOptionsAndListener(t)
	mainOpts.FQDN = "video-gate-main"
	mainOpts.Auth.Handlers = []config.AuthHandlerConfig{keys(ownerKeyID, ownerKey, memberKeyID, memberKey)}
	cams := []string{"cam", "localcam"}
	// Rendered as app renders an access policy: the owner holds everything, the Member a subset.
	mainOpts.Auth.UserPermissions = []config.UserPermission{
		{User: apiKeyUser(ownerKeyID), Permissions: []config.Permission{
			machinePerm,
			{Resources: append([]string{"_machine"}, cams...), AllowedMethods: serviceMethods(streampb.StreamService_ServiceDesc)},
			{Resources: cams, AllowedMethods: serviceMethods(camerapb.CameraService_ServiceDesc)},
		}},
		{User: apiKeyUser(memberKeyID), Permissions: []config.Permission{
			machinePerm,
			{Resources: cams, AllowedMethods: []string{addStreamMethod}},
		}},
	}
	test.That(t, main.StartWeb(ctx, mainOpts), test.ShouldBeNil)

	dial := func(t *testing.T, keyID, key string) streampb.StreamServiceClient {
		t.Helper()
		conn, err := rgrpc.Dial(ctx, mainAddr, logger.Sublogger("client"),
			rpc.WithForceDirectGRPC(),
			rpc.WithAllowInsecureWithCredentialsDowngrade(),
			rutils.WithEntityCredentials(keyID, rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: key}),
		)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { test.That(t, conn.Close(), test.ShouldBeNil) })
		return streampb.NewStreamServiceClient(conn)
	}
	owner := dial(t, ownerKeyID, ownerKey)
	member := dial(t, memberKeyID, memberKey)

	// Over direct gRPC, AddStream past authorization fails because it needs WebRTC, so that error
	// means the gate allowed the caller.
	addStream := func(c streampb.StreamServiceClient, name string) error {
		_, err := c.AddStream(ctx, &streampb.AddStreamRequest{Name: name})
		return err
	}
	expectAllowed := func(t *testing.T, c streampb.StreamServiceClient, name string) {
		t.Helper()
		// Also waits for the main machine to connect to the remote.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			err := addStream(c, name)
			test.That(tb, err, test.ShouldNotBeNil)
			test.That(tb, err.Error(), test.ShouldContainSubstring, "can only add a stream over a WebRTC")
		})
	}
	expectDenied := func(t *testing.T, c streampb.StreamServiceClient, name string) {
		t.Helper()
		err := addStream(c, name)
		test.That(t, status.Code(err), test.ShouldEqual, codes.PermissionDenied)
		test.That(t, err.Error(), test.ShouldContainSubstring, "requires full access")
	}

	t.Run("owner may stream the remote camera and the Member may not", func(t *testing.T) {
		expectAllowed(t, owner, "cam")
		expectDenied(t, member, "cam")
	})

	t.Run("Member may stream a local camera", func(t *testing.T) {
		expectAllowed(t, member, "localcam")
	})

	t.Run("without forward_caller the Member may stream the remote camera", func(t *testing.T) {
		main.Reconfigure(ctx, mainCfg(false))
		defer main.Reconfigure(ctx, mainCfg(true))
		expectAllowed(t, member, "cam")
	})
}
