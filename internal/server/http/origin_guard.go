package http

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/buggregator/server/v2/internal/server/sameorigin"
)

// OriginGuard is the one Origin policy of the UI and management API
// (/api/…), the WebSocket and /auth/…: a page of another site must not read,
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
// gets 403 with no CORS headers. A request without Origin (curl, SDKs, a
// link) passes: browsers send Origin on every write and on every read a
// page could see. When the server listens on loopback the Host must be a
// loopback name or the host of a listed origin, so a DNS-rebound name cannot
// pass as the UI.
//
// It wraps the CORS middleware; mux is the router it guards, used to tell
// ingestion routes from the rest.
func OriginGuard(next http.Handler, mux *http.ServeMux, origins []string) http.Handler {
	allowed := make(map[string]bool, len(origins))
	hosts := make(map[string]bool, len(origins))
	for _, o := range origins {
		if o == "" || o == "*" {
			continue
		}
		allowed[o] = true
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			hosts[strings.ToLower(u.Host)] = true
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !guardedPath(r.URL.Path) || isIngestion(mux, r) {
			next.ServeHTTP(w, r)
			return
		}
		if onLoopback(r) && !sameorigin.Loopback(r.Host) && !hosts[strings.ToLower(r.Host)] {
			refuse(w, "host_not_allowed", "this host name is not allowed; add its origin to cors_origins")
			return
		}
		origin := r.Header.Get("Origin")
		switch {
		case origin == "":
		case origin == "null":
			refuse(w, "origin_null", "not available to pages without an origin (sandboxed frames, file://)")
			return
		case r.Header.Get("Sec-Fetch-Site") == "same-origin", allowed[origin], sameOrLoopbackOrigin(origin, r.Host):
		default:
			refuse(w, "cross_origin", "not available to pages of other sites; add the origin to cors_origins")
			return
		}
		next.ServeHTTP(w, r)
	})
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

// onLoopback: the connection came in on a loopback address.
func onLoopback(r *http.Request) bool {
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return ok && addr != nil && sameorigin.Loopback(addr.String())
}

func guardedPath(p string) bool {
	return strings.HasPrefix(p, "/api/") || p == "/api" ||
		p == "/connection/websocket" || p == "/ws" ||
		strings.HasPrefix(p, "/auth/")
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
	_, pattern := mux.Handler(probe)
	return pattern == "/" || strings.Contains(pattern, "/cron/{slug}/{key}")
}
