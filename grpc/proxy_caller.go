package grpc

import (
	"context"
	"sync/atomic"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// ProxyCallerMetadataKey is the outgoing metadata key that labels a direct-proxy call with the
// identity of the caller it is made on behalf of, as "<USER_TYPE>/<ID>" (e.g. "api-key-id/<id>").
const ProxyCallerMetadataKey = "viam-proxy-caller"

// ProxyCallerLabel returns the viam-proxy-caller value for id, using the same user types as
// user_permissions. It returns "" for an unauthenticated identity, which is never labeled.
func ProxyCallerLabel(id Identity) string {
	if !id.Authenticated() {
		return ""
	}
	return id.AuthType() + "/" + id.AuthID()
}

type directProxyContextKey struct{}

type directProxyTarget struct {
	remote string
	caller string
}

// DirectProxyCall records that a request directly addresses a remote's resource, and on whose
// behalf.
type DirectProxyCall struct {
	target atomic.Pointer[directProxyTarget]
}

// ContextWithDirectProxyCall returns a context carrying an unset DirectProxyCall.
func ContextWithDirectProxyCall(ctx context.Context) (context.Context, *DirectProxyCall) {
	call := &DirectProxyCall{}
	return context.WithValue(ctx, directProxyContextKey{}, call), call
}

// DirectProxyCallFromContext returns the DirectProxyCall attached to ctx, or nil.
func DirectProxyCallFromContext(ctx context.Context) *DirectProxyCall {
	call, _ := ctx.Value(directProxyContextKey{}).(*DirectProxyCall)
	return call
}

// ContextWithoutDirectProxyCall returns ctx with any DirectProxyCall hidden. Use it for calls a
// machine makes on its own behalf while serving a request, such as opening state that later calls
// from every caller share, so that they are not labeled with the caller who happened to trigger
// them.
func ContextWithoutDirectProxyCall(ctx context.Context) context.Context {
	if DirectProxyCallFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, directProxyContextKey{}, (*DirectProxyCall)(nil))
}

// Set records that the request addresses a resource served by remote on behalf of caller. It is a
// no-op on a nil call, for a local resource (empty remote), or for an unauthenticated caller.
func (c *DirectProxyCall) Set(remote string, caller Identity) {
	if c == nil || remote == "" {
		return
	}
	label := ProxyCallerLabel(caller)
	if label == "" {
		return
	}
	c.target.Store(&directProxyTarget{remote: remote, caller: label})
}

// proxyCallerFor returns the caller label to send to remote, if ctx is a direct-proxy call to it.
func proxyCallerFor(ctx context.Context, remote string) (string, bool) {
	call := DirectProxyCallFromContext(ctx)
	if call == nil {
		return "", false
	}
	target := call.target.Load()
	if target == nil || target.remote != remote {
		return "", false
	}
	return target.caller, true
}

// ProxyCallerUnaryClientInterceptor labels unary calls to remote that are direct-proxy calls with
// the caller's identity. Install it only on connections whose remote config sets forward_caller.
func ProxyCallerUnaryClientInterceptor(remote string) googlegrpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply interface{},
		cc *googlegrpc.ClientConn,
		invoker googlegrpc.UnaryInvoker,
		opts ...googlegrpc.CallOption,
	) error {
		if caller, ok := proxyCallerFor(ctx, remote); ok {
			ctx = metadata.AppendToOutgoingContext(ctx, ProxyCallerMetadataKey, caller)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// ProxyCallerStreamClientInterceptor is the streaming counterpart of
// ProxyCallerUnaryClientInterceptor.
func ProxyCallerStreamClientInterceptor(remote string) googlegrpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *googlegrpc.StreamDesc,
		cc *googlegrpc.ClientConn,
		method string,
		streamer googlegrpc.Streamer,
		opts ...googlegrpc.CallOption,
	) (googlegrpc.ClientStream, error) {
		if caller, ok := proxyCallerFor(ctx, remote); ok {
			ctx = metadata.AppendToOutgoingContext(ctx, ProxyCallerMetadataKey, caller)
		}
		return streamer(ctx, desc, cc, method, opts...)
	}
}
