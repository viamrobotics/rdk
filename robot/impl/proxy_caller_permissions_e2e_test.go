package robotimpl

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	audioinpb "go.viam.com/api/component/audioin/v1"
	motorpb "go.viam.com/api/component/motor/v1"
	robotpb "go.viam.com/api/robot/v1"
	streampb "go.viam.com/api/stream/v1"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/audioin"
	"go.viam.com/rdk/components/motor"
	fakemotor "go.viam.com/rdk/components/motor/fake"
	"go.viam.com/rdk/config"
	rgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

// serviceMethods returns the fully qualified names of every method of a gRPC service.
func serviceMethods(desc googlegrpc.ServiceDesc) []string {
	methods := make([]string, 0, len(desc.Methods)+len(desc.Streams))
	for _, m := range desc.Methods {
		methods = append(methods, "/"+desc.ServiceName+"/"+m.MethodName)
	}
	for _, s := range desc.Streams {
		methods = append(methods, "/"+desc.ServiceName+"/"+s.StreamName)
	}
	return methods
}

// audioInCallErrors makes one unary and one streaming call to the named audioin through conn and
// returns their errors.
func audioInCallErrors(ctx context.Context, conn rpc.ClientConn, name string, logger logging.Logger) (unaryErr, streamErr error) {
	client, err := audioin.NewClientFromConn(ctx, conn, "", audioin.Named(name), logger)
	if err != nil {
		return err, err
	}
	defer func() {
		utils.UncheckedError(client.Close(ctx))
	}()
	_, unaryErr = client.DoCommand(ctx, map[string]interface{}{})
	chunks, streamErr := client.GetAudio(ctx, "pcm16", 0, 0, nil)
	if streamErr == nil {
		for range chunks {
		}
	}
	return unaryErr, streamErr
}

// TestProxyCallerPermissionIntersection asserts that a remote whose user_permissions give the main
// machine's key member access allows a call proxied through the main machine only if the labeled
// caller is allowed too: a user with no rights on the remote is denied, a user with rights is
// allowed, and calls carrying no label (a local resource using the remote, or a remote config
// without forward_caller) are checked against the main machine alone, as before.
func TestProxyCallerPermissionIntersection(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	recModel := resource.DefaultModelFamily.WithModel("perm-recorder-" + uuid.NewString())
	fwdModel := resource.DefaultModelFamily.WithModel("perm-forwarder-" + uuid.NewString())
	resource.RegisterComponent(audioin.API, recModel, resource.Registration[audioin.AudioIn, resource.NoNativeConfig]{
		Constructor: func(_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger) (audioin.AudioIn, error) {
			return recordingAudioIn(conf.Name, &proxyCallerRecorder{}), nil
		},
	})
	defer resource.Deregister(audioin.API, recModel)
	resource.RegisterComponent(audioin.API, fwdModel, resource.Registration[audioin.AudioIn, resource.NoNativeConfig]{
		Constructor: func(_ context.Context, deps resource.Dependencies, conf resource.Config, _ logging.Logger) (audioin.AudioIn, error) {
			for _, dep := range deps {
				if a, ok := dep.(audioin.AudioIn); ok {
					return forwardingAudioIn(conf.Name, a), nil
				}
			}
			return nil, errors.New("missing audioin dependency")
		},
	})
	defer resource.Deregister(audioin.API, fwdModel)

	apiKey := func(id, key string) config.AuthHandlerConfig {
		return config.AuthHandlerConfig{
			Type:   rpc.CredentialsTypeAPIKey,
			Config: rutils.AttributeMap{id: key, "keys": []string{id}},
		}
	}
	twoKeys := func(id1, key1, id2, key2 string) config.AuthHandlerConfig {
		return config.AuthHandlerConfig{
			Type:   rpc.CredentialsTypeAPIKey,
			Config: rutils.AttributeMap{id1: key1, id2: key2, "keys": []string{id1, id2}},
		}
	}

	// The main machine's key and two users of the main machine. Only the member has an entry on
	// the remote; the outsider has no rights in the remote's org.
	machineKeyID, machineKey := uuid.NewString(), utils.RandomAlphaString(32)
	memberKeyID, memberKey := uuid.NewString(), utils.RandomAlphaString(32)
	outsiderKeyID, outsiderKey := uuid.NewString(), utils.RandomAlphaString(32)

	recPerm := config.Permission{Resources: []string{"rec"}, AllowedMethods: serviceMethods(audioinpb.AudioInService_ServiceDesc)}
	motPerm := config.Permission{Resources: []string{"mot"}, AllowedMethods: serviceMethods(motorpb.MotorService_ServiceDesc)}
	remoteOpts, _, remoteAddr := robottestutils.CreateBaseOptionsAndListener(t)
	remoteOpts.FQDN = "proxy-perms-remote"
	remoteOpts.Auth.Handlers = []config.AuthHandlerConfig{apiKey(machineKeyID, machineKey)}
	remoteOpts.Auth.UserPermissions = []config.UserPermission{
		{
			User: config.User{Type: config.UserTypeAPIKeyID, ID: machineKeyID},
			Permissions: []config.Permission{
				recPerm,
				motPerm,
				{
					Resources: []string{"_machine"},
					AllowedMethods: append(serviceMethods(robotpb.RobotService_ServiceDesc),
						serviceMethods(streampb.StreamService_ServiceDesc)...),
				},
			},
		},
		{User: config.User{Type: config.UserTypeAPIKeyID, ID: memberKeyID}, Permissions: []config.Permission{recPerm, motPerm}},
	}
	remoteCfg := &config.Config{Components: []resource.Config{
		{Name: "rec", API: audioin.API, Model: recModel},
		{Name: "mot", API: motor.API, Model: resource.DefaultModelFamily.WithModel("fake"), ConvertedAttributes: &fakemotor.Config{}},
	}}
	remote := setupLocalRobot(t, ctx, remoteCfg, logger.Sublogger("remote"))
	test.That(t, remote.StartWeb(ctx, remoteOpts), test.ShouldBeNil)

	mainCfg := func(forwardCaller bool) *config.Config {
		cfg := &config.Config{
			AllowInsecureCreds: true,
			Remotes: []config.Remote{{
				Name:          "remote",
				Address:       remoteAddr,
				ForwardCaller: forwardCaller,
				Auth: config.RemoteAuth{
					Entity:      machineKeyID,
					Credentials: &rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: machineKey},
				},
			}},
			Components: []resource.Config{{
				Name:      "fwd",
				API:       audioin.API,
				Model:     fwdModel,
				DependsOn: []string{"rec"},
			}},
		}
		test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
		return cfg
	}
	main := setupLocalRobot(t, ctx, mainCfg(true), logger.Sublogger("main"))
	mainOpts, _, mainAddr := robottestutils.CreateBaseOptionsAndListener(t)
	mainOpts.FQDN = "proxy-perms-main"
	mainOpts.Auth.Handlers = []config.AuthHandlerConfig{twoKeys(memberKeyID, memberKey, outsiderKeyID, outsiderKey)}
	test.That(t, main.StartWeb(ctx, mainOpts), test.ShouldBeNil)

	dialAs := func(t *testing.T, keyID, key string) rpc.ClientConn {
		t.Helper()
		conn, err := rgrpc.Dial(ctx, mainAddr, logger.Sublogger("client"),
			rpc.WithForceDirectGRPC(),
			rpc.WithAllowInsecureWithCredentialsDowngrade(),
			rutils.WithEntityCredentials(keyID, rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: key}),
		)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { test.That(t, conn.Close(), test.ShouldBeNil) })
		return conn
	}
	member := dialAs(t, memberKeyID, memberKey)
	outsider := dialAs(t, outsiderKeyID, outsiderKey)

	// expectAllowed also waits for the main machine to connect to the remote and build "fwd".
	expectAllowed := func(t *testing.T, conn rpc.ClientConn, name string) {
		t.Helper()
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			unaryErr, streamErr := audioInCallErrors(ctx, conn, name, logger)
			test.That(tb, unaryErr, test.ShouldBeNil)
			test.That(tb, streamErr, test.ShouldBeNil)
		})
	}
	expectDenied := func(t *testing.T, conn rpc.ClientConn, name string) {
		t.Helper()
		unaryErr, streamErr := audioInCallErrors(ctx, conn, name, logger)
		test.That(t, status.Code(unaryErr), test.ShouldEqual, codes.PermissionDenied)
		test.That(t, status.Code(streamErr), test.ShouldEqual, codes.PermissionDenied)
	}

	t.Run("member with rights on the remote is allowed", func(t *testing.T) {
		expectAllowed(t, member, "rec")
	})

	t.Run("member is allowed a call that needs a session without rights to start one", func(t *testing.T) {
		// SetPower is safety-heartbeat monitored, so the first such call through the main machine
		// starts a session on the remote. That session is the main machine's own, so the member
		// needs no _machine rights on the remote for it.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			client, err := motor.NewClientFromConn(ctx, member, "", motor.Named("mot"), logger)
			test.That(tb, err, test.ShouldBeNil)
			defer func() {
				utils.UncheckedError(client.Close(ctx))
			}()
			test.That(tb, client.SetPower(ctx, 0.5, nil), test.ShouldBeNil)
		})
	})

	t.Run("user with no rights in the remote's org is denied", func(t *testing.T) {
		expectAllowed(t, member, "rec")
		expectDenied(t, outsider, "rec")
	})

	t.Run("local resource using the remote is checked against the main machine only", func(t *testing.T) {
		expectAllowed(t, outsider, "fwd")
	})

	t.Run("the remote counts labeled calls by machine, originating caller, and resource", func(t *testing.T) {
		remoteStats := func() map[string]int64 {
			return remote.(*localRobot).webSvc.ProxyCallerStats().Stats().(map[string]int64)
		}
		expectAllowed(t, member, "rec")
		before := remoteStats()

		unaryErr, streamErr := audioInCallErrors(ctx, member, "rec", logger)
		test.That(t, unaryErr, test.ShouldBeNil)
		test.That(t, streamErr, test.ShouldBeNil)
		expectDenied(t, outsider, "rec")
		unaryErr, streamErr = audioInCallErrors(ctx, outsider, "fwd", logger)
		test.That(t, unaryErr, test.ShouldBeNil)
		test.That(t, streamErr, test.ShouldBeNil)

		changed := map[string]int64{}
		for k, v := range remoteStats() {
			if d := v - before[k]; d != 0 {
				changed[k] = d
			}
		}
		machine := "api-key-id/" + machineKeyID
		// The outsider has no entry on the remote, so it is counted as unknown, and its stream is
		// rejected before its first message names a resource. Calls through "fwd" carry no labels.
		test.That(t, changed, test.ShouldResemble, map[string]int64{
			machine + ".api-key-id/" + memberKeyID + ".rec.allowed": 2,
			machine + ".unknown.rec.rejected":                       1,
			machine + ".unknown._any.rejected":                      1,
		})
	})

	t.Run("without forward_caller the main machine's rights apply, as before", func(t *testing.T) {
		main.Reconfigure(ctx, mainCfg(false))
		defer main.Reconfigure(ctx, mainCfg(true))
		expectAllowed(t, outsider, "rec")
	})
}
