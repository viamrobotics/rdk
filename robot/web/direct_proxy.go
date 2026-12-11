package web

import (
	"context"
	"sync/atomic"

	googlegrpc "google.golang.org/grpc"

	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/robot"
)

// remoteTargetedBy returns the configured remote serving the resource that req addresses, or "" if
// it addresses a local resource or none. A remote resource is detected whether the caller names it
// bare or with its configured prefix.
func (svc *webService) remoteTargetedBy(fullMethod string, req interface{}) string {
	name := resourceNameFromRequest(fullMethod, req)
	if name == "" {
		return ""
	}
	// Only resource APIs address a resource by name. Other services' requests can carry a camera's
	// name too (StreamService's AddStream, GetStreamOptions), and the calls this machine then makes
	// to that camera on its own behalf must not be labeled with the caller.
	if _, _, err := robot.TypeAndMethodDescFromMethod(svc.r, fullMethod); err != nil {
		return ""
	}
	remote, err := svc.r.RemoteBySimpleName(name)
	if err != nil {
		return ""
	}
	return remote
}

// directProxyUnaryInterceptor marks authenticated unary requests that directly address a remote's
// resource, so that connections to remotes with forward_caller set label them with the caller.
// Requests to local resources are never marked, even if those resources call the remote.
func (svc *webService) directProxyUnaryInterceptor(
	ctx context.Context,
	req interface{},
	info *googlegrpc.UnaryServerInfo,
	handler googlegrpc.UnaryHandler,
) (interface{}, error) {
	id := rdkgrpc.IdentityFromContext(ctx)
	if !id.Authenticated() {
		return handler(ctx, req)
	}
	if remote := svc.remoteTargetedBy(info.FullMethod, req); remote != "" {
		var call *rdkgrpc.DirectProxyCall
		ctx, call = rdkgrpc.ContextWithDirectProxyCall(ctx)
		call.Set(remote, id)
	}
	return handler(ctx, req)
}

// directProxyStreamInterceptor is the streaming counterpart of directProxyUnaryInterceptor. A
// stream names its resource in its first message, so the mark is attached up front and set when
// that message arrives, which is before a handler can look up the resource it would call.
// foreignServiceHandler receives untyped messages and sets the mark itself.
func (svc *webService) directProxyStreamInterceptor(
	srv interface{},
	ss googlegrpc.ServerStream,
	info *googlegrpc.StreamServerInfo,
	handler googlegrpc.StreamHandler,
) error {
	id := rdkgrpc.IdentityFromContext(ss.Context())
	if !id.Authenticated() {
		return handler(srv, ss)
	}
	ctx, call := rdkgrpc.ContextWithDirectProxyCall(ss.Context())
	return handler(srv, &directProxyServerStream{
		ServerStream: ss,
		ctx:          ctx,
		svc:          svc,
		fullMethod:   info.FullMethod,
		call:         call,
		id:           id,
	})
}

type directProxyServerStream struct {
	googlegrpc.ServerStream
	ctx        context.Context
	svc        *webService
	fullMethod string
	call       *rdkgrpc.DirectProxyCall
	id         rdkgrpc.Identity
	received   atomic.Bool
}

func (ss *directProxyServerStream) Context() context.Context {
	return ss.ctx
}

// RecvMsg sets the mark from the first message only, since that is where a stream names its
// resource. Until then the stream is unmarked, so nothing it sends to a remote is labeled; handlers
// read the first message before calling the resource, so the forwarded call carries the label.
func (ss *directProxyServerStream) RecvMsg(m interface{}) error {
	if err := ss.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if ss.received.CompareAndSwap(false, true) {
		ss.call.Set(ss.svc.remoteTargetedBy(ss.fullMethod, m), ss.id)
	}
	return nil
}
