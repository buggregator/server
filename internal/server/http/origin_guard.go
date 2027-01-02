package http

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/buggregator/server/v2/internal/server/sameorigin"
)

// OriginGuard is the one Origin policy of the UI and management API
// (/api/…), the WebSockets (that of MQTT at /mqtt too), /auth/…, /mcp and /mcp/{name}: a page of another site must not read,
// change or delete events, whatever cors_origins says. Ingestion (the
// pipeline's catch-all, Sentry cron check-ins) keeps its CORS, so browser
// SDKs on any page (and file:// pages) still send events.
//
// On those paths a browser request is let through when it comes from:
//   - the UI itself (Sec-Fetch-Site: same-origin, or Origin equal to Host);
//   - a page on a loopback address while Buggregator is reached on one (the
//     frontend dev server on localhost:3000);
//   - an origin listed in origins (cors_origins; "*" counts for ingestion
//     only).
//
// Anything else — another site, Origin: null (sandboxed frames, file://) —
// gets 403 with no CORS headers. A request without Origin and fetch
// metadata (curl, SDKs, other services) passes: browsers send Origin on
// every write and on every read a page could see.
//
// DNS rebinding: a page of a name that later resolves to Buggregator is
// same-origin with it, so a browser request must also name an allowed Host:
// an IP address, localhost, *.localhost, host.docker.internal, an entry of hosts
// (a host name, or a URL whose host is taken)
// (allowed_hosts; "*" turns the check off) or the host of a listed origin.
//
// It wraps the CORS middleware; mux is the router it guards, used to tell
// ingestion routes from the rest.
func OriginGuard(next http.Handler, mux *http.ServeMux, origins, hosts []string) http.Handler {
	allowed := make(map[string]bool, len(origins))
	for _, o := range origins {
		if o != "" && o != "*" {
			allowed[NormalizeOrigin(o)] = true
		}
	}
	hostRefused := hostCheck(origins, hosts)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !guardedPath(r.URL.Path) && !mqttUpgrade(r) || isIngestion(mux, r) {
			next.ServeHTTP(w, r)
			return
		}
		if hostRefused(w, r) {
			return
		}
		origin := r.Header.Get("Origin")
		switch {
		case origin == "":
		case origin == "null":
			refuse(w, "origin_null", "not available to pages without an origin (sandboxed frames, file://)")
			return
		case r.Header.Get("Sec-Fetch-Site") == "same-origin", allowed[NormalizeOrigin(origin)], sameOrLoopbackOrigin(origin, r.Host):
		case mcpPath(r.URL.Path):
			refuse(w, "cross_origin", "MCP is not available to pages of other sites")
			return
		default:
			refuse(w, "cross_origin", "not available to pages of other sites: add the origin to server.cors_origins (CORS_ORIGINS)")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HostGuard is OriginGuard's Host check alone, on every path: for a listener
// of its own (MCP over HTTP) that has its own Origin check.
func HostGuard(next http.Handler, origins, hosts []string) http.Handler {
	hostRefused := hostCheck(origins, hosts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostRefused(w, r) {
			next.ServeHTTP(w, r)
		}
	})
}

// hostCheck answers 403 and returns true when a browser request (Origin or
// fetch metadata) names a Host that is not allowed, see OriginGuard.
func hostCheck(origins, hosts []string) func(http.ResponseWriter, *http.Request) bool {
	allowed := make(map[string]bool, len(origins)+len(hosts))
	anyHost := false
	for _, o := range origins {
		if o == "" || o == "*" {
			continue
		}
		if u, err := url.Parse(NormalizeOrigin(o)); err == nil && u.Hostname() != "" {
			allowed[u.Hostname()] = true
		}
	}
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "*" {
			anyHost = true
		}
		if h != "" {
			allowed[hostname(h)] = true
		}
	}
	return func(w http.ResponseWriter, r *http.Request) bool {
		fromBrowser := r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != ""
		if !fromBrowser || anyHost || hostAllowed(r.Host, allowed) {
			return false
		}
		refuse(w, "host_not_allowed", "host "+hostname(r.Host)+" is not allowed: add it to server.allowed_hosts (ALLOWED_HOSTS)")
		return true
	}
}

// NormalizeOrigin brings an origin to scheme://host[:port] in lower case,
// without a path, a trailing slash or the scheme's default port, so
// "https://App.example:443/" and "https://app.example" match.
func NormalizeOrigin(o string) string {
	u, err := url.Parse(strings.TrimSpace(o))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.ToLower(strings.TrimSpace(o)), "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if p := u.Port(); p != "" && !(scheme == "http" && p == "80") && !(scheme == "https" && p == "443") {
		host += ":" + p
	}
	return scheme + "://" + host
}

// hostAllowed: the Host header names an IP address (no DNS, nothing to
// rebind), localhost, host.docker.internal or an allowed host.
func hostAllowed(hostport string, allowed map[string]bool) bool {
	h := hostname(hostport)
	// *.localhost names resolve to loopback in browsers and cannot be rebound.
	if h == "" || net.ParseIP(h) != nil || sameorigin.Loopback(h) || strings.HasSuffix(h, ".localhost") || h == "host.docker.internal" {
		return true
	}
	return allowed[h]
}

// hostname: the host of a Host header or host[:port], lower case, without
// port and brackets.
func hostname(hostport string) string {
	if strings.Contains(hostport, "://") {
		if u, err := url.Parse(hostport); err == nil {
			return strings.ToLower(u.Hostname())
		}
	}
	h := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		h = host
	}
	return strings.ToLower(strings.Trim(h, "[]"))
}

func refuse(w http.ResponseWriter, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"code":"` + code + `","error":"` + msg + `"}` + "\n"))
}

// sameOrLoopbackOrigin: the origin is the host the request was sent to, or
// both are loopback addresses (another port of this machine).
func sameOrLoopbackOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, host) {
		return true
	}
	return sameorigin.Loopback(u.Host) && sameorigin.Loopback(host)
}

func guardedPath(p string) bool {
	return strings.HasPrefix(p, "/api/") || p == "/api" ||
		p == "/connection/websocket" || p == "/ws" ||
		strings.HasPrefix(p, "/auth/") || mcpPath(p) || mcpSignIn(p)
}

// mqttUpgrade: MQTT over WebSocket, where a page could publish to the person's
// broker. The page of the UI has the same path.
func mqttUpgrade(r *http.Request) bool {
	return r.URL.Path == "/mqtt" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// mcpPath: our own MCP server, or one of the person's behind the MCP debugger. A
// page that reached those would act with the tools of an agent.
func mcpPath(p string) bool { return p == "/mcp" || strings.HasPrefix(p, "/mcp/") }

// mcpSignIn: what agents read about the sign-in to a server of the person, see
// mcpdebug/signin.go. Its steps are under /mcp/{name}.
func mcpSignIn(p string) bool {
	return strings.HasPrefix(p, "/.well-known/") && strings.Contains(p, "/mcp/")
}

// isIngestion: the route the mux picks for the request (for a preflight,
// for the method it asks about) is the ingestion pipeline's catch-all or a
// Sentry cron check-in.
func isIngestion(mux *http.ServeMux, r *http.Request) bool {
	probe := r
	if r.Method == http.MethodOptions {
		if m := r.Header.Get("Access-Control-Request-Method"); m != "" {
			probe = r.Clone(r.Context())
			probe.Method = m
		}
	}
	if isAssetRequest(probe) {
		return false // no route of the mux, see WithAssets
	}
	_, pattern := mux.Handler(probe)
	return pattern == "/" || strings.Contains(pattern, "/cron/{slug}/{key}")
}
