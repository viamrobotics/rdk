package web

import (
	"net"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/rs/cors"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/logging"
	weboptions "go.viam.com/rdk/robot/web/options"
)

// nonBrowserHeader is a request header that marks a request as not triggered by a web page.
// Pages cannot attach custom headers to navigations or resource loads, and can only attach
// them to a cross-origin fetch after a CORS preflight, which the guard answers by origin.
const nonBrowserHeader = "X-Viam-Client"

// browserGuard protects a web server that has no authentication from being driven by web
// pages. Without credentials to check, any page a user opens could otherwise send requests
// to a server on their machine or network, either cross-origin or, through DNS rebinding,
// as a same-origin request to an attacker-controlled hostname that resolves to the server.
//
// It restricts the Host header to names that cannot be rebound and the Origin header to
// pages served from this machine, each extendable through the network config.
type browserGuard struct {
	logger         logging.Logger
	allowedHosts   map[string]struct{}
	allowedOrigins map[string]struct{}
}

func newBrowserGuard(options weboptions.Options, listenerTCPAddr *net.TCPAddr, logger logging.Logger) *browserGuard {
	guard := &browserGuard{
		logger:         logger,
		allowedHosts:   map[string]struct{}{},
		allowedOrigins: map[string]struct{}{},
	}

	addHost := func(hostMaybePort string) {
		if host := normalizeHost(hostMaybePort); host != "" {
			guard.allowedHosts[host] = struct{}{}
		}
	}
	addHost(options.Network.BindAddress)
	hosts := options.GetHosts(listenerTCPAddr)
	for _, names := range [][]string{hosts.Names, hosts.Internal, hosts.External, options.Network.AllowedHosts} {
		for _, name := range names {
			addHost(name)
		}
	}

	for _, origin := range options.Network.AllowedOrigins {
		guard.allowedOrigins[normalizeOrigin(origin)] = struct{}{}
	}
	return guard
}

// normalizeHost reduces a Host header value, or an address in the same form, to a bare
// lowercase hostname or IP address.
func normalizeHost(hostMaybePort string) string {
	host := hostMaybePort
	if h, _, err := net.SplitHostPort(hostMaybePort); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func normalizeOrigin(origin string) string {
	return strings.ToLower(strings.TrimSuffix(origin, "/"))
}

// hostAllowed reports whether the Host header of a request names this server in a way an
// attacker cannot have arranged through DNS: an IP address, a name that is only resolved
// locally (localhost, mDNS), or a name the server is configured to be known by.
func (g *browserGuard) hostAllowed(hostMaybePort string) bool {
	host := normalizeHost(hostMaybePort)
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") || net.ParseIP(host) != nil {
		return true
	}
	_, ok := g.allowedHosts[host]
	return ok
}

// originAllowed reports whether a web page with the given origin may call this server.
func (g *browserGuard) originAllowed(origin string) bool {
	if rpc.IsLoopbackOrigin(origin) {
		return true
	}
	_, ok := g.allowedOrigins[normalizeOrigin(origin)]
	return ok
}

// middleware rejects requests that fail the host or origin checks before they reach next.
// Rejecting, as opposed to only withholding CORS headers, matters because requests that
// need no CORS preflight would otherwise still be executed.
func (g *browserGuard) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.hostAllowed(r.Host) {
			g.logger.Debugw("rejecting request to unauthenticated server for disallowed host; "+
				"add it to network.allowed_hosts if it is expected", "host", r.Host, "path", r.URL.Path)
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}

		// Only browsers send Origin, so its absence normally means a non-browser client.
		// Browsers can omit it on cross-site requests made without CORS (e.g. a GET from
		// an <img>), which Sec-Fetch-Site still identifies.
		origin := r.Header.Get("Origin")
		if origin == "" && r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			origin = "null"
		}
		if origin != "" && !g.originAllowed(origin) {
			g.logger.Debugw("rejecting request to unauthenticated server for disallowed origin; "+
				"add it to network.allowed_origins if it is expected", "origin", origin, "path", r.URL.Path)
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}

		// A plain-HTTP server on a non-loopback address receives neither Origin nor
		// Sec-Fetch-Site on such a GET, so nothing above identifies it as coming from a
		// page. The response stays unreadable to the page, which only matters for GETs
		// that act.
		if origin == "" && r.Method == http.MethodGet && isStateChangingGet(r.URL.Path) && !provablyNotCrossSitePage(r) {
			g.logger.Debugw("rejecting state-changing GET to unauthenticated server that may come from a web page",
				"path", r.URL.Path)
			http.Error(w, "this GET changes machine state and could have been triggered by a web page; "+
				"send the "+nonBrowserHeader+" header (any value) to confirm it was not", http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// stateChangingGetRoutes match the REST gateway routes that change machine state despite
// being served over GET. Each is matched against the whole cleaned request path.
//
// TODO: remove once the API maps StopAll and EncoderService.ResetPosition to POST.
var stateChangingGetRoutes = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/stop_all$`),
	regexp.MustCompile(`^/api/v1/component/encoder/.+/reset_position$`),
}

// isStateChangingGet reports whether urlPath is one of stateChangingGetRoutes.
func isStateChangingGet(urlPath string) bool {
	urlPath = path.Clean(urlPath)
	for _, route := range stateChangingGetRoutes {
		if route.MatchString(urlPath) {
			return true
		}
	}
	return false
}

// provablyNotCrossSitePage reports whether a request without an Origin header carries
// evidence, which a page on another site cannot forge, that such a page did not trigger it.
func provablyNotCrossSitePage(r *http.Request) bool {
	if r.Header.Get(nonBrowserHeader) != "" {
		return true
	}
	// "none" is a navigation the user started themselves, such as typing the URL.
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "same-origin" || site == "none"
}

// cors returns a CORS handler granting access to the origins this guard allows.
func (g *browserGuard) cors() *cors.Cors {
	return cors.New(cors.Options{
		AllowOriginFunc: g.originAllowed,
		AllowedMethods: []string{
			http.MethodHead, http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		},
		AllowedHeaders: []string{"*"},
	})
}
