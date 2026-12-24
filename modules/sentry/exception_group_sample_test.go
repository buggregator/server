package sentry

import (
	"fmt"
	"testing"
)

// A group opens its newest error, whatever the event ids sort like.
func TestExceptionGroupSampleIsNewest(t *testing.T) {
	const tie = "2026-12-24 10:00:02"
	tests := []struct {
		name  string
		query string
		// Stored in this order: event id, received_at, level.
		errors [][3]string
		want   string
	}{
		{"newest id sorts first", "", [][3]string{
			{"ccc", "2026-12-24 10:00:00", "error"},
			{"bbb", "2026-12-24 10:00:01", "error"},
			{"aaa", "2026-12-24 10:00:02", "error"},
		}, "aaa"},
		{"stored out of order", "", [][3]string{
			{"aaa", "2026-12-24 10:00:02", "error"},
			{"ccc", "2026-12-24 10:00:00", "error"},
		}, "aaa"},
		{"same second: the last stored", "", [][3]string{
			{"ccc", tie, "error"}, {"aaa", tie, "error"}, {"bbb", tie, "error"}, {"abc", tie, "error"},
		}, "abc"},
		{"newest of the filtered", "&level=error", [][3]string{
			{"ccc", "2026-12-24 10:00:00", "error"},
			{"aaa", "2026-12-24 10:00:01", "error"},
			{"bbb", "2026-12-24 10:00:02", "warning"},
		}, "aaa"},
		{"same second, filtered", "&level=error&project=default", [][3]string{
			{"ccc", tie, "error"}, {"aaa", tie, "error"}, {"bbb", tie, "warning"},
		}, "aaa"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := clearTestDB(t)
			for _, e := range tt.errors {
				// One type and value: one group. The message names the error.
				storeRawError(t, db, fmt.Sprintf(`{"event_id":%q,"level":%q,"message":"log of %s",
					"exception":{"values":[{"type":"RuntimeException","value":"boom"}]}}`, e[0], e[2], e[0]))
				if _, err := db.Exec(`UPDATE sentry_error_events SET received_at = ? WHERE event_id = ?`, e[1], e[0]); err != nil {
					t.Fatal(err)
				}
			}
			code, body := apiGet(t, db, "/api/sentry/exceptions?grouped=true"+tt.query)
			if code != 200 {
				t.Fatalf("%d %v", code, body)
			}
			rows := listData(t, body)
			if len(rows) != 1 {
				t.Fatalf("%d groups, want 1: %v", len(rows), rows)
			}
			if rows[0]["sample_event_id"] != tt.want || rows[0]["message"] != "log of "+tt.want {
				t.Errorf("sample %v (%v), want %s", rows[0]["sample_event_id"], rows[0]["message"], tt.want)
			}
		})
	}
}
