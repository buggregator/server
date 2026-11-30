package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"

	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
)

// storedRecorder is a module that records what EventService hands to
// modules after a store or a replace.
type storedRecorder struct {
	module.BaseModule
	stored   []event.Event
	replaced [][2]event.Event
}

func (r *storedRecorder) Name() string                 { return "recorder" }
func (r *storedRecorder) Type() string                 { return "recorder" }
func (r *storedRecorder) OnEventStored(ev event.Event) { r.stored = append(r.stored, ev) }
func (r *storedRecorder) OnEventReplaced(old, replacement event.Event) {
	r.replaced = append(r.replaced, [2]event.Event{old, replacement})
}

func newReplaceService(t *testing.T) (*serverhttp.EventService, *storage.SQLiteStore, *storedRecorder) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	store.SetSearchFunc(func(_ string, payload json.RawMessage) string { return string(payload) })
	rec := &storedRecorder{}
	registry := module.NewRegistry()
	registry.Register(rec)
	return serverhttp.NewEventService(store, ws.NewHub(), registry, nil, db), store, rec
}

func allEvents(t *testing.T, store *storage.SQLiteStore) []event.Event {
	t.Helper()
	evs, err := store.FindAll(context.Background(), event.FindOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestEventService_ReplaceKey(t *testing.T) {
	type in struct {
		uuid, typ, project, key, payload string
	}
	cases := []struct {
		name   string
		events []in
		// want: the stored events' payload "v" values, newest first.
		want []string
	}{
		{"same key replaces", []in{
			{"a", "monolog", "", "health", `{"v":"1"}`},
			{"b", "monolog", "", "health", `{"v":"2"}`},
			{"c", "monolog", "", "health", `{"v":"3"}`},
		}, []string{"3"}},
		{"no key adds", []in{
			{"a", "monolog", "", "", `{"v":"1"}`},
			{"b", "monolog", "", "", `{"v":"2"}`},
		}, []string{"2", "1"}},
		{"other key adds", []in{
			{"a", "monolog", "", "k1", `{"v":"1"}`},
			{"b", "monolog", "", "k2", `{"v":"2"}`},
		}, []string{"2", "1"}},
		{"same key other type adds", []in{
			{"a", "monolog", "", "k", `{"v":"1"}`},
			{"b", "ray", "", "k", `{"v":"2"}`},
		}, []string{"2", "1"}},
		{"same key other project adds", []in{
			{"a", "monolog", "p1", "k", `{"v":"1"}`},
			{"b", "monolog", "p2", "k", `{"v":"2"}`},
		}, []string{"2", "1"}},
		{"key from payload root", []in{
			{"a", "custom", "", "", `{"v":"1","replace_key":"tile"}`},
			{"b", "custom", "", "", `{"v":"2","replace_key":"tile"}`},
		}, []string{"2"}},
		{"key is trimmed", []in{
			{"a", "monolog", "", "k", `{"v":"1"}`},
			{"b", "monolog", "", "  k ", `{"v":"2"}`},
		}, []string{"2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			es, store, _ := newReplaceService(t)
			for _, e := range c.events {
				inc := &event.Incoming{UUID: e.uuid, Type: e.typ, Project: e.project, ReplaceKey: e.key, Payload: json.RawMessage(e.payload)}
				if err := es.HandleIncoming(context.Background(), inc); err != nil {
					t.Fatal(err)
				}
			}
			evs := allEvents(t, store)
			var got []string
			for _, ev := range evs {
				var p struct{ V string }
				json.Unmarshal(ev.Payload, &p)
				got = append(got, p.V)
			}
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("stored %v, want %v", got, c.want)
			}
		})
	}
}

func TestEventService_ReplaceKeepsUUIDPinAndNotifies(t *testing.T) {
	es, store, rec := newReplaceService(t)
	ctx := context.Background()

	first := &event.Incoming{UUID: "first", Type: "monolog", ReplaceKey: "health", Payload: json.RawMessage(`{"message":"state alpha"}`)}
	if err := es.HandleIncoming(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := store.Pin(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	before, _ := store.FindByUUID(ctx, "first")

	second := &event.Incoming{UUID: "second", Type: "monolog", ReplaceKey: "health", Payload: json.RawMessage(`{"message":"state omega"}`)}
	if err := es.HandleIncoming(ctx, second); err != nil {
		t.Fatal(err)
	}
	if second.UUID != "first" {
		t.Errorf("answer uuid = %q, want the kept uuid first", second.UUID)
	}

	evs := allEvents(t, store)
	if len(evs) != 1 {
		t.Fatalf("stored %d events, want 1", len(evs))
	}
	ev := evs[0]
	if ev.UUID != "first" || !ev.IsPinned || ev.ReplaceKey != "health" || !strings.Contains(string(ev.Payload), "omega") {
		t.Errorf("stored %+v (payload %s), want uuid first, pinned, key health, new payload", ev, ev.Payload)
	}
	if ev.Timestamp < before.Timestamp {
		t.Errorf("timestamp %v went back from %v", ev.Timestamp, before.Timestamp)
	}

	// Search follows the new payload.
	found, _ := store.FindAll(ctx, event.FindOptions{Search: "omega", Limit: 10})
	gone, _ := store.FindAll(ctx, event.FindOptions{Search: "alpha", Limit: 10})
	if len(found) != 1 || len(gone) != 0 {
		t.Errorf("search: new text %d hits, old text %d hits; want 1 and 0", len(found), len(gone))
	}

	// Modules see the replaced event under the kept uuid, as the WS
	// event.received preview is built from it.
	if len(rec.replaced) != 1 || rec.replaced[0][0].UUID != "first" || rec.replaced[0][1].UUID != "first" {
		t.Errorf("OnEventReplaced calls %+v", rec.replaced)
	}
	last := rec.stored[len(rec.stored)-1]
	if last.UUID != "first" || !last.IsPinned || !strings.Contains(string(last.Payload), "omega") {
		t.Errorf("OnEventStored after replace got %+v", last)
	}
}

// TestIngestion_ReplaceKeyHeader sends HTTP dumps with a file and the header
// through the real pipeline: one event remains under the first uuid, with
// only the last request's attachment.
func TestIngestion_ReplaceKeyHeader(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	files := storage.NewAttachmentStore("memory", "")
	store := storage.NewSQLiteStore(db)
	registry := module.NewRegistry()
	registry.Register(httpdumps.New(files, db))
	if err := registry.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	es := serverhttp.NewEventService(store, ws.NewHub(), registry, nil, db)
	pipeline := serverhttp.NewIngestionPipeline(registry.Handlers(), es, fstest.MapFS{"index.html": {Data: []byte("x")}})

	var uuids []string
	for _, v := range []string{"one", "two", "three"} {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", v+".txt")
		fw.Write([]byte(v))
		mw.Close()
		req := httptest.NewRequest("POST", "/state", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-Buggregator-Replace-Key", "tile")
		w := httptest.NewRecorder()
		pipeline.ServeHTTP(w, req)
		if w.Code >= 300 {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		for _, ev := range allEvents(t, store) {
			uuids = append(uuids, ev.UUID)
		}
	}
	evs := allEvents(t, store)
	if len(evs) != 1 || evs[0].ReplaceKey != "tile" || evs[0].Type != "http-dump" {
		t.Fatalf("stored %+v", evs)
	}
	for _, u := range uuids {
		if u != evs[0].UUID {
			t.Errorf("uuids after each request %v: the first must be kept", uuids)
			break
		}
	}
	var names []string
	rows, err := db.Query(`SELECT name, path FROM http_dump_attachments ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, path string
		rows.Scan(&name, &path)
		names = append(names, name)
		if data, err := files.Get(path); err != nil || string(data) != "three" {
			t.Errorf("attachment %s: %q, %v", path, data, err)
		}
	}
	if strings.Join(names, ",") != "three.txt" {
		t.Errorf("attachments %v, want only three.txt", names)
	}
	if _, err := files.Get(evs[0].UUID + "/one.txt"); err == nil {
		t.Error("old attachment file one.txt still stored")
	}
}
