package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/module"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

// mcpMainPort serves the main port as Run does: /mcp, the intake ("dump"),
// CORS and the origin guard.
func mcpMainPort(t *testing.T, ctx context.Context, cfg Config) *httptest.Server {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	registry := module.NewRegistry()
	a := New(cfg, db, registry, ws.NewHub(), storage.NewSQLiteStore(db), nil, nil)
	store, es := a.wireEventService()
	mux := http.NewServeMux()
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	var server *sdkmcp.Server
	if a.cfg.MCP.On() {
		server = a.newMCPServer(ctx, store, es)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "dump") })
	a.registerMCP(ctx, mux, server)
	origins := a.cfg.Server.CORSOrigins
	h := httpserver.OriginGuard(httpserver.CORSMiddleware(mux, origins, "/mock/"), mux, origins, a.cfg.Server.AllowedHosts)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPMainPort_Access(t *testing.T) {
	const evil = "http://evil.example"
	anyone := ServerConfig{CORSOrigins: []string{"*"}, AllowedHosts: []string{"*"}}
	listed := ServerConfig{CORSOrigins: []string{"*", "https://app.example"}, AllowedHosts: []string{"bugs.test"}}
	defaults := ServerConfig{CORSOrigins: []string{"*"}}
	sso := AuthConfig{Enabled: true}
	token := MCPConfig{AuthToken: "secret"}

	for _, tt := range []struct {
		name                            string
		cfg                             Config
		method, host, origin, site, tok string
		want                            int
		body                            string
	}{
		{name: "agent, nothing set", cfg: Config{Server: defaults}, want: 200, body: "serverInfo"},
		{name: "agent, by another name", cfg: Config{Server: defaults}, host: "bugs.example.com", want: 200, body: "serverInfo"},

		{name: "other site", cfg: Config{Server: defaults}, origin: evil, site: "cross-site", want: 403, body: "MCP is not available"},
		{name: "other site, preflight", cfg: Config{Server: defaults}, method: "OPTIONS", origin: evil, want: 403, body: "cross_origin"},
		{name: "page without an origin", cfg: Config{Server: defaults}, origin: "null", want: 403, body: "origin_null"},
		{name: "other host", cfg: Config{Server: defaults}, host: "evil.example", origin: evil, want: 403, body: "host_not_allowed"},
		{name: "page of another local port", cfg: Config{Server: defaults}, origin: "http://localhost:3000", want: 403},
		{name: "origin listed for the API", cfg: Config{Server: listed}, origin: "https://app.example", site: "cross-site", want: 403},
		{name: "allowed host", cfg: Config{Server: listed}, host: "bugs.test", origin: "http://bugs.test", want: 200, body: "serverInfo"},
		{name: "everything *: other site", cfg: Config{Server: anyone}, origin: evil, site: "cross-site", want: 403},
		{name: "everything *: other host", cfg: Config{Server: anyone}, host: "evil.example", origin: evil, want: 403, body: "host_not_allowed"},

		{name: "token, not sent", cfg: Config{Server: defaults, MCP: token}, want: 401},
		{name: "token, sent", cfg: Config{Server: defaults, MCP: token}, tok: "secret", want: 200, body: "serverInfo"},
		{name: "sign-in, no token set", cfg: Config{Server: defaults, Auth: sso}, want: 403, body: "mcp_token_required"},
		{name: "sign-in, token not sent", cfg: Config{Server: defaults, Auth: sso, MCP: token}, want: 401},
		{name: "sign-in, token sent", cfg: Config{Server: defaults, Auth: sso, MCP: token}, tok: "secret", want: 200, body: "serverInfo"},

		{name: "off: a dump like any other", cfg: Config{Server: defaults, MCP: MCPConfig{Enabled: new(false)}}, want: 200, body: "dump"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := mcpMainPort(t, t.Context(), tt.cfg)
			if tt.method == "" {
				tt.method = "POST"
			}
			r, _ := http.NewRequest(tt.method, srv.URL+"/mcp", strings.NewReader(mcpInitialize))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if tt.host != "" {
				r.Host = tt.host
			}
			for k, v := range map[string]string{"Origin": tt.origin, "Sec-Fetch-Site": tt.site} {
				if v != "" {
					r.Header.Set(k, v)
				}
			}
			if tt.tok != "" {
				r.Header.Set("Authorization", "Bearer "+tt.tok)
			}
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tt.want || !strings.Contains(string(body), tt.body) {
				t.Errorf("%d %s, want %d with %q", resp.StatusCode, body, tt.want, tt.body)
			}
			if (tt.name == "other site" || tt.body == "cross_origin" || tt.body == "origin_null") && resp.Header.Get("Access-Control-Allow-Origin") != "" {
				t.Error("a refusal carries CORS headers")
			}
		})
	}
}

func connectMCP(t *testing.T, srv *httptest.Server) *sdkmcp.ClientSession {
	t.Helper()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &sdkmcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestMCPMainPort_ReadOnly(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		cs := connectMCP(t, mcpMainPort(t, t.Context(), Config{MCP: MCPConfig{ReadOnly: readOnly}}))
		res, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		has := func(name string) bool {
			return slices.ContainsFunc(res.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == name })
		}
		if !has("event_get") || has("event_delete") == readOnly {
			t.Errorf("read_only %v: event_get %v, event_delete %v", readOnly, has("event_get"), has("event_delete"))
		}
		cs.Close()
	}
}

// The server stops with an agent connected: its open stream must not hold
// http.Server.Shutdown.
func TestMCPMainPort_StopWithAgentConnected(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	srv := mcpMainPort(t, ctx, Config{})
	cs := connectMCP(t, srv)
	defer cs.Close()

	held, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := srv.Config.Shutdown(held); err == nil {
		t.Fatal("no stream was open: the test checks nothing")
	}
	stop()
	done, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.Config.Shutdown(done); err != nil {
		t.Errorf("shutdown with an agent connected: %v", err)
	}
}

// With metrics on, the agent's event stream must open: the metrics wrapper
// has to pass Flush on, or the stream's headers never leave the server.
func TestMCPMainPort_MetricsOn(t *testing.T) {
	inner := mcpMainPort(t, t.Context(), Config{})
	srv := httptest.NewServer(metrics.HTTPMiddleware(inner.Config.Handler, metrics.NewCollector()))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	done := make(chan struct{})
	go func() { // Connect does not heed its context here
		defer close(done)
		defer connectMCP(t, srv).Close()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("an MCP client cannot connect with metrics on")
	}
}

func TestMCPSettings(t *testing.T) {
	sso := AuthConfig{Enabled: true}
	for _, tt := range []struct {
		name string
		cfg  Config
		want httpserver.MCPSettings
	}{
		{"nothing set", Config{}, httpserver.MCPSettings{State: "on", Auth: "none"}},
		{"token, read only", Config{MCP: MCPConfig{AuthToken: "s", ReadOnly: true}}, httpserver.MCPSettings{State: "on", Auth: "token", ReadOnly: true}},
		{"off", Config{MCP: MCPConfig{Enabled: new(false)}, Auth: sso}, httpserver.MCPSettings{State: "off", Auth: "none"}},
		{"sign-in", Config{Auth: sso}, httpserver.MCPSettings{State: "token_required", Auth: "none"}},
		{"sign-in, token", Config{Auth: sso, MCP: MCPConfig{AuthToken: "s"}}, httpserver.MCPSettings{State: "on", Auth: "token"}},
	} {
		if got := (&App{cfg: tt.cfg}).mcpSettings(); got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
}
