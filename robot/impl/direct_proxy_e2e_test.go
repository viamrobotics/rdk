package robotimpl

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/testutils"
	"google.golang.org/grpc/metadata"

	"go.viam.com/rdk/components/audioin"
	"go.viam.com/rdk/config"
	rgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

// proxyCallerRecorder records the viam-proxy-caller values of the last unary and streaming calls
// a remote's resource received.
type proxyCallerRecorder struct {
	mu     sync.Mutex
	unary  []string
	stream []string
}

func proxyCallersIn(ctx context.Context) []string {
	md, _ := metadata.FromIncomingContext(ctx)
	return md.Get(rgrpc.ProxyCallerMetadataKey)
}

func (r *proxyCallerRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unary, r.stream = nil, nil
}

func (r *proxyCallerRecorder) last() (unary, stream []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unary, r.stream
}

// recordingAudioIn records the viam-proxy-caller values of the DoCommand and GetAudio calls it
// receives.
func recordingAudioIn(name string, rec *proxyCallerRecorder) audioin.AudioIn {
	a := inject.NewAudioIn(name)
	a.DoFunc = func(ctx context.Context, _ map[string]interface{}) (map[string]interface{}, error) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.unary = proxyCallersIn(ctx)
		return map[string]interface{}{}, nil
	}
	a.GetAudioFunc = func(ctx context.Context, _ string, _ float32, _ int64, _ map[string]interface{}) (
		chan *audioin.AudioChunk, error,
	) {
		rec.mu.Lock()
		rec.stream = proxyCallersIn(ctx)
		rec.mu.Unlock()
		ch := make(chan *audioin.AudioChunk, 1)
		ch <- &audioin.AudioChunk{AudioData: []byte{1}, AudioInfo: &rutils.AudioInfo{Codec: "pcm16"}}
		close(ch)
		return ch, nil
	}
	return a
}

// forwardingAudioIn is a local resource that serves its calls by calling dep, a remote's resource.
func forwardingAudioIn(name string, dep audioin.AudioIn) audioin.AudioIn {
	a := inject.NewAudioIn(name)
	a.DoFunc = dep.DoCommand
	a.GetAudioFunc = dep.GetAudio
	return a
}

// callAudioIn makes one unary and one streaming call to the named audioin through conn.
func callAudioIn(tb testing.TB, ctx context.Context, conn rpc.ClientConn, name string, logger logging.Logger) {
	tb.Helper()
	client, err := audioin.NewClientFromConn(ctx, conn, "", audioin.Named(name), logger)
	test.That(tb, err, test.ShouldBeNil)
	defer func() {
		test.That(tb, client.Close(ctx), test.ShouldBeNil)
	}()

	_, err = client.DoCommand(ctx, map[string]interface{}{})
	test.That(tb, err, test.ShouldBeNil)

	chunks, err := client.GetAudio(ctx, "pcm16", 0, 0, nil)
	test.That(tb, err, test.ShouldBeNil)
	for range chunks {
	}
}

// TestDirectProxyCallerLabel asserts that a main machine labels calls a client makes directly to a
// remote's resource with the client's identity, over WebRTC and direct gRPC, for unary and
// streaming calls, and that it labels nothing when forward_caller is false, when the caller is
// unauthenticated, or when the call addresses a local resource that uses the remote's resource.
func TestDirectProxyCallerLabel(t *testing.T) {
	logger := logging.NewInMemoryLogger(t)
	ctx := context.Background()

	recModel := resource.DefaultModelFamily.WithModel("proxy-caller-recorder-" + uuid.NewString())
	fwdModel := resource.DefaultModelFamily.WithModel("proxy-caller-forwarder-" + uuid.NewString())
	rec := &proxyCallerRecorder{}
	resource.RegisterComponent(audioin.API, recModel, resource.Registration[audioin.AudioIn, resource.NoNativeConfig]{
		Constructor: func(_ context.Context, _ resource.Dependencies, conf resource.Config, _ logging.Logger) (audioin.AudioIn, error) {
			return recordingAudioIn(conf.Name, rec), nil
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

	remoteCfg := &config.Config{Components: []resource.Config{{Name: "rec", API: audioin.API, Model: recModel}}}
	remote := setupLocalRobot(t, ctx, remoteCfg, logger.Sublogger("remote"))
	remoteOpts, _, remoteAddr := robottestutils.CreateBaseOptionsAndListener(t)
	test.That(t, remote.StartWeb(ctx, remoteOpts), test.ShouldBeNil)

	mainCfg := func(forwardCaller bool, prefix string) *config.Config {
		cfg := &config.Config{
			Remotes: []config.Remote{{
				Name:          "remote",
				Address:       remoteAddr,
				Insecure:      true,
				ForwardCaller: forwardCaller,
				Prefix:        prefix,
			}},
			Components: []resource.Config{{
				Name:      "fwd",
				API:       audioin.API,
				Model:     fwdModel,
				DependsOn: []string{prefix + "rec"},
			}},
		}
		test.That(t, cfg.Ensure(false, logger), test.ShouldBeNil)
		return cfg
	}

	keyID, key := uuid.NewString(), utils.RandomAlphaString(32)
	startMain := func(withAuth bool) (string, func(*config.Config)) {
		main := setupLocalRobot(t, ctx, mainCfg(true, ""), logger.Sublogger("main"))
		opts, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
		if withAuth {
			opts.FQDN = "direct-proxy-test"
			opts.Auth.Handlers = []config.AuthHandlerConfig{{
				Type:   rpc.CredentialsTypeAPIKey,
				Config: rutils.AttributeMap{keyID: key, "keys": []string{keyID}},
			}}
		}
		test.That(t, main.StartWeb(ctx, opts), test.ShouldBeNil)
		return addr, func(cfg *config.Config) { main.Reconfigure(ctx, cfg) }
	}

	dial := func(t *testing.T, addr string, transport rpc.DialOption, withAuth bool) rpc.ClientConn {
		t.Helper()
		opts := []rpc.DialOption{transport, rpc.WithAllowInsecureWithCredentialsDowngrade()}
		if withAuth {
			opts = append(opts, rutils.WithEntityCredentials(keyID,
				rpc.Credentials{Type: rpc.CredentialsTypeAPIKey, Payload: key}))
		} else {
			opts = append(opts, rpc.WithInsecure())
		}
		conn, err := rgrpc.Dial(ctx, addr, logger.Sublogger("client"), opts...)
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { test.That(t, conn.Close(), test.ShouldBeNil) })
		return conn
	}

	// expectLabels calls name through conn and asserts the labels the remote's resource received.
	expectLabels := func(t *testing.T, conn rpc.ClientConn, name string, want []string) {
		t.Helper()
		rec.reset()
		// The main machine connects to the remote and builds the local resource asynchronously.
		testutils.WaitForAssertion(t, func(tb testing.TB) {
			tb.Helper()
			callAudioIn(tb, ctx, conn, name, logger)
		})
		unary, stream := rec.last()
		test.That(t, unary, test.ShouldResemble, want)
		test.That(t, stream, test.ShouldResemble, want)
	}

	authedAddr, reconfigureAuthed := startMain(true)
	label := []string{"api-key-id/" + keyID}

	for _, tc := range []struct {
		name      string
		transport rpc.DialOption
	}{
		{"webrtc", rpc.WithDisableDirectGRPC()},
		{"grpc", rpc.WithForceDirectGRPC()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dial(t, authedAddr, tc.transport, true)
			test.That(t, conn.PeerConn() != nil, test.ShouldEqual, tc.name == "webrtc")

			t.Run("direct call to the remote's resource is labeled", func(t *testing.T) {
				expectLabels(t, conn, "rec", label)
			})
			t.Run("local resource using the remote's resource is not labeled", func(t *testing.T) {
				expectLabels(t, conn, "fwd", nil)
			})
		})
	}

	t.Run("nothing is labeled when forward_caller is false", func(t *testing.T) {
		reconfigureAuthed(mainCfg(false, ""))
		defer reconfigureAuthed(mainCfg(true, ""))
		conn := dial(t, authedAddr, rpc.WithForceDirectGRPC(), true)
		expectLabels(t, conn, "rec", nil)
		expectLabels(t, conn, "fwd", nil)
	})

	t.Run("prefixed remote resource is labeled", func(t *testing.T) {
		reconfigureAuthed(mainCfg(true, "pfx-"))
		defer reconfigureAuthed(mainCfg(true, ""))
		conn := dial(t, authedAddr, rpc.WithForceDirectGRPC(), true)
		expectLabels(t, conn, "pfx-rec", label)
		expectLabels(t, conn, "fwd", nil)
	})

	t.Run("unauthenticated caller is not labeled", func(t *testing.T) {
		unauthedAddr, _ := startMain(false)
		conn := dial(t, unauthedAddr, rpc.WithForceDirectGRPC(), false)
		expectLabels(t, conn, "rec", nil)
	})
}
