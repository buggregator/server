package mcp

import (
	"context"
	"database/sql"

	"github.com/buggregator/server/v2/modules/sentry"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type logsListInput struct {
	Source  string `json:"source,omitempty" jsonschema:"Comma list of monolog, sentry, otel"`
	Level   string `json:"level,omitempty" jsonschema:"Comma list of trace, debug, info, warn, error, fatal (Monolog WARNING is warn, NOTICE info, CRITICAL/ALERT/EMERGENCY fatal)"`
	Channel string `json:"channel,omitempty" jsonschema:"Exact Monolog channel"`
	Service string `json:"service,omitempty" jsonschema:"Exact service name of a Sentry or OpenTelemetry log"`
	TraceID string `json:"trace_id,omitempty" jsonschema:"Only logs of this trace"`
	SpanID  string `json:"span_id,omitempty" jsonschema:"Only logs of this span (Sentry/OpenTelemetry logs)"`
	Search  string `json:"search,omitempty" jsonschema:"Words that must all occur in the message or in a value of its context/extra/attributes (not in keys), case-insensitive for Latin letters; \"quoted text\" is one phrase"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Window  string `json:"window,omitempty" jsonschema:"Only logs within this period: 15m, 1h, 24h, 7d"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Logs to return, newest first (default 50, max 200)"`
}

// registerLogTools adds logs_list: one stream of Monolog records, Sentry
// logs and OpenTelemetry logs, as GET /api/logs.
func registerLogTools(server *sdkmcp.Server, db *sql.DB) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "logs_list",
		Description: "Application logs from every source in one stream, newest first: Monolog records, Sentry logs and OpenTelemetry logs. " +
			"Each row has source, level (one vocabulary: trace, debug, info, warn, error, fatal; Monolog's own name in level_name), message (body), " +
			"channel or service, trace_id/span_id when known, timestamp and attributes (Monolog context/extra). " +
			"Filter by source, level, trace_id (all logs of one request; see trace_get) or search words. total counts every match.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in logsListInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := sentry.LogsForAgent(db, sentry.LogsQuery{
			Source: in.Source, Level: in.Level, Channel: in.Channel, Service: in.Service,
			TraceID: in.TraceID, SpanID: in.SpanID, Search: in.Search, Project: in.Project,
			Window: in.Window, Limit: in.Limit,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})
}
