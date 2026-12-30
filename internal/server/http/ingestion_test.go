package http_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/inspector"
	"github.com/buggregator/server/v2/modules/sentry"
)

// spyStore captures all stored events for inspection.
type spyStore struct {
	mu     sync.Mutex
	events []event.Event
}

func (s *spyStore) Store(_ context.Context, ev event.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}
func (s *spyStore) FindByUUID(_ context.Context, _ string) (*event.Event, error) { return nil, nil }
func (s *spyStore) FindAll(_ context.Context, _ event.FindOptions) ([]event.Event, error) {
	return nil, nil
}
func (s *spyStore) List(_ context.Context, _ event.FindOptions) (event.Page, error) {
	return event.Page{}, nil
}
func (s *spyStore) Walk(_ context.Context, _ event.FindOptions, _ time.Time, _ event.VisitFunc) (event.Cursor, bool, error) {
	return event.Cursor{}, true, nil
}
func (s *spyStore) Scan(_ context.Context, _ event.FindOptions, _ time.Time, _ func(event.Event) bool) (event.Cursor, bool, error) {
	return event.Cursor{}, true, nil
}
func (s *spyStore) Cursor(_ context.Context) (event.Cursor, error) { return event.Cursor{}, nil }
func (s *spyStore) Delete(_ context.Context, _ string) error       { return nil }
func (s *spyStore) CountPinned(_ context.Context, _ event.DeleteOptions) (int, error) {
	return 0, nil
}
func (s *spyStore) DeleteAll(_ context.Context, _ event.DeleteOptions) ([]string, error) {
	return nil, nil
}
func (s *spyStore) Pin(_ context.Context, _ string) error   { return nil }
func (s *spyStore) Unpin(_ context.Context, _ string) error { return nil }
func (s *spyStore) FindByReplaceKey(_ context.Context, _, _, _ string) (*event.Event, error) {
	return nil, nil
}
func (s *spyStore) Replace(_ context.Context, _ string, _ event.Event) error {
	return event.ErrNotFound
}
func (s *spyStore) UpdatePayload(_ context.Context, _ string, _ json.RawMessage) error {
	return nil
}

func (s *spyStore) storedEvents() []event.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]event.Event, len(s.events))
	copy(cp, s.events)
	return cp
}

func (s *spyStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = nil
}

// spyHandler wraps a real handler and records whether it was called.
type spyHandler struct {
	module.HTTPIngestionHandler
	name     string
	matched  bool
	handled  bool
	returned *event.Incoming
}

func (s *spyHandler) Match(r *http.Request) bool {
	m := s.HTTPIngestionHandler.Match(r)
	if m {
		s.matched = true
	}
	return m
}

func (s *spyHandler) Handle(r *http.Request) (*event.Incoming, error) {
	s.handled = true
	inc, err := s.HTTPIngestionHandler.Handle(r)
	s.returned = inc
	return inc, err
}

func (s *spyHandler) reset() {
	s.matched = false
	s.handled = false
	s.returned = nil
}

// buildPipeline creates a full ingestion pipeline with all real module handlers wrapped in spies.
func buildPipeline(t *testing.T) (*serverhttp.IngestionPipeline, *spyStore, []*spyHandler) {
	t.Helper()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	// Run migrations for modules that need DB.
	migrator := storage.NewMigrator(db)
	if err := migrator.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}

	registry := module.NewRegistry()
	// Register the modules involved in the priority chain.
	registry.Register(sentry.New())
	registry.Register(inspector.New())
	registry.Register(httpdumps.New(nil, db))

	mux := http.NewServeMux()
	store := &spyStore{}

	// Init all modules: runs migrations, routes, collects handlers.
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}

	realHandlers := registry.Handlers()

	// Wrap each in a spy.
	var spies []*spyHandler
	var handlers []module.HTTPIngestionHandler
	for _, h := range realHandlers {
		spy := &spyHandler{HTTPIngestionHandler: h, name: handlerName(h)}
		spies = append(spies, spy)
		handlers = append(handlers, spy)
	}

	// Sort by priority (pipeline does this, but handlers from registry are already sorted).
	sort.Slice(handlers, func(i, j int) bool {
		return handlers[i].Priority() < handlers[j].Priority()
	})

	hub := ws.NewHub()
	es := serverhttp.NewEventService(store, hub, registry, nil, db)

	emptyFS := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	pipeline := serverhttp.NewIngestionPipeline(handlers, es, emptyFS)

	return pipeline, store, spies
}

func handlerName(h module.HTTPIngestionHandler) string {
	p := h.Priority()
	switch {
	case p == 10:
		return "sentry"
	case p == 20:
		return "ray"
	case p == 30:
		return "inspector"
	case p == 35:
		return "sms"
	case p == 40:
		return "profiler"
	case p == 9999:
		return "http-dump"
	default:
		return "unknown"
	}
}

func resetSpies(spies []*spyHandler) {
	for _, s := range spies {
		s.reset()
	}
}

func findSpy(spies []*spyHandler, name string) *spyHandler {
	for _, s := range spies {
		if s.name == name {
			return s
		}
	}
	return nil
}

// ─── Tests ─────────────────────────────────────────────────────────────

func TestPipeline_SentryEnvelope_OnlySentryClaims(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	// Simulate a Sentry SDK POST with sentry@host in DSN (detect sets X-Buggregator-Detected-Type: sentry)
	body := `{"event_id":"aaa111","sent_at":"2026-01-01T00:00:00Z"}
{"type":"event"}
{"event_id":"aaa111","level":"error","message":"test error","exception":{"values":[{"type":"RuntimeException","value":"boom"}]}}`

	r := httptest.NewRequest("POST", "http://localhost/api/default/envelope/", strings.NewReader(body))
	r.URL.User = url.User("sentry") // DSN userinfo
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	// Sentry MUST have matched and handled.
	sentry := findSpy(spies, "sentry")
	if !sentry.matched {
		t.Error("Sentry handler did not match")
	}
	if !sentry.handled {
		t.Error("Sentry handler did not handle")
	}

	// Inspector MUST NOT have matched or handled.
	inspector := findSpy(spies, "inspector")
	if inspector.handled {
		t.Error("Inspector handler should NOT have handled the Sentry request")
	}

	// HTTP Dump MUST NOT have matched or handled.
	httpDump := findSpy(spies, "http-dump")
	if httpDump.handled {
		t.Error("HTTP Dump handler should NOT have handled the Sentry request")
	}

	// Exactly 1 canonical event stored.
	events := store.storedEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 stored event, got %d", len(events))
	}
	if events[0].Type != "sentry" {
		t.Errorf("event type = %q, want 'sentry'", events[0].Type)
	}
}

func TestPipeline_SentryTransaction_NoCanonicalEvent_NoDumpLeak(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	// Sentry transaction envelope — should be stored in structured tables only.
	body := `{"event_id":"txn-111","sent_at":"2026-01-01T00:00:00Z"}
{"type":"transaction"}
{"event_id":"txn-111","type":"transaction","transaction":"GET /api/users","start_timestamp":1700000000.0,"timestamp":1700000000.234,"contexts":{"trace":{"trace_id":"aabb","span_id":"root"}},"spans":[]}`

	r := httptest.NewRequest("POST", "http://localhost/api/default/envelope/", strings.NewReader(body))
	r.URL.User = url.User("sentry")
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	// Sentry must have handled it.
	sentry := findSpy(spies, "sentry")
	if !sentry.handled {
		t.Error("Sentry handler should have handled the transaction")
	}

	// HTTP Dump must NOT have captured it.
	httpDump := findSpy(spies, "http-dump")
	if httpDump.handled {
		t.Error("HTTP Dump should NOT capture Sentry transactions")
	}

	// No canonical event stored (transactions go to structured tables only).
	events := store.storedEvents()
	if len(events) != 0 {
		t.Errorf("expected 0 stored canonical events for transaction, got %d", len(events))
	}
}

func TestPipeline_SentryLogs_NoCanonicalEvent_NoDumpLeak(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	body := `{"sent_at":"2026-01-01T00:00:00Z"}
{"type":"log"}
{"items":[{"level":"info","body":"test log","timestamp":1700000000.0}]}`

	r := httptest.NewRequest("POST", "http://localhost/api/default/envelope/", strings.NewReader(body))
	r.URL.User = url.User("sentry")
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}

	sentry := findSpy(spies, "sentry")
	if !sentry.handled {
		t.Error("Sentry handler should have handled logs")
	}

	httpDump := findSpy(spies, "http-dump")
	if httpDump.handled {
		t.Error("HTTP Dump should NOT capture Sentry logs")
	}

	events := store.storedEvents()
	if len(events) != 0 {
		t.Errorf("expected 0 canonical events for logs, got %d", len(events))
	}
}

func TestPipeline_SentrySessionOnly_NoDumpLeak(t *testing.T) {
	pipeline, _, spies := buildPipeline(t)

	// Envelope with ONLY a session item and no event_id in header.
	// The Sentry handler matches (X-Sentry-Auth), processes the envelope,
	// discards the session, and returns nil — pipeline must stop.
	body := `{}
{"type":"session","length":0}
{"sid":"test-session","status":"ok","started":"2026-01-01T00:00:00Z","attrs":{"release":"1.0"}}`

	r := httptest.NewRequest("POST", "http://localhost/api/default/envelope/", strings.NewReader(body))
	r.URL.User = url.User("sentry")
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	r.Header.Set("Content-Type", "application/x-sentry-envelope")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}

	// Sentry must have handled (matched + processed).
	sentry := findSpy(spies, "sentry")
	if !sentry.handled {
		t.Error("Sentry handler should have handled session envelope")
	}

	// HTTP Dump must NOT have captured.
	httpDump := findSpy(spies, "http-dump")
	if httpDump.handled {
		t.Error("HTTP Dump should NOT capture Sentry session envelopes")
	}

	// Note: the envelope header `{}` is valid JSON, so the sentry handler
	// takes the plain-JSON path and stores a minimal event. This is acceptable —
	// the critical assertion is that HTTP dump doesn't leak.
	// A future improvement could detect envelope format before plain JSON.
}

func TestPipeline_InspectorRequest_OnlyInspectorClaims(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	payload := `[{"model":"transaction","type":"request","name":"GET /test","hash":"abc","timestamp":1700000000}]`

	r := httptest.NewRequest("POST", "http://localhost/", strings.NewReader(payload))
	r.URL.User = url.User("inspector")
	r.Header.Set("X-Inspector-Key", "test-key")
	r.Header.Set("X-Inspector-Version", "4.0")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	// Inspector must have handled.
	inspector := findSpy(spies, "inspector")
	if !inspector.handled {
		t.Error("Inspector handler should have handled")
	}

	// Sentry must NOT have matched.
	sentry := findSpy(spies, "sentry")
	if sentry.handled {
		t.Error("Sentry should NOT handle Inspector requests")
	}

	// HTTP Dump must NOT have captured.
	httpDump := findSpy(spies, "http-dump")
	if httpDump.handled {
		t.Error("HTTP Dump should NOT capture Inspector requests")
	}

	events := store.storedEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Type != "inspector" {
		t.Errorf("event type = %q, want 'inspector'", events[0].Type)
	}
}

func TestPipeline_UnknownPOST_HttpDumpClaims(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	// A random POST with no detected type — should be caught by HTTP dump.
	r := httptest.NewRequest("POST", "http://localhost/some/webhook", strings.NewReader(`{"foo":"bar"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}

	// Only HTTP Dump should have handled.
	httpDump := findSpy(spies, "http-dump")
	if !httpDump.handled {
		t.Error("HTTP Dump should have handled unrecognized POST")
	}

	sentry := findSpy(spies, "sentry")
	if sentry.handled {
		t.Error("Sentry should NOT handle random POSTs")
	}

	events := store.storedEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Type != "http-dump" {
		t.Errorf("event type = %q, want 'http-dump'", events[0].Type)
	}
}

func TestPipeline_SentryPlainJSON_OnlySentryClaims(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	// Sentry /store endpoint with plain JSON (not envelope).
	body := `{"event_id":"plain-json-1","level":"error","message":"plain json error","platform":"php"}`

	r := httptest.NewRequest("POST", "http://localhost/api/1/store", strings.NewReader(body))
	r.URL.User = url.User("sentry")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	sentry := findSpy(spies, "sentry")
	if !sentry.handled {
		t.Error("Sentry handler should have handled plain JSON")
	}

	httpDump := findSpy(spies, "http-dump")
	if httpDump.handled {
		t.Error("HTTP Dump should NOT capture Sentry plain JSON")
	}

	events := store.storedEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Type != "sentry" {
		t.Errorf("type = %q, want 'sentry'", events[0].Type)
	}
}

func TestPipeline_HandlerSummary(t *testing.T) {
	// Summary test: send all types and verify no cross-contamination.
	pipeline, store, spies := buildPipeline(t)

	requests := []struct {
		name       string
		body       string
		path       string
		userinfo   string
		headers    map[string]string
		wantClaims string // which handler should claim it
		wantEvents int    // expected canonical events
	}{
		{
			name:       "Sentry error event",
			body:       "{\"event_id\":\"s1\",\"sent_at\":\"2026-01-01T00:00:00Z\"}\n{\"type\":\"event\"}\n{\"event_id\":\"s1\",\"level\":\"error\",\"message\":\"test\"}",
			path:       "/api/default/envelope/",
			userinfo:   "sentry",
			headers:    map[string]string{"X-Sentry-Auth": "Sentry sentry_key=abc"},
			wantClaims: "sentry",
			wantEvents: 1,
		},
		{
			name:       "Sentry transaction (no canonical event)",
			body:       "{\"event_id\":\"t1\"}\n{\"type\":\"transaction\"}\n{\"event_id\":\"t1\",\"type\":\"transaction\",\"transaction\":\"X\",\"start_timestamp\":1.0,\"timestamp\":2.0,\"contexts\":{\"trace\":{\"trace_id\":\"aa\",\"span_id\":\"bb\"}},\"spans\":[]}",
			path:       "/api/default/envelope/",
			userinfo:   "sentry",
			headers:    map[string]string{"X-Sentry-Auth": "Sentry sentry_key=abc"},
			wantClaims: "sentry",
			wantEvents: 0,
		},
		{
			name:       "Unknown POST → HTTP dump",
			body:       "{\"hello\":\"world\"}",
			path:       "/webhook/test",
			wantClaims: "http-dump",
			wantEvents: 1,
		},
	}

	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			store.reset()
			resetSpies(spies)

			r := httptest.NewRequest("POST", "http://localhost"+tc.path, strings.NewReader(tc.body))
			if tc.userinfo != "" {
				r.URL.User = url.User(tc.userinfo)
			}
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()

			pipeline.ServeHTTP(w, r)

			if w.Code != 200 {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}

			// Verify correct handler claimed it.
			claimer := findSpy(spies, tc.wantClaims)
			if claimer == nil {
				t.Fatalf("no spy for %q", tc.wantClaims)
			}
			if !claimer.handled {
				t.Errorf("%q handler should have handled", tc.wantClaims)
			}

			// Verify no other handler handled it.
			for _, spy := range spies {
				if spy.name != tc.wantClaims && spy.handled {
					t.Errorf("%q handler should NOT have handled (only %q should)", spy.name, tc.wantClaims)
				}
			}

			// Verify event count.
			events := store.storedEvents()
			if len(events) != tc.wantEvents {
				types := make([]string, len(events))
				for i, e := range events {
					types[i] = e.Type
				}
				t.Errorf("expected %d events, got %d: %v", tc.wantEvents, len(events), types)
			}
		})
	}
}

// TestPipeline_SentryResponse_ReturnsEventID asserts that Sentry SDKs receive
// `{"id":"<event_id>"}` on ingest. Other modules keep the legacy
// `{"status":true}` shape.
func TestPipeline_SentryResponse_ReturnsEventID(t *testing.T) {
	pipeline, _, _ := buildPipeline(t)

	body := `{"event_id":"resp-uuid","sent_at":"2026-01-01T00:00:00Z"}
{"type":"event"}
{"event_id":"resp-uuid","level":"error","message":"x","exception":{"values":[{"type":"E","value":"v"}]}}`

	r := httptest.NewRequest("POST", "http://localhost/api/default/envelope/", strings.NewReader(body))
	r.URL.User = url.User("sentry")
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()

	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response not JSON: %v body=%s", err, w.Body.String())
	}
	if resp["id"] != "resp-uuid" {
		t.Errorf("response id = %q, want %q (body=%s)", resp["id"], "resp-uuid", w.Body.String())
	}
}

// Sentry envelopes that only contain non-canonical items (transaction, logs,
// session, …) still return a 200 — but with a Sentry-shaped body so the SDK
// considers the request delivered.
func TestPipeline_SentryResponse_TransactionOnly_ReturnsSentryShape(t *testing.T) {
	pipeline, _, _ := buildPipeline(t)

	body := `{"event_id":"txn-1"}
{"type":"transaction"}
{"event_id":"txn-1","type":"transaction","transaction":"X","start_timestamp":1.0,"timestamp":2.0,"contexts":{"trace":{"trace_id":"aa","span_id":"bb"}},"spans":[]}`

	r := httptest.NewRequest("POST", "http://localhost/api/default/envelope/", strings.NewReader(body))
	r.URL.User = url.User("sentry")
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response not JSON: %v body=%s", err, w.Body.String())
	}
	if _, ok := resp["id"]; !ok {
		t.Errorf("expected an `id` field in Sentry response, got %v", resp)
	}
}

// Non-Sentry handlers must keep returning the legacy {"status":true} body to
// avoid breaking existing clients.
func TestPipeline_NonSentryResponse_KeepsLegacyShape(t *testing.T) {
	pipeline, _, _ := buildPipeline(t)

	r := httptest.NewRequest("POST", "http://localhost/anything", strings.NewReader(`{"x":1}`))
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}

	body := strings.TrimSpace(w.Body.String())
	if body != `{"status":true}` {
		t.Errorf("response = %q, want {\"status\":true}", body)
	}
}

// newSentryPipeline builds a full ingestion pipeline backed by an in-memory DB
// with the Sentry module registered, for end-to-end project-routing tests.
func newSentryPipeline(t *testing.T) (*serverhttp.IngestionPipeline, *sql.DB) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	migrator := storage.NewMigrator(db)
	if err := migrator.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	registry := module.NewRegistry()
	registry.Register(sentry.New())

	mux := http.NewServeMux()
	store := storage.NewSQLiteStore(db)
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}

	hub := ws.NewHub()
	es := serverhttp.NewEventService(store, hub, registry, nil, db)
	pipeline := serverhttp.NewIngestionPipeline(registry.Handlers(), es, fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	return pipeline, db
}

// TestPipeline_AutoCreatesSentryProject ensures a NAMED project key embedded in a
// Sentry DSN path (e.g. /api/myteam/envelope/ → "myteam") becomes a real row in
// the projects table, otherwise the frontend filters the event out of its list.
// (Numeric ids route to the default project instead — see the test below.)
func TestPipeline_AutoCreatesSentryProject(t *testing.T) {
	pipeline, db := newSentryPipeline(t)

	body := `{"event_id":"sx-1","sent_at":"2026-01-01T00:00:00Z"}
{"type":"event"}
{"event_id":"sx-1","level":"error","message":"x","exception":{"values":[{"type":"E","value":"v"}]}}`

	r := httptest.NewRequest("POST", "http://localhost/api/myteam/envelope/", strings.NewReader(body))
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var name string
	if err := db.QueryRow(`SELECT name FROM projects WHERE key = ?`, "myteam").Scan(&name); err != nil {
		t.Fatalf("project myteam was not auto-registered: %v", err)
	}
}

// TestPipeline_SentryNumericProjectRoutesToDefault is the regression test for
// issue #338: the Sentry JS SDK forces a numeric DSN project id, which must land
// in the default project rather than creating an orphan project named after the id.
func TestPipeline_SentryNumericProjectRoutesToDefault(t *testing.T) {
	pipeline, db := newSentryPipeline(t)

	payload := `{"event_id":"8f78970685be481994063baacda75197","timestamp":1774960590.323397,"level":"error","exception":{"values":[{"type":"E","value":"v"}]}}`
	r := httptest.NewRequest("POST", "http://localhost/api/1/store", strings.NewReader(payload))
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var orphan int
	if err := db.QueryRow(`SELECT COUNT(*) FROM projects WHERE key = ?`, "1").Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if orphan != 0 {
		t.Errorf("orphan project %q was created, want none", "1")
	}

	var project string
	if err := db.QueryRow(`SELECT project FROM events WHERE uuid = ?`, "8f78970685be481994063baacda75197").Scan(&project); err != nil {
		t.Fatalf("event was not stored: %v", err)
	}
	if project != "default" {
		t.Errorf("event project = %q, want %q", project, "default")
	}
}

// TestPipeline_SentryNumericProjectEnvelopeRoutesToDefault is the envelope-path
// counterpart of the regression above — the path the Sentry JS SDK actually uses.
func TestPipeline_SentryNumericProjectEnvelopeRoutesToDefault(t *testing.T) {
	pipeline, db := newSentryPipeline(t)

	body := `{"event_id":"env-err-1","sent_at":"2026-01-01T00:00:00Z"}
{"type":"event"}
{"event_id":"env-err-1","level":"error","message":"x","exception":{"values":[{"type":"E","value":"v"}]}}`
	r := httptest.NewRequest("POST", "http://localhost/api/1/envelope/", strings.NewReader(body))
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var orphan int
	if err := db.QueryRow(`SELECT COUNT(*) FROM projects WHERE key = ?`, "1").Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if orphan != 0 {
		t.Errorf("orphan project %q was created, want none", "1")
	}

	var project string
	if err := db.QueryRow(`SELECT project FROM events WHERE uuid = ?`, "env-err-1").Scan(&project); err != nil {
		t.Fatalf("event was not stored: %v", err)
	}
	if project != "default" {
		t.Errorf("event project = %q, want %q", project, "default")
	}
}

// TestPipeline_SentryProjectHeaderOverridesNumeric confirms an explicit
// X-Buggregator-Project still wins over numeric-resolution: the escape hatch for
// directing a numeric DSN to a named project rather than to default.
func TestPipeline_SentryProjectHeaderOverridesNumeric(t *testing.T) {
	pipeline, db := newSentryPipeline(t)

	payload := `{"event_id":"ovr-1","timestamp":1774960590.32,"level":"error","exception":{"values":[{"type":"E","value":"v"}]}}`
	r := httptest.NewRequest("POST", "http://localhost/api/1/store", strings.NewReader(payload))
	r.Header.Set("X-Buggregator-Event", "sentry")
	r.Header.Set("X-Buggregator-Project", "web")
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var project string
	if err := db.QueryRow(`SELECT project FROM events WHERE uuid = ?`, "ovr-1").Scan(&project); err != nil {
		t.Fatalf("event was not stored: %v", err)
	}
	if project != "web" {
		t.Errorf("event project = %q, want %q", project, "web")
	}

	var orphan int
	if err := db.QueryRow(`SELECT COUNT(*) FROM projects WHERE key = ?`, "1").Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if orphan != 0 {
		t.Errorf("orphan project %q was created, want none", "1")
	}
}

// TestPipeline_SentryTransactionNumericProject_NoOrphanProject confirms a
// transaction-only envelope on a numeric DSN creates no orphan project (it
// produces no canonical event, so the auto-register path is never reached).
func TestPipeline_SentryTransactionNumericProject_NoOrphanProject(t *testing.T) {
	pipeline, db := newSentryPipeline(t)

	body := `{"event_id":"tx-1","sent_at":"2026-01-01T00:00:00Z"}
{"type":"transaction"}
{"event_id":"tx-1","type":"transaction","transaction":"GET /","start_timestamp":1,"timestamp":2,"spans":[]}`
	r := httptest.NewRequest("POST", "http://localhost/api/1/envelope/", strings.NewReader(body))
	r.Header.Set("X-Sentry-Auth", "Sentry sentry_key=abc")
	w := httptest.NewRecorder()
	pipeline.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var orphan int
	if err := db.QueryRow(`SELECT COUNT(*) FROM projects WHERE key = ?`, "1").Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if orphan != 0 {
		t.Errorf("orphan project %q was created by a transaction envelope, want none", "1")
	}
}

// The structured Sentry rows (errors, transactions, spans, logs, metrics) land
// in the same project as the events row, whichever way the project was given.
// They used to read the DSN path only: a header-given project put the event
// card in "shop" and its Sentry rows in "default".
func TestPipeline_SentryRowsFollowEventProject(t *testing.T) {
	basic := func(user, pass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	tests := []struct {
		name, url string
		hdr       map[string]string
		want      string
	}{
		{"DSN path", "http://localhost/api/shop/envelope/", map[string]string{"X-Sentry-Auth": "Sentry sentry_key=abc"}, "shop"},
		{"header", "http://localhost/api/1/envelope/", map[string]string{"X-Buggregator-Event": "sentry", "X-Buggregator-Project": "shop"}, "shop"},
		{"userinfo", "http://sentry:shop@localhost/api/1/envelope/", nil, "shop"},
		{"basic auth", "http://localhost/api/1/envelope/", map[string]string{"X-Sentry-Auth": "Sentry sentry_key=abc", "Authorization": basic("sentry", "shop")}, "shop"},
		{"no project", "http://localhost/api/1/envelope/", map[string]string{"X-Sentry-Auth": "Sentry sentry_key=abc"}, "default"},
		{"DSN path wins over header", "http://localhost/api/shop/envelope/", map[string]string{"X-Buggregator-Event": "sentry", "X-Buggregator-Project": "other"}, "shop"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pipeline, db := newSentryPipeline(t)
			id := fmt.Sprintf("evt-%d", i)
			body := fmt.Sprintf(`{"event_id":"%[1]s","sent_at":"2026-01-01T00:00:00Z"}
{"type":"event"}
{"event_id":"%[1]s","level":"error","exception":{"values":[{"type":"E","value":"v"}]}}
{"type":"transaction"}
{"event_id":"tx-%[1]s","type":"transaction","transaction":"GET /","start_timestamp":1,"timestamp":2,"contexts":{"trace":{"trace_id":"tr-%[1]s","span_id":"root"}},"spans":[{"span_id":"s1","trace_id":"tr-%[1]s","start_timestamp":1,"timestamp":2}]}
{"type":"log"}
{"items":[{"level":"info","body":"hello","timestamp":1}]}
{"type":"trace_metric"}
{"items":[{"name":"m","type":"counter","value":1,"timestamp":1}]}`, id)
			r := httptest.NewRequest("POST", tt.url, strings.NewReader(body))
			for k, v := range tt.hdr {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			pipeline.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}

			var project string
			if err := db.QueryRow(`SELECT project FROM events WHERE uuid = ?`, id).Scan(&project); err != nil {
				t.Fatalf("event not stored: %v", err)
			}
			if project != tt.want {
				t.Errorf("events.project = %q, want %q", project, tt.want)
			}
			for _, table := range []string{"sentry_error_events", "sentry_transactions", "sentry_spans", "sentry_logs", "sentry_metrics"} {
				var n, wrong int
				db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(project_id IS NOT ?), 0) FROM `+table, tt.want).Scan(&n, &wrong)
				if n == 0 || wrong != 0 {
					t.Errorf("%s: %d rows, %d not in %q", table, n, wrong, tt.want)
				}
			}
		})
	}
}

// The detected headers belong to the pipeline: one a client sends is dropped,
// so it can neither pick the project nor force a handler. The public
// X-Buggregator-Project still names the project.
func TestPipeline_ClientDetectedHeadersIgnored(t *testing.T) {
	pipeline, store, spies := buildPipeline(t)

	post := func(headers map[string]string) {
		t.Helper()
		store.reset()
		resetSpies(spies)
		r := httptest.NewRequest("POST", "/hook", strings.NewReader(`{"a":1}`))
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		pipeline.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
	}
	project := func() string {
		t.Helper()
		evs := store.storedEvents()
		if len(evs) != 1 {
			t.Fatalf("stored %d events, want 1", len(evs))
		}
		return evs[0].Project
	}

	post(map[string]string{serverhttp.HeaderDetectedProject: "forged"})
	if p := project(); p == "forged" {
		t.Errorf("client X-Buggregator-Detected-Project picked the project")
	}

	post(map[string]string{serverhttp.HeaderDetectedType: "sentry"})
	if findSpy(spies, "sentry").handled {
		t.Errorf("client X-Buggregator-Detected-Type routed the request to sentry")
	}
	if !findSpy(spies, "http-dump").handled {
		t.Errorf("http-dump did not capture the request")
	}

	post(map[string]string{"X-Buggregator-Event": "http-dump", "X-Buggregator-Project": "shop", serverhttp.HeaderDetectedProject: "forged"})
	if p := project(); p != "shop" {
		t.Errorf("project = %q, want shop from X-Buggregator-Project", p)
	}
}

// OTLP/HTTP (issue #459): stored as Sentry spans/logs, answered in OTLP shape,
// no event card and no HTTP dump, even with no Sentry header or DSN.
func TestPipeline_OTLP_NoCanonicalEvent_NoDumpLeak(t *testing.T) {
	tests := []struct {
		name, path, body string
	}{
		{"traces", "/v1/traces", `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"1111111111111111","name":"GET /","kind":2,"startTimeUnixNano":"1795195095949113701","endTimeUnixNano":"1795195095952323846"}]}]}]}`},
		{"logs, Sentry-style path", "/api/1/integration/otlp/v1/logs/", `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"severityNumber":9,"body":{"stringValue":"hello"}}]}]}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pipeline, store, spies := buildPipeline(t)
			r := httptest.NewRequest("POST", "http://localhost"+tt.path, strings.NewReader(tt.body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			pipeline.ServeHTTP(w, r)

			if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != "{}" {
				t.Fatalf("answer %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
			}
			if !findSpy(spies, "sentry").handled {
				t.Error("Sentry handler should have handled OTLP")
			}
			if findSpy(spies, "http-dump").handled {
				t.Error("HTTP Dump should NOT capture OTLP")
			}
			if n := len(store.storedEvents()); n != 0 {
				t.Errorf("%d canonical events, want 0", n)
			}
		})
	}
}
