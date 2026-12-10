package sentry

import (
	"database/sql"
	"net/http"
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
		{TraceID: trace, Level: "warn", Body: "Slow query", Timestamp: epochTS("1002")},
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
		{"?search=ORDER", []string{"monolog:error:Order 5 failed"}},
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

	// The neutral addresses answer as the Sentry ones.
	for _, path := range []string{"/api/traces", "/api/traces/" + trace, "/api/traces/known?ids=" + trace} {
		if code, _ := apiGet(t, db, path); code != 200 {
			t.Errorf("%s: %d", path, code)
		}
	}
}
