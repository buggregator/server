package related

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// A request of a minute, on web-1, that logs at its 40th second. Nearby is what
// came within two seconds of its start, its log or its end, whatever ran in
// between, and not from another machine.
func TestRelated_AroundTheParts(t *testing.T) {
	const slow = "cccc0000000000000000000000000003"
	const start = 1766001000 // 2025-12-17T19:50:00Z
	db, _ := testDB(t)
	store := storage.NewSQLiteStore(db)
	at := func(sec int) string { return fmt.Sprintf("2025-12-17T19:%02d:%02dZ", 50+sec/60, sec%60) }
	txn := func(id, trace string, from, to int, payload string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO sentry_transactions (id, event_id, trace_id, transaction_name, start_ts, end_ts, payload, project_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'shop')`, id, id, trace, id, at(from), at(to), payload); err != nil {
			t.Fatal(err)
		}
	}
	txn("slow", slow, 0, 60, `{"server_name":"web-1"}`)
	// Without a trace id: another trace's are left out anyway.
	txn("in-between", "", 10, 20, `{}`)
	txn("all-along", "", 5, 100, `{"attributes":{"otel.resource":{"host.name":"web-1"}}}`)
	for _, l := range [][]any{
		{"log-between", "sentry", nil, at(30)},
		{"log-near", "sentry", `{"server.address":{"value":"web-1","type":"string"}}`, at(41)},
		{"log-plain", "sentry", `{"server.address":"web-1"}`, at(41)},
		{"log-web-2", "sentry", `{"server.address":"web-2"}`, at(41)},
		{"log-otel", "otel", `{"server.address":"listens.example","otel.resource":{"host.name":"web-1"}}`, at(41)},
	} {
		if _, err := db.Exec(`INSERT INTO sentry_logs (id, source, attributes, log_ts, level, body, project_id) VALUES (?, ?, ?, ?, 'info', 'x', 'shop')`, l...); err != nil {
			t.Fatal(err)
		}
	}
	for _, ev := range []struct {
		uuid, typ, facet, value string
		sec                     float64
	}{
		{"tied-log", "monolog", event.FacetTrace, slow, 40},
		{"dump-start", "var-dump", event.FacetHost, "shop.example", 1.5},
		{"dump-between", "var-dump", "", "", 30},
		{"dump-end", "var-dump", "", "", 61},
		{"dump-after", "var-dump", "", "", 63},
		{"ray-web-1", "ray", event.FacetHost, "web-1", 41},
		{"ray-web-2", "ray", event.FacetHost, "web-2", 41},
	} {
		if err := store.Store(context.Background(), event.Event{UUID: ev.uuid, Type: ev.typ, Project: "shop", Payload: json.RawMessage(`{}`), Timestamp: start + ev.sec}); err != nil {
			t.Fatal(err)
		}
		if ev.facet != "" {
			if _, err := db.Exec(`INSERT INTO event_facets (uuid, key, value) VALUES (?, ?, ?)`, ev.uuid, ev.facet, ev.value); err != nil {
				t.Fatal(err)
			}
		}
	}

	const near = "all-along: dump-end:var-dump dump-start:var-dump log-near: log-otel: log-plain: ray-web-1:ray"
	code, a := get(t, db, "trace_id="+slow)
	if code != 200 || ids(a.Items) != "slow: tied-log:monolog" || ids(a.Nearby) != near || a.OtherHosts != 2 {
		t.Errorf("%d items %q, other hosts %d, nearby %q\nwant %q", code, ids(a.Items), a.OtherHosts, ids(a.Nearby), near)
	}
	hosts := map[string]string{"slow": "web-1", "all-along": "web-1", "log-near": "web-1", "log-plain": "web-1", "log-otel": "web-1", "ray-web-1": "web-1"}
	for _, it := range append(a.Items, a.Nearby...) {
		if it.Host != hosts[it.ID] {
			t.Errorf("%s: host %q, want %q", it.ID, it.Host, hosts[it.ID])
		}
	}
	if a.Window == nil || a.Window.From != "2025-12-17T19:49:58.000Z" || a.Window.To != "2025-12-17T19:51:02.000Z" {
		t.Errorf("window %+v", a.Window)
	}
	// Wide enough, the periods meet: everything of the minute.
	if _, a := get(t, db, "trace_id="+slow+"&window_sec=15"); a.Near["dump"] != 4 || a.Near["log"] != 4 || a.Near["transaction"] != 2 {
		t.Errorf("window_sec=15: %v", a.Near)
	}
	// The MCP tool still reads the whole time of the request.
	res, err := Find(context.Background(), db, Input{TraceID: slow})
	if err != nil || res.Near["dump"] != 4 || res.Near["ray"] != 2 || res.OtherHosts != 0 {
		t.Errorf("Find: %+v %v", res, err)
	}
}

// Parts far apart make a period each, but never more than the reads can take.
func TestAround(t *testing.T) {
	if got := fmt.Sprint(around([]float64{40, 10, 11, 13}, 1)); got != "[{9 14} {39 41}]" {
		t.Error(got)
	}
	var many []float64
	for i := range 6000 {
		many = append(many, float64(i)/10)
	}
	if got := around(many, 0.01); len(got) > maxPeriods || got[0].From != -0.01 || got[len(got)-1].To != 599.91 {
		t.Errorf("%d periods, %v to %v", len(got), got[0], got[len(got)-1])
	}
	var apart []float64
	for i := range 150 {
		apart = append(apart, float64(i)*4)
	}
	if got := around(apart, 1); len(got) > maxPeriods {
		t.Errorf("%d periods", len(got))
	}
}

// Periods take what came in them and nothing around, with no trace to keep to.
func TestFind_Periods(t *testing.T) {
	db, _ := testDB(t)
	store := storage.NewSQLiteStore(db)
	for uuid, at := range map[string]float64{"first": 1766002000, "gap": 1766002005, "second": 1766002010.5, "past": 1766002011.5} {
		if err := store.Store(context.Background(), event.Event{UUID: uuid, Type: "var-dump", Project: "shop", Payload: json.RawMessage(`{}`), Timestamp: at}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Find(context.Background(), db, Input{Project: "shop", Periods: []Period{{From: 1766001999, To: 1766002001}, {From: 1766002010, To: 1766002011}}})
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, it := range res.Items {
		got += it.ID + ":" + it.MatchedBy + " "
	}
	if got != "first:"+ByTime+" second:"+ByTime+" " {
		t.Errorf("items %q", got)
	}
	if res.From != "2025-12-17T20:06:39.000Z" || res.To != "2025-12-17T20:06:51.000Z" {
		t.Errorf("from %s to %s", res.From, res.To)
	}
	// Quiet periods are no error.
	if res, err = Find(context.Background(), db, Input{Project: "shop", Periods: []Period{{From: 1, To: 2}}}); err != nil || len(res.Items) != 0 {
		t.Errorf("%+v %v", res, err)
	}
	if _, err = Find(context.Background(), db, Input{At: "1766002000", Periods: []Period{{From: 1, To: 2}}}); err == nil {
		t.Error("two starts are taken")
	}
}
