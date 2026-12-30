package sentry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/monolog"
)

func newFindEnv(t *testing.T) *changesEnv {
	e := newChangesEnv(t)
	facets := monolog.New("").PreviewMapper().(event.FacetExtractor)
	e.store.SetFacetFunc(func(typ string, payload json.RawMessage) []event.Facet {
		if typ != "monolog" {
			return nil
		}
		return facets.Facets(payload)
	})
	return e
}

// spans stores streamed spans; each is a JSON object without its trace.
func (e *changesEnv) spans(traceID, project, source string, spans ...string) {
	e.Helper()
	var raw []RawSpan
	for _, s := range spans {
		var span RawSpan
		e.must(json.Unmarshal([]byte(s), &span))
		var attrs struct{ Attrs map[string]any }
		e.must(json.Unmarshal([]byte(s), &attrs))
		span.TraceID, span.Source, span.Attrs = traceID, source, attrs.Attrs
		raw = append(raw, span)
	}
	e.must(storeSpansV2(e.m.db, raw, nil, project))
}

func (e *changesEnv) get(path string) (int, map[string]any, string) {
	e.Helper()
	mux := http.NewServeMux()
	registerAPI(mux, e.m.db, func(h http.Handler) http.Handler { return h })
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body, w.Body.String()
}

// find lists the ids of the traces of an answer.
func (e *changesEnv) find(query string) (ids string, meta map[string]any) {
	e.Helper()
	code, body, raw := e.get("/api/traces/find?" + query)
	if code != 200 {
		e.Fatalf("%s: %d %s", query, code, raw)
	}
	return waitAnswer{body: body}.ids(), body["meta"].(map[string]any)
}

const (
	entrySpan = `{"span_id":"r1","op":"http.server","description":"POST /checkout","status":"ok","start_timestamp":1000.0001,"timestamp":1000.5,"is_segment":true,"data":{"service.name":"shop","http.request.method":"POST"}}`
	slowQuery = `{"span_id":"q1","parent_span_id":"r1","op":"db.sql.query","description":"SELECT 1","status":"internal_error","start_timestamp":1000.1,"timestamp":1000.6,"data":{"service.name":"shop","db.system":"mysql","rows":"3"}}`
)

// fill stores: a, a whole trace with a failed query; b, two spans of
// OpenTelemetry without a root; c, a Monolog error in a transaction.
func (e *changesEnv) fill() {
	e.spans("a", "shop", "", entrySpan, slowQuery)
	e.spans("b", "billing", sourceOTel,
		`{"span_id":"2","parent_span_id":"1","op":"http.client","description":"GET rates","status":"ok","start_timestamp":2000.2,"timestamp":2000.3,"attrs":{"port":8080,"ok":true,"tags":["x","y"],"otel.events":[{"name":"exception","attributes":{"exception.message":"card declined"}}]}}`,
		`{"span_id":"3","parent_span_id":"2","op":"db","description":"redis","status":"ok","start_timestamp":2000.21,"timestamp":2000.22}`)
	e.transaction("c")
	e.event("m1", "monolog", monologLine("ERROR", "boom", "c"))
}

func TestTracesFind(t *testing.T) {
	e := newFindEnv(t)
	e.fill()
	for query, want := range map[string]string{
		"":                                       "abc",
		"order=newest":                           "cba",
		"order=newest&limit=2":                   "cb",
		"limit=1":                                "a",
		"trace_id=A&trace_id=c":                  "ac",
		"project=billing":                        "b",
		"project=billing&project=shop":           "ab",
		"source=otel":                            "b",
		"has_errors=true":                        "ac",
		"has_errors=0":                           "abc",
		"n_plus_one=true":                        "",
		"service=SHO*":                           "a",
		"service=none":                           "",
		"service=*":                              "abc",
		"name=post+/check*":                      "a",
		"name=GET+rates":                         "b",
		"name=GET":                               "",
		"min_duration_ms=599.9":                  "ac",
		"min_duration_ms=599.95":                 "c",
		"min_spans=2":                            "ab",
		"has_root=true":                          "ac",
		"has_root=false":                         "b",
		"from=1h":                                "abc",
		"from=1w&to=0.5h":                        "",
		"to=2026-01-01":                          "",
		"to=2026":                                "",
		"search=declined+card":                   "b",
		"search=db.system%3Dmysql":               "a",
		"search=http.server:+post":               "a",
		"search=^exception.message%3D&regex=1":   "",
		"search=exception.message%3D&regex=true": "b",
		`spans={"op":"db*"}`:                     "ab",
		`spans=[{"op":"http.server"},{"op":"db*","attributes":{"db.system":"MySQL"}}]`:   "a",
		`spans={"op":"http.server","attributes":{"db.system":"mysql"}}`:                  "",
		`spans={"attributes":{"port":8080,"ok":"true","tags":["z","y"]}}`:                "b",
		`spans={"attributes":{"rows":3}}`:                                                "a",
		`spans={"is_error":true,"peer_type":["db","cache"]}`:                             "a",
		`spans={"description":"POST /checkout","service_name":"shop","source":"sentry"}`: "a",
	} {
		q := query
		if i := strings.Index(q, "spans={"); i >= 0 || strings.HasPrefix(q, "spans=[") {
			q = "spans=" + url.QueryEscape(q[len("spans="):])
		}
		if got, meta := e.find(q); got != want || meta["cursor"] == "" || meta["has_more"] != strings.Contains(q, "limit=") {
			t.Errorf("%s: %q %v, want %q", query, got, meta, want)
		}
	}
	for _, bad := range []string{
		"levle=1", "name=", "name=a&name=b", "source=x", "has_errors=yes", "has_root=", "min_duration_ms=-1", "min_duration_ms=NaN", "min_spans=0", "min_spans=1.5",
		"has_errors=true&service=%zz", "from=1h&to=2h", "from=0w", "from=5201w",
		"from=soon", "from=1&from=2", "regex=true", "search=%22%22", "search=(&regex=true", "limit=0", "limit=101", "order=up", "since=", "since=soon", "offset=1", "window=1h",
		"spans=x", "spans=[]", "spans={}", "spans=[1]", `spans={"opp":"x"}`, `spans={"op":""}`, `spans={"op":[]}`, `spans={"op":true}`, `spans={"is_error":"x"}`,
		`spans={"source":"x"}`, `spans={"attributes":{}}`, `spans={"attributes":{"a":null}}`, "name=%ff",
	} {
		if name, value, _ := strings.Cut(bad, "="); name == "spans" {
			bad = "spans=" + url.QueryEscape(value)
		}
		if code, _, raw := e.get("/api/traces/find?" + bad); code != 400 {
			t.Errorf("%s: %d %s", bad, code, raw)
		}
	}
}

// from and to take the forms of Trap's filter: an ISO 8601 time is the whole
// span of its last unit.
func TestChangeTime(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		v    string
		end  bool
		want string
	}{
		{"1w", false, "2026-12-24T12:00:00Z"},
		{"2026-12-31T10:00", true, "2026-12-31T10:00:59.999999Z"},
		{"2026-12-31T10:00Z", false, "2026-12-31T10:00:00Z"},
		{"2026-12-31T10:00:05", true, "2026-12-31T10:00:05.999999Z"},
		{"2026-12-31T10:00:05.737Z", true, "2026-12-31T10:00:05.737999Z"},
		{"2026-12-31T10:00:05.737123Z", true, "2026-12-31T10:00:05.737123Z"},
		{"2026-12-31T10:00:05+02:00", false, "2026-12-31T08:00:05Z"},
		{"2026-12-31", true, "2026-12-31T23:59:59.999999Z"},
	} {
		at, ok := changeTime(tt.v, now, tt.end)
		if got := time.UnixMicro(at).UTC().Format(time.RFC3339Nano); !ok || got != tt.want {
			t.Errorf("%s (end %v): %s %v, want %s", tt.v, tt.end, got, ok, tt.want)
		}
	}
}

func TestTracesFind_Row(t *testing.T) {
	e := newFindEnv(t)
	e.fill()
	_, body, _ := e.get("/api/traces/find")
	rows := body["data"].([]any)
	for i, want := range []map[string]any{
		{"trace_id": "a", "transaction_name": "POST /checkout", "op": "http.server", "status": "error", "root_status": "ok", "timestamp": 1000.0001, "duration_ms": 599.9,
			"services": []any{"shop"}, "sources": []any{"sentry"}, "projects": []any{"shop"}, "span_count": 2.0, "error_count": 1.0, "failed_spans": 1.0, "exceptions": 0.0, "error_logs": 0.0, "n_plus_one_count": 0.0},
		{"trace_id": "b", "transaction_id": nil, "transaction_name": "GET rates", "op": "http.client", "status": "ok", "timestamp": 2000.2, "duration_ms": 100.0,
			"services": []any{}, "sources": []any{"otel"}, "projects": []any{"billing"}, "span_count": 2.0, "error_count": 0.0},
		{"trace_id": "c", "status": "error", "root_status": "", "projects": []any{"default"}, "span_count": 1.0, "error_count": 1.0, "error_logs": 1.0},
	} {
		row := rows[i].(map[string]any)
		for k, v := range want {
			if got, has := row[k]; !has || fmt.Sprint(got) != fmt.Sprint(v) {
				t.Errorf("%s of %v: %v, want %v", k, want["trace_id"], got, v)
			}
		}
		if at, _ := row["updated_timestamp"].(float64); at < 1.7e9 {
			t.Errorf("updated_timestamp: %v", row["updated_timestamp"])
		}
	}
}

// Every trace is read once by the cursor, also those from before the numbers;
// one that changes comes again.
func TestTracesFind_Pages(t *testing.T) {
	e := newFindEnv(t)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		e.transaction(id)
	}
	_, err := e.m.db.Exec(`UPDATE sentry_traces SET seq = NULL, changed_at = NULL, last_seen = '2026-01-02 03:04:05' WHERE trace_id IN ('a', 'b', 'c')`)
	e.must(err)
	read := func(since string) (string, string) {
		got := ""
		for range 10 {
			ids, meta := e.find("limit=2" + since)
			got += ids
			since = "&since=" + url.QueryEscape(meta["cursor"].(string))
			if meta["has_more"] == false {
				break
			}
		}
		return got, since
	}
	got, since := read("")
	if got != "abcde" {
		t.Errorf("all: %q", got)
	}
	if got, _ := e.find("order=newest"); got != "edcba" {
		t.Errorf("newest: %q", got)
	}
	e.error("x", "b", false)
	if got, _ := read(since); got != "b" {
		t.Errorf("the changed one: %q", got)
	}
	if got, _ := e.find("order=newest" + since); got != "b" {
		t.Errorf("the changed one, newest: %q", got)
	}
}

func TestTracesFindWait(t *testing.T) {
	e := newFindEnv(t)
	e.fill()
	if a := e.wait("find", "timeout=60ms"); a.code != 408 || a.ids() != "" || a.body["message"] != "timeout: 0 of 1 matching traces after 60ms" || a.body["meta"].(map[string]any)["cursor"] == "" {
		t.Errorf("without since only what comes from now on: %d %v", a.code, a.body)
	}
	since := "since=" + url.QueryEscape(e.cursor())
	a := e.during("find", since+"&has_root=true&trace_id=d", func() {
		e.spans("d", "shop", "", slowQuery)
		e.spans("d", "shop", "", entrySpan)
	})
	if a.code != 200 || a.ids() != "d" || a.body["data"].([]any)[0].(map[string]any)["span_count"] != 2.0 {
		t.Errorf("the root came: %d %v", a.code, a.body)
	}
	if a := e.wait("find", since+"&count=2&timeout=60ms"); a.code != 408 || a.ids() != "d" {
		t.Errorf("one of two: %d %v", a.code, a.body)
	}
	for _, bad := range []string{"limit=1", "order=oldest", "count=0", "timeout=x"} {
		if a := e.wait("find", bad); a.code != 400 {
			t.Errorf("%s: %d %v", bad, a.code, a.body)
		}
	}
}

func TestTraceRead(t *testing.T) {
	e := newFindEnv(t)
	e.fill()
	var many []string
	for i := range 6 {
		many = append(many, fmt.Sprintf(`{"span_id":"n%d","parent_span_id":"r1","op":"db.sql.query","description":"SELECT * FROM t WHERE id = %d","start_timestamp":%v,"timestamp":%v}`, i, i, 1001+i, 1001.5+float64(i)))
	}
	e.spans("n", "", "", append(many, entrySpan)...)
	e.error("err", "n", false)

	_, a, _ := e.get("/api/traces/A/spans")
	txn := a["transaction"].(map[string]any)
	if a["trace_id"] != "a" || a["duration_ms"] != 599.9 || txn["span_id"] != "r1" || txn["transaction_name"] != "POST /checkout" || txn["parent_span_id"] != nil ||
		txn["is_error"] != false || txn["timestamp"] != 1000.0001 || txn["duration_ms"] != 499.9 || txn["attributes"].(map[string]any)["http.request.method"] != "POST" {
		t.Errorf("a: %v", a)
	}
	spans := a["spans"].([]any)
	if span := spans[0].(map[string]any); len(spans) != 1 || span["span_id"] != "q1" || span["start_offset_ms"] != 99.9 || span["duration_ms"] != 500.0 || span["is_error"] != true ||
		span["peer_type"] != "db" || span["attributes"].(map[string]any)["db.system"] != "mysql" || a["spans_omitted"] != nil {
		t.Errorf("spans: %v", spans)
	}
	if code, b, raw := e.get("/api/traces/b/spans"); code != 200 || b["transaction"] != nil || len(b["spans"].([]any)) != 2 || b["spans"].([]any)[0].(map[string]any)["start_offset_ms"] != 0.0 {
		t.Errorf("without a root: %d %s", code, raw)
	}
	_, n, _ := e.get("/api/traces/n/spans?max_spans=2")
	if omitted, _ := n["spans_omitted"].(map[string]any); len(n["spans"].([]any)) != 2 || omitted["count"] != 6.0 || omitted["limit"] != 2.0 || omitted["reason"] != "too_many" {
		t.Errorf("omitted: %v", n["spans_omitted"])
	}
	if groups := n["n_plus_one"].([]any); len(groups) != 1 || groups[0].(map[string]any)["count"] != 6.0 {
		t.Errorf("n_plus_one: %v", groups)
	}
	if errors := n["related_errors"].([]any); len(errors) != 1 || errors[0].(map[string]any)["uuid"] != "err" || errors[0].(map[string]any)["frame"] != nil {
		t.Errorf("related_errors: %v", errors)
	}
	if _, c, _ := e.get("/api/traces/c/spans"); c["related_log_count"] != 1.0 {
		t.Errorf("related_log_count: %v", c["related_log_count"])
	}

	code, _, text := e.get("/api/traces/a/text")
	if want := "trace a, 2 spans, service shop, source sentry, project shop, status error, updated at "; code != 200 || !strings.HasPrefix(text, want) ||
		!strings.Contains(text, "\n- http.server: POST /checkout [+0.00 ms, 499.90 ms] service:shop id:r1\n") ||
		!strings.Contains(text, "\n  - db.sql.query: SELECT 1 [+99.90 ms, 500.00 ms] ERROR internal_error service:shop id:q1\n      db.system=mysql\n") {
		t.Errorf("text: %d %s", code, text)
	}
	if _, _, text := e.get("/api/traces/n/text"); !strings.Contains(text, "- n_plus_one: 6 spans, 3000.00 ms in total, in transaction \"POST /checkout\", first id:n0\n  SELECT * FROM t WHERE id = ?\n") {
		t.Errorf("findings: %s", text)
	}
	// Spans that came with their transaction and tell their place in the code.
	raw := `{"event_id":"tm","transaction":"GET /list","start_timestamp":1000,"timestamp":1009,"contexts":{"trace":{"trace_id":"m","span_id":"1"}},"spans":[`
	for i := range 6 {
		raw += fmt.Sprintf(`{"span_id":"m%d","parent_span_id":"1","op":"db.sql.query","description":"SELECT * FROM t WHERE id = %d","start_timestamp":%v,"timestamp":%v,"data":{"code.filepath":"/app/x.php","code.lineno":9}},`, i, i, 1001+i, 1001.5+float64(i))
	}
	raw = strings.TrimSuffix(raw, ",") + "]}"
	var txn2 Transaction
	e.must(json.Unmarshal([]byte(raw), &txn2))
	_, err := storeTransaction(e.m.db, &txn2, json.RawMessage(raw), "")
	e.must(err)
	if _, _, text := e.get("/api/traces/m/text"); !strings.Contains(text, "- n_plus_one: 6 spans, 3000.00 ms in total, in transaction \"GET /list\", from /app/x.php:9, first id:m0\n") {
		t.Errorf("findings: %s", text)
	}
	if _, _, text := e.get("/api/traces/a/text?max_length=100"); !strings.Contains(text, "[Truncated: 100 of ") {
		t.Errorf("cut: %s", text)
	}
	for path, want := range map[string]int{
		"none/text": 404, "none/spans": 404, "a/spans?project=billing": 404, "a/text?project=billing": 404, "a/spans?project=shop": 200,
		"a/spans?project=": 400, "a/spans?project=shop&project=x": 400, "a/spans?max_spans=0": 400, "a/spans?max_spans=2001": 400, "a/spans?max_spans=2": 200,
		"a/text?max_spans=2": 400, "a/spans?max_length=200": 400, "a/text?max_length=99": 400, "a/text?max_length=1e3": 400,
	} {
		if code, _, raw := e.get("/api/traces/" + path); code != want {
			t.Errorf("%s: %d, want %d: %s", path, code, want, raw)
		}
	}
}
