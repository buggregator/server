package mcp

import (
	"context"
	"database/sql"

	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/internal/related"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type correlateInput struct {
	UUID      string   `json:"uuid,omitempty" jsonschema:"Start from this event, of any type"`
	TraceID   string   `json:"trace_id,omitempty" jsonschema:"Start from this trace"`
	RequestID string   `json:"request_id,omitempty" jsonschema:"Start from an id your app puts into its signals (an X-Request-Id header, a log context field, a Sentry tag); found as text in the newest events, transactions and logs. At least 6 characters"`
	At        string   `json:"at,omitempty" jsonschema:"Start from this moment (RFC 3339 or unix seconds) when you have no id"`
	WindowSec *float64 `json:"window_sec,omitempty" jsonschema:"Also take what happened this many seconds before and after (default 5, max 300); 0 = only what is tied by an id"`
	Project   string   `json:"project,omitempty" jsonschema:"Only this project. Without it: items tied by an id come from every project; items matched by time come from the projects of the tied ones plus default (where signals without a project land), or from every project when you start from at or all tied items are in default"`
	Limit     int      `json:"limit,omitempty" jsonschema:"Timeline items to return (default 100, max 300)"`
}

func registerCorrelateTools(server *sdkmcp.Server, db *sql.DB) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "debug_correlate",
		Description: "What else happened around one failure, in one call: a timeline of exceptions, failed spans, requests (transactions), logs, HTTP calls, mail, SMS, var-dumps, Ray dumps and profiles. " +
			"Give one of uuid (any event), trace_id, request_id or at. " +
			"matched_by says how sure each item is: trace and request_id items belong to the same request; time items only happened close to it and may be unrelated; a request that began over an hour before the window is not among them. Items of another trace are left out (other_traces counts them). " +
			"truncated=true: too much happened and only part was read, failures first; counts are too low and quiet items may be missing; narrow window_sec or project. " +
			"likely_cause is the earliest failure, a starting point and not a verdict. " +
			"Read an item in full by its kind: exception → sentry_event, transaction and span → trace_get with its trace_id, log → logs_list, http → http_get, mail → smtp_get, dump → vardump_get, profile → profiler_top, the rest → event_get.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in correlateInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := related.Find(ctx, db, related.Input{
			UUID: in.UUID, TraceID: in.TraceID, RequestID: in.RequestID, At: in.At,
			WindowSec: in.WindowSec, Project: in.Project, Limit: in.Limit,
		})
		if err != nil {
			return nil, nil, err
		}
		return mcptool.JSON(correlateAnswer(res)), nil, nil
	})
}

func correlateAnswer(r *related.Result) map[string]any {
	counts := map[string]int{}
	for _, m := range []map[string]int{r.Tied, r.Near} {
		for kind, n := range m {
			counts[kind] += n
		}
	}
	res := map[string]any{
		"anchor_time": r.AnchorTime,
		"trace_ids":   r.TraceIDs,
		"counts":      counts,
		"timeline":    r.Items,
	}
	if r.From != "" {
		res["window"] = map[string]any{"from": r.From, "to": r.To}
	}
	if r.Truncated {
		res["truncated"] = true
	}
	if r.Omitted > 0 {
		res["omitted"] = r.Omitted
	}
	if r.OtherTraces > 0 {
		res["other_traces"] = r.OtherTraces
	}
	if r.Cause != nil {
		res["likely_cause"] = r.Cause.Brief()
	}
	return res
}
