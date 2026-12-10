package sentry

import (
	"database/sql"
	"encoding/json"
	"testing"
)

// A chained error as sentry-php 3.22 sends it for
// throw new PaymentDeclinedException('Card declined', 0, new RuntimeException('Gateway timeout')):
// exception.values oldest first, the thrown exception last.
const chainedPayload = `{"event_id":"chain0000000000000000000000000001","level":"error","platform":"php",
	"contexts":{"trace":{"trace_id":"cccc0000000000000000000000000001","span_id":"c000000000000001"}},
	"exception":{"values":[
		{"type":"RuntimeException","value":"Gateway timeout","mechanism":{"type":"chained","handled":true,"exception_id":1,"parent_id":0}},
		{"type":"App\\Exceptions\\PaymentDeclinedException","value":"Card declined","mechanism":{"type":"generic","handled":false,"exception_id":0}}
	]}}`

// captureMessage with params: the {formatted, message, params} form, no exception.
const messagePayload = `{"event_id":"msg00000000000000000000000000001","level":"warning","platform":"php",
	"contexts":{"trace":{"trace_id":"cccc0000000000000000000000000001","span_id":"c000000000000002"}},
	"message":{"message":"Order %s not found","params":["7"],"formatted":"Order 7 not found"}}`

func storeRawError(t *testing.T, db *sql.DB, payload string) {
	t.Helper()
	var ev ErrorEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		t.Fatal(err)
	}
	if _, err := storeErrorEvent(db, &ev, json.RawMessage(payload), "default"); err != nil {
		t.Fatal(err)
	}
}

func TestMainExceptionIsLastOfChain(t *testing.T) {
	db, _ := clearTestDB(t)
	storeRawError(t, db, chainedPayload)
	storeRawError(t, db, messagePayload)

	// Grouped by the thrown exception: same group as the exception alone.
	var ev ErrorEvent
	_ = json.Unmarshal([]byte(`{"exception":{"values":[{"type":"App\\Exceptions\\PaymentDeclinedException","value":"Card declined"}]}}`), &ev)
	var fp string
	var handled sql.NullInt64
	if err := db.QueryRow(`SELECT fingerprint, handled FROM sentry_error_events WHERE event_id = 'chain0000000000000000000000000001'`).Scan(&fp, &handled); err != nil {
		t.Fatal(err)
	}
	if fp != computeFingerprint(&ev) {
		t.Errorf("fingerprint %s, want the thrown exception's %s", fp, computeFingerprint(&ev))
	}
	if !handled.Valid || handled.Int64 != 0 {
		t.Errorf("handled %v, want 0 (the thrown exception's mechanism)", handled)
	}

	type row struct{ typ, msg any }
	rows := func(path string) map[string]row {
		t.Helper()
		code, body := apiGet(t, db, path)
		if code != 200 {
			t.Fatalf("%s: %d %v", path, code, body)
		}
		out := map[string]row{}
		for _, r := range listData(t, body) {
			id, _ := r["sample_event_id"].(string)
			if id == "" {
				id, _ = r["event_id"].(string)
			}
			out[id] = row{r["exception_type"], r["message"]}
		}
		return out
	}
	for _, path := range []string{"/api/sentry/exceptions?grouped=true", "/api/sentry/exceptions"} {
		got := rows(path)
		if r := got["chain0000000000000000000000000001"]; r.typ != `App\Exceptions\PaymentDeclinedException` || r.msg != "" {
			t.Errorf("%s chained: %+v", path, r)
		}
		if r := got["msg00000000000000000000000000001"]; r.typ != "" || r.msg != "Order 7 not found" {
			t.Errorf("%s message event: %+v", path, r)
		}
	}

	// Detail: the thrown exception first, its cause below.
	code, body := apiGet(t, db, "/api/sentry/exceptions/chain0000000000000000000000000001")
	if code != 200 {
		t.Fatalf("detail: %d %v", code, body)
	}
	exs, _ := body["exceptions"].([]any)
	if len(exs) != 2 || exs[0].(map[string]any)["exception_type"] != `App\Exceptions\PaymentDeclinedException` ||
		exs[1].(map[string]any)["exception_type"] != "RuntimeException" {
		t.Errorf("detail exceptions %v, want thrown first", exs)
	}

	// The trace's errors: the thrown exception, and the message's text.
	errs := loadRelatedErrors(db, "cccc0000000000000000000000000001", "", nil)
	got := map[string]map[string]any{}
	for _, e := range errs {
		got[e["id"].(string)] = e
	}
	if e := got["chain0000000000000000000000000001"]; e == nil || e["exception_type"] != `App\Exceptions\PaymentDeclinedException` {
		t.Errorf("related chained %v", e)
	}
	if e := got["msg00000000000000000000000000001"]; e == nil || e["message"] != "Order 7 not found" {
		t.Errorf("related message %v", e)
	}
}

// The migration reverses positions stored oldest first, so 0 is the thrown
// exception for events stored before it too.
func TestMainExceptionMigration(t *testing.T) {
	db, _ := clearTestDB(t)
	storeRawError(t, db, chainedPayload)
	// Put the rows back in the old order (position = index in values).
	if _, err := db.Exec(`UPDATE sentry_exceptions SET position = 1 - position`); err != nil {
		t.Fatal(err)
	}
	sqlText, err := migrations.ReadFile("migrations/2024_01_01_000046_sentry_exceptions_main_first.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(sqlText)); err != nil {
		t.Fatal(err)
	}
	var typ string
	if err := db.QueryRow(`SELECT exception_type FROM sentry_exceptions WHERE position = 0`).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != `App\Exceptions\PaymentDeclinedException` {
		t.Errorf("position 0 = %s, want the thrown exception", typ)
	}
}
