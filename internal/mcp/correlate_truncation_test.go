package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// 250 info logs, then the error log at the end of one trace.
func TestMCP_CorrelateManyLogs(t *testing.T) {
	db, store, _ := setupDB(t)
	base := time.Unix(1000, 0).UTC()
	for i := 0; i < 251; i++ {
		level, body := "info", fmt.Sprintf("step %d", i)
		if i == 250 {
			level, body = "error", "payment failed"
		}
		if _, err := db.Exec(`INSERT INTO sentry_logs (id, trace_id, level, body, log_ts) VALUES (?, 'tr1', ?, ?, ?)`,
			fmt.Sprintf("l%03d", i), level, body, base.Add(time.Duration(i)*10*time.Millisecond).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	var c correlated
	raw := callTool(t, connectMCP(t, db, store), "debug_correlate", map[string]any{"trace_id": "tr1", "limit": 300})
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.Cause.ID != "l250" || !c.Truncated {
		t.Errorf("the only error of the trace is missing or the cut is not told: %+v, truncated %v", c.Cause, c.Truncated)
	}
}

// 400 dumps in the window before the moment, the failure right at the moment.
func TestMCP_CorrelateManyEvents(t *testing.T) {
	db, store, _ := setupDB(t)
	add := func(id, typ string, ts float64, p string) {
		if err := store.Store(context.Background(), event.Event{UUID: id, Type: typ, Project: "default", Timestamp: ts, Payload: json.RawMessage(p)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 400; i++ {
		add(fmt.Sprintf("d%03d", i), "var-dump", 1766000000-4+float64(i)*0.005, `{"payload":{"type":"string","value":"x"}}`)
	}
	add("boom", "sentry", 1766000000, `{"level":"error","timestamp":1766000000,"exception":{"values":[{"type":"E","value":"boom"}]}}`)
	var c correlated
	raw := callTool(t, connectMCP(t, db, store), "debug_correlate", map[string]any{"at": "1766000000"})
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.Cause.ID != "boom" || !c.Truncated {
		t.Errorf("the exception at the asked moment is missing or the cut is not told: %+v, truncated %v", c.Cause, c.Truncated)
	}
}

// A trace of an hour that failed at its end, asked by its id: the window goes
// around the failure, not around the start.
func TestMCP_CorrelateLongTrace(t *testing.T) {
	db, store, _ := setupDB(t)
	base := time.Unix(1766000000, 0).UTC()
	for i, l := range []struct {
		level string
		after time.Duration
	}{{"info", 0}, {"error", time.Hour}} {
		if _, err := db.Exec(`INSERT INTO sentry_logs (id, trace_id, level, body, log_ts, project_id) VALUES (?, 'tr1', ?, 'x', ?, 'default')`,
			fmt.Sprintf("l%d", i), l.level, base.Add(l.after).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	for id, ts := range map[string]float64{"start": 1766000001, "end": 1766003599} {
		if err := store.Store(context.Background(), event.Event{UUID: id, Type: "var-dump", Project: "default", Timestamp: ts, Payload: json.RawMessage(`{"payload":{"value":"x"}}`)}); err != nil {
			t.Fatal(err)
		}
	}
	var c correlated
	if err := json.Unmarshal([]byte(callTool(t, connectMCP(t, db, store), "debug_correlate", map[string]any{"trace_id": "tr1"})), &c); err != nil {
		t.Fatal(err)
	}
	if got := c.matched(); got != "end:time l0:trace l1:trace" || c.Truncated {
		t.Errorf("got %q, truncated %v", got, c.Truncated)
	}
}
