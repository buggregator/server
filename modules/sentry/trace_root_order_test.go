package sentry

import (
	"slices"
	"testing"
)

// Of two transactions without a parent the earlier one is the root of the
// trace, also when it started on a whole second: as text "…:40.15Z" is before
// "…:40Z".
func TestTraces_RootIsTheEarliestByTime(t *testing.T) {
	db := setupTestDB(t)
	const trace = "ffff0000000000000000000000000002"
	if _, err := db.Exec(`INSERT INTO sentry_traces (trace_id) VALUES (?)`, trace); err != nil {
		t.Fatal(err)
	}
	for id, start := range map[string]string{
		"later":   "2026-12-24T12:00:40.15Z",
		"first":   "2026-12-24T12:00:40Z",
		"another": "2026-12-24T12:00:40.100000001Z",
	} {
		if _, err := db.Exec(`INSERT INTO sentry_transactions (id, event_id, trace_id, transaction_name, start_ts, payload, service_name)
			VALUES (?, ?, ?, ?, ?, '{}', ?)`, id, id, trace, id, start, id); err != nil {
			t.Fatal(err)
		}
	}

	_, body := apiGet(t, db, "/api/traces")
	if rows := listData(t, body); len(rows) != 1 || rows[0]["transaction_name"] != "first" {
		t.Errorf("list: %v, want one row, first", rows)
	}
	if _, services := traceSourcesServices(db, trace, "", nil); !slices.Equal(services, []string{"first", "another", "later"}) {
		t.Errorf("services: %v, want them by time", services)
	}
	var root string
	if err := db.QueryRow(`SELECT id FROM sentry_transactions r WHERE trace_id = ? ORDER BY `+rootOrder+` LIMIT 1`, trace).Scan(&root); err != nil || root != "first" {
		t.Errorf("root = %q %v, want first", root, err)
	}

	// Only the tie on the time is sorted: the index has the rest of the order.
	for _, step := range queryPlan(t, db, recordedQuery{
		sql: `SELECT id FROM sentry_transactions r WHERE trace_id = ? ORDER BY ` + rootOrder + ` LIMIT 1`, args: []any{trace},
	}) {
		if step != "SEARCH r USING INDEX idx_sentry_txn_trace_root (trace_id=?)" && step != "USE TEMP B-TREE FOR LAST TERM OF ORDER BY" {
			t.Errorf("plan: %s", step)
		}
	}
}
