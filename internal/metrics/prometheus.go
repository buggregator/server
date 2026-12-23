package metrics

import (
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// HandlePrometheus serves GET /metrics on the main port, where the UI has a
// page of the same address: a browser opening it gets page, everyone else the
// Prometheus text.
func HandlePrometheus(page http.Handler) http.Handler {
	scrape := promhttp.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One address, two answers: a cache must not mix them up.
		w.Header().Add("Vary", "Accept")
		if opensPage(r) {
			page.ServeHTTP(w, r)
			return
		}
		scrape.ServeHTTP(w, r)
	})
}

// opensPage: the Accept header is one a browser sends when it opens an
// address. Every browser names both types there; scrapers name neither. In
// doubt (no Accept, */*, only one of the two, as Java's default "text/html,
// image/gif, …") the answer stays the metrics, so no scrape config breaks.
func opensPage(r *http.Request) bool {
	accept := strings.ToLower(strings.Join(r.Header.Values("Accept"), ","))
	return strings.Contains(accept, "text/html") && strings.Contains(accept, "application/xhtml+xml")
}
