package sentry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

type changesEnv struct {
	*testing.T
	m     *Module
	store *storage.SQLiteStore
}

func newChangesEnv(t *testing.T) *changesEnv {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &changesEnv{T: t, m: &Module{db: db}, store: storage.NewSQLiteStore(db)}
	migrator := storage.NewMigrator(db)
	e.must(migrator.AddFromFS("core", storage.CoreMigrations, "migrations"))
	e.must(e.m.RegisterMigrations(migrator))
	e.must(migrator.Run())
	e.must(e.store.TrackChanges(context.Background()))
	e.store.OnChange(e.m.EventChanged, "sentry", "monolog")
	return e
}

func (e *changesEnv) must(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

// list reads the traces or the logs after since: their ids (a log's body), the
// newest first, and the cursor of the answer.
func (e *changesEnv) list(what, since string) (ids, cursor string) {
	e.Helper()
	r := httptest.NewRequest("GET", "/?since="+url.QueryEscape(since), nil)
	res, _, err := tracesList(e.m.db, r)
	field := "trace_id"
	if what == "logs" {
		res, _, err = logStream(e.m.db, r, 100)
		field = "body"
	}
	e.must(err)
	for _, row := range res["data"].([]map[string]any) {
		ids += row[field].(string)
	}
	meta := res["meta"].(map[string]any)
	if n := len(res["data"].([]map[string]any)); meta["total"] != n {
		e.Errorf("%s: total %v of %d rows", what, meta["total"], n)
	}
	return ids, meta["cursor"].(string)
}

func (e *changesEnv) cursor() string {
	e.Helper()
	c, err := e.store.Cursor(context.Background())
	e.must(err)
	return c.String()
}

func (e *changesEnv) transaction(traceID string) {
	e.Helper()
	var txn Transaction
	raw := fmt.Sprintf(`{"event_id":"t%[1]s","transaction":"GET /","start_timestamp":1000,"timestamp":1001,"contexts":{"trace":{"trace_id":"%[1]s","span_id":"1"}}}`, traceID)
	e.must(json.Unmarshal([]byte(raw), &txn))
	_, err := storeTransaction(e.m.db, &txn, json.RawMessage(raw), "")
	e.must(err)
}

func (e *changesEnv) error(id, traceID string, replace bool) {
	e.Helper()
	var ev ErrorEvent
	raw := fmt.Sprintf(`{"event_id":"%s","contexts":{"trace":{"trace_id":"%s"}}}`, id, traceID)
	e.must(json.Unmarshal([]byte(raw), &ev))
	_, err := storeErrorEventReplacing(e.m.db, &ev, json.RawMessage(raw), "", replace)
	e.must(err)
}

func (e *changesEnv) event(id, typ, payload string) {
	e.Helper()
	e.must(e.store.Store(context.Background(), event.Event{UUID: id, Type: typ, Payload: json.RawMessage(payload), Timestamp: 1000, Project: "default"}))
}

func monologLine(level, body, traceID string) string {
	return fmt.Sprintf(`{"level_name":%q,"message":%q,"context":[],"extra":{"trace_id":%q}}`, level, body, traceID)
}

func TestTracesSince(t *testing.T) {
	e := newChangesEnv(t)
	ctx := context.Background()
	e.transaction("a")
	e.transaction("b")
	span := func(id string) {
		var s RawSpan
		e.must(json.Unmarshal([]byte(`{"span_id":"9","start_timestamp":1000,"timestamp":1001,"trace_id":"`+id+`"}`), &s))
		e.must(storeSpansV2(e.m.db, []RawSpan{s}, nil, ""))
	}
	log := func(level, id string) {
		e.must(storeLogs(e.m.db, []LogRecord{{TraceID: id, Level: level, Body: "x"}}, ""))
	}
	for _, step := range []struct {
		what string
		do   func()
		want string
	}{
		{"nothing", func() {}, ""},
		{"a transaction", func() { e.transaction("c") }, "c"},
		{"a span", func() { span("a") }, "a"},
		{"an exception", func() { e.error("e1", "b", false); e.event("e1", "sentry", `{}`) }, "b"},
		{"the exception moves to another trace", func() { e.error("e1", "c", true) }, "cb"},
		{"the exception is deleted on its own", func() { e.must(e.store.Delete(ctx, "e1")) }, "c"},
		{"an error log", func() { log("error", "a") }, "a"},
		{"an info log", func() { log("info", "a") }, ""},
		{"a Monolog error", func() { e.event("m1", "monolog", monologLine("CRITICAL", "m", "b")) }, "b"},
		{"a Monolog info", func() { e.event("m2", "monolog", monologLine("INFO", "m", "b")) }, ""},
		{"it becomes an error", func() { e.must(e.store.UpdatePayload(ctx, "m2", json.RawMessage(monologLine("ERROR", "m", "a")))) }, "a"},
		{"it stays an error", func() { e.must(e.store.UpdatePayload(ctx, "m2", json.RawMessage(monologLine("ALERT", "n", "a")))) }, ""},
		{"it is an error no more", func() { e.must(e.store.UpdatePayload(ctx, "m2", json.RawMessage(monologLine("INFO", "n", "a")))) }, "a"},
		{"a Monolog error is deleted by uuid", func() {
			_, err := e.store.DeleteAll(ctx, event.DeleteOptions{UUIDs: []string{"m1", "m2"}})
			e.must(err)
		}, "b"},
		{"an error of no trace known", func() { e.error("e2", "zz", false) }, ""},
	} {
		c := e.cursor()
		step.do()
		got, now := e.list("traces", c)
		if len(got) != len(step.want) || (got != step.want && len(got) == 1) {
			t.Errorf("%s: %q, want %q", step.what, got, step.want)
		}
		if again, _ := e.list("traces", now); again != "" {
			t.Errorf("%s: %q comes twice", step.what, again)
		}
	}
	var left int
	e.must(e.m.db.QueryRow(`SELECT COUNT(*) FROM sentry_error_events WHERE event_id = 'e1'`).Scan(&left))
	if left != 0 {
		t.Errorf("%d rows of the deleted exception are left", left)
	}
}

// The order is the server's, whatever time the lines carry.
func TestLogsSince(t *testing.T) {
	e := newChangesEnv(t)
	lines := func(at string, bodies ...string) {
		var logs []LogRecord
		for _, b := range bodies {
			l := LogRecord{Level: "info", Body: b}
			e.must(json.Unmarshal([]byte(at), &l.Timestamp))
			logs = append(logs, l)
		}
		e.must(storeLogs(e.m.db, logs, ""))
	}
	lines("5000", "a")
	e.event("m1", "monolog", monologLine("INFO", "b", ""))
	c := e.cursor()
	lines("2000", "d", "d")
	e.event("m2", "monolog", monologLine("INFO", "c", "")) // of 1000
	got, now := e.list("logs", c)
	if got != "ddc" {
		t.Errorf("after the cursor: %q", got)
	}
	e.must(e.store.UpdatePayload(context.Background(), "m1", json.RawMessage(monologLine("INFO", "e", ""))))
	if got, _ = e.list("logs", now); got != "e" {
		t.Errorf("an updated record: %q", got)
	}
}

// Rows from before the numbers go by the time they were stored at.
func TestSinceOldRows(t *testing.T) {
	e := newChangesEnv(t)
	e.transaction("a")
	e.must(storeLogs(e.m.db, []LogRecord{{Level: "info", Body: "l"}}, ""))
	e.event("m", "monolog", monologLine("INFO", "m", ""))
	for _, st := range []string{
		`UPDATE sentry_traces SET seq = NULL, changed_at = NULL, last_seen = '2026-01-02 03:04:05'`,
		`UPDATE sentry_logs SET seq = NULL, stored_at = NULL, received_at = '2026-01-02 03:04:05'`,
		`DELETE FROM event_changes`,
		`UPDATE events SET timestamp = '1767323045.500000'`,
	} {
		_, err := e.m.db.Exec(st)
		e.must(err)
	}
	for since, want := range map[string]string{
		"2026-01-02T03:04:05.4Z": "a+lm",
		"2026-01-02T03:04:06Z":   "+",
		e.cursor():               "+",
	} {
		traces, _ := e.list("traces", since)
		logs, _ := e.list("logs", since)
		if got := traces + "+" + logs; got != want && got != "a+ml" {
			t.Errorf("since %s: %q, want %q", since, got, want)
		}
	}
	for _, bad := range []string{"", "soon", "2999-01-01T00:00:00Z"} {
		r := httptest.NewRequest("GET", "/?since="+bad, nil)
		if _, code, err := tracesList(e.m.db, r); code != 400 || err == nil {
			t.Errorf("traces since=%q: %d", bad, code)
		}
		if _, code, err := logStream(e.m.db, r, 100); code != 400 || err == nil {
			t.Errorf("logs since=%q: %d", bad, code)
		}
	}
}

// order=oldest reads the lines in the order they were added, each once, over
// both sources and over those from before the numbers.
func TestLogsOldestFirst(t *testing.T) {
	e := newChangesEnv(t)
	line := func(body, traceID string) {
		e.must(storeLogs(e.m.db, []LogRecord{{Level: "info", Body: body, TraceID: traceID}}, ""))
	}
	line("b", "x")
	line("c", "x")
	e.event("m1", "monolog", monologLine("INFO", "a", "x"))
	for _, st := range []string{
		`UPDATE sentry_logs SET seq = NULL, stored_at = 2000500000`,
		`DELETE FROM event_changes`, // m1 is of 1000
	} {
		_, err := e.m.db.Exec(st)
		e.must(err)
	}
	line("d", "x")
	line("not this one", "y")
	e.event("m2", "monolog", monologLine("INFO", "e", "x"))
	e.event("r", "ray", `{}`)
	line("f", "x")
	e.must(e.store.UpdatePayload(context.Background(), "m2", json.RawMessage(monologLine("INFO", "g", "x"))))

	for _, limit := range []int{1, 2, 100} {
		got, since := "", ""
		for more, left := true, 6; more; left -= limit {
			q := fmt.Sprintf("/?trace_id=x&order=oldest&limit=%d%s", limit, since)
			res, code, err := logStream(e.m.db, httptest.NewRequest("GET", q, nil), 100)
			if err != nil {
				t.Fatal(q, code, err)
			}
			for _, row := range res["data"].([]map[string]any) {
				got += row["body"].(string)
			}
			meta := res["meta"].(map[string]any)
			if meta["total"] != left && left > 0 {
				t.Errorf("%s: total %v, want %d", q, meta["total"], left)
			}
			more = meta["has_more"].(bool)
			since = "&since=" + url.QueryEscape(meta["cursor"].(string))
		}
		if want := "abcdfg"; got != want && got != "acbdfg" { // b and c are of one microsecond
			t.Errorf("limit %d: %q, want %q", limit, got, want)
		}
	}
	if _, code, _ := logStream(e.m.db, httptest.NewRequest("GET", "/?order=oldest&page=1", nil), 100); code != 400 {
		t.Errorf("order=oldest with a page: %d", code)
	}
}
