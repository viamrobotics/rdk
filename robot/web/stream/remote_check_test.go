package webstream

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/viamrobotics/webrtc/v3"
	"go.viam.com/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/web/stream/state"
)

func TestVersionHonorsStreamCheck(t *testing.T) {
	for _, tc := range []struct {
		version string
		honors  bool
	}{
		{"v1.20.1", false},
		{"v1.22.0", false},
		{"v1.22.0-rc0", false},
		{"v0.99.0", false},
		{"v1.23.0", true},
		{"v1.23.0-rc0", true},
		{"v1.24.2", true},
		{"v2.0.0", true},
		{"1.23.0", true},
		{"1.22.3", false},
		{"v1.21.1-dev.12-abcdef012", true},
		{"dev-abcdef012", true},
		{"dev-unknown", true},
		{"", true},
		{"unknown", true},
		{"v1.x.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			test.That(t, versionHonorsStreamCheck(tc.version), test.ShouldEqual, tc.honors)
		})
	}
}

type versionRobot struct {
	robot.Robot
	mu      sync.Mutex
	version string
	err     error
	calls   int
}

func (r *versionRobot) Version(context.Context) (robot.VersionResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return robot.VersionResponse{Version: r.version}, r.err
}

func TestRemoteHonorsStreamCheck(t *testing.T) {
	ctx := context.Background()
	newServer := func(t *testing.T) *Server {
		return &Server{logger: logging.NewTestLogger(t), remoteVersions: map[string]remoteVersionCheck{}}
	}

	t.Run("an old release is not asked, and the answer is cached", func(t *testing.T) {
		server := newServer(t)
		rr := &versionRobot{version: "v1.20.1"}
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeFalse)
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeFalse)
		test.That(t, rr.calls, test.ShouldEqual, 1)
	})

	t.Run("a current release and a dev build are asked", func(t *testing.T) {
		server := newServer(t)
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", &versionRobot{version: "v1.23.0"}), test.ShouldBeTrue)
		test.That(t, server.remoteHonorsStreamCheck(ctx, "c", &versionRobot{version: "dev-unknown"}), test.ShouldBeTrue)
	})

	t.Run("a remote that denies GetVersion is old and not asked", func(t *testing.T) {
		server := newServer(t)
		rr := &versionRobot{err: status.Error(codes.PermissionDenied, "no GetVersion grant")}
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeFalse)
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeFalse)
		test.That(t, rr.calls, test.ShouldEqual, 1)
	})

	t.Run("a remote whose version can't be read otherwise is asked", func(t *testing.T) {
		server := newServer(t)
		rr := &versionRobot{err: status.Error(codes.Unavailable, "reconnecting")}
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeTrue)
		rr.err = context.DeadlineExceeded
		test.That(t, server.remoteHonorsStreamCheck(ctx, "c", rr), test.ShouldBeTrue)
	})

	t.Run("an expired answer is refreshed", func(t *testing.T) {
		server := newServer(t)
		rr := &versionRobot{version: "v1.20.1"}
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeFalse)
		server.remoteVersions["b"] = remoteVersionCheck{honors: false}
		rr.version = "v1.23.0"
		test.That(t, server.remoteHonorsStreamCheck(ctx, "b", rr), test.ShouldBeTrue)
		test.That(t, rr.calls, test.ShouldEqual, 2)
	})
}

// TestRecheckRemoteViewers verifies that a re-check removes only the viewers a remote now denies,
// keeps viewers whose check fails for another reason, and asks once per camera and caller chain.
func TestRecheckRemoteViewers(t *testing.T) {
	logger := logging.NewTestLogger(t)

	newPC := func() *webrtc.PeerConnection {
		pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
		test.That(t, err, test.ShouldBeNil)
		t.Cleanup(func() { test.That(t, pc.Close(), test.ShouldBeNil) })
		return pc
	}
	newClosedState := func() *state.StreamState {
		ss := state.New(nil, nil, logger)
		test.That(t, ss.Close(), test.ShouldBeNil)
		return ss
	}
	addTrack := func(pc *webrtc.PeerConnection, streamID string) *webrtc.RTPSender {
		track, err := webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", streamID,
		)
		test.That(t, err, test.ShouldBeNil)
		sender, err := pc.AddTrack(track)
		test.That(t, err, test.ShouldBeNil)
		return sender
	}

	allowed := rdkgrpc.Caller{Identity: rdkgrpc.Identity{Entity: "allowed"}}
	revoked := rdkgrpc.Caller{Identity: rdkgrpc.Identity{Entity: "revoked"}}
	unreachable := rdkgrpc.Caller{Identity: rdkgrpc.Identity{Entity: "unreachable"}}
	// The same viewer arriving through a front machine is a different chain, which the remote
	// answers separately.
	revokedViaFront := rdkgrpc.Caller{
		Identity:     rdkgrpc.Identity{Entity: "front"},
		ProxyCallers: []rdkgrpc.Identity{{Entity: "revoked"}},
	}

	pc1, pc2 := newPC(), newPC()
	senders := map[string]*webrtc.RTPSender{
		"pc1-allowed":     addTrack(pc1, "allowed"),
		"pc1-revoked":     addTrack(pc1, "revoked"),
		"pc2-revoked":     addTrack(pc2, "revoked"),
		"pc2-unreachable": addTrack(pc2, "unreachable"),
		"pc2-front":       addTrack(pc2, "front"),
	}
	ps := func(sender string, caller rdkgrpc.Caller) *peerState {
		return &peerState{streamState: newClosedState(), senders: []*webrtc.RTPSender{senders[sender]}, authCaller: caller}
	}

	var mu sync.Mutex
	asked := map[string]int{}
	server := &Server{
		logger: logger,
		activePeerStreams: map[*webrtc.PeerConnection]map[string]*peerState{
			pc1: {
				"cam":  ps("pc1-allowed", allowed),
				"cam2": ps("pc1-revoked", revoked),
			},
			pc2: {
				"cam2": ps("pc2-revoked", revoked),
				"cam3": ps("pc2-unreachable", unreachable),
				"cam4": ps("pc2-front", revokedViaFront),
			},
		},
		remoteViewerCheck: func(_ context.Context, name string, caller rdkgrpc.Caller) error {
			mu.Lock()
			asked[viewerKey(name, caller)]++
			mu.Unlock()
			switch {
			case caller.Identity == revoked.Identity:
				return status.Error(codes.PermissionDenied, "revoked")
			case caller.Identity == unreachable.Identity:
				return status.Error(codes.Unavailable, "remote unreachable")
			case len(caller.ProxyCallers) > 0:
				return errors.New("not a gRPC status")
			default:
				return nil
			}
		},
	}

	server.recheckRemoteViewers(context.Background())

	test.That(t, asked[viewerKey("cam2", revoked)], test.ShouldEqual, 1)
	test.That(t, len(asked), test.ShouldEqual, 4)

	_, ok := server.activePeerStreams[pc1]["cam"]
	test.That(t, ok, test.ShouldBeTrue)
	test.That(t, senders["pc1-allowed"].Track(), test.ShouldNotBeNil)

	for _, removed := range []struct {
		pc     *webrtc.PeerConnection
		sender string
	}{{pc1, "pc1-revoked"}, {pc2, "pc2-revoked"}} {
		_, ok := server.activePeerStreams[removed.pc]["cam2"]
		test.That(t, ok, test.ShouldBeFalse)
		test.That(t, senders[removed.sender].Track(), test.ShouldBeNil)
	}

	for _, kept := range []struct{ name, sender string }{{"cam3", "pc2-unreachable"}, {"cam4", "pc2-front"}} {
		_, ok := server.activePeerStreams[pc2][kept.name]
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, senders[kept.sender].Track(), test.ShouldNotBeNil)
	}
}
