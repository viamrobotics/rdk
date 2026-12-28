package web

import (
	"net"
	"net/http"
	"strings"

	"github.com/rs/cors"
	"go.viam.com/utils/rpc"

	"go.viam.com/rdk/logging"
	weboptions "go.viam.com/rdk/robot/web/options"
)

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

		next.ServeHTTP(w, r)
	})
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
