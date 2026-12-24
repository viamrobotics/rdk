package grpc

import (
	"context"
	"fmt"
	"net"
	"testing"

	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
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

func logFieldMap(t *testing.T, fields []any) map[string]any {
	t.Helper()
	test.That(t, len(fields)%2, test.ShouldEqual, 0)
	m := map[string]any{}
	for i := 0; i < len(fields); i += 2 {
		key, ok := fields[i].(string)
		test.That(t, ok, test.ShouldBeTrue)
		m[key] = fields[i+1]
	}
	return m
}

func TestAuditLogFields(t *testing.T) {
	t.Run("unauthenticated", func(t *testing.T) {
		fields := logFieldMap(t, AuditLogFields(context.Background()))
		test.That(t, fields, test.ShouldResemble, map[string]any{
			"auth_type":       "unauthenticated",
			"auth_id":         "",
			"connection_type": "unknown",
		})
	})

	t.Run("api key over grpc", func(t *testing.T) {
		ctx := rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{Entity: "key-1"})
		ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 7), Port: 4321}})
		fields := logFieldMap(t, AuditLogFields(ctx))
		test.That(t, fields, test.ShouldResemble, map[string]any{
			"auth_type":       AuthTypeAPIKeyID,
			"auth_id":         "key-1",
			"connection_type": "grpc",
			"remote_address":  "10.0.0.7:4321",
		})
	})

	t.Run("app user with e-mail", func(t *testing.T) {
		ctx := rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{
			Entity:       "fusionauth-subject",
			AuthMetadata: map[string]string{"app_user_id": "u1", "email": "someone@example.com"},
		})
		fields := logFieldMap(t, AuditLogFields(ctx))
		test.That(t, fields["auth_type"], test.ShouldEqual, AuthTypeAppUserID)
		test.That(t, fields["auth_id"], test.ShouldEqual, "u1")
		test.That(t, fields["email"], test.ShouldEqual, "someone@example.com")
	})

	t.Run("proxy callers", func(t *testing.T) {
		fields := logFieldMap(t, AuditLogFields(incomingWithProxyCallers("app-user-id/u1", "api-key-id/k1")))
		test.That(t, fields["auth_id"], test.ShouldEqual, "machine-key")
		test.That(t, fields["proxy_callers"], test.ShouldResemble, []string{"app-user-id/u1", "api-key-id/k1"})
		_, invalid := fields["invalid_proxy_callers"]
		test.That(t, invalid, test.ShouldBeFalse)
	})

	t.Run("malformed proxy caller", func(t *testing.T) {
		fields := logFieldMap(t, AuditLogFields(incomingWithProxyCallers("not-a-label")))
		test.That(t, fields["auth_id"], test.ShouldEqual, "machine-key")
		test.That(t, fields["invalid_proxy_callers"], test.ShouldEqual, true)
		test.That(t, fields["proxy_callers_error"], test.ShouldContainSubstring, "not-a-label")
	})
}
