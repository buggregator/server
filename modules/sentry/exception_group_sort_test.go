package sentry

import (
	"fmt"
	"strings"
	"testing"
)

// sort=last_seen puts the group with the newest error first, so a new rare
// error is on the first page; without it the most frequent come first.
func TestExceptionGroupsSort(t *testing.T) {
	db, _ := clearTestDB(t)
	for i, e := range [][2]string{ // type, received_at; in the order stored
		{"Frequent", "2026-12-24 10:00:00"},
		{"Frequent", "2026-12-24 10:00:01"},
		{"Frequent", "2026-12-24 10:00:02"},
		{"Late", "2026-12-24 10:00:05"},
		{"Late", "2026-12-24 09:00:00"},
		{"SameSecond", "2026-12-24 10:00:05"},
	} {
		storeRawError(t, db, fmt.Sprintf(`{"event_id":"e%d","level":"error","exception":{"values":[{"type":%q,"value":"boom"}]}}`, i, e[0]))
		if _, err := db.Exec(`UPDATE sentry_error_events SET received_at = ? WHERE event_id = ?`, e[1], fmt.Sprintf("e%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"":                                       "Frequent Late SameSecond",
		"&sort=count":                            "Frequent Late SameSecond",
		"&sort=last_seen":                        "SameSecond Late Frequent",
		"&sort=last_seen&limit=1":                "SameSecond",
		"&sort=last_seen&limit=1&page=3":         "Frequent",
		"&sort=last_seen&to=2026-12-24T10:00:02": "Frequent Late",
	} {
		code, body := apiGet(t, db, "/api/sentry/exceptions?grouped=true"+query)
		if code != 200 {
			t.Fatalf("%s: %d %v", query, code, body)
		}
		var got []string
		for _, row := range listData(t, body) {
			got = append(got, row["exception_type"].(string))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: %v, want %s", query, got, want)
		}
	}
	if code, _ := apiGet(t, db, "/api/sentry/exceptions?grouped=true&sort=newest"); code != 400 {
		t.Errorf("unknown sort: %d, want 400", code)
	}
}
