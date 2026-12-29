package server_test

import (
	"context"
	"io"
	"net"
	"testing"

	pb "go.viam.com/api/robot/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc"

	"go.viam.com/rdk/config"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/robot/server"
	"go.viam.com/rdk/testutils/inject"
)

// tunnelStream opens a tunnel to port and then ends the stream.
type tunnelStream struct {
	grpc.ServerStream
	ctx  context.Context
	port uint32
	sent bool
}

func (s *tunnelStream) Context() context.Context { return s.ctx }

func (s *tunnelStream) Recv() (*pb.TunnelRequest, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return &pb.TunnelRequest{DestinationPort: s.port}, nil
}

func (s *tunnelStream) Send(*pb.TunnelResponse) error { return nil }

func TestTunnelAudit(t *testing.T) {
	//nolint: noctx
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	defer listener.Close()
	//nolint:forcetypeassert
	port := listener.Addr().(*net.TCPAddr).Port

	logger, _ := logging.NewObservedTestLogger(t)
	activityLogs := logging.NewObservedActivityLogger(t, logger)
	injectRobot := &inject.Robot{
		LoggerFunc: func() logging.Logger { return logger },
		ListTunnelsFunc: func(ctx context.Context) ([]config.TrafficTunnelEndpoint, error) {
			return []config.TrafficTunnelEndpoint{{Port: port}}, nil
		},
	}
	srv := server.New(injectRobot)
	ctx := rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{Entity: "key-1"})

	t.Run("allowed port", func(t *testing.T) {
		test.That(t, srv.Tunnel(&tunnelStream{ctx: ctx, port: uint32(port)}), test.ShouldBeNil)

		events := activityLogs.TakeAll()
		test.That(t, events, test.ShouldHaveLength, 2)
		opened, closed := events[0].ContextMap(), events[1].ContextMap()
		test.That(t, opened["activity"], test.ShouldEqual, "tunnel")
		test.That(t, opened["event"], test.ShouldEqual, "open")
		test.That(t, opened["port"], test.ShouldEqual, port)
		test.That(t, opened["auth_type"], test.ShouldEqual, "api-key-id")
		test.That(t, opened["auth_id"], test.ShouldEqual, "key-1")
		test.That(t, opened["audit_id"], test.ShouldNotBeEmpty)
		test.That(t, closed["event"], test.ShouldEqual, "close")
		test.That(t, closed["audit_id"], test.ShouldEqual, opened["audit_id"])
		test.That(t, closed["auth_id"], test.ShouldEqual, "key-1")
		test.That(t, closed["duration_s"], test.ShouldNotBeNil)
	})

	t.Run("port that is not a tunnel endpoint", func(t *testing.T) {
		err := srv.Tunnel(&tunnelStream{ctx: ctx, port: 1})
		test.That(t, err, test.ShouldNotBeNil)

		events := activityLogs.TakeAll()
		test.That(t, events, test.ShouldHaveLength, 1)
		rejected := events[0].ContextMap()
		test.That(t, rejected["event"], test.ShouldEqual, "reject")
		test.That(t, rejected["port"], test.ShouldEqual, 1)
		test.That(t, rejected["auth_id"], test.ShouldEqual, "key-1")
	})
}
