package mcp

import (
	"context"
	"database/sql"

	"github.com/buggregator/server/v2/internal/event"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ToolProvider is implemented by modules that add their own MCP tools.
type ToolProvider interface {
	RegisterMCPTools(server *sdkmcp.Server)
}

// EventDeleter deletes one event; event.ErrNotFound when there is none. The app
// gives the event service, which also tells the open pages.
type EventDeleter interface {
	Delete(ctx context.Context, uuid string) error
}

// NewServer creates an MCP server with all Buggregator tools and
// resources registered, plus the tools of the given providers.
func NewServer(db *sql.DB, store event.Store, deleter EventDeleter, providers ...ToolProvider) *sdkmcp.Server {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "buggregator",
		Version: "1.0.0",
	}, &sdkmcp.ServerOptions{
		// The logging capability is what a server without options declares.
		Capabilities: &sdkmcp.ServerCapabilities{Logging: &sdkmcp.LoggingCapabilities{}},
		SubscribeHandler: func(_ context.Context, req *sdkmcp.SubscribeRequest) error {
			return checkSubscription(req.Params.URI)
		},
		UnsubscribeHandler: func(context.Context, *sdkmcp.UnsubscribeRequest) error { return nil },
	})

	registerEventTools(server, store, deleter)
	registerProfilerTools(server, db)
	registerSentryTools(server, store)
	registerQueueTools(server, db)
	registerTraceTools(server, db)
	registerLogTools(server, db)
	registerVarDumpTools(server, store)
	registerServiceMapTools(server, db)
	registerCorrelateTools(server, db)
	registerResources(server, db)
	for _, p := range providers {
		p.RegisterMCPTools(server)
	}

	return server
}
