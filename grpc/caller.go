package grpc

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/grpc/metadata"
)

// Caller is everyone a request must be authorized as: connection and proxy-callers.
type Caller struct {
	Identity Identity
	// ProxyCallers are the labeled callers, as identityPerms lookup keys: only Entity (api-key-id)
	// or AppUserID (app-user-id) is set. They are not connection identities; Identity methods such
	// as Authenticated do not apply, and they must only be checked via ownPermsFor.
	ProxyCallers []Identity
	// InvalidProxyCallers is set as long as one proxy caller in the chain could not
	// provide a valid key-id pair.
	InvalidProxyCallers bool
}

// CallerFromContext returns the caller of the request, as well as all proxy callers recorded in the header.
func CallerFromContext(ctx context.Context) (Caller, error) {
	caller := Caller{Identity: IdentityFromContext(ctx)}
	md, _ := metadata.FromIncomingContext(ctx)
	labels := md.Get(ProxyCallerMetadataKey)
	if len(labels) > MaxProxyCallerChain {
		return Caller{Identity: caller.Identity, InvalidProxyCallers: true},
			fmt.Errorf("%s chain of %d is longer than %d", ProxyCallerMetadataKey, len(labels), MaxProxyCallerChain)
	}
	for _, label := range labels {
		id, err := parseProxyCaller(label)
		if err != nil {
			return Caller{Identity: caller.Identity, InvalidProxyCallers: true}, err
		}
		caller.ProxyCallers = append(caller.ProxyCallers, id)
	}
	return caller, nil
}

func parseProxyCaller(label string) (Identity, error) {
	userType, id, ok := strings.Cut(label, "/")
	if !ok || id == "" {
		return Identity{}, fmt.Errorf("malformed %s value %q", ProxyCallerMetadataKey, label)
	}
	switch userType {
	case AuthTypeAPIKeyID:
		return Identity{Entity: id}, nil
	case AuthTypeAppUserID:
		return Identity{AppUserID: id}, nil
	default:
		return Identity{}, fmt.Errorf("unknown user type in %s value %q", ProxyCallerMetadataKey, label)
	}
}

// ProxyCallerLabels creates a list of all proxy callers of the request.
func (c Caller) ProxyCallerLabels() []string {
	labels := make([]string, 0, len(c.ProxyCallers))
	for _, id := range c.ProxyCallers {
		if id.AppUserID != "" {
			labels = append(labels, AuthTypeAppUserID+"/"+id.AppUserID)
		} else {
			labels = append(labels, AuthTypeAPIKeyID+"/"+id.Entity)
		}
	}
	return labels
}
