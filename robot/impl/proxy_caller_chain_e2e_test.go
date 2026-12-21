package robotimpl

import (
	"context"
	"testing"

	"github.com/google/uuid"
	audioinpb "go.viam.com/api/component/audioin/v1"
	robotpb "go.viam.com/api/robot/v1"
	streampb "go.viam.com/api/stream/v1"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/components/audioin"
	"go.viam.com/rdk/config"
	rgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

// TestProxyCallerChain asserts that in a chain A → B → C each member hop (forward_caller set)
// appends its caller to the chain it received, a hop with full access drops the chain, and C
// allows a call only if every caller in the chain may make it. A client cannot gain another
// user's rights on C by sending that user's viam-proxy-caller label to A: A appends the client itself after it.
func TestProxyCallerChain(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	rec := &proxyCallerRecorder{}
	recModel := resource.DefaultModelFamily.WithModel("chain-recorder-" + uuid.NewString())
	resource.RegisterComponent(audioin.API, recModel, resource.Registration[audioin.AudioIn, resource.NoNativeConfig]{
		Constructor: func(_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger) (audioin.AudioIn, error) {
			return recordingAudioIn(conf.Name, rec), nil
		},
	})
	defer resource.Deregister(audioin.API, recModel)

	apiKeys := func(idsAndKeys ...string) config.AuthHandlerConfig {
		attrs := rutils.AttributeMap{}
		var ids []string
		for i := 0; i < len(idsAndKeys); i += 2 {
			attrs[idsAndKeys[i]] = idsAndKeys[i+1]
			ids = append(ids, idsAndKeys[i])
		}
		attrs["keys"] = ids
		return config.AuthHandlerConfig{Type: rpc.CredentialsTypeAPIKey, Config: attrs}
	}
	apiKeyUser := func(id string) config.User {
		return config.User{Type: config.UserTypeAPIKeyID, ID: id}
	}
	label := func(id string) string { return "api-key-id/" + id }

	// A's key on B, B's key on C, and two users of A. Only the member has an entry on C.
	aKeyID, aKey := uuid.NewString(), utils.RandomAlphaString(32)
	bKeyID, bKey := uuid.NewString(), utils.RandomAlphaString(32)
	memberKeyID, memberKey := uuid.NewString(), utils.RandomAlphaString(32)
	outsiderKeyID, outsiderKey := uuid.NewString(), utils.RandomAlphaString(32)

	recPerm := config.Permission{Resources: []string{"rec"}, AllowedMethods: serviceMethods(audioinpb.AudioInService_ServiceDesc)}
	cOpts, _, cAddr := robottestutils.CreateBaseOptionsAndListener(t)
	cOpts.FQDN = "proxy-chain-c"
	cOpts.Auth.Handlers = []config.AuthHandlerConfig{apiKeys(bKeyID, bKey)}
	cOpts.Auth.UserPermissions = []config.UserPermission{
		{User: apiKeyUser(bKeyID), Permissions: []config.Permission{
			recPerm,
			{
				Resources: []string{"_machine"},
				AllowedMethods: append(serviceMethods(robotpb.RobotService_ServiceDesc),
					serviceMethods(streampb.StreamService_ServiceDesc)...),
			},
		}},
		{User: apiKeyUser(aKeyID), Permissions: []config.Permission{recPerm}},
		{User: apiKeyUser(memberKeyID), Permissions: []config.Permission{recPerm}},
	}
	c := setupLocalRobot(t, ctx, &config.Config{
		Components: []resource.Config{{Name: "rec", API: audioin.API, Model: recModel}},
	}, logger.Sublogger("c"))
	test.That(t, c.StartWeb(ctx, cOpts), test.ShouldBeNil)

	remoteCfg := func(name, addr, keyID, key string, forwardCaller bool) *config.Config {
		cfg := &config.Config{
			AllowInsecureCreds: true,
			Remotes: []config.Remote{{
				Name:          name,
				Address:       addr,
				ForwardCaller: forwardCaller,
				Auth: config.RemoteAuth{
					Entity:      keyID,
					Credentials: &rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: key},
				},
			}},
		}
		test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
		return cfg
	}
	bCfg := func(forwardCaller bool) *config.Config { return remoteCfg("c", cAddr, bKeyID, bKey, forwardCaller) }
	b := setupLocalRobot(t, ctx, bCfg(true), logger.Sublogger("b"))
	bOpts, _, bAddr := robottestutils.CreateBaseOptionsAndListener(t)
	bOpts.FQDN = "proxy-chain-b"
	bOpts.Auth.Handlers = []config.AuthHandlerConfig{apiKeys(aKeyID, aKey)}
	test.That(t, b.StartWeb(ctx, bOpts), test.ShouldBeNil)

	aCfg := func(forwardCaller bool) *config.Config { return remoteCfg("b", bAddr, aKeyID, aKey, forwardCaller) }
	a := setupLocalRobot(t, ctx, aCfg(true), logger.Sublogger("a"))
	aOpts, _, aAddr := robottestutils.CreateBaseOptionsAndListener(t)
	aOpts.FQDN = "proxy-chain-a"
	aOpts.Auth.Handlers = []config.AuthHandlerConfig{apiKeys(memberKeyID, memberKey, outsiderKeyID, outsiderKey)}
	test.That(t, a.StartWeb(ctx, aOpts), test.ShouldBeNil)

	dialAs := func(t *testing.T, keyID, key string) rpc.ClientConn {
		t.Helper()
		conn, err := rgrpc.Dial(ctx, aAddr, logger.Sublogger("client"),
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

	// The waits also cover A and B reconnecting to their remotes after a reconfigure.
	expectAllowed := func(t *testing.T, ctx context.Context, conn rpc.ClientConn, wantChain ...string) {
		t.Helper()
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			rec.reset()
			unaryErr, streamErr := audioInCallErrors(ctx, conn, "rec", logger)
			test.That(tb, unaryErr, test.ShouldBeNil)
			test.That(tb, streamErr, test.ShouldBeNil)
			unary, stream := rec.last()
			test.That(tb, unary, test.ShouldResemble, wantChain)
			test.That(tb, stream, test.ShouldResemble, wantChain)
		})
	}
	expectDenied := func(t *testing.T, ctx context.Context, conn rpc.ClientConn) {
		t.Helper()
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			unaryErr, streamErr := audioInCallErrors(ctx, conn, "rec", logger)
			test.That(tb, status.Code(unaryErr), test.ShouldEqual, codes.PermissionDenied)
			test.That(tb, status.Code(streamErr), test.ShouldEqual, codes.PermissionDenied)
		})
	}

	t.Run("member hops A and B each append their caller", func(t *testing.T) {
		expectAllowed(t, ctx, member, label(memberKeyID), label(aKeyID))
		expectDenied(t, ctx, outsider)
	})

	t.Run("a forged label sent to A does not grant its rights", func(t *testing.T) {
		forged := metadata.AppendToOutgoingContext(ctx, rgrpc.ProxyCallerMetadataKey, label(memberKeyID))
		expectDenied(t, forged, outsider)
	})

	t.Run("C counts calls by the machine before it and the caller that started the chain", func(t *testing.T) {
		cStats := func() map[string]int64 {
			return c.(*localRobot).webSvc.ProxyCallerStats().Stats().(map[string]int64)
		}
		changedSince := func(before map[string]int64) map[string]int64 {
			changed := map[string]int64{}
			for k, v := range cStats() {
				if d := v - before[k]; d != 0 {
					changed[k] = d
				}
			}
			return changed
		}
		machine := label(bKeyID)

		before := cStats()
		unaryErr, streamErr := audioInCallErrors(ctx, member, "rec", logger)
		test.That(t, unaryErr, test.ShouldBeNil)
		test.That(t, streamErr, test.ShouldBeNil)
		test.That(t, changedSince(before), test.ShouldResemble, map[string]int64{
			machine + "." + label(memberKeyID) + ".rec.allowed": 2,
		})

		// Labels are a claim, not proof: a forged first label is counted as that caller, though
		// the call is still denied because the forger is checked too.
		before = cStats()
		forged := metadata.AppendToOutgoingContext(ctx, rgrpc.ProxyCallerMetadataKey, label(memberKeyID))
		expectDenied(t, forged, outsider)
		test.That(t, changedSince(before), test.ShouldResemble, map[string]int64{
			machine + "." + label(memberKeyID) + ".rec.rejected":  1,
			machine + "." + label(memberKeyID) + "._any.rejected": 1,
		})
	})

	t.Run("full hop A drops the chain and B labels A's key", func(t *testing.T) {
		a.Reconfigure(ctx, aCfg(false))
		defer a.Reconfigure(ctx, aCfg(true))
		expectAllowed(t, ctx, outsider, label(aKeyID))
	})

	t.Run("full hop B drops the chain", func(t *testing.T) {
		b.Reconfigure(ctx, bCfg(false))
		defer b.Reconfigure(ctx, bCfg(true))
		expectAllowed(t, ctx, outsider)
		forged := metadata.AppendToOutgoingContext(ctx, rgrpc.ProxyCallerMetadataKey, label(memberKeyID))
		expectAllowed(t, forged, outsider)
	})
}
