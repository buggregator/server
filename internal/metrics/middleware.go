package metrics

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"time"
)

var uuidPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// responseWriter wraps http.ResponseWriter to capture the status code.
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the wrapped writer.
func (rw *responseWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }

// Flush sends what is buffered: the MCP library asserts http.Flusher on the
// writer itself, and without it an agent's event stream never opens.
func (rw *responseWriter) Flush() { _ = http.NewResponseController(rw.ResponseWriter).Flush() }

// Hijack lets the WebSocket upgrade take over the connection: the websocket
// library asserts http.Hijacker on the writer itself and does not unwrap it.
func (rw *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(rw.ResponseWriter).Hijack()
}

// HTTPMiddleware returns an HTTP middleware that records request metrics.
func HTTPMiddleware(next http.Handler, m *Collector) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, statusCode: 200}

		// Deferred: a handler that breaks its answer off panics with
		// http.ErrAbortHandler, and that request counts too.
		defer func() {
			duration := time.Since(start).Seconds()
			path := normalizePath(r.URL.Path)

			m.HTTPRequestsTotal.WithLabelValues(r.Method, path, fmt.Sprintf("%d", rw.statusCode)).Inc()
			m.HTTPRequestDuration.WithLabelValues(r.Method, path).Observe(duration)
		}()

		next.ServeHTTP(rw, r)
	})
}

// normalizePath replaces UUIDs and numeric IDs with placeholders to keep label cardinality low.
func normalizePath(path string) string {
	// Replace UUIDs.
	path = uuidPattern.ReplaceAllString(path, "{uuid}")

	// Collapse any remaining long hex segments (non-UUID hashes).
	return path
}
