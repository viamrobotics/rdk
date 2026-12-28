package web

import (
	"context"
	"sync"
	"time"

	"github.com/viamrobotics/webrtc/v3"
	"go.viam.com/utils/rpc"
	googlegrpc "google.golang.org/grpc"

	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/robot/client"
)

// directConnectionLogInterval is how long a direct gRPC caller stays recorded as connected.
const directConnectionLogInterval = time.Hour

// connectionKey identifies a connection by an authenticated caller. A WebRTC connection is
// identified by its peer connection. A direct gRPC connection exposes no connection object, so it
// is identified by the caller's remote address, which is set only when pc is nil.
type connectionKey struct {
	pc         *webrtc.PeerConnection
	remoteAddr string
	authType   string
	authID     string
}

// connectionLogger logs the caller of the first authenticated RPC on each connection.
//
// A WebRTC connection is logged exactly once. A direct gRPC connection has no unique
// identifier and does not notify us when it closes, so we key on its remote address
// and expire it after [directConnectionLogInterval]. A connection that outlives the
// interval is logged again at most once per interval.
type connectionLogger struct {
	logger logging.Logger
	now    func() time.Time
	mu     sync.RWMutex
	seen   map[connectionKey]time.Time
}

func newConnectionLogger(logger logging.Logger) *connectionLogger {
	return &connectionLogger{
		logger: logger,
		now:    time.Now,
		seen:   map[connectionKey]time.Time{},
	}
}

// observe logs the caller of the RPC carried by ctx if it is the first authenticated RPC on its
// connection.
func (cl *connectionLogger) observe(ctx context.Context, fullMethod string) {
	id := rdkgrpc.IdentityFromContext(ctx)
	if !id.Authenticated() {
		return
	}
	key := connectionKey{authType: id.AuthType(), authID: id.AuthID()}
	if pc, ok := rpc.ContextPeerConnection(ctx); ok && pc != nil {
		key.pc = pc
	} else {
		key.remoteAddr = rpc.PeerConnectionInfoFromContext(ctx).RemoteAddress
	}

	now := cl.now()
	cl.mu.RLock()
	loggedAt, seen := cl.seen[key]
	cl.mu.RUnlock()
	if seen && !key.expired(loggedAt, now) {
		return
	}

	cl.mu.Lock()
	if loggedAt, seen = cl.seen[key]; seen && !key.expired(loggedAt, now) {
		cl.mu.Unlock()
		return
	}
	// Connections end without notice, so we pay the cost of cleaning up expired
	// entries while we already hold the lock here.
	for other, otherLoggedAt := range cl.seen {
		if other.expired(otherLoggedAt, now) {
			delete(cl.seen, other)
		}
	}
	cl.seen[key] = now
	cl.mu.Unlock()

	fields := append(rdkgrpc.AuditLogFields(ctx), "method", fullMethod)
	if clientInfo, ok := client.GetViamClientInfo(ctx); ok {
		fields = append(fields, "client", clientInfo)
	}
	cl.logger.Infow("authenticated client connected", fields...)
}

// expired returns whether a connection logged at loggedAt should no longer be remembered at now.
func (k connectionKey) expired(loggedAt, now time.Time) bool {
	if k.pc != nil {
		return pcIsClosed(k.pc)
	}
	return now.Sub(loggedAt) >= directConnectionLogInterval
}

func (cl *connectionLogger) unaryInterceptor(
	ctx context.Context, req any, info *googlegrpc.UnaryServerInfo, handler googlegrpc.UnaryHandler,
) (any, error) {
	cl.observe(ctx, info.FullMethod)
	return handler(ctx, req)
}

func (cl *connectionLogger) streamInterceptor(
	srv any, ss googlegrpc.ServerStream, info *googlegrpc.StreamServerInfo, handler googlegrpc.StreamHandler,
) error {
	cl.observe(ss.Context(), info.FullMethod)
	return handler(srv, ss)
}
