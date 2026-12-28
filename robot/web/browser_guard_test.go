package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.viam.com/test"
	"go.viam.com/utils"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/config"
	rgrpc "go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	weboptions "go.viam.com/rdk/robot/web/options"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/rdk/testutils/robottestutils"
	rutils "go.viam.com/rdk/utils"
)

func TestBrowserGuardAllowlists(t *testing.T) {
	options := weboptions.New()
	options.Network.BindAddress = "bound.example:8080"
	options.Network.AllowedHosts = []string{"Extra.Example"}
	options.Network.AllowedOrigins = []string{"https://Dashboard.example:8443/"}
	options.Managed = true
	options.FQDN = "machine.abc.viam.cloud"
	options.LocalFQDN = "machine.abc.local.viam.cloud"
	guard := newBrowserGuard(options, &net.TCPAddr{IP: net.IPv4zero, Port: 8080}, logging.NewTestLogger(t))

	t.Run("hosts", func(t *testing.T) {
		for host, expected := range map[string]bool{
			"localhost":                         true,
			"localhost:8080":                    true,
			"LOCALHOST.:8080":                   true,
			"127.0.0.1:8080":                    true,
			"192.168.1.10":                      true,
			"192.168.1.10:8080":                 true,
			"[::1]:8080":                        true,
			"[fe80::1]":                         true,
			"my-pi.local:8080":                  true,
			"bound.example":                     true,
			"bound.example:9999":                true,
			"extra.example:8080":                true,
			"machine.abc.viam.cloud":            true,
			"machine.abc.local.viam.cloud:8080": true,
			"":                                  false,
			":8080":                             false,
			"evil.example":                      false,
			"evil.example:8080":                 false,
			"localhost.evil.example":            false,
			"127.0.0.1.evil.example":            false,
			"my-pi.local.evil.example":          false,
			"notbound.example":                  false,
			"other.viam.cloud":                  false,
		} {
			t.Run(host, func(t *testing.T) {
				test.That(t, guard.hostAllowed(host), test.ShouldEqual, expected)
			})
		}
	})

	t.Run("origins", func(t *testing.T) {
		for origin, expected := range map[string]bool{
			"http://localhost:5173":          true,
			"https://localhost":              true,
			"http://127.0.0.1:3000":          true,
			"http://[::1]:3000":              true,
			"https://dashboard.example:8443": true,
			"https://dashboard.example":      false,
			"http://dashboard.example:8443":  false,
			"https://evil.example":           false,
			"http://192.168.1.10:8080":       false,
			"http://localhost.evil.example":  false,
			"http://bound.example:8080":      false,
			"null":                           false,
		} {
			t.Run(origin, func(t *testing.T) {
				test.That(t, guard.originAllowed(origin), test.ShouldEqual, expected)
			})
		}
	})
}

func TestBrowserGuardStateChangingGet(t *testing.T) {
	guard := newBrowserGuard(weboptions.New(), &net.TCPAddr{IP: net.IPv4zero, Port: 8080}, logging.NewTestLogger(t))
	handler := guard.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	const (
		stopAll       = "/api/v1/stop_all"
		resetPosition = "/api/v1/component/encoder/enc1/reset_position"
	)
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		allowed bool
	}{
		// What a page on another site produces against a plain-HTTP, non-loopback server.
		{name: "stop_all without headers", path: stopAll},
		{name: "reset_position without headers", path: resetPosition},
		{name: "reset_position with slash in name", path: "/api/v1/component/encoder/a/b/reset_position"},
		{name: "stop_all with unclean path", path: "/api/v1//stop_all/"},
		{name: "stop_all same-site", path: stopAll, headers: map[string]string{"Sec-Fetch-Site": "same-site"}},
		{name: "stop_all cross-site", path: stopAll, headers: map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{name: "stop_all foreign origin", path: stopAll, headers: map[string]string{"Origin": guardForeignOrigin}},

		{name: "stop_all non-browser header", path: stopAll, headers: map[string]string{nonBrowserHeader: "curl"}, allowed: true},
		{name: "reset_position non-browser header", path: resetPosition, headers: map[string]string{nonBrowserHeader: "1"}, allowed: true},
		{name: "stop_all allowed origin", path: stopAll, headers: map[string]string{"Origin": guardLoopbackOrigin}, allowed: true},
		{name: "stop_all same-origin", path: stopAll, headers: map[string]string{"Sec-Fetch-Site": "same-origin"}, allowed: true},
		{name: "stop_all typed URL", path: stopAll, headers: map[string]string{"Sec-Fetch-Site": "none"}, allowed: true},
		{name: "read-only GET without headers", path: "/api/v1/resources/list", allowed: true},
		{name: "other encoder GET without headers", path: "/api/v1/component/encoder/enc1/position", allowed: true},
		{name: "index without headers", path: "/", allowed: true},
		{name: "POST without headers", method: http.MethodPost, path: stopAll, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			req := httptest.NewRequestWithContext(context.Background(), method, "http://192.168.1.10:8080"+tc.path, nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			expected := http.StatusForbidden
			if tc.allowed {
				expected = http.StatusOK
			}
			test.That(t, recorder.Code, test.ShouldEqual, expected)
		})
	}
}

const (
	guardForeignOrigin  = "https://evil.example"
	guardLoopbackOrigin = "http://localhost:5173"
	guardConfigOrigin   = "https://dashboard.example"
)

// guardRequest describes one HTTP request to a running web service.
type guardRequest struct {
	name        string
	method      string
	path        string
	contentType string
	body        string
}

// The requests cover each kind of handler on the web server. The REST POST uses a content
// type that browsers send cross-origin without a CORS preflight.
var guardRequests = []guardRequest{
	{name: "index", method: http.MethodGet, path: "/"},
	{name: "REST GET", method: http.MethodGet, path: "/api/v1/resources/list"},
	{name: "REST POST", method: http.MethodPost, path: "/api/v1/operations/cancel", contentType: "text/plain", body: `{"id":"x"}`},
	{
		name: "gRPC-Web", method: http.MethodPost, path: "/viam.robot.v1.RobotService/ResourceNames",
		contentType: "application/grpc-web-text", body: "AAAAAAA=",
	},
}

// doGuardRequest sends req and returns the response's status code and
// Access-Control-Allow-Origin header.
func doGuardRequest(
	t *testing.T, addr string, req guardRequest, host, origin string, extraHeaders map[string]string,
) (int, string) {
	t.Helper()
	httpReq, err := http.NewRequestWithContext(
		context.Background(), req.method, "http://"+addr+req.path, strings.NewReader(req.body),
	)
	test.That(t, err, test.ShouldBeNil)
	if host != "" {
		httpReq.Host = host
	}
	if origin != "" {
		httpReq.Header.Set("Origin", origin)
	}
	if req.contentType != "" {
		httpReq.Header.Set("Content-Type", req.contentType)
	}
	for k, v := range extraHeaders {
		httpReq.Header.Set(k, v)
	}
	// Keep-alive connections would outlive the test as idle goroutines.
	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := httpClient.Do(httpReq)
	test.That(t, err, test.ShouldBeNil)
	_, err = io.Copy(io.Discard, resp.Body)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp.Body.Close(), test.ShouldBeNil)
	return resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin")
}

func TestBrowserGuardUnauthenticated(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx, injectRobot := setupRobotCtx(t)

	svc := New(injectRobot, logger)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	options.Network.AllowedHosts = []string{"robot.example"}
	options.Network.AllowedOrigins = []string{guardConfigOrigin}
	test.That(t, svc.Start(ctx, options), test.ShouldBeNil)
	defer func() {
		test.That(t, svc.Close(context.Background()), test.ShouldBeNil)
	}()

	for _, req := range guardRequests {
		t.Run(req.name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				host    string
				origin  string
				headers map[string]string
				allowed bool
			}{
				{name: "non-browser client", allowed: true},
				{name: "loopback origin", origin: guardLoopbackOrigin, allowed: true},
				{name: "configured origin", origin: guardConfigOrigin, allowed: true},
				{name: "configured host", host: "robot.example:8080", allowed: true},
				{name: "mDNS host", host: "robot.local:8080", allowed: true},
				{name: "foreign origin", origin: guardForeignOrigin},
				{name: "opaque origin", origin: "null"},
				{name: "cross-site without origin", headers: map[string]string{"Sec-Fetch-Site": "cross-site"}},
				{name: "rebound host", host: "evil.example:8080"},
				{name: "rebound host with its own origin", host: "evil.example:8080", origin: "http://evil.example:8080"},
				{name: "rebound host with loopback origin", host: "evil.example:8080", origin: guardLoopbackOrigin},
			} {
				t.Run(tc.name, func(t *testing.T) {
					status, allowOrigin := doGuardRequest(t, addr, req, tc.host, tc.origin, tc.headers)
					if !tc.allowed {
						test.That(t, status, test.ShouldEqual, http.StatusForbidden)
						test.That(t, allowOrigin, test.ShouldBeEmpty)
						return
					}
					test.That(t, status, test.ShouldEqual, http.StatusOK)
					if tc.origin != "" && req.path != "/" {
						test.That(t, allowOrigin, test.ShouldEqual, tc.origin)
					}
				})
			}
		})
	}

	t.Run("state-changing GET", func(t *testing.T) {
		var stops atomic.Int32
		injectRobot.(*inject.Robot).StopAllFunc = func(context.Context, map[resource.Name]map[string]interface{}) error {
			stops.Add(1)
			return nil
		}
		stopAll := guardRequest{method: http.MethodGet, path: "/api/v1/stop_all"}

		status, _ := doGuardRequest(t, addr, stopAll, "", "", nil)
		test.That(t, status, test.ShouldEqual, http.StatusForbidden)
		test.That(t, stops.Load(), test.ShouldEqual, 0)

		status, _ = doGuardRequest(t, addr, stopAll, "", "", map[string]string{nonBrowserHeader: "test"})
		test.That(t, status, test.ShouldEqual, http.StatusOK)
		test.That(t, stops.Load(), test.ShouldEqual, 1)
	})

	t.Run("preflight", func(t *testing.T) {
		preflight := guardRequest{method: http.MethodOptions, path: "/viam.robot.v1.RobotService/ResourceNames"}
		headers := map[string]string{
			"Access-Control-Request-Method":  http.MethodPost,
			"Access-Control-Request-Headers": "content-type,x-grpc-web",
		}
		_, allowOrigin := doGuardRequest(t, addr, preflight, "", guardConfigOrigin, headers)
		test.That(t, allowOrigin, test.ShouldEqual, guardConfigOrigin)

		status, allowOrigin := doGuardRequest(t, addr, preflight, "", guardForeignOrigin, headers)
		test.That(t, status, test.ShouldEqual, http.StatusForbidden)
		test.That(t, allowOrigin, test.ShouldBeEmpty)
	})

	t.Run("gRPC client", func(t *testing.T) {
		conn, err := rgrpc.Dial(context.Background(), addr, logger)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, conn.Close(), test.ShouldBeNil)
	})
}

// With auth handlers configured the server relies on credentials, and must keep accepting
// any host and origin so that web apps hosted elsewhere can connect.
func TestBrowserGuardNotAppliedWithAuth(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx, injectRobot := setupRobotCtx(t)

	svc := New(injectRobot, logger)
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	apiKeyID := "key-id"
	options.Auth.Handlers = []config.AuthHandlerConfig{
		{
			Type: rpc.CredentialsTypeAPIKey,
			Config: rutils.AttributeMap{
				apiKeyID: utils.RandomAlphaString(32),
				"keys":   []string{apiKeyID},
			},
		},
	}
	test.That(t, svc.Start(ctx, options), test.ShouldBeNil)
	defer func() {
		test.That(t, svc.Close(context.Background()), test.ShouldBeNil)
	}()

	for _, req := range guardRequests {
		t.Run(req.name, func(t *testing.T) {
			status, allowOrigin := doGuardRequest(t, addr, req, "evil.example:8080", guardForeignOrigin, nil)
			test.That(t, status, test.ShouldNotEqual, http.StatusForbidden)
			if req.path != "/" {
				test.That(t, allowOrigin, test.ShouldNotBeEmpty)
			}
		})
	}
}
