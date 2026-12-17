package web

import (
	"context"
	"reflect"
	"testing"

	commonpb "go.viam.com/api/common/v1"
	camerapb "go.viam.com/api/component/camera/v1"
	robotpb "go.viam.com/api/robot/v1"
	streampb "go.viam.com/api/stream/v1"
	"go.viam.com/test"
	"go.viam.com/utils/rpc"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.viam.com/rdk/config"
	rdkgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
)

const (
	testKeyID     = "c6f77790-5405-488a-9c9c-9612402fb9b0"
	testAppUserID = "a1b2c3d4-0000-4000-8000-000000000001"
	getImages     = "/viam.component.camera.v1.CameraService/GetImages"
	getReadings   = "/viam.component.sensor.v1.SensorService/GetReadings"
	listStreams   = "/proto.stream.v1.StreamService/ListStreams"
	addStream     = "/proto.stream.v1.StreamService/AddStream"
	resourceNames = "/viam.robot.v1.RobotService/ResourceNames"
	machineStatus = "/viam.robot.v1.RobotService/GetMachineStatus"
	authenticate  = "/proto.rpc.v1.AuthService/Authenticate"
)

func ctxWithUser(user string) context.Context {
	return rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{Entity: user})
}

// ctxWithAppUserID simulates an SSO client as the auth layer presents it: the auth
// entity is the FusionAuth user ID, and the app user ID is on the entity's auth metadata.
func ctxWithAppUserID(subject, appUserID string) context.Context {
	return rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{
		Entity:       subject,
		AuthMetadata: map[string]string{"app_user_id": appUserID},
	})
}

func assertDenied(t *testing.T, err error) {
	t.Helper()
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, status.Code(err), test.ShouldEqual, codes.PermissionDenied)
}

func apiKeyUser(id string) config.User {
	return config.User{Type: config.UserTypeAPIKeyID, ID: id}
}

func appUserIDUser(id string) config.User {
	return config.User{Type: config.UserTypeAppUserID, ID: id}
}

func TestUserPermsAuthorizerNoUserPerms(t *testing.T) {
	test.That(t, newUserPermsAuthorizer(nil, logging.NewTestLogger(t)), test.ShouldBeNil)
	test.That(t, newUserPermsAuthorizer([]config.UserPermission{}, logging.NewTestLogger(t)), test.ShouldBeNil)
}

func TestUserPermsAuthorizer(t *testing.T) {
	// The same person's API key ID and app user ID are two entries sharing permissions.
	sharedPerms := []config.Permission{
		{Resources: []string{"_machine"}, AllowedMethods: []string{resourceNames, listStreams}},
		{Resources: []string{"cam1", "cam2"}, AllowedMethods: []string{getImages, addStream}},
		{Resources: []string{"sensor1"}, AllowedMethods: []string{getReadings}},
	}
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{User: apiKeyUser(testKeyID), Permissions: sharedPerms},
		{User: appUserIDUser(testAppUserID), Permissions: sharedPerms},
	}, logging.NewTestLogger(t))
	test.That(t, ra, test.ShouldNotBeNil)

	appUserCtx := ctxWithAppUserID("95ae43d3-a007-4e75-afd0-ea9317758a48", testAppUserID)
	for _, ctx := range []context.Context{ctxWithUser(testKeyID), appUserCtx} {
		// resource-scoped grants apply to every listed resource and no others
		err := ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
		test.That(t, err, test.ShouldBeNil)
		err = ra.authorize(ctx, addStream, &streampb.AddStreamRequest{Name: "cam2"})
		test.That(t, err, test.ShouldBeNil)
		assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam3"}))
		assertDenied(t, ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "cam1"}))

		// machine-scoped methods match only _machine grants
		err = ra.authorize(ctx, resourceNames, &robotpb.ResourceNamesRequest{})
		test.That(t, err, test.ShouldBeNil)
		err = ra.authorize(ctx, listStreams, &streampb.ListStreamsRequest{})
		test.That(t, err, test.ShouldBeNil)

		// ungranted machine-scoped methods are denied: no default endpoints
		assertDenied(t, ra.authorize(ctx, machineStatus, &robotpb.GetMachineStatusRequest{}))

		// auth handshake plumbing is always exempt
		err = ra.authorize(ctx, authenticate, nil)
		test.That(t, err, test.ShouldBeNil)
	}

	// unknown user with no default entry: fully restricted
	otherCtx := ctxWithUser("someone-else")
	assertDenied(t, ra.authorize(otherCtx, resourceNames, &robotpb.ResourceNamesRequest{}))
	assertDenied(t, ra.authorize(otherCtx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))

	// unauthenticated: fully restricted, but plumbing still exempt
	assertDenied(t, ra.authorize(context.Background(), resourceNames, &robotpb.ResourceNamesRequest{}))
	err := ra.authorize(context.Background(), authenticate, nil)
	test.That(t, err, test.ShouldBeNil)
}

func TestUserPermsAuthorizerMachineSentinel(t *testing.T) {
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{
			User: apiKeyUser(testKeyID),
			Permissions: []config.Permission{
				// machine-scoped method granted under a plain resource name does nothing
				{Resources: []string{"robot"}, AllowedMethods: []string{resourceNames}},
				// resource method granted under _machine does nothing for named requests
				{Resources: []string{"_machine"}, AllowedMethods: []string{getImages}},
			},
		},
	}, logging.NewTestLogger(t))

	ctx := ctxWithUser(testKeyID)
	assertDenied(t, ra.authorize(ctx, resourceNames, &robotpb.ResourceNamesRequest{}))
	assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
}

func TestUserPermsAuthorizerDefaultUser(t *testing.T) {
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{
			User:        apiKeyUser(testKeyID),
			Permissions: []config.Permission{{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}}},
		},
		{
			User: config.User{Type: config.UserTypeDefault},
			Permissions: []config.Permission{
				{Resources: []string{"_machine"}, AllowedMethods: []string{resourceNames}},
				{Resources: []string{"sensor1"}, AllowedMethods: []string{getReadings}},
			},
		},
	}, logging.NewTestLogger(t))

	// unknown authenticated users inherit the default user's permissions
	otherCtx := ctxWithUser("someone-else")
	err := ra.authorize(otherCtx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"})
	test.That(t, err, test.ShouldBeNil)
	err = ra.authorize(otherCtx, resourceNames, &robotpb.ResourceNamesRequest{})
	test.That(t, err, test.ShouldBeNil)
	assertDenied(t, ra.authorize(otherCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))

	// a user with their own entry does not inherit the default user's permissions
	ctx := ctxWithUser(testKeyID)
	assertDenied(t, ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))

	// unauthenticated users do not get the default user's permissions
	assertDenied(t, ra.authorize(context.Background(), resourceNames, &robotpb.ResourceNamesRequest{}))
}

func TestUserPermsAuthorizerDuplicateUser(t *testing.T) {
	camPerm := []config.Permission{{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}}}
	sensorPerm := []config.Permission{{Resources: []string{"sensor1"}, AllowedMethods: []string{getReadings}}}

	ra := newUserPermsAuthorizer([]config.UserPermission{
		{User: apiKeyUser(testKeyID), Permissions: camPerm},
		{User: config.User{Type: config.UserTypeDefault}, Permissions: sensorPerm},
		{User: apiKeyUser(testKeyID), Permissions: sensorPerm},
	}, logging.NewTestLogger(t))

	// colliding user is fully restricted: no granted methods and no default fallback
	ctx := ctxWithUser(testKeyID)
	assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
	assertDenied(t, ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))

	// a duplicate after the collision does not resurrect permissions
	ra = newUserPermsAuthorizer([]config.UserPermission{
		{User: apiKeyUser(testKeyID)},
		{User: apiKeyUser(testKeyID)},
		{User: apiKeyUser(testKeyID), Permissions: camPerm},
	}, logging.NewTestLogger(t))
	assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))

	// duplicate default users fully restrict unknown users
	ra = newUserPermsAuthorizer([]config.UserPermission{
		{User: config.User{Type: config.UserTypeDefault}, Permissions: sensorPerm},
		{User: config.User{Type: config.UserTypeDefault}, Permissions: camPerm},
	}, logging.NewTestLogger(t))
	otherCtx := ctxWithUser("someone-else")
	assertDenied(t, ra.authorize(otherCtx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))
	assertDenied(t, ra.authorize(otherCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))

	// duplicate app user IDs collide the same way api key IDs do
	ra = newUserPermsAuthorizer([]config.UserPermission{
		{User: appUserIDUser(testAppUserID), Permissions: camPerm},
		{User: appUserIDUser(testAppUserID), Permissions: sensorPerm},
	}, logging.NewTestLogger(t))
	appUserCtx := ctxWithAppUserID("95ae43d3-a007-4e75-afd0-ea9317758a48", testAppUserID)
	assertDenied(t, ra.authorize(appUserCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
}

func TestUserPermsAuthorizerMultipleUsers(t *testing.T) {
	const otherAppUserID = "a1b2c3d4-0000-4000-8000-000000000002"
	camPerm := []config.Permission{{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}}}
	sensorPerm := []config.Permission{{Resources: []string{"sensor1"}, AllowedMethods: []string{getReadings}}}
	appUserCtx := ctxWithAppUserID("95ae43d3-a007-4e75-afd0-ea9317758a48", testAppUserID)

	t.Run("one entry grants every user it names", func(t *testing.T) {
		ra := newUserPermsAuthorizer([]config.UserPermission{
			{
				Users:       []config.User{apiKeyUser(testKeyID), appUserIDUser(testAppUserID), appUserIDUser(otherAppUserID)},
				Permissions: camPerm,
			},
		}, logging.NewTestLogger(t))

		for _, ctx := range []context.Context{
			ctxWithUser(testKeyID),
			appUserCtx,
			ctxWithAppUserID("0ad2d0b4-4a1e-4a60-9b44-2ff1a0b3a0a6", otherAppUserID),
		} {
			err := ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
			test.That(t, err, test.ShouldBeNil)
			assertDenied(t, ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))
		}

		// Grouped users share one permSet rather than each holding a copy, so a machine's
		// memory tracks the number of entries, not the number of subjects.
		byKeyID := ra.identityPerms[rdkgrpc.Identity{Entity: testKeyID}]
		byAppUserID := ra.identityPerms[rdkgrpc.Identity{AppUserID: testAppUserID}]
		test.That(t, reflect.ValueOf(byKeyID).Pointer(), test.ShouldEqual, reflect.ValueOf(byAppUserID).Pointer())
	})

	t.Run("users supersedes user", func(t *testing.T) {
		ra := newUserPermsAuthorizer([]config.UserPermission{
			{User: apiKeyUser(testKeyID), Users: []config.User{appUserIDUser(testAppUserID)}, Permissions: camPerm},
		}, logging.NewTestLogger(t))

		err := ra.authorize(appUserCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
		test.That(t, err, test.ShouldBeNil)
		// The ignored user gets no entry at all, so it is fully restricted.
		assertDenied(t, ra.authorize(ctxWithUser(testKeyID), getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
	})

	t.Run("a user named twice in one entry is not a collision", func(t *testing.T) {
		ra := newUserPermsAuthorizer([]config.UserPermission{
			{Users: []config.User{apiKeyUser(testKeyID), apiKeyUser(testKeyID)}, Permissions: camPerm},
		}, logging.NewTestLogger(t))
		err := ra.authorize(ctxWithUser(testKeyID), getImages, &camerapb.GetImagesRequest{Name: "cam1"})
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("a user named by two entries is fully restricted", func(t *testing.T) {
		ra := newUserPermsAuthorizer([]config.UserPermission{
			{Users: []config.User{apiKeyUser(testKeyID), appUserIDUser(testAppUserID)}, Permissions: camPerm},
			{User: apiKeyUser(testKeyID), Permissions: sensorPerm},
		}, logging.NewTestLogger(t))

		ctx := ctxWithUser(testKeyID)
		assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
		assertDenied(t, ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))

		// The collision restricts only the colliding user, not everyone the entry named.
		err := ra.authorize(appUserCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
		test.That(t, err, test.ShouldBeNil)
	})

	t.Run("default inside users behaves like default in user", func(t *testing.T) {
		ra := newUserPermsAuthorizer([]config.UserPermission{
			{Users: []config.User{apiKeyUser(testKeyID), {Type: config.UserTypeDefault}}, Permissions: camPerm},
		}, logging.NewTestLogger(t))

		otherCtx := ctxWithUser("someone-else")
		err := ra.authorize(otherCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
		test.That(t, err, test.ShouldBeNil)
		assertDenied(t, ra.authorize(otherCtx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"}))
	})

	t.Run("an entry naming nobody is skipped", func(t *testing.T) {
		ra := newUserPermsAuthorizer([]config.UserPermission{
			{Permissions: camPerm},
			{Users: []config.User{apiKeyUser(testKeyID)}, Permissions: sensorPerm},
		}, logging.NewTestLogger(t))

		ctx := ctxWithUser(testKeyID)
		err := ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "sensor1"})
		test.That(t, err, test.ShouldBeNil)
		assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
		// The skipped entry grants nothing to anyone, rather than becoming a default.
		assertDenied(t, ra.authorize(ctxWithUser("someone-else"), getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
	})
}

func TestUserPermsAuthorizerSameNameDifferentAPI(t *testing.T) {
	// a permission naming "cam1" is harmless for a same-named resource of another
	// API: the method's service prefix disambiguates
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{
			User:        apiKeyUser(testKeyID),
			Permissions: []config.Permission{{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}}},
		},
	}, logging.NewTestLogger(t))
	ctx := ctxWithUser(testKeyID)
	err := ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
	test.That(t, err, test.ShouldBeNil)
	assertDenied(t, ra.authorize(ctx, getReadings, &commonpb.GetReadingsRequest{Name: "cam1"}))
}

func TestUpdateUserPermissionsRevocation(t *testing.T) {
	logger := logging.NewTestLogger(t)
	svc := &webService{logger: logger}

	// seed: benji may stream cam1 and cam2
	svc.UpdateUserPermissions([]config.UserPermission{
		{
			User: apiKeyUser(testKeyID),
			Permissions: []config.Permission{
				{Resources: []string{"cam1", "cam2"}, AllowedMethods: []string{addStream, getImages}},
			},
		},
	})

	newStream := func(id rdkgrpc.Identity, method, resourceName string) *authzServerStream {
		ctx, cancel := context.WithCancel(context.Background())
		ss := &authzServerStream{
			svc: svc, ctx: ctx, cancel: cancel, fullMethod: method,
			caller: rdkgrpc.Caller{Identity: id}, checked: true, resourceName: resourceName,
		}
		svc.registerAuthzStream(ss)
		return ss
	}
	cam1Stream := newStream(rdkgrpc.Identity{Entity: testKeyID}, getImages, "cam1")
	cam2Stream := newStream(rdkgrpc.Identity{Entity: testKeyID}, getImages, "cam2")

	// narrowing to cam1-only revokes exactly the cam2 stream
	svc.UpdateUserPermissions([]config.UserPermission{
		{
			User: apiKeyUser(testKeyID),
			Permissions: []config.Permission{
				{Resources: []string{"cam1"}, AllowedMethods: []string{addStream, getImages}},
			},
		},
	})
	test.That(t, cam1Stream.revoked.Load(), test.ShouldBeFalse)
	test.That(t, cam2Stream.revoked.Load(), test.ShouldBeTrue)
	test.That(t, cam2Stream.ctx.Err(), test.ShouldNotBeNil)
	assertDenied(t, cam2Stream.SendMsg(nil))

	// unary authorization reflects the new permissions immediately
	ra := svc.userPermsAuth.Load()
	test.That(t, ra, test.ShouldNotBeNil)
	ctx := ctxWithUser(testKeyID)
	err := ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"})
	test.That(t, err, test.ShouldBeNil)
	assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam2"}))

	// removing user_permissions entirely restores unrestricted access; no revocations
	svc.UpdateUserPermissions(nil)
	test.That(t, svc.userPermsAuth.Load(), test.ShouldBeNil)
	test.That(t, cam1Stream.revoked.Load(), test.ShouldBeFalse)

	// a no-op update does not log or re-sweep (same pointer retained)
	svc.UpdateUserPermissions(nil)
	test.That(t, svc.userPermsAuth.Load(), test.ShouldBeNil)
}

func TestUserPermsAuthorizerDenialLogging(t *testing.T) {
	logger, logs := logging.NewObservedTestLogger(t)
	// This authorizer grants nothing to our SSO caller, so the request is denied.
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{User: apiKeyUser("someone-else"), Permissions: nil},
	}, logger)
	test.That(t, ra, test.ShouldNotBeNil)

	// An SSO caller as the auth layer presents it: FusionAuth subject as the entity,
	// app user ID and e-mail on the auth metadata.
	ctx := rpc.ContextWithAuthEntity(context.Background(), rpc.EntityInfo{
		Entity:       "95ae43d3-a007-4e75-afd0-ea9317758a48",
		AuthMetadata: map[string]string{"app_user_id": "11111", "email": "steve@viam.com"},
	})
	assertDenied(t, ra.authorize(ctx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))

	denials := logs.FilterMessageSnippet("unauthorized").All()
	test.That(t, denials, test.ShouldHaveLength, 1)
	fields := denials[0].ContextMap()
	test.That(t, fields["method"], test.ShouldEqual, getImages)
	test.That(t, fields["resource"], test.ShouldEqual, "cam1")
	test.That(t, fields["auth_type"], test.ShouldEqual, "app-user-id")
	test.That(t, fields["auth_id"], test.ShouldEqual, "11111")
	test.That(t, fields["email"], test.ShouldEqual, "steve@viam.com")

	// An api-key caller (no app_user_id/email) logs auth_type api-key-id and no email.
	logs.TakeAll()
	keyCtx := ctxWithUser("some-key-id")
	assertDenied(t, ra.authorize(keyCtx, getImages, &camerapb.GetImagesRequest{Name: "cam1"}))
	keyDenials := logs.FilterMessageSnippet("unauthorized").All()
	test.That(t, keyDenials, test.ShouldHaveLength, 1)
	keyFields := keyDenials[0].ContextMap()
	test.That(t, keyFields["auth_type"], test.ShouldEqual, "api-key-id")
	test.That(t, keyFields["auth_id"], test.ShouldEqual, "some-key-id")
	_, hasEmail := keyFields["email"]
	test.That(t, hasEmail, test.ShouldBeFalse)

	// A machine-scoped method (no named resource) logs resource "_machine".
	logs.TakeAll()
	assertDenied(t, ra.authorize(keyCtx, resourceNames, &robotpb.ResourceNamesRequest{}))
	machineDenials := logs.FilterMessageSnippet("unauthorized").All()
	test.That(t, machineDenials, test.ShouldHaveLength, 1)
	test.That(t, machineDenials[0].ContextMap()["resource"], test.ShouldEqual, "_machine")
}

// fakeServerStream is a minimal googlegrpc.ServerStream whose only meaningful method is
// Context(); the stream-creation gate and our test handler use nothing else.
type fakeServerStream struct {
	googlegrpc.ServerStream
	ctx context.Context
}

func (f *fakeServerStream) Context() context.Context { return f.ctx }

func TestUserPermsStreamInterceptorGate(t *testing.T) {
	logger := logging.NewTestLogger(t)
	svc := &webService{logger: logger}
	// testKeyID may invoke getImages, but only on cam1.
	svc.UpdateUserPermissions([]config.UserPermission{
		{
			User:        apiKeyUser(testKeyID),
			Permissions: []config.Permission{{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}}},
		},
	})

	// call runs the stream interceptor and reports whether the handler was reached.
	call := func(ctx context.Context, method string) (handlerRan bool, err error) {
		info := &googlegrpc.StreamServerInfo{FullMethod: method}
		handler := func(_ interface{}, _ googlegrpc.ServerStream) error {
			handlerRan = true
			return nil
		}
		err = svc.userPermsStreamInterceptor(nil, &fakeServerStream{ctx: ctx}, info, handler)
		return handlerRan, err
	}

	// user with access to the method on some resource: gate passes, handler runs (the
	// per-resource check happens later, on the first message)
	ran, err := call(ctxWithUser(testKeyID), getImages)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ran, test.ShouldBeTrue)

	// unknown user with no access to the method at all: rejected before the handler
	ran, err = call(ctxWithUser("nobody"), getImages)
	assertDenied(t, err)
	test.That(t, ran, test.ShouldBeFalse)

	// known user, but a method they have zero access to: rejected before the handler
	ran, err = call(ctxWithUser(testKeyID), getReadings)
	assertDenied(t, err)
	test.That(t, ran, test.ShouldBeFalse)

	// exempt plumbing methods always pass through, even unauthenticated
	ran, err = call(context.Background(), authenticate)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, ran, test.ShouldBeTrue)
}

// ctxWithProxyCallers simulates a request from a machine authenticated as machineKeyID that
// labels the callers it acts for with viam-proxy-caller metadata.
func ctxWithProxyCallers(machineKeyID string, labels ...string) context.Context {
	md := metadata.MD{}
	for _, label := range labels {
		md.Append(rdkgrpc.ProxyCallerMetadataKey, label)
	}
	return metadata.NewIncomingContext(ctxWithUser(machineKeyID), md)
}

func TestUserPermsAuthorizerProxyCallers(t *testing.T) {
	const (
		machineKeyID  = "machine-key-id"
		memberKeyID   = "member-key-id"
		outsiderKeyID = "outsider-key-id"
	)
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{
			User: apiKeyUser(machineKeyID),
			Permissions: []config.Permission{
				{Resources: []string{"cam1", "cam2"}, AllowedMethods: []string{getImages}},
				{Resources: []string{"_machine"}, AllowedMethods: []string{resourceNames}},
			},
		},
		{
			User: apiKeyUser(memberKeyID),
			Permissions: []config.Permission{
				{Resources: []string{"cam1", "cam3"}, AllowedMethods: []string{getImages}},
				{Resources: []string{"_machine"}, AllowedMethods: []string{resourceNames}},
			},
		},
		{
			User:        appUserIDUser(testAppUserID),
			Permissions: []config.Permission{{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}}},
		},
		{
			User:        config.User{Type: config.UserTypeDefault},
			Permissions: []config.Permission{{Resources: []string{"cam1", "cam2"}, AllowedMethods: []string{getImages}}},
		},
	}, logging.NewTestLogger(t))
	cam := func(name string) *camerapb.GetImagesRequest { return &camerapb.GetImagesRequest{Name: name} }

	t.Run("allowed only where the machine and the labeled caller both are", func(t *testing.T) {
		ctx := ctxWithProxyCallers(machineKeyID, "api-key-id/"+memberKeyID)
		test.That(t, ra.authorize(ctx, getImages, cam("cam1")), test.ShouldBeNil)
		test.That(t, ra.authorize(ctx, resourceNames, &robotpb.ResourceNamesRequest{}), test.ShouldBeNil)
		assertDenied(t, ra.authorize(ctx, getImages, cam("cam2"))) // machine only
		assertDenied(t, ra.authorize(ctx, getImages, cam("cam3"))) // caller only
	})

	t.Run("app-user-id label matches the app user's entry", func(t *testing.T) {
		ctx := ctxWithProxyCallers(machineKeyID, "app-user-id/"+testAppUserID)
		test.That(t, ra.authorize(ctx, getImages, cam("cam1")), test.ShouldBeNil)
		assertDenied(t, ra.authorize(ctx, getImages, cam("cam2")))
	})

	t.Run("labeled caller without an entry is denied, even with a default user", func(t *testing.T) {
		ctx := ctxWithProxyCallers(machineKeyID, "api-key-id/"+outsiderKeyID)
		assertDenied(t, ra.authorize(ctx, getImages, cam("cam1")))
		assertDenied(t, ra.authorize(ctx, resourceNames, &robotpb.ResourceNamesRequest{}))
	})

	t.Run("every labeled caller must be allowed", func(t *testing.T) {
		ctx := ctxWithProxyCallers(machineKeyID, "api-key-id/"+memberKeyID, "app-user-id/"+testAppUserID)
		test.That(t, ra.authorize(ctx, getImages, cam("cam1")), test.ShouldBeNil)
		ctx = ctxWithProxyCallers(machineKeyID, "api-key-id/"+memberKeyID, "api-key-id/"+outsiderKeyID)
		assertDenied(t, ra.authorize(ctx, getImages, cam("cam1")))
	})

	t.Run("an invalid label denies the call", func(t *testing.T) {
		ctx := ctxWithProxyCallers(machineKeyID, "api-key-id/"+memberKeyID, "default/x")
		assertDenied(t, ra.authorize(ctx, getImages, cam("cam1")))
	})

	t.Run("without labels only the machine is checked", func(t *testing.T) {
		ctx := ctxWithProxyCallers(machineKeyID)
		test.That(t, ra.authorize(ctx, getImages, cam("cam2")), test.ShouldBeNil)
	})

	t.Run("stream gate needs one resource allowed for everyone", func(t *testing.T) {
		machine := rdkgrpc.Identity{Entity: machineKeyID}
		caller := rdkgrpc.Caller{Identity: machine, ProxyCallers: []rdkgrpc.Identity{{Entity: memberKeyID}}}
		test.That(t, ra.allowedOnAnyResource(caller, getImages), test.ShouldBeTrue)

		disjoint := newUserPermsAuthorizer([]config.UserPermission{
			{User: apiKeyUser(machineKeyID), Permissions: []config.Permission{
				{Resources: []string{"cam2"}, AllowedMethods: []string{getImages}},
			}},
			{User: apiKeyUser(memberKeyID), Permissions: []config.Permission{
				{Resources: []string{"cam3"}, AllowedMethods: []string{getImages}},
			}},
		}, logging.NewTestLogger(t))
		test.That(t, disjoint.allowedOnAnyResource(caller, getImages), test.ShouldBeFalse)

		outsider := rdkgrpc.Caller{Identity: machine, ProxyCallers: []rdkgrpc.Identity{{Entity: outsiderKeyID}}}
		test.That(t, ra.allowedOnAnyResource(outsider, getImages), test.ShouldBeFalse)
		test.That(t, ra.allowedOnAnyResource(rdkgrpc.Caller{Identity: machine, InvalidProxyCallers: true}, getImages),
			test.ShouldBeFalse)
	})
}

func TestUpdateUserPermissionsRevokesProxyCallerStreams(t *testing.T) {
	const machineKeyID, memberKeyID = "machine-key-id", "member-key-id"
	svc := &webService{logger: logging.NewTestLogger(t)}
	perms := func(memberResources ...string) []config.UserPermission {
		return []config.UserPermission{
			{User: apiKeyUser(machineKeyID), Permissions: []config.Permission{
				{Resources: []string{"cam1"}, AllowedMethods: []string{getImages}},
			}},
			{User: apiKeyUser(memberKeyID), Permissions: []config.Permission{
				{Resources: memberResources, AllowedMethods: []string{getImages}},
			}},
		}
	}
	svc.UpdateUserPermissions(perms("cam1"))

	ctx, cancel := context.WithCancel(context.Background())
	ss := &authzServerStream{
		svc: svc, ctx: ctx, cancel: cancel, fullMethod: getImages, checked: true, resourceName: "cam1",
		caller: rdkgrpc.Caller{
			Identity:     rdkgrpc.Identity{Entity: machineKeyID},
			ProxyCallers: []rdkgrpc.Identity{{Entity: memberKeyID}},
		},
	}
	svc.registerAuthzStream(ss)

	// The machine keeps cam1 but the labeled caller loses it, so the stream is revoked.
	svc.UpdateUserPermissions(perms("cam2"))
	test.That(t, ss.revoked.Load(), test.ShouldBeTrue)
}

func TestUserPermsAuthorizerFullAccess(t *testing.T) {
	apiKey := func(id string) config.User { return config.User{Type: config.UserTypeAPIKeyID, ID: id} }
	appUser := func(id string) config.User { return config.User{Type: config.UserTypeAppUserID, ID: id} }
	everything := []config.Permission{
		{Resources: []string{"_machine"}, AllowedMethods: []string{resourceNames, listStreams}},
		{Resources: []string{"cam", "cam2"}, AllowedMethods: []string{getImages, addStream}},
	}

	// Rendered the way app renders an access policy: owners and operators share one entry granting
	// everything, and each Member has an entry of its own.
	ra := newUserPermsAuthorizer([]config.UserPermission{
		{Users: []config.User{apiKey("owner-key"), appUser("operator-user")}, Permissions: everything},
		{User: apiKey("member"), Permissions: []config.Permission{
			{Resources: []string{"_machine"}, AllowedMethods: []string{resourceNames}},
			{Resources: []string{"cam"}, AllowedMethods: []string{addStream}},
		}},
		{User: apiKey("member-with-everything"), Permissions: everything},
	}, logging.NewTestLogger(t))

	owner := rdkgrpc.Identity{Entity: "owner-key"}
	operator := rdkgrpc.Identity{Entity: "fusionauth-id", AppUserID: "operator-user"}
	member := rdkgrpc.Identity{Entity: "member"}

	test.That(t, ra.hasFullAccess(owner), test.ShouldBeTrue)
	test.That(t, ra.hasFullAccess(operator), test.ShouldBeTrue)
	test.That(t, ra.hasFullAccess(member), test.ShouldBeFalse)
	test.That(t, ra.hasFullAccess(rdkgrpc.Identity{Entity: "member-with-everything"}), test.ShouldBeTrue)
	test.That(t, ra.hasFullAccess(rdkgrpc.Identity{Entity: "unlisted"}), test.ShouldBeFalse)
	test.That(t, ra.hasFullAccess(rdkgrpc.Identity{}), test.ShouldBeFalse)

	t.Run("default user", func(t *testing.T) {
		withDefault := func(perms []config.Permission) *userPermsAuthorizer {
			return newUserPermsAuthorizer([]config.UserPermission{
				{User: apiKey("owner-key"), Permissions: everything},
				{User: config.User{Type: config.UserTypeDefault}, Permissions: perms},
			}, logging.NewTestLogger(t))
		}
		unlisted := rdkgrpc.Identity{Entity: "unlisted"}
		test.That(t, withDefault(everything).hasFullAccess(unlisted), test.ShouldBeTrue)
		test.That(t, withDefault(everything[:1]).hasFullAccess(unlisted), test.ShouldBeFalse)
	})

	t.Run("a collision leaves the user without full access", func(t *testing.T) {
		collided := newUserPermsAuthorizer([]config.UserPermission{
			{User: apiKey("owner-key"), Permissions: everything},
			{User: apiKey("owner-key"), Permissions: everything},
			{User: apiKey("other-owner"), Permissions: everything},
		}, logging.NewTestLogger(t))
		test.That(t, collided.hasFullAccess(owner), test.ShouldBeFalse)
		test.That(t, collided.hasFullAccess(rdkgrpc.Identity{Entity: "other-owner"}), test.ShouldBeTrue)
	})
}
