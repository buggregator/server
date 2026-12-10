package sentry

import "testing"

// A trace's errors carry the event's own sub-second time: received_at is
// whole seconds and put the error before the request start on the timeline.
func TestRelatedErrorEventTime(t *testing.T) {
	db, _ := clearTestDB(t)
	storeRawError(t, db, `{"event_id":"time0000000000000000000000000001","level":"error","timestamp":1700000000.205,
		"contexts":{"trace":{"trace_id":"dddd0000000000000000000000000001","span_id":"d000000000000001"}},
		"exception":{"values":[{"type":"RuntimeException","value":"boom"}]}}`)
	storeRawError(t, db, `{"event_id":"time0000000000000000000000000002","level":"error",
		"contexts":{"trace":{"trace_id":"dddd0000000000000000000000000001","span_id":"d000000000000001"}},
		"exception":{"values":[{"type":"RuntimeException","value":"no time"}]}}`)

	got := map[string]map[string]any{}
	for _, e := range loadRelatedErrors(db, "dddd0000000000000000000000000001", "", nil) {
		got[e["id"].(string)] = e
	}
	if ts := got["time0000000000000000000000000001"]["event_ts"]; ts != "2023-11-14T22:13:20.205Z" {
		t.Errorf("event_ts %v, want 2023-11-14T22:13:20.205Z", ts)
	}
	// Without a timestamp: the receive time.
	if e := got["time0000000000000000000000000002"]; e["event_ts"] != e["received_at"] || e["event_ts"] == "" {
		t.Errorf("event_ts %v, want received_at %v", e["event_ts"], e["received_at"])
	}
}
