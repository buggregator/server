package http_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

func setupAPI(t *testing.T) (*http.ServeMux, *storage.SQLiteStore) {
	t.Helper()
	// Empty limits keep the historical behaviour: return everything.
	return setupAPILimits(t, serverhttp.ListLimits{})
}

func setupAPILimits(t *testing.T, limits serverhttp.ListLimits) (*http.ServeMux, *storage.SQLiteStore) {
	t.Helper()
	return setupAPIWith(t, limits, nil)
}

func setupAPIWith(t *testing.T, limits serverhttp.ListLimits, updateStatus func() any) (*http.ServeMux, *storage.SQLiteStore) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	store := storage.NewSQLiteStore(db)
	if err := store.TrackChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	registry := module.NewRegistry()
	es := serverhttp.NewEventService(store, hub, registry, nil, db)

	mux := http.NewServeMux()
	noopMiddleware := func(next http.Handler) http.Handler { return next }
	serverhttp.RegisterAPI(mux, store, event.NewPreviewRegistry(), es, "test-version", db, []string{"sentry", "ray"}, serverhttp.AuthSettings{}, noopMiddleware, limits, updateStatus, map[string]int{"http": 8000, "smtp": 1025}, serverhttp.MCPSettings{})

	return mux, store
}

func TestAPI_Version(t *testing.T) {
	mux, _ := setupAPI(t)

	r := httptest.NewRequest("GET", "/api/version", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	var resp map[string]string
	json.NewDecoder(w.Body).Decode(&resp)
	if resp["version"] != "test-version" {
		t.Errorf("version = %q", resp["version"])
	}
}

func TestAPI_Settings(t *testing.T) {
	mux, _ := setupAPI(t)

	r := httptest.NewRequest("GET", "/api/settings", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	if resp["version"] != "test-version" {
		t.Errorf("version = %q", resp["version"])
	}
	if api, _ := resp["api"].(map[string]any); api["version"] != "1" {
		t.Errorf("api = %v", resp["api"])
	}
	events, ok := resp["events"].([]any)
	if !ok || len(events) != 2 {
		t.Errorf("events = %v", resp["events"])
	}
	ports, ok := resp["ports"].(map[string]any)
	if !ok || ports["http"] != float64(8000) || ports["smtp"] != float64(1025) {
		t.Errorf("ports = %v", resp["ports"])
	}
}

// /api/settings carries the new-version check: null when it is off.
func TestAPI_SettingsUpdate(t *testing.T) {
	get := func(mux *http.ServeMux) map[string]any {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/settings", nil))
		var resp map[string]any
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	off, _ := setupAPI(t)
	if resp := get(off); resp["update"] != nil {
		t.Errorf("check off: update = %v", resp["update"])
	} else if _, ok := resp["update"]; !ok {
		t.Error("check off: no update field")
	}

	on, _ := setupAPIWith(t, serverhttp.ListLimits{}, func() any {
		return map[string]any{"current": "2.7.0", "latest": "2.8.0", "url": "https://github.com/buggregator/server/releases/tag/v2.8.0", "available": true}
	})
	u, ok := get(on)["update"].(map[string]any)
	if !ok || u["latest"] != "2.8.0" || u["available"] != true || u["current"] != "2.7.0" {
		t.Errorf("check on: update = %v", u)
	}
}

func TestAPI_Events_Empty(t *testing.T) {
	mux, _ := setupAPI(t)

	r := httptest.NewRequest("GET", "/api/events", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	data, ok := resp["data"].([]any)
	if !ok {
		t.Fatal("data is not array")
	}
	if len(data) != 0 {
		t.Errorf("len = %d, want 0", len(data))
	}
}

func TestAPI_Events_CRUD(t *testing.T) {
	mux, store := setupAPI(t)
	ctx := context.Background()

	// Store an event
	ev := event.Event{
		UUID:      "test-uuid-1",
		Type:      "sentry",
		Payload:   json.RawMessage(`{"message":"error"}`),
		Timestamp: 1700000000.0,
		Project:   "default",
	}
	store.Store(ctx, ev)

	// GET /api/events
	t.Run("list events", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/api/events", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		data := resp["data"].([]any)
		if len(data) != 1 {
			t.Errorf("len = %d, want 1", len(data))
		}
	})

	// GET /api/events?type=sentry
	t.Run("filter by type", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/api/events?type=ray", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		data := resp["data"].([]any)
		if len(data) != 0 {
			t.Errorf("len = %d, want 0", len(data))
		}
	})

	// GET /api/event/{uuid}
	t.Run("get single event", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/api/event/test-uuid-1", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		if w.Code != 200 {
			t.Fatalf("status = %d", w.Code)
		}
		var resp map[string]any
		json.NewDecoder(w.Body).Decode(&resp)
		if resp["uuid"] != "test-uuid-1" {
			t.Errorf("uuid = %v", resp["uuid"])
		}
	})

	// GET /api/event/{uuid} not found
	t.Run("get nonexistent event", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/api/event/nonexistent", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		if w.Code != 404 {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})

	// POST /api/event/{uuid}/pin
	t.Run("pin event", func(t *testing.T) {
		r := httptest.NewRequest("POST", "/api/event/test-uuid-1/pin", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		if w.Code != 200 {
			t.Fatalf("status = %d", w.Code)
		}

		found, _ := store.FindByUUID(ctx, "test-uuid-1")
		if !found.IsPinned {
			t.Error("expected pinned")
		}
	})

	// DELETE /api/event/{uuid}/pin
	t.Run("unpin event", func(t *testing.T) {
		r := httptest.NewRequest("DELETE", "/api/event/test-uuid-1/pin", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		found, _ := store.FindByUUID(ctx, "test-uuid-1")
		if found.IsPinned {
			t.Error("expected unpinned")
		}
	})

	// DELETE /api/event/{uuid}
	t.Run("delete event", func(t *testing.T) {
		r := httptest.NewRequest("DELETE", "/api/event/test-uuid-1", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		if w.Code != 200 {
			t.Fatalf("status = %d", w.Code)
		}

		found, _ := store.FindByUUID(ctx, "test-uuid-1")
		if found != nil {
			t.Error("expected event to be deleted")
		}
	})

	for _, uuid := range []string{"test-uuid-1", "nonexistent"} {
		t.Run("delete missing event "+uuid, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/event/"+uuid, nil))
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"deleted":0,"status":true}` {
				t.Errorf("status = %d, body = %s; want 200 with deleted 0", w.Code, w.Body)
			}
		})
	}
}

func TestAPI_DeleteAll(t *testing.T) {
	mux, store := setupAPI(t)
	ctx := context.Background()

	for _, ev := range []event.Event{
		{UUID: "d1", Type: "sentry", Payload: json.RawMessage(`{}`), Timestamp: 1.0, Project: "default"},
		{UUID: "d2", Type: "ray", Payload: json.RawMessage(`{}`), Timestamp: 2.0, Project: "default"},
	} {
		store.Store(ctx, ev)
	}

	body := `{"type":"sentry"}`
	r := httptest.NewRequest("DELETE", "/api/events", strings.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}

	all, _ := store.FindAll(ctx, event.FindOptions{})
	if len(all) != 1 {
		t.Errorf("len = %d, want 1", len(all))
	}
}

// A body that does not parse deletes nothing (400); an empty body still
// deletes everything.
func TestAPI_DeleteAll_BadBody(t *testing.T) {
	mux, store := setupAPI(t)
	ctx := context.Background()
	for _, u := range []string{"b1", "b2"} {
		store.Store(ctx, event.Event{UUID: u, Type: "sentry", Payload: json.RawMessage(`{}`), Timestamp: 1.0, Project: "default"})
	}

	for _, body := range []string{`{"type":"sentry"`, `type=sentry`, `{"uuids":"b1"}`, `{"uuids":[]}`, `{"uuids":null}`, `{"uuids":[null]}`,
		`{"keep_pinned":null}`, `{"keep_pinned":"yes"}`, `{"type":5}`, `{"level":"error"}`, `null`, `[]`, `{} {}`} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/events", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, w.Code)
		}
	}
	if all, _ := store.FindAll(ctx, event.FindOptions{}); len(all) != 2 {
		t.Fatalf("after bad bodies len = %d, want 2", len(all))
	}

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/events", nil))
	if w.Code != 200 {
		t.Fatalf("empty body: status = %d", w.Code)
	}
	if all, _ := store.FindAll(ctx, event.FindOptions{}); len(all) != 0 {
		t.Errorf("after empty body len = %d, want 0", len(all))
	}
}

// keep_pinned reaches the store: the body field is read.
func TestAPI_DeleteAll_KeepPinned(t *testing.T) {
	mux, store := setupAPI(t)
	ctx := context.Background()
	for _, u := range []string{"p1", "u1"} {
		store.Store(ctx, event.Event{UUID: u, Type: "sentry", Payload: json.RawMessage(`{}`), Timestamp: 1.0, Project: "default"})
	}
	store.Pin(ctx, "p1")

	r := httptest.NewRequest("DELETE", "/api/events", strings.NewReader(`{"type":"sentry","project":"default","keep_pinned":true}`))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	all, _ := store.FindAll(ctx, event.FindOptions{})
	if len(all) != 1 || all[0].UUID != "p1" {
		t.Errorf("left %v, want only pinned p1", all)
	}
}

// until keeps the events newer than it, over HTTP and over the WebSocket RPC
// the UI uses; a bad one is 400 and deletes nothing.
func TestAPI_DeleteAll_Until(t *testing.T) {
	calls := map[string]func(mux *http.ServeMux, body string) int{
		"http": func(mux *http.ServeMux, body string) int {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/events", strings.NewReader(body)))
			return w.Code
		},
		"rpc": func(mux *http.ServeMux, body string) int {
			out, err := ws.NewMuxRPCHandler(mux).HandleRPC("DELETE", "api/events", json.RawMessage(body))
			if err != nil {
				t.Fatal(err)
			}
			var res struct{ Code int }
			json.Unmarshal(out, &res)
			return res.Code
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			mux, store := setupAPI(t)
			ctx := context.Background()
			for u, ts := range map[string]float64{"old": 1767323044, "at": 1767323045.123456, "new": 1767323045.123457} {
				store.Store(ctx, event.Event{UUID: u, Type: "sentry", Payload: json.RawMessage(`{}`), Timestamp: ts, Project: "default"})
			}
			for _, until := range []string{`null`, `"1767323045"`, `0`, `-1`, `{}`, `1767323045123`} {
				if code := call(mux, `{"until":`+until+`}`); code != http.StatusBadRequest {
					t.Errorf("until %s: %d, want 400", until, code)
				}
			}
			if all, _ := store.FindAll(ctx, event.FindOptions{}); len(all) != 3 {
				t.Fatalf("after bad values %d events, want 3", len(all))
			}
			if code := call(mux, `{"until":1767323045.123456}`); code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
			if all, _ := store.FindAll(ctx, event.FindOptions{}); len(all) != 1 || all[0].UUID != "new" {
				t.Errorf("left %v, want only new", all)
			}
		})
	}
}

func TestAPI_Projects(t *testing.T) {
	mux, _ := setupAPI(t)

	r := httptest.NewRequest("GET", "/api/projects", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	data := resp["data"].([]any)
	if len(data) != 1 {
		t.Errorf("len = %d, want 1 (default project)", len(data))
	}
	proj := data[0].(map[string]any)
	if proj["key"] != "default" {
		t.Errorf("key = %v", proj["key"])
	}
}

func TestAPI_Events_Limits(t *testing.T) {
	store := func(t *testing.T, mux *http.ServeMux, s *storage.SQLiteStore, n int, ts float64) {
		t.Helper()
		ctx := context.Background()
		for i := 0; i < n; i++ {
			if err := s.Store(ctx, event.Event{
				UUID:      "uuid-" + strconv.Itoa(i) + "-" + strconv.FormatFloat(ts, 'f', 0, 64),
				Type:      "sentry",
				Payload:   json.RawMessage(`{"message":"error"}`),
				Timestamp: ts + float64(i),
				Project:   "default",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	list := func(t *testing.T, mux *http.ServeMux, query string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/events"+query, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)

		var resp struct {
			Data []event.Event  `json:"data"`
			Meta map[string]any `json:"meta"`
		}
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return len(resp.Data), resp.Meta
	}

	now := float64(time.Now().Unix())

	t.Run("default limit caps the response", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{DefaultLimit: 5, MaxLimit: 10})
		store(t, mux, s, 12, now)

		if n, meta := list(t, mux, ""); n != 5 || meta["limit"] != float64(5) {
			t.Fatalf("got %d events, meta %v; want 5", n, meta)
		}
	})

	t.Run("explicit limit is capped by max_limit", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{DefaultLimit: 5, MaxLimit: 10})
		store(t, mux, s, 12, now)

		if n, _ := list(t, mux, "?limit=1000"); n != 10 {
			t.Fatalf("got %d events, want 10 (max_limit)", n)
		}
	})

	t.Run("default window hides old events", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{DefaultLimit: 100, DefaultWindow: time.Hour})
		store(t, mux, s, 3, now-24*3600) // yesterday
		store(t, mux, s, 2, now-60)      // a minute ago

		if n, _ := list(t, mux, ""); n != 2 {
			t.Fatalf("got %d events in the last hour, want 2", n)
		}
		// window=all opts out of the default window.
		if n, _ := list(t, mux, "?window=all"); n != 5 {
			t.Fatalf("got %d events for window=all, want 5", n)
		}
		// An explicit window overrides the default one.
		if n, _ := list(t, mux, "?window=7d"); n != 5 {
			t.Fatalf("got %d events for window=7d, want 5", n)
		}
	})

	t.Run("explicit from/to bounds", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{DefaultLimit: 100, DefaultWindow: time.Hour})
		store(t, mux, s, 4, 1700000000) // long before the default window

		from := strconv.FormatFloat(1700000000, 'f', 0, 64)
		to := strconv.FormatFloat(1700000002, 'f', 0, 64)
		if n, _ := list(t, mux, "?from="+from+"&to="+to); n != 3 {
			t.Fatalf("got %d events for [%s..%s], want 3", n, from, to)
		}
		if n, _ := list(t, mux, "?from=2023-01-01"); n != 4 {
			t.Fatalf("got %d events for an ISO from, want 4", n)
		}
	})

	t.Run("no default limit returns everything", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{MaxLimit: 10})
		store(t, mux, s, 12, now)

		if n, meta := list(t, mux, ""); n != 12 || meta["limit"] != float64(0) {
			t.Fatalf("got %d events, meta %v; want all 12", n, meta)
		}
	})

	t.Run("pinned old event survives a small cap", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{DefaultLimit: 3})
		store(t, mux, s, 5, now)
		if err := s.Store(context.Background(), event.Event{
			UUID: "pinned-old", Type: "sentry", Payload: json.RawMessage(`{}`),
			Timestamp: now - 30*24*3600, Project: "default", IsPinned: true,
		}); err != nil {
			t.Fatal(err)
		}

		r := httptest.NewRequest("GET", "/api/events", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var resp struct {
			Data []event.Event `json:"data"`
		}
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Data) != 3 || resp.Data[0].UUID != "pinned-old" {
			t.Fatalf("got %d events, first %q; want 3 with pinned-old first", len(resp.Data), resp.Data[0].UUID)
		}
	})

	t.Run("offset without limit", func(t *testing.T) {
		mux, s := setupAPILimits(t, serverhttp.ListLimits{})
		store(t, mux, s, 5, now)

		r := httptest.NewRequest("GET", "/api/events?offset=2", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s; want 200", w.Code, w.Body.String())
		}
		if n, _ := list(t, mux, "?offset=2"); n != 3 {
			t.Fatalf("got %d events, want 3", n)
		}
	})
}

func TestParseWindow(t *testing.T) {
	cases := map[string]time.Duration{
		"15m":  15 * time.Minute,
		"24h":  24 * time.Hour,
		"7d":   7 * 24 * time.Hour,
		"1.5d": 36 * time.Hour,
	}
	for in, want := range cases {
		got, err := serverhttp.ParseWindow(in)
		if err != nil || got != want {
			t.Errorf("ParseWindow(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := serverhttp.ParseWindow("yesterday"); err == nil {
		t.Error("ParseWindow(\"yesterday\") should fail")
	}
}

func TestAPI_Events_Since(t *testing.T) {
	mux, store := setupAPI(t)
	get := func(path string, code int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != code {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return body
	}
	add := func(uuid string) {
		t.Helper()
		if err := store.Store(context.Background(), event.Event{UUID: uuid, Type: "ray", Payload: []byte(`{}`), Timestamp: 1700000000, Project: "default"}); err != nil {
			t.Fatal(err)
		}
	}
	add("before")
	cursor := get("/api/events/cursor", 200)["cursor"].(string)
	add("after")
	body := get("/api/events?since="+cursor, 200)
	if data := body["data"].([]any); len(data) != 1 || data[0].(map[string]any)["uuid"] != "after" {
		t.Errorf("since: %v", data)
	}
	next := body["meta"].(map[string]any)["cursor"].(string)
	if data := get("/api/events?since="+next, 200)["data"].([]any); len(data) != 0 {
		t.Errorf("since the cursor of the answer: %v", data)
	}
	for _, bad := range []string{"", "yesterday", "2999-01-01T00:00:00Z", next + ".1", next + "&since=" + next} {
		get("/api/events?since="+bad, 400)
	}
}
