package sentry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

func TestReplaceKeyTag(t *testing.T) {
	cases := []struct {
		name, payload, want string
	}{
		{"object", `{"event_id":"e","tags":{"replace_key":"health","env":"dev"}}`, "health"},
		{"pairs", `{"event_id":"e","tags":[["env","dev"],["replace_key","queue"]]}`, "queue"},
		{"no tag", `{"event_id":"e","tags":{"env":"dev"}}`, ""},
		{"no tags", `{"event_id":"e","replace_key":"x"}`, ""},
		{"not a string", `{"tags":{"replace_key":1}}`, ""},
		{"bad json", `{"tags":`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := replaceKeyTag([]byte(c.payload)); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// TestReplaceKey_ErrorRowsFollowTheFeedEvent: errors with one replace key
// (plain /store and an envelope; the key as a tag or as the request header)
// replace the feed event in place, and the structured error rows follow it:
// one row, under the feed event's uuid, with the newest payload.
func TestReplaceKey_ErrorRowsFollowTheFeedEvent(t *testing.T) {
	for _, viaHeader := range []bool{false, true} {
		name := "tag"
		if viaHeader {
			name = "header"
		}
		t.Run(name, func(t *testing.T) { testErrorRowsFollow(t, viaHeader) })
	}
}

func testErrorRowsFollow(t *testing.T, viaHeader bool) {
	db := setupTestDB(t)
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	es := httpserver.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	h := &handler{db: db}
	ctx := context.Background()

	errorJSON := func(id, msg, key string) string {
		tags := `{}`
		if key != "" && !viaHeader {
			tags = `{"replace_key":"` + key + `"}`
		}
		return `{"event_id":"` + id + `","level":"error","platform":"php","tags":` + tags +
			`,"exception":{"values":[{"type":"RuntimeException","value":"` + msg + `"}]},` +
			`"breadcrumbs":{"values":[{"message":"` + msg + `"}]}}`
	}
	send := func(path, body string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if viaHeader && !strings.Contains(body, "plain") {
			r.Header.Set(httpserver.HeaderReplaceKey, "health")
		}
		inc, err := h.Handle(r)
		if err != nil || inc == nil {
			t.Fatalf("handle %s: %v, %v", path, inc, err)
		}
		if inc.ReplaceKey == "" { // as the ingestion pipeline does
			inc.ReplaceKey = r.Header.Get(httpserver.HeaderReplaceKey)
		}
		if err := es.HandleIncoming(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	send("/api/1/store/", errorJSON("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1", "first", "health"))
	send("/api/1/store/", errorJSON("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2", "second", "health"))
	send("/api/1/envelope/", `{"event_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3"}`+"\n"+`{"type":"event"}`+"\n"+
		errorJSON("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3", "third", "health"))
	send("/api/1/store/", errorJSON("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1", "plain", ""))

	evs, _ := store.FindAll(ctx, event.FindOptions{Type: "sentry"})
	if len(evs) != 2 {
		t.Fatalf("feed events = %d, want the replaced one and the plain one", len(evs))
	}
	var kept string
	for _, e := range evs {
		if e.ReplaceKey == "health" {
			kept = e.UUID
		}
	}
	if kept != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1" {
		t.Fatalf("kept uuid %q, want the first event's", kept)
	}

	rows, err := db.Query(`SELECT event_id, payload FROM sentry_error_events WHERE event_id LIKE 'a%'`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var id, payload string
		rows.Scan(&id, &payload)
		got = append(got, id)
		if !strings.Contains(payload, "third") {
			t.Errorf("error row %s keeps an old payload: %s", id, payload)
		}
	}
	rows.Close() // one connection: close before the next query
	for _, id := range got {
		if _, err := store.FindByUUID(ctx, id); err != nil {
			t.Errorf("error row %s links to no feed event: %v", id, err)
		}
	}
	if len(got) != 1 || got[0] != kept {
		t.Fatalf("error rows of the key %v, want [%s]", got, kept)
	}

	for table, want := range map[string]int{"sentry_exceptions": 1, "sentry_breadcrumbs": 1} {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE error_event_id IN (SELECT id FROM sentry_error_events WHERE event_id = ?)`, kept).Scan(&n)
		if n != want {
			t.Errorf("%s of the kept event = %d, want %d", table, n, want)
		}
	}
	var orphans int
	db.QueryRow(`SELECT COUNT(*) FROM sentry_exceptions WHERE error_event_id NOT IN (SELECT id FROM sentry_error_events)`).Scan(&orphans)
	if orphans != 0 {
		t.Errorf("%d exception rows left without their error event", orphans)
	}
}

// TestReplaceKey_TransactionDoesNotReplace: a legacy /store transaction
// carrying the tag (a scope tag is on every event) leaves the stored error
// and its rows alone.
func TestReplaceKey_TransactionDoesNotReplace(t *testing.T) {
	db := setupTestDB(t)
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	es := httpserver.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	h := &handler{db: db}
	ctx := context.Background()

	inc, err := h.Handle(httptest.NewRequest(http.MethodPost, "/api/1/store/", strings.NewReader(
		`{"event_id":"ccccccccccccccccccccccccccccccc1","level":"error","tags":{"replace_key":"health"},`+
			`"exception":{"values":[{"type":"RuntimeException","value":"boom"}]}}`)))
	if err != nil || inc == nil {
		t.Fatalf("error: %v, %v", inc, err)
	}
	if err := es.HandleIncoming(ctx, inc); err != nil {
		t.Fatal(err)
	}
	txn, err := h.Handle(httptest.NewRequest(http.MethodPost, "/api/1/store/", strings.NewReader(
		`{"event_id":"ccccccccccccccccccccccccccccccc2","type":"transaction","transaction":"GET /","tags":{"replace_key":"health"},`+
			`"start_timestamp":1,"timestamp":2,"spans":[]}`)))
	if err != nil || txn != nil {
		t.Fatalf("transaction: %v, %v", txn, err)
	}

	var n int
	db.QueryRow(`SELECT COUNT(*) FROM sentry_error_events WHERE event_id = ? AND payload LIKE '%boom%'`,
		"ccccccccccccccccccccccccccccccc1").Scan(&n)
	if n != 1 {
		t.Errorf("error rows of the stored error = %d, want 1 (untouched by the transaction)", n)
	}
	db.QueryRow(`SELECT COUNT(*) FROM sentry_exceptions`).Scan(&n)
	if n != 1 {
		t.Errorf("exception rows = %d, want 1", n)
	}
}
