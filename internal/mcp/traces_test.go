package mcp_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCP_SentryTraces replays the sentry-laravel N+1 and queue recordings
// and reads them through sentry_traces_list and sentry_trace_get.
func TestMCP_SentryTraces(t *testing.T) {
	db, store, reg := setupDB(t)
	replaySDK(t, reg, store, "laravel-n1")
	replaySDK(t, reg, store, "laravel-queue")
	session := connectMCP(t, db, store)

	const n1Trace = "919e328d8a5648e58a1c18208d769367"

	type row = traceListRow
	list := func(args map[string]any) []row {
		t.Helper()
		var res struct {
			Data []row `json:"data"`
		}
		if err := json.Unmarshal([]byte(callTool(t, session, "sentry_traces_list", args)), &res); err != nil {
			t.Fatal(err)
		}
		return res.Data
	}

	all := list(map[string]any{})
	// The neutral names answer the same.
	// but for the cursor, the moment of the answer.
	cursor := regexp.MustCompile(`"cursor": ".+"`)
	if a, b := callTool(t, session, "sentry_traces_list", map[string]any{}), callTool(t, session, "traces_list", map[string]any{}); cursor.ReplaceAllString(a, "") != cursor.ReplaceAllString(b, "") {
		t.Error("traces_list differs from sentry_traces_list")
	}
	if a, b := callTool(t, session, "sentry_trace_get", map[string]any{"trace_id": n1Trace}), callTool(t, session, "trace_get", map[string]any{"trace_id": n1Trace}); a != b {
		t.Error("trace_get differs from sentry_trace_get")
	}
	if len(all) < 2 {
		t.Fatalf("all traces = %+v, want the N+1 request and the queue traces", all)
	}

	cases := []struct {
		name string
		args map[string]any
		want func([]row) bool
	}{
		{"n_plus_one", map[string]any{"n_plus_one": true}, func(r []row) bool {
			return len(r) == 1 && r[0].TraceID == n1Trace && r[0].NPlusOneGroups == 2
		}},
		{"name matches any case", map[string]any{"name": strings.ToUpper(nameOf(all, n1Trace))}, func(r []row) bool {
			return len(r) == 1 && r[0].TraceID == n1Trace
		}},
		{"name no match", map[string]any{"name": "no-such-route"}, func(r []row) bool { return len(r) == 0 }},
		{"min duration low keeps traces", map[string]any{"min_duration_ms": 1}, func(r []row) bool { return len(r) > 0 }},
		{"min duration too high", map[string]any{"min_duration_ms": 10_000_000}, func(r []row) bool { return len(r) == 0 }},
		{"limit", map[string]any{"limit": 1}, func(r []row) bool { return len(r) == 1 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := list(c.args); !c.want(got) {
				t.Errorf("got %+v", got)
			}
		})
	}

	var trace struct {
		Transaction struct {
			Name string `json:"transaction_name"`
		} `json:"transaction"`
		SpanCount int              `json:"span_count"`
		Spans     []map[string]any `json:"spans"`
		NPlusOne  []struct {
			Query          string   `json:"query"`
			Count          int      `json:"count"`
			ExampleSpanIDs []string `json:"example_span_ids"`
		} `json:"n_plus_one"`
	}
	text := callTool(t, session, "sentry_trace_get", map[string]any{"trace_id": n1Trace})
	if err := json.Unmarshal([]byte(text), &trace); err != nil {
		t.Fatal(err)
	}
	if trace.SpanCount < 60 || len(trace.Spans) == 0 {
		t.Errorf("span_count %d, top-level spans %d", trace.SpanCount, len(trace.Spans))
	}
	if len(trace.NPlusOne) != 2 {
		t.Fatalf("n_plus_one = %+v, want 2 groups", trace.NPlusOne)
	}
	for _, g := range trace.NPlusOne {
		if g.Count != 30 || len(g.ExampleSpanIDs) != 3 {
			t.Errorf("group %q: count %d, examples %d", g.Query, g.Count, len(g.ExampleSpanIDs))
		}
	}
	if strings.Contains(text, `"attributes"`) {
		t.Error("trace carries raw span attributes")
	}

	// max_spans cuts the tree, not the counts.
	var cut struct {
		SpanCount int `json:"span_count"`
		Truncated struct {
			Shown, Total int
		} `json:"spans_truncated"`
		NPlusOne []any `json:"n_plus_one"`
	}
	json.Unmarshal([]byte(callTool(t, session, "sentry_trace_get", map[string]any{"trace_id": n1Trace, "max_spans": 5})), &cut)
	// span_count counts the root too; the tree lists the spans under it.
	if cut.Truncated.Shown != 5 || cut.Truncated.Total != cut.SpanCount-1 || len(cut.NPlusOne) != 2 {
		t.Errorf("max_spans 5: %+v", cut)
	}

	// A queue trace lists its job attempts.
	var queueTrace string
	for _, r := range all {
		if r.TraceID != n1Trace {
			text := callTool(t, session, "sentry_trace_get", map[string]any{"trace_id": r.TraceID})
			if strings.Contains(text, `"attempt"`) {
				queueTrace = r.TraceID
				break
			}
		}
	}
	if queueTrace == "" {
		t.Error("no queue trace lists queue_jobs attempts")
	}

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name: "sentry_trace_get", Arguments: map[string]any{"trace_id": "nope"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("unknown trace: want a tool error")
	}
}

// TestMCP_TracesWait: a cursor of traces_list taken before the code runs, then
// the wait with the filter of GET /api/traces/find.
func TestMCP_TracesWait(t *testing.T) {
	db, store, reg := setupDB(t)
	if err := store.TrackChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	session := connectMCP(t, db, store)
	type answer struct {
		Data []struct {
			TraceID   string `json:"trace_id"`
			SpanCount int    `json:"span_count"`
		}
		TimedOut bool `json:"timed_out"`
		Meta     struct{ Cursor string }
	}
	call := func(tool string, args map[string]any) (a answer) {
		t.Helper()
		if err := json.Unmarshal([]byte(callTool(t, session, tool, args)), &a); err != nil {
			t.Fatal(err)
		}
		return a
	}

	before := call("traces_list", nil).Meta.Cursor
	replaySDK(t, reg, store, "laravel-n1")
	const n1Trace = "919e328d8a5648e58a1c18208d769367"
	found := map[string]any{
		"since": before, "trace_id": n1Trace, "has_root": true, "n_plus_one": true, "min_spans": 60, "min_duration_ms": 0.5,
		"spans": []map[string]any{{"op": "http.server"}, {"op": "db*"}}, "timeout_sec": 10,
	}
	if a := call("traces_wait", found); a.TimedOut || len(a.Data) != 1 || a.Data[0].TraceID != n1Trace || a.Data[0].SpanCount < 60 || a.Meta.Cursor == "" {
		t.Errorf("a trace since the cursor: %+v", a)
	}
	// Without since only what comes from now on; the answer has a cursor to wait on.
	if a := call("traces_wait", map[string]any{"timeout_sec": 1}); !a.TimedOut || a.Data == nil || len(a.Data) != 0 || a.Meta.Cursor == "" {
		t.Errorf("nothing new: %+v", a)
	}
	for name, args := range map[string]map[string]any{
		"since":       {"since": "soon"},
		"spans":       {"spans": []map[string]any{{"opp": "db"}}},
		"empty spans": {"spans": []map[string]any{}},
		"regex":       {"regex": true},
		"count":       {"count": 101},
	} {
		res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: "traces_wait", Arguments: args})
		if err != nil || !res.IsError {
			t.Errorf("%s: %v %+v, want a tool error", name, err, res)
		}
	}
}

type traceListRow struct {
	TraceID        string `json:"trace_id"`
	Name           string `json:"transaction_name"`
	NPlusOneGroups int    `json:"n_plus_one_groups"`
}

func nameOf(rows []traceListRow, id string) string {
	for _, r := range rows {
		if r.TraceID == id {
			return r.Name
		}
	}
	return ""
}
