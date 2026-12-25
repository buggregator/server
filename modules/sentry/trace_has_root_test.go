package sentry

import (
	"encoding/json"
	"testing"
)

// A worker's transaction may come while the request that started it still
// runs: has_root says whether the root is there.
func TestTraces_HasRoot(t *testing.T) {
	db, _ := clearTestDB(t)
	const trace = "ffff0000000000000000000000000001"
	store := func(project, id, parent string, start, end float64) {
		t.Helper()
		ctx := map[string]any{"trace_id": trace, "span_id": id}
		if parent != "" {
			ctx["parent_span_id"] = parent
		}
		payload, _ := json.Marshal(map[string]any{
			"event_id": id, "type": "transaction", "transaction": id,
			"start_timestamp": start, "timestamp": end,
			"contexts": map[string]any{"trace": ctx},
		})
		var tx Transaction
		if err := json.Unmarshal(payload, &tx); err != nil {
			t.Fatal(err)
		}
		if _, err := storeTransaction(db, &tx, payload, project); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		for _, query := range []string{"", "?project=worker"} {
			_, detail := apiGet(t, db, "/api/sentry/traces/"+trace+query)
			if detail["has_root"] != want {
				t.Errorf("trace%s: has_root = %v, want %v", query, detail["has_root"], want)
			}
		}
		for _, query := range []string{"", "?ids=" + trace, "?project=worker", "?project=worker&ids=" + trace} {
			_, body := apiGet(t, db, "/api/traces"+query)
			if rows := listData(t, body); len(rows) != 1 || rows[0]["has_root"] != want {
				t.Errorf("list%s: %v, want one row, has_root %v", query, rows, want)
			}
		}
	}

	store("worker", "job", "request-span", 1000.15, 1000.3)
	check(false)
	store("shop", "request", "", 1000.0, 1000.5)
	check(true)
}
