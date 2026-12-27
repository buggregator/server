package sentry

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A span of 8 ms is 8 ms whatever the fraction of its start: the difference
// of two epoch floats is 7.99…, and cutting it showed 7 (#12334).
func TestComputeDurationMS_RoundsWhateverTheStart(t *testing.T) {
	for us := 0; us < 1_000_000; us += 137 {
		start := json.Number(fmt.Sprintf("1795020502.%06d", us))
		end := json.Number(fmt.Sprintf("%d.%06d", 1795020502+(us+8000)/1_000_000, (us+8000)%1_000_000))
		if got := computeDurationMS(start, end); got == nil || *got != 8 {
			t.Fatalf("computeDurationMS(%s, %s) = %v, want 8", start, end, got)
		}
	}

	tests := []struct {
		start, end string
		want       int
	}{
		{"1000.0001", "1000.0076", 8}, // 7.5
		{"1000.0001", "1000.0075", 7}, // 7.4
		{"1.795020502100000E9", "1.795020502108000E9", 8},
		{"1000.5", "1000.4", 0}, // ends before it starts
	}
	for _, tt := range tests {
		if got := computeDurationMS(json.Number(tt.start), json.Number(tt.end)); got == nil || *got != tt.want {
			t.Errorf("computeDurationMS(%s, %s) = %v, want %d", tt.start, tt.end, got, tt.want)
		}
	}
	if computeDurationMS("", "1") != nil || computeDurationMS("x", "1") != nil {
		t.Error("want nil without both times")
	}
}

// One trace sent at different moments shows the same times everywhere: the
// transaction, its span, the span's offset and the whole trace in the list.
func TestTraceTimes_DoNotDependOnStart(t *testing.T) {
	// start + 1209.7 ms: a span of 8 ms, which ends the trace at 1217.7 ms.
	at := func(us int) string { return fmt.Sprintf("%d.%06d", 1795020502+us/1_000_000, us%1_000_000) }
	for _, us := range []int{0, 100, 327121, 499900, 500400, 813600, 999400, 999999} {
		t.Run(at(us), func(t *testing.T) {
			db, _ := clearTestDB(t)
			payload := strings.NewReplacer("$start", at(us), "$end", at(us+1217700), "$span", at(us+1209700)).Replace(`{
				"event_id": "txn-1", "type": "transaction", "transaction": "GET /", "start_timestamp": $start, "timestamp": $end,
				"contexts": {"trace": {"trace_id": "trace-1", "span_id": "root"}},
				"spans": [{"span_id": "s1", "parent_span_id": "root", "trace_id": "trace-1", "op": "db.query", "start_timestamp": $span, "timestamp": $end}]
			}`)
			var tx Transaction
			if err := json.Unmarshal([]byte(payload), &tx); err != nil {
				t.Fatal(err)
			}
			if _, err := storeTransaction(db, &tx, json.RawMessage(payload), "shop"); err != nil {
				t.Fatal(err)
			}

			check := func(what string, got any, want float64) {
				t.Helper()
				if got != want {
					t.Errorf("%s = %v, want %v", what, got, want)
				}
			}
			_, list := apiGet(t, db, "/api/sentry/traces")
			row := listData(t, list)[0]
			check("list duration_ms", row["duration_ms"], 1218)
			preview := row["preview_spans"].([]any)[0].(map[string]any)
			check("preview duration_ms", preview["duration_ms"], 8)
			check("preview start_offset_ms", preview["start_offset_ms"], 1210)

			_, detail := apiGet(t, db, "/api/sentry/traces/trace-1")
			check("transaction duration_ms", detail["transaction"].(map[string]any)["duration_ms"], 1218)
			span := detail["spans"].([]any)[0].(map[string]any)
			check("span duration_ms", span["duration_ms"], 8)
			check("span start_offset_ms", span["start_offset_ms"], 1210)
		})
	}
}
