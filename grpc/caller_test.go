package grpc

import (
	"context"
	"fmt"
	"testing"

	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc/metadata"
)

func incomingWithProxyCallers(labels ...string) context.Context {
	ctx := rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{Entity: "machine-key"})
	md := metadata.MD{}
	for _, label := range labels {
		md.Append(ProxyCallerMetadataKey, label)
	}
	return metadata.NewIncomingContext(ctx, md)
}

func TestCallerFromContext(t *testing.T) {
	machine := Identity{Entity: "machine-key"}

	t.Run("no labels", func(t *testing.T) {
		caller, err := CallerFromContext(incomingWithProxyCallers())
		test.That(t, err, test.ShouldBeNil)
		test.That(t, caller, test.ShouldResemble, Caller{Identity: machine})
	})

	t.Run("labels are parsed in order, keyed like user_permissions", func(t *testing.T) {
		caller, err := CallerFromContext(incomingWithProxyCallers("app-user-id/u1", "api-key-id/k1"))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, caller, test.ShouldResemble, Caller{
			Identity:     machine,
			ProxyCallers: []Identity{{AppUserID: "u1"}, {Entity: "k1"}},
		})
		test.That(t, caller.ProxyCallerLabels(), test.ShouldResemble, []string{"app-user-id/u1", "api-key-id/k1"})
	})

	t.Run("chain length limit", func(t *testing.T) {
		labels := make([]string, MaxProxyCallerChain+1)
		for i := range labels {
			labels[i] = fmt.Sprintf("api-key-id/hop%d", i)
		}
		caller, err := CallerFromContext(incomingWithProxyCallers(labels[:MaxProxyCallerChain]...))
		test.That(t, err, test.ShouldBeNil)
		test.That(t, caller.ProxyCallers, test.ShouldHaveLength, MaxProxyCallerChain)

		caller, err = CallerFromContext(incomingWithProxyCallers(labels...))
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, caller.InvalidProxyCallers, test.ShouldBeTrue)
		test.That(t, caller.ProxyCallers, test.ShouldBeEmpty)
	})

	for _, label := range []string{"api-key-id", "api-key-id/", "default/x", "unknown/x", ""} {
		t.Run("invalid label "+label, func(t *testing.T) {
			caller, err := CallerFromContext(incomingWithProxyCallers("api-key-id/k1", label))
			test.That(t, err, test.ShouldNotBeNil)
			test.That(t, caller.InvalidProxyCallers, test.ShouldBeTrue)
			test.That(t, caller.Identity, test.ShouldResemble, machine)
		})
	}
}
