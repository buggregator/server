package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// StartHTTP runs the MCP server over HTTP (Streamable HTTP / SSE).
// This enables remote MCP access for AI assistants over the network.
// If authToken is non-empty, requests must include "Authorization: Bearer <token>".
func StartHTTP(ctx context.Context, addr, authToken string, server *sdkmcp.Server) error {
	mux := http.NewServeMux()
	mux.Handle("/", httpHandler(authToken, server))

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
func httpHandler(authToken string, server *sdkmcp.Server) http.Handler {
	var h http.Handler = sdkmcp.NewStreamableHTTPHandler(
		func(r *http.Request) *sdkmcp.Server {
			return server
		},
		nil,
	)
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
