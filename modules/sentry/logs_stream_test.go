package sentry

import (
	"database/sql"
	"encoding/json"
	"github.com/buggregator/server/v2/internal/event"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// storeMonolog stores a Monolog record as the monolog module does: a
// generic event with the record as payload.
func storeMonolog(t *testing.T, db *sql.DB, uuid, project, payload string, ts float64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO events (uuid, type, payload, timestamp, project, is_pinned) VALUES (?, 'monolog', ?, ?, ?, 0)`,
		uuid, payload, ts, project); err != nil {
		t.Fatal(err)
	}
}

func seedLogStream(t *testing.T, db *sql.DB) {
	t.Helper()
	const trace = "ffff0000000000000000000000000001"
	// 1000.0 … 1004.0, one record each second, oldest first.
	storeMonolog(t, db, "mono-1", "default",
		`{"message":"Order 5 failed","channel":"app","level":400,"level_name":"ERROR","context":{"order":5},"extra":{"trace_id":"`+trace+`"}}`, 1000)
	storeMonolog(t, db, "mono-2", "shop",
		`{"message":"Cache warmed","channel":"cache","level":250,"level_name":"NOTICE","context":{"trace_id":"other"},"extra":{}}`, 1001)
	if err := storeLogs(db, []LogRecord{
		{TraceID: trace, SpanID: "a000000000000001", Level: "warn", Body: "Slow query", Timestamp: epochTS("1002")},
		{Level: "info", Body: "Worker started", Timestamp: epochTS("1003"), Source: sourceOTel, ServiceName: "worker"},
	}, "default"); err != nil {
		t.Fatal(err)
	}
	storeMonolog(t, db, "mono-3", "default",
		`{"message":"Disk full","channel":"app","level":600,"level_name":"EMERGENCY","context":{},"extra":{}}`, 1004)
}

func TestLogStream(t *testing.T) {
	db, _ := clearTestDB(t)
	seedLogStream(t, db)

	ids := func(query string) []string {
		t.Helper()
		code, body := apiGet(t, db, "/api/logs"+query)
		if code != 200 {
			t.Fatalf("%s: %d %v", query, code, body)
		}
		var out []string
		for _, r := range listData(t, body) {
			out = append(out, r["source"].(string)+":"+r["level"].(string)+":"+r["body"].(string))
		}
		return out
	}
	tests := []struct {
		query string
		want  []string
	}{
		{"", []string{"monolog:fatal:Disk full", "otel:info:Worker started", "sentry:warn:Slow query", "monolog:info:Cache warmed", "monolog:error:Order 5 failed"}},
		{"?source=monolog", []string{"monolog:fatal:Disk full", "monolog:info:Cache warmed", "monolog:error:Order 5 failed"}},
		{"?source=sentry,otel", []string{"otel:info:Worker started", "sentry:warn:Slow query"}},
		{"?level=error,fatal", []string{"monolog:fatal:Disk full", "monolog:error:Order 5 failed"}},
		{"?channel=cache", []string{"monolog:info:Cache warmed"}},
		{"?service=worker", []string{"otel:info:Worker started"}},
		{"?trace_id=ffff0000000000000000000000000001", []string{"sentry:warn:Slow query", "monolog:error:Order 5 failed"}},
		{"?trace_id=other", []string{"monolog:info:Cache warmed"}},
		{"?span_id=a000000000000001", []string{"sentry:warn:Slow query"}},
		{"?span_id=none", nil},
		{"?search=ORDER", []string{"monolog:error:Order 5 failed"}},
		// Every word, in the message or context/extra, any order.
		{"?search=failed+5", []string{"monolog:error:Order 5 failed"}},
		{"?search=cache+other", []string{"monolog:info:Cache warmed"}},
		{"?search=%22failed+order%22", nil},
		{"?search=%22order+5%22", []string{"monolog:error:Order 5 failed"}},
		{"?project=shop", []string{"monolog:info:Cache warmed"}},
		{"?from=1001&to=1003", []string{"otel:info:Worker started", "sentry:warn:Slow query", "monolog:info:Cache warmed"}},
		{"?limit=2&page=2", []string{"sentry:warn:Slow query", "monolog:info:Cache warmed"}},
	}
	for _, tt := range tests {
		got := ids(tt.query)
		if len(got) != len(tt.want) {
			t.Errorf("%s: %v, want %v", tt.query, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("%s: %v, want %v", tt.query, got, tt.want)
				break
			}
		}
	}

	_, body := apiGet(t, db, "/api/logs?limit=1")
	if meta := body["meta"].(map[string]any); meta["total"] != float64(5) {
		t.Errorf("total %v, want 5", meta["total"])
	}
	row := listData(t, body)[0]
	if row["level_name"] != "EMERGENCY" || row["channel"] != "app" || row["timestamp"] != "1970-01-01T00:16:44.000Z" || row["id"] != "mono-3" {
		t.Errorf("monolog row %v", row)
	}
	if attrs, _ := row["attributes"].(map[string]any); attrs == nil || attrs["context"] == nil {
		t.Errorf("monolog attributes %v", row["attributes"])
	}

	for _, q := range []string{"?source=ray", "?level=notice"} {
		if code, _ := apiGet(t, db, "/api/logs"+q); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
}

// /api/traces/{id}/related: the trace's exceptions and its logs from every
// source in one call.
func TestTraceRelated(t *testing.T) {
	db, _ := clearTestDB(t)
	seedLogStream(t, db)
	const trace = "ffff0000000000000000000000000001"
	storeTestTxn(t, db, map[string]any{
		"event_id": "txn-r", "type": "transaction", "transaction": "GET /orders",
		"start_timestamp": 1000.0, "timestamp": 1000.3,
		"contexts": map[string]any{"trace": map[string]any{"trace_id": trace, "span_id": "f000000000000001"}},
	})

	code, body := apiGet(t, db, "/api/traces/"+trace+"/related")
	if code != 200 {
		t.Fatalf("%d %v", code, body)
	}
	logs, _ := body["logs"].([]any)
	if len(logs) != 2 || body["logs_total"] != float64(2) {
		t.Errorf("logs %v total %v, want the Monolog and the Sentry log", logs, body["logs_total"])
	}
	if ex, _ := body["exceptions"].([]any); ex == nil {
		t.Errorf("exceptions %v, want a list", body["exceptions"])
	}

	// The trace's log count covers every source, as the list above.
	if _, detail := apiGet(t, db, "/api/traces/"+trace); detail["related_log_count"] != float64(2) {
		t.Errorf("related_log_count %v, want 2 (Monolog + Sentry)", detail["related_log_count"])
	}

	// The neutral addresses answer as the Sentry ones.
	for _, path := range []string{"/api/traces", "/api/traces/" + trace, "/api/traces/known?ids=" + trace} {
		if code, _ := apiGet(t, db, path); code != 200 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

// /api/logs/facets: each facet counted without its own filter; source and
// level list their whole vocabulary.
func TestLogFacets(t *testing.T) {
	db, _ := clearTestDB(t)
	seedLogStream(t, db)

	tests := []struct {
		query string
		want  map[string]map[string]float64
	}{
		{"", map[string]map[string]float64{
			"source":  {"monolog": 3, "sentry": 1, "otel": 1},
			"level":   {"trace": 0, "debug": 0, "info": 2, "warn": 1, "error": 1, "fatal": 1},
			"channel": {"app": 2, "cache": 1},
			"service": {"worker": 1},
		}},
		{"?source=monolog&level=error,fatal", map[string]map[string]float64{
			"source":  {"monolog": 2, "sentry": 0, "otel": 0},
			"level":   {"trace": 0, "debug": 0, "info": 1, "warn": 0, "error": 1, "fatal": 1},
			"channel": {"app": 2},
			"service": {},
		}},
		{"?channel=cache", map[string]map[string]float64{
			"source":  {"monolog": 1, "sentry": 0, "otel": 0},
			"level":   {"trace": 0, "debug": 0, "info": 1, "warn": 0, "error": 0, "fatal": 0},
			"channel": {"app": 2, "cache": 1},
			"service": {},
		}},
		{"?project=shop", map[string]map[string]float64{
			"source":  {"monolog": 1, "sentry": 0, "otel": 0},
			"level":   {"trace": 0, "debug": 0, "info": 1, "warn": 0, "error": 0, "fatal": 0},
			"channel": {"cache": 1},
			"service": {},
		}},
		// One second, one Sentry log: the bounds pushed into each branch
		// keep the edges.
		{"?from=1002&to=1002", map[string]map[string]float64{
			"source":  {"monolog": 0, "sentry": 1, "otel": 0},
			"level":   {"trace": 0, "debug": 0, "info": 0, "warn": 1, "error": 0, "fatal": 0},
			"channel": {},
			"service": {},
		}},
	}
	for _, tt := range tests {
		code, body := apiGet(t, db, "/api/logs/facets"+tt.query)
		if code != 200 {
			t.Fatalf("%s: %d %v", tt.query, code, body)
		}
		for key, want := range tt.want {
			got, _ := body[key].(map[string]any)
			if len(got) != len(want) {
				t.Errorf("%s %s: %v, want %v", tt.query, key, got, want)
				continue
			}
			for v, n := range want {
				if got[v] != n {
					t.Errorf("%s %s: %v, want %v", tt.query, key, got, want)
					break
				}
			}
		}
	}
	if code, _ := apiGet(t, db, "/api/logs/facets?level=notice"); code != http.StatusBadRequest {
		t.Errorf("level=notice: %d, want 400", code)
	}
}

// /api/logs/histogram: logs per bucket with the error+fatal count, under
// the /api/logs filters.
func TestLogHistogram(t *testing.T) {
	db, _ := clearTestDB(t)
	seedLogStream(t, db)

	tests := []struct {
		query  string
		bucket float64
		want   [][3]float64 // t, total, error
	}{
		{"?bucket=2", 2, [][3]float64{{1000, 2, 1}, {1002, 2, 0}, {1004, 1, 1}}},
		{"", 60, [][3]float64{{960, 5, 2}}},
		{"?level=error,fatal&bucket=60", 60, [][3]float64{{960, 2, 2}}},
		{"?source=sentry,otel&bucket=1", 1, [][3]float64{{1002, 1, 0}, {1003, 1, 0}}},
		{"?project=none", 60, nil},
	}
	for _, tt := range tests {
		code, body := apiGet(t, db, "/api/logs/histogram"+tt.query)
		if code != 200 {
			t.Fatalf("%s: %d %v", tt.query, code, body)
		}
		data, ok := body["data"].([]any)
		if !ok || body["bucket"] != tt.bucket || len(data) != len(tt.want) {
			t.Errorf("%s: %v, want bucket %v data %v", tt.query, body, tt.bucket, tt.want)
			continue
		}
		for i, w := range tt.want {
			b := data[i].(map[string]any)
			if b["t"] != w[0] || b["total"] != w[1] || b["error"] != w[2] {
				t.Errorf("%s: %v, want %v", tt.query, data, tt.want)
				break
			}
		}
	}
	for _, q := range []string{"?bucket=0", "?bucket=x", "?bucket=31622401", "?source=ray"} {
		if code, _ := apiGet(t, db, "/api/logs/histogram"+q); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
}

// Read as absent, a parameter that cannot be decoded would widen the answer.
func TestLogs_UnreadableQuery(t *testing.T) {
	db, _ := clearTestDB(t)
	for _, path := range []string{"/api/logs", "/api/logs/facets", "/api/logs/histogram"} {
		for _, q := range []string{"?service=%zz", "?search=a;b"} {
			if code, body := apiGet(t, db, path+q); code != http.StatusBadRequest {
				t.Errorf("%s%s: %d %v, want 400", path, q, code, body)
			}
		}
		// As the web UI writes them (URLSearchParams).
		if code, body := apiGet(t, db, path+"?level=error%2Cfatal&search=100%25+a%3Bb&project=shop&window=24h"); code != http.StatusOK {
			t.Errorf("%s: %d %v, want 200", path, code, body)
		}
	}
}

// /api/sentry/logs narrows to one span as /api/logs does.
func TestSentryLogsSpanFilter(t *testing.T) {
	db, _ := clearTestDB(t)
	seedLogStream(t, db)
	code, body := apiGet(t, db, "/api/sentry/logs?span_id=a000000000000001")
	if code != 200 {
		t.Fatalf("%d %v", code, body)
	}
	if rows := listData(t, body); len(rows) != 1 || rows[0]["body"] != "Slow query" {
		t.Errorf("rows %v, want the one log of the span", rows)
	}
}

func TestSearchTerms(t *testing.T) {
	for in, want := range map[string][]string{
		"":                 nil,
		"  order  5 ":      {"order", "5"},
		`"order 5" failed`: {"order 5", "failed"},
		`disk "full`:       {"disk", "full"},
		`a "" b`:           {"a", "b"},
	} {
		got := event.SearchTerms(in)
		if len(got) != len(want) {
			t.Errorf("%q: %q, want %q", in, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%q: %q, want %q", in, got, want)
				break
			}
		}
	}
}

// Search reads the message and attribute values, never the JSON around
// them: keys, the wrappers of the stream and the "type" of a Sentry
// {value, type} pair match nothing; escaped text is found as written.
func TestLogStreamSearchValues(t *testing.T) {
	db, _ := clearTestDB(t)
	// As the monolog handler stores it: json.Marshal writes & as &.
	payload, _ := json.Marshal(map[string]any{
		"message": "Redirect", "channel": "http", "level_name": "INFO",
		"context": map[string]any{"url": "/a?x=1&y=2", "attempt": 3}, "extra": map[string]any{},
	})
	storeMonolog(t, db, "mono-amp", "default", string(payload), 1000)
	if err := storeLogs(db, []LogRecord{{
		Level: "info", Body: "Booted", Timestamp: epochTS("1001"),
		Attributes: map[string]any{
			"sentry.environment": map[string]any{"value": "eu-west", "type": "string"},
		},
	}}, "default"); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		search string
		want   []string
	}{
		{"x=1&y=2", []string{"Redirect"}},
		{"u0026", nil},
		{"3", []string{"Redirect"}},
		{"EU-WEST", []string{"Booted"}},
		{"redirect /a?x=1", []string{"Redirect"}},
		{"context", nil},
		{"extra", nil},
		{"url", nil},
		{"string", nil},
		{"type", nil},
		{"value", nil},
		{"sentry", nil},
	}
	for _, tt := range tests {
		code, body := apiGet(t, db, "/api/logs?search="+url.QueryEscape(tt.search))
		if code != 200 {
			t.Fatalf("%q: %d %v", tt.search, code, body)
		}
		var got []string
		for _, r := range listData(t, body) {
			got = append(got, r["body"].(string))
		}
		if strings.Join(got, ",") != strings.Join(tt.want, ",") {
			t.Errorf("search %q: %v, want %v", tt.search, got, tt.want)
		}
	}
}
