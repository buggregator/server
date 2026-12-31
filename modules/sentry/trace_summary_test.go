package sentry

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The trace list, the trace page and the MCP tools show the same span and
// error counts for a trace (UX audit #9221, findings 1 and 3).

// checkTraceCounts compares the list row, the detail summary and both MCP
// tools against the expected counts and status.
func checkTraceCounts(t *testing.T, db *sql.DB, traceID string, spans, errs int, status string) {
	t.Helper()
	_, list := apiGet(t, db, "/api/sentry/traces")
	var row map[string]any
	for _, r := range listData(t, list) {
		if r["trace_id"] == traceID {
			row = r
		}
	}
	if row == nil {
		t.Fatalf("trace %s not listed: %v", traceID, list)
	}
	if row["span_count"] != float64(spans) || row["error_count"] != float64(errs) || row["status"] != status {
		t.Errorf("list: span_count %v error_count %v status %v, want %d %d %s", row["span_count"], row["error_count"], row["status"], spans, errs, status)
	}

	_, detail := apiGet(t, db, "/api/sentry/traces/"+traceID)
	sum, _ := detail["summary"].(map[string]any)
	if sum["span_count"] != float64(spans) || sum["error_count"] != float64(errs) || sum["status"] != status {
		t.Errorf("detail summary %v, want %d spans %d errors %s", sum, spans, errs, status)
	}
	// The header (root) plus the listed spans are every span of the trace.
	if n := len(detail["spans"].([]any)) + 1; n != spans {
		t.Errorf("detail lists %d spans with the root, summary says %d", n, spans)
	}

	agentList, err := TracesForAgent(t.Context(), db, TracesQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range agentList["data"].([]map[string]any) {
		if r["trace_id"] == traceID && (r["span_count"] != spans || r["error_count"] != errs || r["status"] != status) {
			t.Errorf("MCP list: span_count %v error_count %v status %v", r["span_count"], r["error_count"], r["status"])
		}
	}
	agentTrace, err := TraceForAgent(db, traceID, "", 0)
	if err != nil || agentTrace == nil {
		t.Fatalf("MCP trace: %v %v", agentTrace, err)
	}
	if s := agentTrace["summary"].(map[string]any); agentTrace["span_count"] != spans || s["error_count"] != errs || s["status"] != status {
		t.Errorf("MCP trace: span_count %v summary %v", agentTrace["span_count"], s)
	}
}

func storeTestTxn(t *testing.T, db *sql.DB, txn map[string]any) {
	t.Helper()
	payload, _ := json.Marshal(txn)
	var tx Transaction
	if err := json.Unmarshal(payload, &tx); err != nil {
		t.Fatal(err)
	}
	if _, err := storeTransaction(db, &tx, payload, "default"); err != nil {
		t.Fatal(err)
	}
}

// Sentry Laravel: GET /orders ends «ok» but threw an exception and wrote
// an error log. The trace has errors and does not read «ok».
func TestTraceSummary_SentryExceptionAndErrorLog(t *testing.T) {
	db, _ := clearTestDB(t)
	const trace = "aaaa0000000000000000000000000001"
	storeTestTxn(t, db, map[string]any{
		"event_id": "txn-orders", "type": "transaction", "transaction": "GET /orders",
		"start_timestamp": 1000.0, "timestamp": 1000.3,
		"contexts": map[string]any{"trace": map[string]any{"trace_id": trace, "span_id": "a000000000000001", "op": "http.server", "status": "ok"}},
		"spans": []map[string]any{
			{"span_id": "a000000000000002", "parent_span_id": "a000000000000001", "trace_id": trace, "op": "db.sql.query", "description": "select * from orders", "start_timestamp": 1000.01, "timestamp": 1000.05, "status": "ok"},
		},
	})
	payload := []byte(`{"event_id":"err-orders","level":"error","platform":"php",
		"exception":{"values":[{"type":"RuntimeException","value":"Orders backend down"}]},
		"contexts":{"trace":{"trace_id":"` + trace + `","span_id":"a000000000000001"}}}`)
	var ev ErrorEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatal(err)
	}
	if _, err := storeErrorEvent(db, &ev, payload, "default"); err != nil {
		t.Fatal(err)
	}
	if err := storeLogs(db, []LogRecord{
		{TraceID: trace, Level: "error", Body: "Orders backend down"},
		{TraceID: trace, Level: "info", Body: "GET /orders"},
	}, "default"); err != nil {
		t.Fatal(err)
	}

	// Spans: the transaction and its db span. Errors: the exception and the error log.
	checkTraceCounts(t, db, trace, 2, 2, "error")

	_, detail := apiGet(t, db, "/api/sentry/traces/"+trace)
	sum := detail["summary"].(map[string]any)
	if sum["exceptions"] != float64(1) || sum["error_logs"] != float64(1) || sum["failed_spans"] != float64(0) {
		t.Errorf("summary parts %v", sum)
	}
	_, list := apiGet(t, db, "/api/sentry/traces")
	if row := listData(t, list)[0]; row["root_status"] != "ok" {
		t.Errorf("root_status %v, want the root's own ok", row["root_status"])
	}
}

// OTel: api calls worker; the worker's server span and its client span
// fail. Three spans, two failed, in every view.
func TestTraceSummary_OTelTwoServices(t *testing.T) {
	db, _ := clearTestDB(t)
	const trace = "bbbb0000000000000000000000000002"
	span := func(id, parent, name string, kind, code int, start, end string) string {
		s := `{"traceId":"` + trace + `","spanId":"` + id + `","name":"` + name + `","kind":` + itoa(kind) +
			`,"startTimeUnixNano":"` + start + `","endTimeUnixNano":"` + end + `"`
		if parent != "" {
			s += `,"parentSpanId":"` + parent + `"`
		}
		if code != 0 {
			s += `,"status":{"code":` + itoa(code) + `}`
		}
		return s + `}`
	}
	resource := func(service string, spans ...string) string {
		return `{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"` + service + `"}}]},"scopeSpans":[{"spans":[` + strings.Join(spans, ",") + `]}]}`
	}
	body := `{"resourceSpans":[` +
		resource("api", span("b000000000000001", "", "GET /checkout", 2, 0, "1795195095000000000", "1795195095300000000")) + `,` +
		resource("worker",
			span("b000000000000002", "b000000000000001", "POST /charge", 2, 2, "1795195095050000000", "1795195095250000000"),
			span("b000000000000003", "b000000000000002", "POST psp", 3, 2, "1795195095060000000", "1795195095240000000")) +
		`]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	serveOTLP(t, &handler{db: db}, r)

	checkTraceCounts(t, db, trace, 3, 2, "error")
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// ?has_errors=1 keeps traces with any error; ?sort=duration orders by the
// root transaction's duration, longest first.
func TestTracesList_HasErrorsAndSort(t *testing.T) {
	db, _ := clearTestDB(t)
	store := func(trace, name, status string, start, end float64) {
		storeTestTxn(t, db, map[string]any{
			"event_id": "txn-" + trace, "type": "transaction", "transaction": name,
			"start_timestamp": start, "timestamp": end,
			"contexts": map[string]any{"trace": map[string]any{"trace_id": trace, "span_id": "c00000000000000" + trace[len(trace)-1:], "status": status}},
		})
	}
	store("cccc0000000000000000000000000001", "fast ok", "ok", 1000.0, 1000.1)
	store("cccc0000000000000000000000000002", "slow ok", "ok", 1001.0, 1002.0)
	store("cccc0000000000000000000000000003", "mid failed", "internal_error", 1002.0, 1002.5)
	// An ok trace with only an error log counts as having errors.
	store("cccc0000000000000000000000000004", "logged", "ok", 1003.0, 1003.2)
	if err := storeLogs(db, []LogRecord{{TraceID: "cccc0000000000000000000000000004", Level: "fatal", Body: "boom"}}, "default"); err != nil {
		t.Fatal(err)
	}

	names := func(query string) []string {
		t.Helper()
		code, body := apiGet(t, db, "/api/sentry/traces"+query)
		if code != 200 {
			t.Fatalf("%s: %d %v", query, code, body)
		}
		var out []string
		for _, r := range listData(t, body) {
			out = append(out, r["transaction_name"].(string))
		}
		return out
	}
	if got := strings.Join(names("?has_errors=1"), ","); got != "logged,mid failed" {
		t.Errorf("has_errors: %s", got)
	}
	if got := strings.Join(names("?sort=duration"), ","); got != "slow ok,mid failed,logged,fast ok" {
		t.Errorf("sort=duration: %s", got)
	}
	if got := strings.Join(names("?has_errors=1&sort=duration&project=default"), ","); got != "mid failed,logged" {
		t.Errorf("has_errors+sort+project: %s", got)
	}
	if got := names("?has_errors=1&project=other"); len(got) != 0 {
		t.Errorf("other project: %v", got)
	}
	for _, q := range []string{"?has_errors=yes", "?sort=name"} {
		if code, _ := apiGet(t, db, "/api/sentry/traces"+q); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
}

// /api/sentry/counts splits traces and logs by source.
func TestAPICounts_BySource(t *testing.T) {
	db, _ := clearTestDB(t)
	storeTestTxn(t, db, map[string]any{
		"event_id": "txn-s", "type": "transaction", "transaction": "GET /",
		"start_timestamp": 1000.0, "timestamp": 1000.1,
		"contexts": map[string]any{"trace": map[string]any{"trace_id": "dddd0000000000000000000000000001", "span_id": "d000000000000001"}},
	})
	r := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"dddd0000000000000000000000000002","spanId":"d000000000000002","name":"job","kind":2,"startTimeUnixNano":"1795195095000000000","endTimeUnixNano":"1795195095100000000"}]}]}]}`))
	r.Header.Set("Content-Type", "application/json")
	serveOTLP(t, &handler{db: db}, r)
	if err := storeLogs(db, []LogRecord{{Level: "info", Body: "a"}, {Level: "info", Body: "b", Source: sourceOTel}}, "default"); err != nil {
		t.Fatal(err)
	}

	_, body := apiGet(t, db, "/api/sentry/counts")
	by, _ := body["by_source"].(map[string]any)
	want := map[string]map[string]float64{
		"traces":     {"sentry": 1, "otel": 1},
		"logs":       {"sentry": 1, "otel": 1},
		"exceptions": {"sentry": 0, "otel": 0},
	}
	for kind, w := range want {
		got, _ := by[kind].(map[string]any)
		for src, n := range w {
			if got[src] != n {
				t.Errorf("by_source.%s.%s = %v, want %v (%v)", kind, src, got[src], n, by)
			}
		}
	}
	if body["traces"] != float64(2) || body["logs"] != float64(2) {
		t.Errorf("totals %v", body)
	}
}

// /api/sentry/traces/known answers which trace ids have a stored trace.
func TestTracesKnown(t *testing.T) {
	db, _ := clearTestDB(t)
	storeTestTxn(t, db, map[string]any{
		"event_id": "txn-k", "type": "transaction", "transaction": "GET /",
		"start_timestamp": 1000.0, "timestamp": 1000.1,
		"contexts": map[string]any{"trace": map[string]any{"trace_id": "eeee0000000000000000000000000001", "span_id": "e000000000000001"}},
	})
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?ids=eeee0000000000000000000000000001,eeee0000000000000000000000000002", 1},
		{"?ids=eeee0000000000000000000000000002", 0},
		{"", 0},
		{"?ids=eeee0000000000000000000000000001&project=other", 0},
	} {
		code, body := apiGet(t, db, "/api/sentry/traces/known"+tc.query)
		known, _ := body["known"].([]any)
		if code != 200 || len(known) != tc.want {
			t.Errorf("%s: %d %v, want %d known", tc.query, code, body, tc.want)
		}
	}
	many := make([]string, 201)
	for i := range many {
		many[i] = itoa(i)
	}
	if code, _ := apiGet(t, db, "/api/sentry/traces/known?ids="+strings.Join(many, ",")); code != http.StatusBadRequest {
		t.Errorf("201 ids: %d, want 400", code)
	}
}

func TestTracesList_ByIDs(t *testing.T) {
	db, _ := clearTestDB(t)
	const a, b, c = "abcd0000000000000000000000000001", "abcd0000000000000000000000000002", "abcd0000000000000000000000000003"
	for i, trace := range []string{a, b, c} {
		storeTestTxn(t, db, map[string]any{
			"event_id": "txn-" + trace, "type": "transaction", "transaction": "GET /" + itoa(i),
			"start_timestamp": 1000.0 + float64(i), "timestamp": 1000.5 + float64(i),
			"contexts": map[string]any{"trace": map[string]any{"trace_id": trace, "span_id": "a00000000000000" + itoa(i)}},
		})
	}
	for query, want := range map[string]string{
		"?ids=" + a + "," + c:                   c + " " + a, // newest first
		"?ids=" + a + "&ids=" + a + "," + b:     b + " " + a,
		"?ids=" + b + ",ffff":                   b,
		"?ids=ffff":                             "",
		"?ids=":                                 "",
		"?ids=" + a + "&project=other":          "",
		"?limit=1&ids=" + a + "," + b + "," + c: c,
		"?name=/1&ids=" + a + "," + b + "," + c: b,
	} {
		code, body := apiGet(t, db, "/api/traces"+query)
		if code != 200 {
			t.Fatalf("%s: %d %v", query, code, body)
		}
		var got []string
		for _, r := range listData(t, body) {
			got = append(got, r["trace_id"].(string))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %q", query, got, want)
		}
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = itoa(i)
	}
	if code, _ := apiGet(t, db, "/api/traces?ids="+strings.Join(many, ",")); code != http.StatusBadRequest {
		t.Errorf("101 ids: %d, want 400", code)
	}
}
