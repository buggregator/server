package mcp_test

import (
	"encoding/json"
	"testing"
)

// TestMCP_LogsList reads a Monolog record and an OpenTelemetry log of one
// trace through logs_list, as GET /api/logs lists them.
func TestMCP_LogsList(t *testing.T) {
	db, store, _ := setupDB(t)
	const trace = "eeee0000000000000000000000000001"
	if _, err := db.Exec(`INSERT INTO events (uuid, type, payload, timestamp, project, is_pinned) VALUES
		('m1', 'monolog', '{"message":"Payment declined","channel":"billing","level_name":"WARNING","context":{"card":"visa"},"extra":{"trace_id":"` + trace + `"}}', 1000, 'default', 0),
		('m2', 'monolog', '{"message":"Cache warmed","channel":"cache","level_name":"INFO","context":{},"extra":{}}', 1001, 'default', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sentry_logs (id, trace_id, span_id, level, body, attributes, log_ts, project_id, source, service_name)
		VALUES ('o1', ?, 'a000000000000001', 'error', 'Gateway timeout', '{"gateway":"stripe"}', '1970-01-01T00:16:42Z', 'default', 'otel', 'billing-api')`, trace); err != nil {
		t.Fatal(err)
	}
	session := connectMCP(t, db, store)

	list := func(args map[string]any) (int, []string) {
		t.Helper()
		var res struct {
			Total int `json:"total"`
			Data  []struct {
				Source string `json:"source"`
				Level  string `json:"level"`
				Body   string `json:"body"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(callTool(t, session, "logs_list", args)), &res); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range res.Data {
			out = append(out, r.Source+":"+r.Level+":"+r.Body)
		}
		return res.Total, out
	}
	tests := []struct {
		args  map[string]any
		total int
		want  []string
	}{
		{map[string]any{}, 3, []string{"otel:error:Gateway timeout", "monolog:info:Cache warmed", "monolog:warn:Payment declined"}},
		{map[string]any{"trace_id": trace}, 2, []string{"otel:error:Gateway timeout", "monolog:warn:Payment declined"}},
		{map[string]any{"source": "otel", "level": "error"}, 1, []string{"otel:error:Gateway timeout"}},
		{map[string]any{"search": "visa declined"}, 1, []string{"monolog:warn:Payment declined"}},
		{map[string]any{"search": "stripe"}, 1, []string{"otel:error:Gateway timeout"}},
		{map[string]any{"limit": 1}, 3, []string{"otel:error:Gateway timeout"}},
	}
	for _, tt := range tests {
		total, got := list(tt.args)
		if total != tt.total || len(got) != len(tt.want) {
			t.Errorf("%v: total %d %v, want %d %v", tt.args, total, got, tt.total, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("%v: %v, want %v", tt.args, got, tt.want)
				break
			}
		}
	}
}
