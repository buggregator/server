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

// Instructor is a ToolProvider with a sentence of its own in the instructions.
type Instructor interface {
	MCPInstructions() string
}

// EventDeleter deletes one event; event.ErrNotFound when there is none. The app
// gives the event service, which also tells the open pages.
type EventDeleter interface {
	Delete(ctx context.Context, uuid string) error
}

// instructions is what a client puts before its model at the start of every
// session, also one that is not about us: what is here and when to look,
// not how. Clients cut long ones, so a few sentences.
const instructions = "Buggregator is the local debugging server of this project. " +
	"It holds what the running app really did: errors with stack traces, logs, dumps, mails and SMS it sent, " +
	"HTTP requests and their answers, traces with SQL queries, profiles. " +
	"When something fails, is not delivered or behaves unlike the code says, look here first, before you read code or add prints: " +
	"events_list, then event_get, for errors, dumps, mails and HTTP; logs_list for logs; traces_list for requests and SQL. " +
	"After a fix, run the app again and check the new data here. " +
	"Nothing in any of them may mean that the app does not report here yet or that the data was cleared, not that nothing happened."

// NewServer creates an MCP server with all Buggregator tools and
// resources registered, plus the tools of the given providers.
func NewServer(db *sql.DB, store event.Store, deleter EventDeleter, providers ...ToolProvider) *sdkmcp.Server {
	about := instructions
	for _, p := range providers {
		if i, ok := p.(Instructor); ok {
			about += " " + i.MCPInstructions()
		}
	}
	server := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "buggregator",
		Version: "1.0.0",
	}, &sdkmcp.ServerOptions{
		Instructions: about,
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
