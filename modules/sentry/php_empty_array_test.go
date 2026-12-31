package sentry

import (
	"encoding/json"
	"testing"
)

// PHP encodes an empty map as []: the event, transaction, log, metric or
// check-in around it is stored, not dropped.
func TestEnvelope_PHPEmptyArrays(t *testing.T) {
	for _, tc := range []struct{ name, item, body, table string }{
		{"event, contexts", "event", `{"level":"error","sdk":[],"logentry":[],"contexts":[],"tags":[],"extra":[],"request":[],"user":[],"breadcrumbs":[],
			"exception":{"values":[{"type":"E","value":"x","mechanism":[],"stacktrace":[]}]}}`, "sentry_error_events"},
		{"event, trace", "event", `{"level":"error","message":"x","contexts":{"trace":[]}}`, "sentry_error_events"},
		{"transaction, trace data", "transaction", `{"type":"transaction","transaction":"GET /","start_timestamp":1,"timestamp":2,"sdk":[],
			"contexts":{"trace":{"trace_id":"t1","span_id":"s1","data":[]}},"spans":[]}`, "sentry_transactions"},
		{"transaction, span data", "transaction", `{"type":"transaction","transaction":"GET /","start_timestamp":1,"timestamp":2,
			"contexts":{"trace":{"trace_id":"t1","span_id":"s1"}},
			"spans":[{"span_id":"s2","trace_id":"t1","start_timestamp":1,"timestamp":2,"data":[],"tags":[]}]}`, "sentry_spans"},
		{"span v2, attributes", "span", `{"items":[{"span_id":"s3","trace_id":"t1","name":"x","start_timestamp":1,"end_timestamp":2,"attributes":[]}]}`, "sentry_spans"},
		{"log, attributes", "log", `{"items":[{"timestamp":1,"trace_id":"t1","level":"info","body":"x","attributes":[]}]}`, "sentry_logs"},
		{"metric, attributes", "trace_metric", `{"items":[{"timestamp":1,"trace_id":"t1","name":"m","type":"counter","value":1,"attributes":[]}]}`, "sentry_metrics"},
		{"check-in, contexts", "check_in", `{"check_in_id":"c1","monitor_slug":"job","status":"ok","contexts":[]}`, "cron_checkins"},
		{"check-in, monitor config", "check_in", `{"check_in_id":"c1","monitor_slug":"job","status":"ok","monitor_config":[]}`, "cron_checkins"},
		{"check-in, schedule", "check_in", `{"check_in_id":"c1","monitor_slug":"job","status":"ok","monitor_config":{"schedule":[]}}`, "cron_checkins"},
		{"feedback, user", "feedback", `{"contexts":{"feedback":{"message":"x"}},"user":[]}`, "sentry_feedback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			var body json.RawMessage
			if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
				t.Fatal(err)
			}
			line, _ := json.Marshal(body) // one line, as the envelope needs
			env := `{"event_id":"e1","trace":[]}` + "\n" + `{"type":"` + tc.item + `"}` + "\n" + string(line)
			if _, err := (&handler{db: db}).handleEnvelope([]byte(env), "p"); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM ` + tc.table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Errorf("nothing stored in %s", tc.table)
			}
		})
	}
}

// An empty sampling context does not lose the header's event_id.
func TestEnvelopeHeader_PHPEmptyTrace(t *testing.T) {
	h, _, err := parseEnvelopeItems([]byte(`{"event_id":"e1","trace":[]}` + "\n"))
	if err != nil || h.EventID != "e1" {
		t.Errorf("event_id %q, %v", h.EventID, err)
	}
}

// An empty schedule stores the rest of the config and keeps the monitor's schedule.
func TestCheckIn_PHPEmptySchedule(t *testing.T) {
	db := setupTestDB(t)
	h := &handler{db: db}
	for _, cfg := range []string{
		`{"schedule":{"type":"interval","value":2,"unit":"hour"},"checkin_margin":3}`,
		`{"schedule":[],"checkin_margin":5}`,
		`[]`,
	} {
		item := EnvelopeItem{Payload: json.RawMessage(`{"monitor_slug":"job","status":"ok","monitor_config":` + cfg + `}`)}
		if !h.handleCheckInItem(item, EnvelopeHeader{}, "p") {
			t.Fatalf("%s: check-in dropped", cfg)
		}
	}
	m := mustMonitor(t, db, "p", "job")
	if m.Schedule != (cronSchedule{Type: "interval", Value: "2", Unit: "hour"}) || m.CheckinMargin != 5 {
		t.Errorf("monitor = %+v", m)
	}
}

// A profile without its transaction is still a profile.
func TestProfile_PHPEmptyTransaction(t *testing.T) {
	ev := profileEvent([]byte(`{"transaction":[],"profile":{"frames":[{"function":"a"}],"stacks":[[0]],
		"samples":[{"stack_id":0,"elapsed_since_start_ns":0},{"stack_id":0,"elapsed_since_start_ns":1000}]}}`), "p")
	if ev == nil || ev.Type != "profiler" {
		t.Errorf("got %+v, want a profiler event", ev)
	}
}
