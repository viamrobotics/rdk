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
	"google.golang.org/grpc/metadata"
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

// TestProxyCallerVideoStreamCheck asserts that a viewer adding a stream on the main machine for a
// camera on a forward_caller remote is checked against the remote's user_permissions, through a
// check-only AddStream, along with every machine in the chain.
func TestProxyCallerVideoStreamCheck(t *testing.T) {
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
	newKey := func() (string, string) { return uuid.NewString(), utils.RandomAlphaString(32) }
	machineKeyID, machineKey := newKey()
	frontKeyID, frontKey := newKey()
	memberKeyID, memberKey := newKey()
	outsiderKeyID, outsiderKey := newKey()

	addStream := func(cams ...string) config.Permission {
		return config.Permission{Resources: cams, AllowedMethods: []string{"/proto.stream.v1.StreamService/AddStream"}}
	}
	machinePerm := config.Permission{
		Resources:      []string{"_machine"},
		AllowedMethods: serviceMethods(robotpb.RobotService_ServiceDesc),
	}
	camConf := func(name string) resource.Config {
		return resource.Config{Name: name, API: camera.API, Model: fakecamera.Model, ConvertedAttributes: &fakecamera.Config{}}
	}

	// The remote has two cameras. The member may view both, the front machine (a machine forwarding
	// to the main machine) only "cam", and the outsider neither.
	remoteOpts, _, remoteAddr := robottestutils.CreateBaseOptionsAndListener(t)
	remoteOpts.FQDN = "video-check-remote"
	remoteOpts.Auth.Handlers = []config.AuthHandlerConfig{keys(machineKeyID, machineKey, memberKeyID, memberKey, outsiderKeyID, outsiderKey)}
	remoteOpts.Auth.UserPermissions = []config.UserPermission{
		{User: config.User{Type: config.UserTypeAPIKeyID, ID: machineKeyID}, Permissions: []config.Permission{
			machinePerm, addStream("cam", "cam2"),
			{Resources: []string{"cam", "cam2"}, AllowedMethods: serviceMethods(camerapb.CameraService_ServiceDesc)},
		}},
		{User: config.User{Type: config.UserTypeAPIKeyID, ID: memberKeyID}, Permissions: []config.Permission{addStream("cam", "cam2")}},
		{User: config.User{Type: config.UserTypeAPIKeyID, ID: frontKeyID}, Permissions: []config.Permission{addStream("cam")}},
	}
	remote := setupLocalRobot(t, ctx, &config.Config{Components: []resource.Config{camConf("cam"), camConf("cam2")}},
		logger.Sublogger("remote"))
	test.That(t, remote.StartWeb(ctx, remoteOpts), test.ShouldBeNil)

	remoteConf := func(name, addr, keyID, key string, forwardCaller bool) config.Remote {
		return config.Remote{
			Name: name, Address: addr, ForwardCaller: forwardCaller,
			Auth: config.RemoteAuth{Entity: keyID, Credentials: &rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: key}},
		}
	}
	mainCfg := func(forwardCaller bool) *config.Config {
		cfg := &config.Config{
			AllowInsecureCreds: true,
			Remotes:            []config.Remote{remoteConf("remote", remoteAddr, machineKeyID, machineKey, forwardCaller)},
		}
		test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
		return cfg
	}
	main := setupLocalRobot(t, ctx, mainCfg(true), logger.Sublogger("main"))
	mainOpts, _, mainAddr := robottestutils.CreateBaseOptionsAndListener(t)
	mainOpts.FQDN = "video-check-main"
	mainOpts.Auth.Handlers = []config.AuthHandlerConfig{keys(memberKeyID, memberKey, outsiderKeyID, outsiderKey, frontKeyID, frontKey)}
	test.That(t, main.StartWeb(ctx, mainOpts), test.ShouldBeNil)

	frontCfg := &config.Config{
		AllowInsecureCreds: true,
		Remotes:            []config.Remote{remoteConf("main", mainAddr, frontKeyID, frontKey, true)},
	}
	test.That(t, frontCfg.Ensure(false, logger), test.ShouldBeNil)
	front := setupLocalRobot(t, ctx, frontCfg, logger.Sublogger("front"))
	frontOpts, _, frontAddr := robottestutils.CreateBaseOptionsAndListener(t)
	frontOpts.FQDN = "video-check-front"
	frontOpts.Auth.Handlers = []config.AuthHandlerConfig{keys(memberKeyID, memberKey, outsiderKeyID, outsiderKey)}
	test.That(t, front.StartWeb(ctx, frontOpts), test.ShouldBeNil)

	dial := func(t *testing.T, addr, keyID, key string) streampb.StreamServiceClient {
		t.Helper()
		conn, err := rgrpc.Dial(ctx, addr, logger.Sublogger("client"),
			rpc.WithForceDirectGRPC(),
			rpc.WithAllowInsecureWithCredentialsDowngrade(),
			rutils.WithEntityCredentials(keyID, rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: key}),
		)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { test.That(t, conn.Close(), test.ShouldBeNil) })
		return streampb.NewStreamServiceClient(conn)
	}
	check := func(c streampb.StreamServiceClient, name string, labels ...string) error {
		md := []string{rgrpc.StreamCheckOnlyMetadataKey, "true"}
		for _, l := range labels {
			md = append(md, rgrpc.ProxyCallerMetadataKey, l)
		}
		_, err := c.AddStream(metadata.AppendToOutgoingContext(ctx, md...), &streampb.AddStreamRequest{Name: name})
		return err
	}
	expectAllowed := func(t *testing.T, c streampb.StreamServiceClient, name string) {
		t.Helper()
		// Also waits for the remotes to connect.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			test.That(tb, check(c, name), test.ShouldBeNil)
		})
	}
	expectDenied := func(t *testing.T, c streampb.StreamServiceClient, name string) {
		t.Helper()
		test.That(t, status.Code(check(c, name)), test.ShouldEqual, codes.PermissionDenied)
	}

	member := dial(t, mainAddr, memberKeyID, memberKey)
	outsider := dial(t, mainAddr, outsiderKeyID, outsiderKey)

	t.Run("member is allowed and outsider denied", func(t *testing.T) {
		expectAllowed(t, member, "cam")
		expectDenied(t, outsider, "cam")
	})

	t.Run("AddStream is checked before it requires WebRTC", func(t *testing.T) {
		expectAllowed(t, member, "cam")
		_, err := member.AddStream(ctx, &streampb.AddStreamRequest{Name: "cam"})
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "can only add a stream over a WebRTC")
		_, err = outsider.AddStream(ctx, &streampb.AddStreamRequest{Name: "cam"})
		test.That(t, status.Code(err), test.ShouldEqual, codes.PermissionDenied)
	})

	t.Run("labels a viewer adds only narrow access", func(t *testing.T) {
		expectAllowed(t, member, "cam")
		test.That(t, status.Code(check(outsider, "cam", "api-key-id/"+memberKeyID)), test.ShouldEqual, codes.PermissionDenied)
		test.That(t, status.Code(check(member, "cam2", "api-key-id/"+frontKeyID)), test.ShouldEqual, codes.PermissionDenied)
		test.That(t, status.Code(check(member, "cam", "api-key-id/"+outsiderKeyID)), test.ShouldEqual, codes.PermissionDenied)
		expectAllowed(t, dial(t, remoteAddr, memberKeyID, memberKey), "cam2")
		directOutsider := dial(t, remoteAddr, outsiderKeyID, outsiderKey)
		test.That(t, status.Code(check(directOutsider, "cam")), test.ShouldEqual, codes.PermissionDenied)
	})

	t.Run("every machine in a chain must be allowed", func(t *testing.T) {
		memberViaFront := dial(t, frontAddr, memberKeyID, memberKey)
		outsiderViaFront := dial(t, frontAddr, outsiderKeyID, outsiderKey)
		expectAllowed(t, memberViaFront, "cam")
		expectDenied(t, outsiderViaFront, "cam")
		// The member may view cam2, but the front machine may not.
		expectAllowed(t, member, "cam2")
		expectDenied(t, memberViaFront, "cam2")
	})

	t.Run("the remote counts the check under the camera", func(t *testing.T) {
		stats := func() map[string]int64 {
			return remote.(*localRobot).webSvc.ProxyCallerStats().Stats().(map[string]int64)
		}
		expectAllowed(t, member, "cam")
		before := stats()
		expectAllowed(t, member, "cam")
		expectDenied(t, outsider, "cam")
		changed := map[string]int64{}
		for k, v := range stats() {
			if d := v - before[k]; d != 0 {
				changed[k] = d
			}
		}
		machine := "api-key-id/" + machineKeyID
		test.That(t, changed, test.ShouldResemble, map[string]int64{
			machine + ".api-key-id/" + memberKeyID + ".cam.allowed": 1,
			machine + ".unknown.cam.rejected":                       1,
		})
	})

	t.Run("without forward_caller the remote is not asked", func(t *testing.T) {
		main.Reconfigure(ctx, mainCfg(false))
		defer main.Reconfigure(ctx, mainCfg(true))
		expectAllowed(t, outsider, "cam")
	})
}
