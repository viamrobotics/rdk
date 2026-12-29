package grpc

import (
	"context"
	"slices"
	"sync/atomic"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// ProxyCallerMetadataKey is the outgoing metadata key that labels a direct-proxy call with the
// identity of the caller it is made on behalf of, as "<USER_TYPE>/<ID>" (e.g. "api-key-id/<id>").
const ProxyCallerMetadataKey = "viam-proxy-caller"

// StreamCheckOnlyMetadataKey makes a StreamService/AddStream call check-only: the machine
// authorizes the caller as for AddStream, asks its forward_caller remotes the same, and answers
// without adding a stream.
const StreamCheckOnlyMetadataKey = "viam-stream-check-only"

// IsStreamCheckOnly reports whether the incoming request in ctx is a check-only AddStream.
func IsStreamCheckOnly(ctx context.Context) bool {
	md, _ := metadata.FromIncomingContext(ctx)
	return len(md.Get(StreamCheckOnlyMetadataKey)) > 0
}

// MaxProxyCallerChain is the most viam-proxy-caller values a call may carry.
const MaxProxyCallerChain = 8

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
	remote  string
	callers []string
}

// DirectProxyCall records that a request directly addresses a remote's resource, and on whose
// behalf.
type DirectProxyCall struct {
	// upstream is the viam-proxy-caller chain the request arrived with.
	upstream []string
	target   atomic.Pointer[directProxyTarget]
}

// ContextWithDirectProxyCall returns a context carrying an unset DirectProxyCall. ctx must be the
// incoming request's context, so that the chain it arrived with is carried forward.
func ContextWithDirectProxyCall(ctx context.Context) (context.Context, *DirectProxyCall) {
	md, _ := metadata.FromIncomingContext(ctx)
	call := &DirectProxyCall{upstream: slices.Clone(md.Get(ProxyCallerMetadataKey))}
	return context.WithValue(ctx, directProxyContextKey{}, call), call
}

// ContextWithProxyCaller returns ctx marked as a direct-proxy call to remote on behalf of caller,
// carrying the chain caller arrived with. Unlike ContextWithDirectProxyCall, the chain comes from
// caller rather than ctx's incoming metadata, so it serves calls made on a caller's behalf outside
// that caller's request.
func ContextWithProxyCaller(ctx context.Context, remote string, caller Caller) context.Context {
	call := &DirectProxyCall{upstream: caller.ProxyCallerLabels()}
	call.Set(remote, caller.Identity)
	return context.WithValue(ctx, directProxyContextKey{}, call)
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

// Set records that the request addresses a resource served by remote on behalf of caller, who is
// appended to the chain the request arrived with. It is a no-op on a nil call, for a local resource
// (empty remote), or for an unauthenticated caller.
func (c *DirectProxyCall) Set(remote string, caller Identity) {
	if c == nil || remote == "" {
		return
	}
	label := ProxyCallerLabel(caller)
	if label == "" {
		return
	}
	callers := append(slices.Clip(c.upstream), label)
	c.target.Store(&directProxyTarget{remote: remote, callers: callers})
}

// proxyCallersFor returns the caller chain to send to remote, if ctx is a direct-proxy call to it.
func proxyCallersFor(ctx context.Context, remote string) ([]string, error) {
	call := DirectProxyCallFromContext(ctx)
	if call == nil {
		return nil, nil
	}
	target := call.target.Load()
	if target == nil || target.remote != remote {
		return nil, nil
	}
	if len(target.callers) > MaxProxyCallerChain {
		return nil, status.Errorf(codes.PermissionDenied,
			"%s chain is longer than %d", ProxyCallerMetadataKey, MaxProxyCallerChain)
	}
	return target.callers, nil
}

func withProxyCallers(ctx context.Context, remote string) (context.Context, error) {
	callers, err := proxyCallersFor(ctx, remote)
	if err != nil {
		return nil, err
	}
	for _, caller := range callers {
		ctx = metadata.AppendToOutgoingContext(ctx, ProxyCallerMetadataKey, caller)
	}
	return ctx, nil
}

// ProxyCallerUnaryClientInterceptor labels unary calls to remote that are direct-proxy calls with
// the caller chain, and refuses them if the chain is longer than MaxProxyCallerChain.
func ProxyCallerUnaryClientInterceptor(remote string) googlegrpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply interface{},
		cc *googlegrpc.ClientConn,
		invoker googlegrpc.UnaryInvoker,
		opts ...googlegrpc.CallOption,
	) error {
		ctx, err := withProxyCallers(ctx, remote)
		if err != nil {
			return err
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
		ctx, err := withProxyCallers(ctx, remote)
		if err != nil {
			return nil, err
		}
		return streamer(ctx, desc, cc, method, opts...)
	}
}
