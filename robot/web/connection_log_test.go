package web

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/viamrobotics/webrtc/v3"
	"go.uber.org/zap/zaptest/observer"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/peer"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/testutils/inject"
)

func newTestPeerConnection(t *testing.T) *webrtc.PeerConnection {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, pc.Close(), test.ShouldBeNil) })
	return pc
}

func authedCtx(entity string) context.Context {
	return rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{Entity: entity})
}

func directCtx(ctx context.Context, port int) context.Context {
	return peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 7), Port: port}})
}

// connectionLogs drains the observed logs and returns the connection lines among them.
func connectionLogs(logs *observer.ObservedLogs) []observer.LoggedEntry {
	var entries []observer.LoggedEntry
	for _, entry := range logs.TakeAll() {
		if entry.Message == "authenticated client connected" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func TestConnectionLoggerWebRTC(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)
	cl := newConnectionLogger(logger)
	pc1, pc2 := newTestPeerConnection(t), newTestPeerConnection(t)

	// An unauthenticated RPC is not a connection by a caller.
	cl.observe(rpc.ContextWithPeerConnection(context.Background(), pc1), "/svc/Unauthenticated")
	test.That(t, connectionLogs(logs), test.ShouldBeEmpty)

	ctx1 := rpc.ContextWithPeerConnection(rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{
		Entity:       "fusionauth-subject",
		AuthMetadata: map[string]string{"app_user_id": "u1", "email": "someone@example.com"},
	}), pc1)
	cl.observe(ctx1, "/svc/First")
	cl.observe(ctx1, "/svc/Second")

	entries := connectionLogs(logs)
	test.That(t, entries, test.ShouldHaveLength, 1)
	fields := entries[0].ContextMap()
	test.That(t, fields["method"], test.ShouldEqual, "/svc/First")
	test.That(t, fields["auth_type"], test.ShouldEqual, "app-user-id")
	test.That(t, fields["auth_id"], test.ShouldEqual, "u1")
	test.That(t, fields["email"], test.ShouldEqual, "someone@example.com")
	_, isActivity := fields["activity"]
	test.That(t, isActivity, test.ShouldBeFalse)

	// The same caller on another connection has connected again.
	ctx2 := rpc.ContextWithPeerConnection(authedCtx("key-1"), pc2)
	cl.observe(ctx2, "/svc/First")
	cl.observe(ctx2, "/svc/Second")
	test.That(t, connectionLogs(logs), test.ShouldHaveLength, 1)

	// A closed connection is forgotten when the next one arrives.
	test.That(t, pc1.Close(), test.ShouldBeNil)
	cl.observe(rpc.ContextWithPeerConnection(authedCtx("key-1"), newTestPeerConnection(t)), "/svc/First")
	test.That(t, connectionLogs(logs), test.ShouldHaveLength, 1)
	cl.mu.RLock()
	defer cl.mu.RUnlock()
	test.That(t, cl.seen, test.ShouldHaveLength, 2)
	for key := range cl.seen {
		test.That(t, key.pc, test.ShouldNotEqual, pc1)
	}
}

func TestConnectionLoggerDirect(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)
	cl := newConnectionLogger(logger)
	now := time.Now()
	cl.now = func() time.Time { return now }

	ctx := directCtx(authedCtx("key-1"), 4321)
	cl.observe(ctx, "/svc/First")
	cl.observe(ctx, "/svc/Second")
	entries := connectionLogs(logs)
	test.That(t, entries, test.ShouldHaveLength, 1)
	fields := entries[0].ContextMap()
	test.That(t, fields["auth_type"], test.ShouldEqual, "api-key-id")
	test.That(t, fields["auth_id"], test.ShouldEqual, "key-1")
	test.That(t, fields["connection_type"], test.ShouldEqual, "grpc")
	test.That(t, fields["remote_address"], test.ShouldEqual, "10.0.0.7:4321")

	// Another caller on the same address, and the same caller on another address, are new.
	cl.observe(directCtx(authedCtx("key-2"), 4321), "/svc/First")
	cl.observe(directCtx(authedCtx("key-1"), 4322), "/svc/First")
	test.That(t, connectionLogs(logs), test.ShouldHaveLength, 2)

	// A connection still in use is logged again once its record expires, and the expired records
	// of the others are dropped.
	now = now.Add(directConnectionLogInterval)
	cl.observe(ctx, "/svc/Later")
	cl.observe(ctx, "/svc/Later")
	entries = connectionLogs(logs)
	test.That(t, entries, test.ShouldHaveLength, 1)
	test.That(t, entries[0].ContextMap()["method"], test.ShouldEqual, "/svc/Later")
	cl.mu.RLock()
	defer cl.mu.RUnlock()
	test.That(t, cl.seen, test.ShouldHaveLength, 1)
}

type contextServerStream struct {
	googlegrpc.ServerStream
	ctx context.Context
}

func (s contextServerStream) Context() context.Context { return s.ctx }

func TestConnectionLoggerInterceptors(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)
	svc, ok := New(&inject.Robot{}, logger).(*webService)
	test.That(t, ok, test.ShouldBeTrue)

	var handled int
	_, err := svc.connLogger.unaryInterceptor(
		directCtx(authedCtx("key-1"), 4321), nil, &googlegrpc.UnaryServerInfo{FullMethod: "/svc/Unary"},
		func(ctx context.Context, req any) (any, error) {
			handled++
			return nil, nil
		},
	)
	test.That(t, err, test.ShouldBeNil)
	err = svc.connLogger.streamInterceptor(
		nil, contextServerStream{ctx: directCtx(authedCtx("key-1"), 4322)}, &googlegrpc.StreamServerInfo{FullMethod: "/svc/Stream"},
		func(srv any, ss googlegrpc.ServerStream) error {
			handled++
			return nil
		},
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, handled, test.ShouldEqual, 2)

	entries := connectionLogs(logs)
	test.That(t, entries, test.ShouldHaveLength, 2)
	test.That(t, entries[0].ContextMap()["method"], test.ShouldEqual, "/svc/Unary")
	test.That(t, entries[1].ContextMap()["method"], test.ShouldEqual, "/svc/Stream")
	for _, entry := range entries {
		test.That(t, strings.HasSuffix(entry.LoggerName, ".networking.connections"), test.ShouldBeTrue)
	}
}
