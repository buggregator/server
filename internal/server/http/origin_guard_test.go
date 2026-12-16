package http_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/sentry"
)

// guardedHandler wires the core API, Sentry, HTTP dumps (mocks), the
// WebSocket and ingestion, then CORS "*" and the origin guard, as app.Run
// does with auth off and default cors_origins.
func guardedHandler(t *testing.T) (http.Handler, event.Store) {
	return guardedHandlerWith(t, []string{"*"})
}

func guardedHandlerWith(t *testing.T, origins []string) (http.Handler, event.Store) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	hub := ws.NewHub()
	registry := module.NewRegistry()
	registry.Register(sentry.New())
	registry.Register(httpdumps.New(nil, db))
	mux := http.NewServeMux()
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	noop := func(next http.Handler) http.Handler { return next }
	registry.RegisterProtectedRoutes(mux, noop)
	es := serverhttp.NewEventService(store, hub, registry, nil, db)
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, []string{"sentry"}, serverhttp.AuthSettings{}, noop, serverhttp.ListLimits{}, nil, map[string]int{"http": 8000})
	mux.HandleFunc("GET /connection/websocket", hub.HandleUpgrade)
	mux.HandleFunc("GET /ws", hub.HandleUpgrade)
	mux.Handle("/", serverhttp.NewIngestionPipeline(registry.Handlers(), es, fstest.MapFS{"index.html": {Data: []byte("spa")}}))

	h := serverhttp.CORSMiddleware(mux, origins, "/mock/")
	return serverhttp.OriginGuard(h, mux, origins), store
}

func TestOriginGuard_NullOrigin(t *testing.T) {
	h, store := guardedHandler(t)
	if err := store.Store(t.Context(), event.Event{UUID: "e1", Type: "sentry", Payload: []byte(`{}`), Project: "default", Timestamp: 1}); err != nil {
		t.Fatal(err)
	}
	envelope := "{\"event_id\":\"0123456789abcdef0123456789abcdef\"}\n{\"type\":\"event\"}\n{\"message\":\"boom\",\"level\":\"error\"}"

	tests := []struct {
		name, origin, method, path, preflight, body string
		code                                        int
		acao                                        string
	}{
		// A sandboxed html event's script (Origin: null): no UI API.
		{"read events", "null", "GET", "/api/events", "", "", 403, ""},
		{"read one", "null", "GET", "/api/event/e1", "", "", 403, ""},
		{"delete preflight", "null", "OPTIONS", "/api/event/e1", "DELETE", "", 403, ""},
		{"delete", "null", "DELETE", "/api/event/e1", "", "", 403, ""},
		{"clear all", "null", "DELETE", "/api/events", "", "", 403, ""},
		{"pin, no preflight", "null", "POST", "/api/event/e1/pin", "", "", 403, ""},
		{"settings", "null", "GET", "/api/settings", "", "", 403, ""},
		{"sentry ui", "null", "GET", "/api/sentry/exceptions", "", "", 403, ""},
		{"websocket", "null", "GET", "/connection/websocket", "", "", 403, ""},
		{"websocket /ws", "null", "GET", "/ws", "", "", 403, ""},
		// Ingestion keeps its CORS: a page from file:// still sends events.
		{"sentry envelope", "null", "POST", "/api/1/envelope/", "", envelope, 200, "*"},
		{"sentry envelope preflight", "null", "OPTIONS", "/api/1/envelope/", "POST", "", 204, "*"},
		{"sentry store preflight", "null", "OPTIONS", "/api/1/store/", "POST", "", 204, "*"},
		{"sentry cron check-in", "null", "GET", "/api/1/cron/nightly/public", "", "", 0, "*"},
		{"http dump", "null", "POST", "/anything", "", "hi", 200, "*"},
		// A loopback page (the dev UI on another port) and no origin: as before.
		{"loopback page reads", "http://localhost:5173", "GET", "/api/events", "", "", 200, "*"},
		{"no origin reads", "", "GET", "/api/events", "", "", 200, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "http://127.0.0.1:8000"+tt.path, strings.NewReader(tt.body))
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			if tt.preflight != "" {
				r.Header.Set("Access-Control-Request-Method", tt.preflight)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if tt.code != 0 && w.Code != tt.code {
				t.Errorf("code %d, want %d (%s)", w.Code, tt.code, w.Body.String())
			}
			if tt.code == 0 && w.Code == http.StatusForbidden {
				t.Errorf("refused: %s", w.Body.String())
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tt.acao {
				t.Errorf("Access-Control-Allow-Origin %q, want %q", got, tt.acao)
			}
		})
	}
	// The refused delete did not happen.
	if ev, _ := store.FindByUUID(t.Context(), "e1"); ev == nil {
		t.Error("event e1 was deleted by an Origin: null request")
	}
}

// TestOriginGuard_OtherSite: with default cors_origins ["*"] a page of
// another site cannot read, delete or import through the management API or
// open the WebSocket; it still sends events (GHSA-jv5x-3m8r-p84p).
func TestOriginGuard_OtherSite(t *testing.T) {
	h, store := guardedHandler(t)
	if err := store.Store(t.Context(), event.Event{UUID: "e1", Type: "sentry", Payload: []byte(`{}`), Project: "default", Timestamp: 1}); err != nil {
		t.Fatal(err)
	}
	envelope := "{\"event_id\":\"0123456789abcdef0123456789abcdef\"}\n{\"type\":\"event\"}\n{\"message\":\"boom\",\"level\":\"error\"}"
	const evil = "https://evil.example"

	tests := []struct {
		name, origin, fetchSite, method, path, preflight, body string
		code                                                   int
		acao                                                   string
	}{
		{"read events", evil, "cross-site", "GET", "/api/events", "", "", 403, ""},
		{"read one event", evil, "cross-site", "GET", "/api/event/e1", "", "", 403, ""},
		{"read preflight", evil, "cross-site", "OPTIONS", "/api/events", "GET", "", 403, ""},
		{"clear all", evil, "cross-site", "DELETE", "/api/events", "", "", 403, ""},
		{"clear all preflight", evil, "cross-site", "OPTIONS", "/api/events", "DELETE", "", 403, ""},
		{"openapi import", evil, "cross-site", "POST", "/api/mocks/import/openapi", "", `{"url":"http://127.0.0.1:1/x"}`, 403, ""},
		{"openapi import preflight", evil, "cross-site", "OPTIONS", "/api/mocks/import/openapi", "POST", "", 403, ""},
		{"websocket", evil, "cross-site", "GET", "/connection/websocket", "", "", 403, ""},
		{"no fetch metadata", evil, "", "GET", "/api/events", "", "", 403, ""},
		{"public ip page", "http://192.168.1.5:8080", "cross-site", "GET", "/api/events", "", "", 403, ""},
		// Ingestion keeps CORS "*".
		{"sentry envelope", evil, "cross-site", "POST", "/api/1/envelope/", "", envelope, 200, "*"},
		{"sentry envelope preflight", evil, "cross-site", "OPTIONS", "/api/1/envelope/", "POST", "", 204, "*"},
		{"http dump", evil, "cross-site", "POST", "/anything", "", "hi", 200, "*"},
		// The UI: same origin, also behind a proxy that rewrites Host.
		{"ui same origin", "http://127.0.0.1:8000", "same-origin", "GET", "/api/events", "", "", 200, "*"},
		{"ui behind proxy", "https://bugs.example.com", "same-origin", "GET", "/api/events", "", "", 200, "*"},
		{"ui old browser", "http://127.0.0.1:8000", "", "DELETE", "/api/event/e1", "", "", 0, "*"},
		{"no origin", "", "", "GET", "/api/events", "", "", 200, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "http://127.0.0.1:8000"+tt.path, strings.NewReader(tt.body))
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			if tt.fetchSite != "" {
				r.Header.Set("Sec-Fetch-Site", tt.fetchSite)
			}
			if tt.preflight != "" {
				r.Header.Set("Access-Control-Request-Method", tt.preflight)
			}
			if tt.body != "" && strings.HasPrefix(tt.body, "{\"url") {
				r.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if tt.code != 0 && w.Code != tt.code {
				t.Errorf("code %d, want %d (%s)", w.Code, tt.code, w.Body.String())
			}
			if tt.code == 0 && w.Code == http.StatusForbidden {
				t.Errorf("refused: %s", w.Body.String())
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tt.acao {
				t.Errorf("Access-Control-Allow-Origin %q, want %q", got, tt.acao)
			}
		})
	}
}

// TestOriginGuard_ListedOriginAndHost: an origin listed in cors_origins may
// call the API; on a loopback listener a foreign Host (DNS rebinding) is
// refused unless it is a listed origin's host.
func TestOriginGuard_ListedOriginAndHost(t *testing.T) {
	h, _ := guardedHandlerWith(t, []string{"*", "https://app.example"})
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8000}

	tests := []struct {
		name, host, origin string
		local              net.Addr
		code               int
	}{
		{"listed origin", "127.0.0.1:8000", "https://app.example", loopback, 200},
		{"unlisted origin", "127.0.0.1:8000", "https://other.example", loopback, 403},
		{"rebound host", "evil.example:8000", "http://evil.example:8000", loopback, 403},
		{"rebound host, no origin", "evil.example:8000", "", loopback, 403},
		{"listed host on loopback", "app.example", "", loopback, 200},
		{"localhost host", "localhost:8000", "http://localhost:8000", loopback, 200},
		{"any host off loopback", "bugs.internal:8000", "http://bugs.internal:8000", &net.TCPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 8000}, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://"+tt.host+"/api/events", nil)
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, tt.local))
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.code {
				t.Errorf("code %d, want %d (%s)", w.Code, tt.code, w.Body.String())
			}
		})
	}
}
