package web

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/config"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
)

// exemptMethodPrefixes are gRPC service namespaces that are connection plumbing
// (authentication handshakes, WebRTC signaling, and reflection) rather than
// viam-server endpoints. Enforcing user_permissions on them could prevent clients
// from authenticating.
var exemptMethodPrefixes = []string{
	"/proto.rpc.v1.",
	"/proto.rpc.webrtc.v1.",
	"/grpc.reflection.",
}

func isExemptMethod(fullMethod string) bool {
	for _, prefix := range exemptMethodPrefixes {
		if strings.HasPrefix(fullMethod, prefix) {
			return true
		}
	}
	return false
}

const (
	// machineResource is the special resources string granting methods not associated
	// with a single resource (e.g. RobotService methods and ListStreams). Resource
	// names must begin with a letter or number, so no real resource can claim it.
	machineResource = "_machine"

	// addStreamMethod is the method that creates WebRTC video streams. It is special
	// to authorization: after it succeeds, video flows on the peer connection with no
	// further gRPC calls, so when user_permissions change, active video streams are
	// re-evaluated against this method to decide whether they may keep flowing.
	addStreamMethod = "/proto.stream.v1.StreamService/AddStream"
)

// permSet maps an allowed method to the set of resource names it may be invoked on.
type permSet map[string]map[string]bool

// userPermsAuthorizer decides whether users may invoke endpoints based on the
// user_permissions section of the machine config. A nil *userPermsAuthorizer allows
// everything.
type userPermsAuthorizer struct {
	// identityPerms is keyed by partial identities: an api-key-id user is stored as
	// Identity{Entity: id} and an app-user-id user as Identity{AppUserID: id}. Lookups
	// probe both shapes for a connected client's identity.
	identityPerms map[rdkgrpc.Identity]permSet
	defaultPerms  permSet // permissions of the "default" user; nil if none
	// fullAccess holds the identityPerms keys whose permissions cover every permission any user
	// holds; defaultFullAccess is the same for the default user. See markFullAccess.
	fullAccess        map[rdkgrpc.Identity]bool
	defaultFullAccess bool
	logger            logging.Logger
}

// newUserPermsAuthorizer returns an authorizer for the given user permissions, or nil
// if userPerms is empty (all users unrestricted).
func newUserPermsAuthorizer(userPerms []config.UserPermission, logger logging.Logger) *userPermsAuthorizer {
	if len(userPerms) == 0 {
		return nil
	}
	ra := &userPermsAuthorizer{
		identityPerms: map[rdkgrpc.Identity]permSet{},
		logger:        logger,
	}

	buildPermSet := func(permissions []config.Permission) permSet {
		perms := permSet{}
		for _, perm := range permissions {
			for _, method := range perm.AllowedMethods {
				if perms[method] == nil {
					perms[method] = map[string]bool{}
				}
				for _, res := range perm.Resources {
					perms[method][res] = true
				}
			}
		}
		return perms
	}

	for _, userPerm := range userPerms {
		users := userPerm.Users
		// Users supersedes User: an entry setting both grants only to the Users it lists.
		// An entry setting neither falls through to assign, which warns and skips it.
		if len(users) == 0 {
			users = []config.User{userPerm.User}
		}
		// Built once and shared by every user the entry names. A permSet is only read
		// after construction, so a grouped entry costs one map, not one per user.
		perms := buildPermSet(userPerm.Permissions)
		named := make(map[config.User]struct{}, len(users))
		for _, user := range users {
			// A user named twice within one entry is not a collision, only a redundancy.
			if _, duplicate := named[user]; duplicate {
				continue
			}
			named[user] = struct{}{}
			ra.assign(user, perms)
		}
	}
	ra.markFullAccess()
	return ra
}

// markFullAccess records which users hold every permission any user holds. app renders owners and
// operators as one entry granting every method on every resource, and each Member as a subset of
// that, so this tells an owner or operator from a Member without app naming roles. A Member granted
// everything is indistinguishable from an operator, and is treated as one.
func (ra *userPermsAuthorizer) markFullAccess() {
	union := permSet{}
	add := func(perms permSet) {
		for method, resources := range perms {
			if union[method] == nil {
				union[method] = map[string]bool{}
			}
			for res := range resources {
				union[method][res] = true
			}
		}
	}
	for _, perms := range ra.identityPerms {
		add(perms)
	}
	add(ra.defaultPerms)

	covers := func(perms permSet) bool {
		for method, resources := range union {
			for res := range resources {
				if !perms[method][res] {
					return false
				}
			}
		}
		return true
	}
	ra.fullAccess = map[rdkgrpc.Identity]bool{}
	for key, perms := range ra.identityPerms {
		if covers(perms) {
			ra.fullAccess[key] = true
		}
	}
	ra.defaultFullAccess = ra.defaultPerms != nil && covers(ra.defaultPerms)
}

// assign grants perms to one user. A user may be named by only one entry, so a user
// named by a second is left fully restricted until the collision is fixed.
func (ra *userPermsAuthorizer) assign(user config.User, perms permSet) {
	var key rdkgrpc.Identity
	switch user.Type {
	case config.UserTypeAPIKeyID:
		key = rdkgrpc.Identity{Entity: user.ID}
	case config.UserTypeAppUserID:
		key = rdkgrpc.Identity{AppUserID: user.ID}
	case config.UserTypeDefault:
		if ra.defaultPerms != nil {
			ra.logger.Error(
				"multiple user_permissions entries for default user; fully restricting default user until collision is fixed",
			)
			// An empty permSet fully restricts.
			ra.defaultPerms = permSet{}
			return
		}
		ra.defaultPerms = perms
		return
	default:
		ra.logger.Warnw("unknown user type in user_permissions; ignoring user",
			"type", user.Type, "id", user.ID)
		return
	}
	if _, seen := ra.identityPerms[key]; seen {
		ra.logger.Errorw(
			"multiple user_permissions entries for user; fully restricting user until collision is fixed",
			"type", user.Type, "id", user.ID,
		)
		// An empty permSet fully restricts.
		ra.identityPerms[key] = permSet{}
		return
	}
	ra.identityPerms[key] = perms
}

// permsFor returns the permissions of the given identity, or nil if the identity is
// unauthenticated or unknown with no default user configured.
func (ra *userPermsAuthorizer) permsFor(id rdkgrpc.Identity) permSet {
	if !id.Authenticated() {
		// Unauthenticated (insecure connection): fully restrict.
		return nil
	}
	if key, ok := ra.entryFor(id); ok {
		return ra.identityPerms[key]
	}
	return ra.defaultPerms
}

// entryFor returns the identityPerms key of an authenticated identity's own entry, or false if it
// has none and falls back to the default user.
func (ra *userPermsAuthorizer) entryFor(id rdkgrpc.Identity) (rdkgrpc.Identity, bool) {
	key := rdkgrpc.Identity{Entity: id.Entity}
	if _, ok := ra.identityPerms[key]; ok {
		return key, true
	}
	// The auth entity is an API key ID or a FusionAuth user ID, never an app user ID;
	// app user IDs are matched via the token's auth metadata claim.
	if id.AppUserID != "" {
		key = rdkgrpc.Identity{AppUserID: id.AppUserID}
		if _, ok := ra.identityPerms[key]; ok {
			return key, true
		}
	}
	return rdkgrpc.Identity{}, false
}

// hasFullAccess reports whether an authenticated identity holds full access (see markFullAccess).
func (ra *userPermsAuthorizer) hasFullAccess(id rdkgrpc.Identity) bool {
	if !id.Authenticated() {
		return false
	}
	if key, ok := ra.entryFor(id); ok {
		return ra.fullAccess[key]
	}
	return ra.defaultFullAccess
}

// ownPermsFor returns the permissions of a caller labeled in viam-proxy-caller metadata:
// only its own entry, or nil if it has none. A labeled caller never authenticated to this machine,
// so the default user's permissions do not apply to it.
func (ra *userPermsAuthorizer) ownPermsFor(id rdkgrpc.Identity) permSet {
	return ra.identityPerms[id]
}

// proxyCallersAllow reports whether every labeled caller may invoke fullMethod on resource.
func (ra *userPermsAuthorizer) proxyCallersAllow(caller rdkgrpc.Caller, fullMethod, resource string) bool {
	for _, id := range caller.ProxyCallers {
		if !ra.ownPermsFor(id)[fullMethod][resource] {
			return false
		}
	}
	return true
}

// allowedOnAnyResource reports whether the given caller may invoke fullMethod on at
// least one resource (including the "_machine" sentinel), with every labeled caller
// allowed on that same resource. It gates stream creation: a user with no access to a
// method at all should not be able to open its stream and receive server-pushed
// messages before the per-resource check runs, since that check needs the stream's
// first client message to learn the resource name.
func (ra *userPermsAuthorizer) allowedOnAnyResource(caller rdkgrpc.Caller, fullMethod string) bool {
	if caller.InvalidProxyCallers {
		return false
	}
	for resource := range ra.permsFor(caller.Identity)[fullMethod] {
		if ra.proxyCallersAllow(caller, fullMethod, resource) {
			return true
		}
	}
	return false
}

// allowed returns whether the given caller may invoke fullMethod: the connection's
// identity and every labeled caller must each be allowed. Requests that do not address a
// named resource (e.g. RobotService methods, ListStreams) match only grants under the
// special "_machine" resources string; requests that do address one match only grants
// naming that resource. Exemptions for connection-plumbing methods are the caller's
// responsibility.
func (ra *userPermsAuthorizer) allowed(caller rdkgrpc.Caller, fullMethod, resourceName string) bool {
	if caller.InvalidProxyCallers {
		return false
	}
	if resourceName == "" {
		resourceName = machineResource
	}
	return ra.permsFor(caller.Identity)[fullMethod][resourceName] &&
		ra.proxyCallersAllow(caller, fullMethod, resourceName)
}

// authorize returns nil if the user in ctx may invoke fullMethod.
func (ra *userPermsAuthorizer) authorize(ctx context.Context, fullMethod string, req interface{}) error {
	_, _, err := ra.authorizeCaller(ctx, fullMethod, req)
	return err
}

// authorizeCaller is authorize, also returning the caller and resource name it decided on. Both
// are zero for an exempt method.
func (ra *userPermsAuthorizer) authorizeCaller(
	ctx context.Context, fullMethod string, req interface{},
) (rdkgrpc.Caller, string, error) {
	if isExemptMethod(fullMethod) {
		return rdkgrpc.Caller{}, "", nil
	}
	resourceName := resourceNameFromRequest(fullMethod, req)
	caller, err := rdkgrpc.CallerFromContext(ctx)
	if ra.allowed(caller, fullMethod, resourceName) {
		return caller, resourceName, nil
	}
	logUnauthorized(ra.logger, caller, err, fullMethod, resourceName)
	return caller, resourceName, status.Errorf(codes.PermissionDenied,
		"user is not authorized to invoke %q on resource %q", fullMethod, resourceName)
}

// proxyCallKey returns the machine and caller parts of the stats key for a call carrying
// viam-proxy-caller metadata, or false if the call carries none. The caller is the first label,
// the one that started the chain; a label without its own user_permissions entry is counted as
// unknown, since labels are set by the client.
func (ra *userPermsAuthorizer) proxyCallKey(caller rdkgrpc.Caller) (proxyCallKey, bool) {
	if len(caller.ProxyCallers) == 0 && !caller.InvalidProxyCallers {
		return proxyCallKey{}, false
	}
	key := proxyCallKey{machine: "unauthenticated", caller: invalidProxyCallKey}
	if caller.Identity.Authenticated() {
		key.machine = rdkgrpc.ProxyCallerLabel(caller.Identity)
	}
	if !caller.InvalidProxyCallers {
		key.caller = unknownProxyCallKey
		if _, ok := ra.identityPerms[caller.ProxyCallers[0]]; ok {
			key.caller = caller.ProxyCallerLabels()[0]
		}
	}
	return key, true
}

// proxyCallResource returns the resource part of the stats key: "_machine" for a request that
// names no resource, or the name if it is a resource on this machine. Other names are counted as
// unknown, since they are set by the client.
func (svc *webService) proxyCallResource(resourceName string) string {
	if resourceName == "" {
		return machineResource
	}
	if svc.r == nil {
		return unknownProxyCallKey
	}
	if _, err := svc.r.RemoteBySimpleName(resourceName); err != nil {
		return unknownProxyCallKey
	}
	return resourceName
}

// recordProxyCall counts a user_permissions decision on a call, if it carries viam-proxy-caller
// metadata.
func (svc *webService) recordProxyCall(
	ctx context.Context, ra *userPermsAuthorizer, caller rdkgrpc.Caller, resourceName string, allowed bool,
) {
	key, ok := ra.proxyCallKey(caller)
	if !ok {
		return
	}
	key.resource = svc.proxyCallResource(resourceName)
	svc.proxyCallerStats.record(ctx, key, allowed)
}

// logUnauthorized emits a structured warning for a denied request, identifying the
// method, the resource it addressed, the caller's authorization method (type and ID,
// plus e-mail for an app-user-id caller), any labeled proxy callers, and proxyCallersErr,
// the error CallerFromContext returned for malformed labels, if any. Pass no
// resource for the stream-creation gate, which fires before the resource is known; a
// resource-scoped denial always passes one (possibly "" for a _machine method).
func logUnauthorized(
	logger logging.Logger, caller rdkgrpc.Caller, proxyCallersErr error, fullMethod string, resource ...string,
) {
	id := caller.Identity
	fields := []any{"method", fullMethod}
	if len(resource) > 0 {
		// A machine-scoped method (e.g. a RobotService method) addresses no named
		// resource; surface it as the "_machine" sentinel it was matched against.
		name := resource[0]
		if name == "" {
			name = machineResource
		}
		fields = append(fields, "resource", name)
	}
	fields = append(fields, "auth_type", id.AuthType(), "auth_id", id.AuthID())
	if id.Email != "" {
		fields = append(fields, "email", id.Email)
	}
	if len(caller.ProxyCallers) > 0 {
		fields = append(fields, "proxy_callers", caller.ProxyCallerLabels())
	}
	if caller.InvalidProxyCallers {
		fields = append(fields, "invalid_proxy_callers", true)
	}
	if proxyCallersErr != nil {
		fields = append(fields, "proxy_callers_error", proxyCallersErr.Error())
	}
	logger.Warnw("unauthorized request", fields...)
}

func resourceNameFromRequest(fullMethod string, req interface{}) string {
	if req == nil {
		return ""
	}
	parts := strings.SplitN(strings.TrimPrefix(fullMethod, "/"), "/", 2)
	if len(parts) != 2 {
		return ""
	}
	return resource.GetResourceNameFromRequest(parts[0], parts[1], req)
}

// userPermsUnaryInterceptor enforces the web service's current user_permissions on
// unary RPCs. The authorizer is looked up per request so that user_permissions
// reconfigurations apply to existing connections without a web service restart.
func (svc *webService) userPermsUnaryInterceptor(
	ctx context.Context,
	req interface{},
	info *googlegrpc.UnaryServerInfo,
	handler googlegrpc.UnaryHandler,
) (interface{}, error) {
	if ra := svc.userPermsAuth.Load(); ra != nil && !isExemptMethod(info.FullMethod) {
		caller, resourceName, err := ra.authorizeCaller(ctx, info.FullMethod, req)
		if err == nil && info.FullMethod == addStreamMethod {
			err = svc.authorizeForwardCallerStream(ra, caller.Identity, resourceName)
		}
		svc.recordProxyCall(ctx, ra, caller, resourceName, err == nil)
		if err != nil {
			return nil, err
		}
	}
	return handler(ctx, req)
}

// authorizeForwardCallerStream returns nil if id may watch the named camera's video, given that it
// may AddStream the camera on this machine. Video of a camera on a forward_caller remote is sourced
// under this machine's key and shared by every viewer, so the remote never checks the viewer. Until
// it can, only callers with full access here (owners and operators) may watch it. Only the
// connection identity is checked: AddStream is never forwarded with a caller chain, so each machine
// decides for the one directly in front of it.
func (svc *webService) authorizeForwardCallerStream(ra *userPermsAuthorizer, id rdkgrpc.Identity, name string) error {
	remote := svc.forwardCallerRemoteServing(name)
	if remote == "" || ra.hasFullAccess(id) {
		return nil
	}
	ra.logger.Warnw("unauthorized video stream: video from a forward_caller remote requires full access",
		"resource", name, "remote", remote, "auth_type", id.AuthType(), "auth_id", id.AuthID())
	return status.Errorf(codes.PermissionDenied,
		"user is not authorized to stream %q: video from remote %q requires full access to this machine", name, remote)
}

// forwardCallerRemoteServing returns the forward_caller remote serving the named resource, or "" if
// a local resource, a remote without forward_caller, or nothing serves it. A remote whose
// connection can't be found counts as forward_caller, so the gate fails closed.
func (svc *webService) forwardCallerRemoteServing(name string) string {
	if svc.r == nil || name == "" {
		return ""
	}
	remote, err := svc.r.RemoteBySimpleName(name)
	if err != nil || remote == "" {
		return ""
	}
	rr, ok := svc.r.RemoteByName(remote)
	if !ok {
		return remote
	}
	if fc, ok := rr.(interface{ ForwardCaller() bool }); ok && fc.ForwardCaller() {
		return remote
	}
	return ""
}

// userPermsStreamInterceptor enforces the web service's current user_permissions on
// streaming RPCs. Authorization happens on receipt of the stream's first message,
// since that is where the resource name lives. Streams are tracked so that a
// user_permissions reconfiguration can revoke exactly the streams whose users lost
// access.
func (svc *webService) userPermsStreamInterceptor(
	srv interface{},
	ss googlegrpc.ServerStream,
	info *googlegrpc.StreamServerInfo,
	handler googlegrpc.StreamHandler,
) error {
	// Don't even make an authz server stream if this is an authz-exempt method.
	if isExemptMethod(info.FullMethod) {
		return handler(srv, ss)
	}
	caller, err := rdkgrpc.CallerFromContext(ss.Context())
	// Reject the stream up front if the user cannot invoke this method on any resource.
	// This blocks an unauthorized user from opening the stream and receiving server-pushed
	// messages before the per-resource check (which needs the first client message) has a
	// chance to run. Users with access to some resource pass here and are still checked
	// against the specific resource on their first message.
	if ra := svc.userPermsAuth.Load(); ra != nil && !ra.allowedOnAnyResource(caller, info.FullMethod) {
		logUnauthorized(ra.logger, caller, err, info.FullMethod)
		if key, ok := ra.proxyCallKey(caller); ok {
			key.resource = anyResourceProxyCallKey
			svc.proxyCallerStats.record(ss.Context(), key, false)
		}
		return status.Errorf(codes.PermissionDenied,
			"user is not authorized to invoke %q", info.FullMethod)
	}
	ctx, cancel := context.WithCancel(ss.Context())
	defer cancel()
	authzStream := &authzServerStream{
		ServerStream: ss,
		svc:          svc,
		ctx:          ctx,
		cancel:       cancel,
		fullMethod:   info.FullMethod,
		caller:       caller,
	}
	svc.registerAuthzStream(authzStream)
	// The handler invocation spans the stream's entire lifetime, so unregistration happens
	// once the stream is closed.
	defer svc.unregisterAuthzStream(authzStream)
	return handler(srv, authzStream)
}

// authzServerStream wraps a server stream to authorize its first message and to
// support revocation when user_permissions change mid-stream.
type authzServerStream struct {
	googlegrpc.ServerStream
	svc        *webService
	ctx        context.Context
	cancel     context.CancelFunc
	fullMethod string
	caller     rdkgrpc.Caller

	mu           sync.Mutex
	checked      bool
	resourceName string

	revoked atomic.Bool
}

func (ss *authzServerStream) Context() context.Context {
	return ss.ctx
}

// revoke marks the stream as unauthorized and cancels its context. Handlers
// observing the context exit promptly; any later message on the stream errors.
func (ss *authzServerStream) revoke() {
	ss.revoked.Store(true)
	ss.cancel()
}

func (ss *authzServerStream) revokedErr() error {
	return status.Errorf(codes.PermissionDenied,
		"user is no longer authorized to invoke %q", ss.fullMethod)
}

// firstMessageInfo returns whether the first message has been authorized yet and
// the resource name it carried.
func (ss *authzServerStream) firstMessageInfo() (bool, string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.checked, ss.resourceName
}

func (ss *authzServerStream) RecvMsg(m interface{}) error {
	if ss.revoked.Load() {
		return ss.revokedErr()
	}
	if err := ss.ServerStream.RecvMsg(m); err != nil {
		return err
	}

	ss.mu.Lock()
	first := !ss.checked
	if first {
		ss.checked = true
		ss.resourceName = resourceNameFromRequest(ss.fullMethod, m)
	}
	resourceName := ss.resourceName
	ss.mu.Unlock()

	// If this is the first message and the resource/method combo is not allowed for this
	// user, revoke the stream and return a permission denied error.
	if first {
		if ra := ss.svc.userPermsAuth.Load(); ra != nil {
			allowed := ra.allowed(ss.caller, ss.fullMethod, resourceName)
			ss.svc.recordProxyCall(ss.ctx, ra, ss.caller, resourceName, allowed)
			if !allowed {
				logUnauthorized(ra.logger, ss.caller, nil, ss.fullMethod, resourceName)
				ss.revoke()
				return status.Errorf(codes.PermissionDenied,
					"user is not authorized to invoke %q on resource %q", ss.fullMethod, resourceName)
			}
		}
	}
	// If this is NOT the first message, the stream was initially authorized but a
	// revocation could have made it invalid.
	if ss.revoked.Load() {
		return ss.revokedErr()
	}
	return nil
}

func (ss *authzServerStream) SendMsg(m interface{}) error {
	// Do not allow sending on a revoked stream (the permission denied error or a context
	// canceled error should eventually reach the user).
	if ss.revoked.Load() {
		return ss.revokedErr()
	}
	return ss.ServerStream.SendMsg(m)
}
