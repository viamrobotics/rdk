package grpc

import (
	"context"
	"fmt"
	"testing"

	"go.viam.com/test"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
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

	t.Run("appends the caller to the received chain", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(incomingWithProxyCallers("app-user-id/origin", "api-key-id/hop1"))
		call.Set("remote1", caller)
		unary, stream := outgoingProxyCallers(t, ctx, "remote1")
		want := []string{"app-user-id/origin", "api-key-id/hop1", "api-key-id/key-id"}
		test.That(t, unary, test.ShouldResemble, want)
		test.That(t, stream, test.ShouldResemble, want)
	})

	t.Run("a forged label cannot replace the caller", func(t *testing.T) {
		ctx, call := ContextWithDirectProxyCall(incomingWithProxyCallers("api-key-id/victim"))
		call.Set("remote1", caller)
		unary, _ := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldResemble, []string{"api-key-id/victim", "api-key-id/key-id"})
	})

	t.Run("a received chain is not forwarded on an unmarked call", func(t *testing.T) {
		ctx, _ := ContextWithDirectProxyCall(incomingWithProxyCallers("api-key-id/hop1"))
		unary, stream := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldBeEmpty)
		test.That(t, stream, test.ShouldBeEmpty)
	})

	t.Run("chain length limit", func(t *testing.T) {
		chainOf := func(n int) []string {
			labels := make([]string, n)
			for i := range labels {
				labels[i] = fmt.Sprintf("api-key-id/hop%d", i)
			}
			return labels
		}

		ctx, call := ContextWithDirectProxyCall(incomingWithProxyCallers(chainOf(MaxProxyCallerChain - 1)...))
		call.Set("remote1", caller)
		unary, _ := outgoingProxyCallers(t, ctx, "remote1")
		test.That(t, unary, test.ShouldHaveLength, MaxProxyCallerChain)

		ctx, call = ContextWithDirectProxyCall(incomingWithProxyCallers(chainOf(MaxProxyCallerChain)...))
		call.Set("remote1", caller)
		noop := func(context.Context, string, interface{}, interface{}, *googlegrpc.ClientConn, ...googlegrpc.CallOption) error {
			t.Fatal("a chain over the limit must not be sent")
			return nil
		}
		err := ProxyCallerUnaryClientInterceptor("remote1")(ctx, "/svc/Method", nil, nil, nil, noop)
		test.That(t, status.Code(err), test.ShouldEqual, codes.PermissionDenied)
		_, err = ProxyCallerStreamClientInterceptor("remote1")(ctx, &googlegrpc.StreamDesc{}, nil, "/svc/Method",
			func(context.Context, *googlegrpc.StreamDesc, *googlegrpc.ClientConn, string,
				...googlegrpc.CallOption,
			) (googlegrpc.ClientStream, error) {
				t.Fatal("a chain over the limit must not be sent")
				return nil, nil
			})
		test.That(t, status.Code(err), test.ShouldEqual, codes.PermissionDenied)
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
