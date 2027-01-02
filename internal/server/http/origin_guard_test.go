package http_test

import (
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
	"github.com/buggregator/server/v2/modules/mcpdebug"
	"github.com/buggregator/server/v2/modules/mqtt"
	"github.com/buggregator/server/v2/modules/sentry"
)

// guardedHandler wires the core API, Sentry, HTTP dumps (mocks), the
// WebSocket and ingestion, then CORS "*" and the origin guard, as app.Run
// does with auth off and default cors_origins.
func guardedHandler(t *testing.T) (http.Handler, event.Store) {
	return guardedHandlerWith(t, []string{"*"}, nil)
}

func guardedHandlerWith(t *testing.T, origins, hosts []string) (http.Handler, event.Store) {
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
	mcpServers := mcpdebug.New(mcpdebug.Config{})
	registry.Register(mcpServers)
	t.Cleanup(mcpServers.Close)
	broker := mqtt.New(mqtt.Config{Publish: true})
	registry.Register(broker)
	t.Cleanup(broker.Close)
	mux := http.NewServeMux()
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	noop := func(next http.Handler) http.Handler { return next }
	registry.RegisterProtectedRoutes(mux, noop)
	es := serverhttp.NewEventService(store, hub, registry, nil, db)
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, []string{"sentry"}, serverhttp.AuthSettings{}, noop, serverhttp.ListLimits{}, nil, map[string]int{"http": 8000}, serverhttp.MCPSettings{})
	mux.HandleFunc("GET /connection/websocket", hub.HandleUpgrade)
	mux.HandleFunc("GET /ws", hub.HandleUpgrade)
	mux.Handle("/", serverhttp.NewIngestionPipeline(registry.Handlers(), es, fstest.MapFS{"index.html": {Data: []byte("spa")}}))

	h := serverhttp.CORSMiddleware(mux, origins, "/mock/")
	return serverhttp.OriginGuard(h, mux, origins, hosts), store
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
		{"openapi operations", evil, "cross-site", "POST", "/api/mocks/import/openapi/operations", "", `{"url":"http://127.0.0.1:1/x"}`, 403, ""},
		{"openapi import preflight", evil, "cross-site", "OPTIONS", "/api/mocks/import/openapi", "POST", "", 403, ""},
		{"websocket", evil, "cross-site", "GET", "/connection/websocket", "", "", 403, ""},
		{"mcp server of the person", evil, "cross-site", "POST", "/mcp/shop", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 403, ""},
		{"refresh of an mcp server", evil, "cross-site", "POST", "/api/mcp/refresh", "", `{"server":"s"}`, 403, ""},
		{"call of an mcp tool", evil, "cross-site", "POST", "/api/mcp/call", "", `{"server":"s","tool":"t","confirm":true}`, 403, ""},
		{"repeat of an mcp call", evil, "cross-site", "POST", "/api/mcp/repeat", "", `{"call_id":"c","confirm":true}`, 403, ""},
		{"stop of an mcp call", evil, "cross-site", "POST", "/api/mcp/repeat/stop", "", `{"call_id":"c"}`, 403, ""},
		{"rule for an mcp server", evil, "cross-site", "POST", "/api/mcp/rules", "", `{"server":"s","action":"drop"}`, 403, ""},
		{"mock of an mcp server", evil, "cross-site", "POST", "/api/mcp/mocks", "", `{"from_server":"s"}`, 403, ""},
		{"call of a mock mcp server", evil, "cross-site", "POST", "/mcp/mock/shop", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 403, ""},
		{"reply to an mcp server", evil, "cross-site", "POST", "/api/mcp/repeat/reply", "", `{"call_id":"c","replies":{}}`, 403, ""},
		{"message to an mqtt broker", evil, "cross-site", "POST", "/api/mqtt/publish", "", `{"topic":"a","text":"b"}`, 403, ""},
		{"clearing a retained mqtt message", evil, "cross-site", "POST", "/api/mqtt/publish/clear", "", `{"topic":"a"}`, 403, ""},
		{"frames of mcp-tap", evil, "cross-site", "POST", "/mcp/_tap", "", "{}", 403, ""},
		{"frames of mcp-tap, by the tap", "", "", "POST", "/mcp/_tap", "", "{}", 400, ""},
		{"rules for mcp-tap", evil, "cross-site", "GET", "/mcp/_tap/rules?start=x", "", "", 403, ""},
		{"rules for mcp-tap, by the tap", "", "", "GET", "/mcp/_tap/rules?start=x", "", "", 404, ""},
		{"mcp server, no fetch metadata", evil, "", "POST", "/mcp/shop", "", "{}", 403, ""},
		{"sign-in of a server", evil, "cross-site", "POST", "/mcp/shop/_auth/token", "", "grant_type=refresh_token", 403, ""},
		{"sign-in of a server, register", evil, "", "POST", "/mcp/shop/_auth/register", "", "{}", 403, ""},
		{"sign-in of a server, about it", evil, "cross-site", "GET", "/.well-known/oauth-protected-resource/mcp/shop", "", "", 403, ""},
		{"sign-in of a server, about us", evil, "cross-site", "GET", "/.well-known/oauth-authorization-server/mcp/shop/_auth", "", "", 403, ""},
		{"sign-in of a server, by an agent", "", "", "GET", "/.well-known/oauth-protected-resource/mcp/shop", "", "", 404, ""},
		{"sign-in of a server, the browser comes back", "", "cross-site", "GET", "/mcp/shop/_auth/callback?code=x", "", "", 404, ""},
		{"mcp server, asked by an agent", "", "", "POST", "/mcp/shop", "", "{}", 404, ""},
		{"mcp server, preflight", evil, "cross-site", "OPTIONS", "/mcp/shop", "POST", "", 403, ""},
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

// TestOriginGuard_ListedOriginAndHost: an origin listed in cors_origins
// (written in any form) may call the API; a browser request naming a host
// that is not allowed (DNS rebinding) is refused, other clients are not.
func TestOriginGuard_ListedOriginAndHost(t *testing.T) {
	h, _ := guardedHandlerWith(t, []string{"*", "HTTPS://App.example:443/"}, []string{"bugs.test", "https://Proxy.example/"})

	tests := []struct {
		name, host, origin, fetchSite string
		code                          int
		acao                          string
	}{
		{"listed origin", "127.0.0.1:8000", "https://app.example", "cross-site", 200, "*"},
		{"unlisted origin", "127.0.0.1:8000", "https://other.example", "cross-site", 403, ""},
		{"rebound host, same-origin fetch", "evil.example:8000", "http://evil.example:8000", "same-origin", 403, ""},
		{"rebound host, same-origin GET without Origin", "evil.example:8000", "", "same-origin", 403, ""},
		{"rebound host, old browser", "evil.example:8000", "http://evil.example:8000", "", 403, ""},
		{"service by name, no browser", "buggregator:8000", "", "", 200, ""},
		{"ui by LAN ip", "192.168.1.10:8000", "http://192.168.1.10:8000", "same-origin", 200, "*"},
		{"ui by ipv6", "[fd00::1]:8000", "http://[fd00::1]:8000", "same-origin", 200, "*"},
		{"ui by localhost", "localhost:8000", "http://localhost:8000", "same-origin", 200, "*"},
		{"ui by host.docker.internal", "host.docker.internal:8000", "http://host.docker.internal:8000", "same-origin", 200, "*"},
		{"ui by allowed host", "bugs.test:8000", "http://bugs.test:8000", "same-origin", 200, "*"},
		{"ui by allowed host given as url", "proxy.example", "https://proxy.example", "same-origin", 200, "*"},
		{"ui by *.localhost", "buggregator.app.localhost", "http://buggregator.app.localhost", "same-origin", 200, "*"},
		{"ui by listed origin's host", "app.example", "https://app.example", "same-origin", 200, "*"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://"+tt.host+"/api/events", nil)
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			if tt.fetchSite != "" {
				r.Header.Set("Sec-Fetch-Site", tt.fetchSite)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.code {
				t.Errorf("code %d, want %d (%s)", w.Code, tt.code, w.Body.String())
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tt.acao {
				t.Errorf("Access-Control-Allow-Origin %q, want %q", got, tt.acao)
			}
		})
	}

	// A rebound host on an ingestion route still sends events.
	r := httptest.NewRequest("POST", "http://evil.example:8000/anything", strings.NewReader("hi"))
	r.Header.Set("Origin", "http://evil.example:8000")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("ingestion on a rebound host: code %d", w.Code)
	}
}

// TestOriginGuard_AnyHost: allowed_hosts "*" turns the host check off.
func TestOriginGuard_AnyHost(t *testing.T) {
	h, _ := guardedHandlerWith(t, []string{"*"}, []string{"*"})
	r := httptest.NewRequest("GET", "http://bugs.example:8000/api/events", nil)
	r.Header.Set("Origin", "http://bugs.example:8000")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("code %d, want 200 (%s)", w.Code, w.Body.String())
	}
}

// TestCORS_ListedOriginNormalized: a listed origin written with a trailing
// slash, upper case or the default port gets CORS headers.
func TestCORS_ListedOriginNormalized(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h := serverhttp.CORSMiddleware(next, []string{"HTTPS://App.example:443/", "http://localhost:3000/"})
	for origin, want := range map[string]string{
		"https://app.example":      "https://app.example",
		"http://localhost:3000":    "http://localhost:3000",
		"https://app.example:8443": "",
		"http://app.example":       "",
	} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8000/api/events", nil)
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("%s: ACAO %q, want %q", origin, got, want)
		}
	}
}

// Over MQTT in a WebSocket a page could publish to the person's broker. The page
// of the UI at the same path stays open, also under a name that is not listed.
func TestOriginGuard_MQTTOverWebSocket(t *testing.T) {
	h, _ := guardedHandlerWith(t, []string{"*", "http://shop.test"}, nil)
	const reached = http.StatusServiceUnavailable // the module has no port in this test
	for _, tt := range []struct {
		name, origin, host, upgrade string
		code                        int
	}{
		{"another site", "https://evil.example", "127.0.0.1:8000", "websocket", 403},
		{"no origin of its own", "null", "127.0.0.1:8000", "WebSocket", 403},
		{"a name that leads here", "http://evil.example", "evil.example", "websocket", 403},
		{"a page on this machine", "http://localhost:3000", "127.0.0.1:8000", "websocket", reached},
		{"a listed one", "http://shop.test", "127.0.0.1:8000", "websocket", reached},
		{"an app", "", "buggregator:8000", "websocket", reached},
		{"the page of the UI", "", "buggregator.test", "", 200},
	} {
		r := httptest.NewRequest("GET", "http://"+tt.host+"/mqtt", nil)
		r.Header.Set("Sec-WebSocket-Protocol", "mqtt")
		r.Header.Set("Sec-Fetch-Site", "none")
		if tt.origin != "" {
			r.Header.Set("Origin", tt.origin)
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		} else if tt.upgrade != "" {
			r.Header.Del("Sec-Fetch-Site")
		}
		if tt.upgrade != "" {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", tt.upgrade)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.code {
			t.Errorf("%s: %d, want %d: %s", tt.name, w.Code, tt.code, w.Body)
		}
	}
}
