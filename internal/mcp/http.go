package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	serverhttp "github.com/buggregator/server/v2/internal/server/http"
)

// StartHTTP runs the MCP server over HTTP (Streamable HTTP / SSE).
// This enables remote MCP access for AI assistants over the network.
// If authToken is non-empty, requests must include "Authorization: Bearer <token>".
// corsOrigins and allowedHosts are the main port's settings, for the Host check.
func StartHTTP(ctx context.Context, addr, authToken string, corsOrigins, allowedHosts []string, server *sdkmcp.Server) error {
	mux := http.NewServeMux()
	mux.Handle("/", httpHandler(authToken, corsOrigins, allowedHosts, server))

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	slog.Info("MCP HTTP server started", "addr", addr, "auth", authToken != "")

	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()

	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// httpHandler serves MCP over Streamable HTTP. The SDK refuses cross-origin
// browser requests (Origin check) and POSTs that are not application/json, so
// a web page cannot call the local endpoint (GHSA-89xv-2j6f-qhc8).
// The Host header is checked as on the main port (HostGuard), with or without
// a token, whatever address the server listens on. MCP clients send no Origin
// and connect by any name.
func httpHandler(authToken string, corsOrigins, allowedHosts []string, server *sdkmcp.Server) http.Handler {
	return serverhttp.HostGuard(streamable(authToken, server, nil), corsOrigins, allowedHosts)
}

// Handler serves MCP on /mcp of the main port, behind its OriginGuard, and
// is stricter than the page: no other site gets in, listed in cors_origins or
// not (the SDK's Origin check), and "*" in allowed_hosts does not count.
//
// The SDK's own Host check is off: behind a reverse proxy on this machine
// every connection is a loopback one with a foreign Host. HostGuard judges
// browsers, which is who that check is against.
//
// Streams end with ctx: http.Server.Shutdown would wait for them forever.
func Handler(ctx context.Context, authToken string, corsOrigins, allowedHosts []string, server *sdkmcp.Server) http.Handler {
	names := slices.DeleteFunc(slices.Clone(allowedHosts), func(h string) bool { return strings.TrimSpace(h) == "*" })
	h := streamable(authToken, server, &sdkmcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	h = serverhttp.HostGuard(h, corsOrigins, names)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		h.ServeHTTP(w, r.WithContext(rctx))
	})
}

// ClosedHandler answers /mcp while sign-in is on and no token is set: without
// one MCP would be a way around the sign-in.
func ClosedHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"mcp_token_required","error":"sign-in is on: set mcp.auth_token (MCP_AUTH_TOKEN) on the server and send it as a Bearer token"}` + "\n"))
	})
}

func streamable(authToken string, server *sdkmcp.Server, opts *sdkmcp.StreamableHTTPOptions) http.Handler {
	var h http.Handler = sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, opts)
	if authToken != "" {
		h = authMiddleware(authToken, h)
	}
	return h
}

func authMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+token {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
