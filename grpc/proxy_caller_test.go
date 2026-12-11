package grpc

import (
	"context"
	"testing"

	"go.viam.com/test"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestProxyCallerLabel(t *testing.T) {
	test.That(t, ProxyCallerLabel(Identity{}), test.ShouldEqual, "")
	test.That(t, ProxyCallerLabel(Identity{Entity: "key-id"}), test.ShouldEqual, "api-key-id/key-id")
	test.That(t,
		ProxyCallerLabel(Identity{Entity: "fusionauth-id", AppUserID: "app-user"}),
		test.ShouldEqual, "app-user-id/app-user")
}

// outgoingProxyCallers runs both interceptors for remote on ctx and returns the viam-proxy-caller
// values each would send.
func outgoingProxyCallers(t *testing.T, ctx context.Context, remote string) (unary, stream []string) {
	t.Helper()
	err := ProxyCallerUnaryClientInterceptor(remote)(ctx, "/svc/Method", nil, nil, nil,
		func(ctx context.Context, _ string, _, _ interface{}, _ *googlegrpc.ClientConn, _ ...googlegrpc.CallOption) error {
			md, _ := metadata.FromOutgoingContext(ctx)
			unary = md.Get(ProxyCallerMetadataKey)
			return nil
		})
	test.That(t, err, test.ShouldBeNil)
	_, err = ProxyCallerStreamClientInterceptor(remote)(ctx, &googlegrpc.StreamDesc{}, nil, "/svc/Method",
		func(ctx context.Context, _ *googlegrpc.StreamDesc, _ *googlegrpc.ClientConn, _ string,
			_ ...googlegrpc.CallOption,
		) (googlegrpc.ClientStream, error) {
			md, _ := metadata.FromOutgoingContext(ctx)
			stream = md.Get(ProxyCallerMetadataKey)
			return nil, nil
		})
	test.That(t, err, test.ShouldBeNil)
	return unary, stream
}

func TestProxyCallerClientInterceptors(t *testing.T) {
	caller := Identity{Entity: "key-id"}

	t.Run("labels a direct-proxy call to the matching remote", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("remote1", caller)
		unary, stream := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldResemble, []string{"api-key-id/key-id"})
		test.That(t, stream, test.ShouldResemble, []string{"api-key-id/key-id"})
	})

	t.Run("does not label a call to another remote", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("remote1", caller)
		unary, stream := outgoingProxyCallers(t, ctx, "remote2")
		test.That(t, unary, test.ShouldBeEmpty)
		test.That(t, stream, test.ShouldBeEmpty)
	})

	t.Run("does not label an unmarked call", func(t *testing.T) {
		unary, stream := outgoingProxyCallers(t, context.Background(), "remote1")
		test.That(t, unary, test.ShouldBeEmpty)
		test.That(t, stream, test.ShouldBeEmpty)

		ctx, _ := ContextWithDirectProxyCall(context.Background())
		unary, stream = outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldBeEmpty)
		test.That(t, stream, test.ShouldBeEmpty)
	})

	t.Run("does not label an unauthenticated caller", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("remote1", Identity{})
		unary, stream := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldBeEmpty)
		test.That(t, stream, test.ShouldBeEmpty)
	})

	t.Run("does not label a local resource call", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("", caller)
		unary, _ := outgoingProxyCallers(t, ctx, "")
		test.That(t, unary, test.ShouldBeEmpty)
	})

	t.Run("an empty set does not block a later real set", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("", caller)
		call.Set("remote1", caller)
		unary, _ := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldResemble, []string{"api-key-id/key-id"})
	})

	t.Run("an unauthenticated set does not block a later real set", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("remote1", Identity{})
		call.Set("remote1", caller)
		unary, _ := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldResemble, []string{"api-key-id/key-id"})
	})

	t.Run("does not label a call made without the direct-proxy call", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(context.Background())
		call.Set("remote1", caller)
		own := ContextWithoutDirectProxyCall(ctx)
		test.That(t, DirectProxyCallFromContext(own), test.ShouldBeNil)
		unary, stream := outgoingProxyCallers(t, own, "remote1")
		test.That(t, unary, test.ShouldBeEmpty)
		test.That(t, stream, test.ShouldBeEmpty)

		unary, _ = outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldResemble, []string{"api-key-id/key-id"})
	})
}
