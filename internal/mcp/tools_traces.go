package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"

	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/modules/sentry"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type sentryTracesListInput struct {
	Project       string `json:"project,omitempty" jsonschema:"Project key"`
	Name          string `json:"name,omitempty" jsonschema:"Only traces whose root transaction name contains this text, any case (a route like /orders or a job class)"`
	MinDurationMS int    `json:"min_duration_ms,omitempty" jsonschema:"Only traces whose root transaction took at least this many milliseconds"`
	NPlusOne      bool   `json:"n_plus_one,omitempty" jsonschema:"Only traces with an N+1 query group (the same SQL repeated in one transaction); looks through the newest 1000 traces"`
	Window        string `json:"window,omitempty" jsonschema:"Only traces that started within this period: 15m, 1h, 24h, 7d"`
	Limit         int    `json:"limit,omitempty" jsonschema:"Traces to return (default 20, max 100)"`
}

type sentryTraceGetInput struct {
	TraceID  string `json:"trace_id" jsonschema:"Trace id (from sentry_traces_list, or trace_id of a Sentry error event)"`
	Project  string `json:"project,omitempty" jsonschema:"Only this project's part of a distributed trace"`
	MaxSpans int    `json:"max_spans,omitempty" jsonschema:"Spans to include, earliest first (default 300, max 2000); N+1 groups and counts always cover the whole trace"`
}

// Each trace tool also has a neutral name (traces_list, trace_get): the
// traces are Sentry's and OpenTelemetry's. Both names run the same code.
func registerTraceTools(server *sdkmcp.Server, db *sql.DB) {
	for _, name := range []string{"sentry_traces_list", "traces_list"} {
		registerTracesList(server, db, name)
	}
	for _, name := range []string{"sentry_trace_get", "trace_get"} {
		registerTraceGet(server, db, name)
	}
	registerTracesWait(server, db)
}

const (
	tracesWaitDefault = 20
	tracesWaitMax     = 30
)

type tracesWaitInput struct {
	Since         string           `json:"since,omitempty" jsonschema:"Only traces that change after this moment: meta.cursor of an earlier traces_list or traces_wait, RFC 3339 or unix seconds. Default: the start of this call"`
	TraceID       string           `json:"trace_id,omitempty" jsonschema:"Only this trace"`
	Project       string           `json:"project,omitempty" jsonschema:"Only the part of each trace sent to this project"`
	Source        string           `json:"source,omitempty" jsonschema:"sentry or otel: only traces with a part from it"`
	Service       string           `json:"service,omitempty" jsonschema:"Only traces with a part of this service: the whole name, any case, * for any characters"`
	Name          string           `json:"name,omitempty" jsonschema:"The whole name of the root transaction, any case, * for any characters: GET /api/*"`
	HasRoot       *bool            `json:"has_root,omitempty" jsonschema:"true: the root transaction has come, so the request is done; false: not yet"`
	HasErrors     bool             `json:"has_errors,omitempty" jsonschema:"Only traces with a failed span, a Sentry error, or a log line of level error or fatal"`
	NPlusOne      bool             `json:"n_plus_one,omitempty" jsonschema:"Only traces with an N+1 query group"`
	MinDurationMS float64          `json:"min_duration_ms,omitempty" jsonschema:"The whole trace lasts at least this many milliseconds"`
	MinSpans      int              `json:"min_spans,omitempty" jsonschema:"The trace has at least this many spans and transactions"`
	Spans         []map[string]any `json:"spans,omitempty" jsonschema:"Each condition is met by a span of the trace. Fields: op, description, service_name, source, peer_type (db, http, cache, queue, unknown), is_error, attributes (an object). A text is the whole value, any case, * for any characters; a list is any of its values. Example: [{\"op\": \"db*\", \"attributes\": {\"db.system\": \"mysql\"}}]"`
	From          string           `json:"from,omitempty" jsonschema:"Last changed at this time or later: unix seconds, ISO 8601, or a duration back from now like 5m"`
	To            string           `json:"to,omitempty" jsonschema:"Last changed at this time or earlier, in the forms of from"`
	Search        string           `json:"search,omitempty" jsonschema:"Words that all occur in the names, status messages, attributes (key=value) and events of the spans; \"quoted text\" is one phrase"`
	Regex         bool             `json:"regex,omitempty" jsonschema:"search is a regular expression, any case"`
	Count         int              `json:"count,omitempty" jsonschema:"Traces to wait for (default 1, max 100)"`
	TimeoutSec    int              `json:"timeout_sec,omitempty" jsonschema:"How long to wait, in seconds (default 20, max 30)"`
}

// query is the input as the query of GET /api/traces/find/wait, which checks it.
func (in tracesWaitInput) query() (url.Values, error) {
	q := url.Values{"timeout": {strconv.Itoa(mcptool.Limit(in.TimeoutSec, tracesWaitDefault, tracesWaitMax)) + "s"}}
	for name, v := range map[string]string{
		"since": in.Since, "trace_id": in.TraceID, "project": in.Project, "source": in.Source, "service": in.Service,
		"name": in.Name, "from": in.From, "to": in.To, "search": in.Search,
	} {
		if v != "" {
			q.Set(name, v)
		}
	}
	for name, on := range map[string]bool{"has_errors": in.HasErrors, "n_plus_one": in.NPlusOne, "regex": in.Regex} {
		if on {
			q.Set(name, "true")
		}
	}
	if in.HasRoot != nil {
		q.Set("has_root", strconv.FormatBool(*in.HasRoot))
	}
	if in.MinDurationMS != 0 {
		q.Set("min_duration_ms", strconv.FormatFloat(in.MinDurationMS, 'f', -1, 64))
	}
	for name, n := range map[string]int{"min_spans": in.MinSpans, "count": in.Count} {
		if n != 0 {
			q.Set(name, strconv.Itoa(n))
		}
	}
	if in.Spans != nil {
		spans, err := json.Marshal(in.Spans)
		if err != nil {
			return nil, err
		}
		q.Set("spans", string(spans))
	}
	return q, nil
}

func registerTracesWait(server *sdkmcp.Server, db *sql.DB) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "traces_wait",
		Description: "Wait until a trace that matches changes after since, then return its row. Without since only what comes after the call starts counts: " +
			"take meta.cursor from traces_list before you run the code and pass it as since. " +
			"A trace comes in parts and counts once a change makes it match, so the filter is what to wait for: " +
			"has_root=true for a finished request, spans for the spans you need, has_errors=true. All conditions must hold. " +
			"No trace in time answers timed_out=true with what came; call again with the returned meta.cursor to wait on. " +
			"Then call trace_get with a trace_id.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in tracesWaitInput) (*sdkmcp.CallToolResult, any, error) {
		q, err := in.query()
		if err != nil {
			return nil, nil, err
		}
		res, err := sentry.WaitTracesForAgent(ctx, db, q)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})
}

func registerTracesList(server *sdkmcp.Server, db *sql.DB, name string) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: name,
		Description: "Performance traces from Sentry and OpenTelemetry (requests, commands, queue jobs sent with tracing on), newest first, one row per trace: " +
			"root transaction name, op, status, whole-trace duration, span and error counts, services and the number of N+1 query groups. " +
			"has_root=false: the root transaction has not come, so the request may still be running. " +
			"Filter by route/name, minimum duration or n_plus_one=true to find slow requests and repeated queries. " +
			"Then call trace_get (same as sentry_trace_get) with a trace_id. " +
			"meta.cursor is the moment of the answer: pass it to traces_wait as since.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in sentryTracesListInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := sentry.TracesForAgent(ctx, db, sentry.TracesQuery{
			Project: in.Project, Name: in.Name, MinDurationMS: in.MinDurationMS,
			NPlusOne: in.NPlusOne, Window: in.Window, Limit: in.Limit,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})
}

func registerTraceGet(server *sdkmcp.Server, db *sql.DB, name string) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: name,
		Description: "One trace (Sentry or OpenTelemetry): the root transaction, the request timeline as a span tree (op, description such as the SQL or URL, " +
			"start offset and duration in ms, errors, code place file:line when the SDK sent it), N+1 groups (normalized query, count, total ms, " +
			"origin file:line), the errors raised in the trace and the queue job attempts that ran in it. " +
			"Each error has its type, message and frame (file, line, function of the top in-app frame); " +
			"call sentry_event with the error's id as uuid for the full stack.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in sentryTraceGetInput) (*sdkmcp.CallToolResult, any, error) {
		if in.TraceID == "" {
			return nil, nil, fmt.Errorf("trace_id is required")
		}
		res, err := sentry.TraceForAgent(db, in.TraceID, in.Project, in.MaxSpans)
		if err != nil {
			return nil, nil, err
		}
		if res == nil {
			return nil, nil, fmt.Errorf("trace not found: %s", in.TraceID)
		}
		return jsonResult(res)
	})
}

func jsonResult(v any) (*sdkmcp.CallToolResult, any, error) {
	data, _ := json.MarshalIndent(v, "", "  ")
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(data)}},
	}, nil, nil
}
