package mcp

import (
	"context"
	"database/sql"

	"github.com/buggregator/server/v2/modules/sentry"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type serviceMapInput struct {
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Window  string `json:"window,omitempty" jsonschema:"Period up to now: 15m, 1h, 24h, 7d, or all (default 1h)"`
}

func registerServiceMapTools(server *sdkmcp.Server, db *sql.DB) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "service_map_get",
		Description: "Which services call which, from Sentry and OpenTelemetry traces: nodes (services, databases, caches, queues, external hosts) and edges (calls), " +
			"each with request and error counts, error_rate, average and p95 duration. Each edge has up to three example traces, failed ones first: read one with trace_get.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in serviceMapInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := sentry.ServiceMapForAgent(db, in.Project, in.Window)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})
}
