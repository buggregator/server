package http_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/sentry"
	"github.com/buggregator/server/v2/modules/sms"
)

type testingAPI struct {
	t   *testing.T
	mux *http.ServeMux
	es  *serverhttp.EventService
}

func newTestingAPI(t *testing.T, mods ...module.Module) *testingAPI {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	registry := module.NewRegistry()
	for _, m := range mods {
		registry.Register(m)
	}
	store.SetFacetFunc(registry.Previews().Facets)
	es := serverhttp.NewEventService(store, ws.NewHub(), registry, nil, db)
	registry.WireEventService(es)
	mux := http.NewServeMux()
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	open := func(h http.Handler) http.Handler { return h }
	registry.RegisterProtectedRoutes(mux, open)
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, nil, serverhttp.AuthSettings{}, open, serverhttp.ListLimits{}, nil, nil, serverhttp.MCPSettings{})
	return &testingAPI{t: t, mux: mux, es: es}
}

func newFullTestingAPI(t *testing.T) *testingAPI {
	return newTestingAPI(t, sentry.New(), monolog.New(":0"), sms.New(), httpdumps.New(nil, nil))
}

func (a *testingAPI) send(eventType, project, payload string) {
	a.t.Helper()
	inc := &event.Incoming{Type: eventType, Project: project, Payload: json.RawMessage(payload)}
	if err := a.es.HandleIncoming(context.Background(), inc); err != nil {
		a.t.Error(err)
	}
}

func (a *testingAPI) get(path string, query ...string) (int, map[string]any) {
	a.t.Helper()
	q := url.Values{}
	for i := 0; i < len(query); i += 2 {
		q.Add(query[i], query[i+1])
	}
	w := httptest.NewRecorder()
	a.mux.ServeHTTP(w, httptest.NewRequest("GET", path+"?"+q.Encode(), nil))
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		a.t.Fatalf("%s: %v: %s", path, err, w.Body)
	}
	return w.Code, body
}

func (a *testingAPI) cursor() string {
	a.t.Helper()
	_, body := a.get("/api/events/cursor")
	return body["cursor"].(string)
}

func text(body map[string]any) string {
	b, _ := json.Marshal(body)
	return string(b)
}

func TestEventsWait_StoredAndNew(t *testing.T) {
	const wantJSON = `{"message":"order.paid #2","level_name":"ERROR","channel":"app"}`
	noise := []string{
		`{"message":"order.paid #1","level_name":"INFO","channel":"app"}`,
		`{"message":"other","level_name":"ERROR","channel":"app"}`,
	}
	query := []string{"type", "monolog", "project", "shop", "q", "ORDER.paid", "level", "error", "timeout", "5s"}

	t.Run("stored", func(t *testing.T) {
		a := newFullTestingAPI(t)
		cursor := a.cursor()
		for _, n := range noise {
			a.send("monolog", "shop", n)
		}
		a.send("monolog", "other", wantJSON)
		a.send("monolog", "shop", wantJSON)
		code, body := a.get("/api/events/wait", append(query, "since", cursor)...)
		if code != 200 || !strings.Contains(text(body), "order.paid #2") || body["project"] != "shop" {
			t.Fatalf("%d %v", code, body)
		}
	})
	t.Run("new", func(t *testing.T) {
		a := newFullTestingAPI(t)
		a.send("monolog", "shop", wantJSON) // before the cursor: must not count
		cursor := a.cursor()
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(50 * time.Millisecond)
			for _, n := range noise {
				a.send("monolog", "shop", n)
			}
			a.send("monolog", "other", wantJSON)
			a.send("monolog", "shop", strings.Replace(wantJSON, "#2", "#3", 1))
		}()
		code, body := a.get("/api/events/wait", append(query, "since", cursor)...)
		<-done
		if code != 200 || !strings.Contains(text(body), "order.paid #3") {
			t.Fatalf("%d %v", code, body)
		}
	})
}

func TestEventsWait_TypesAndPeriod(t *testing.T) {
	a := newFullTestingAPI(t)
	a.send("sms", "p", `{"message":"a"}`)
	a.send("monolog", "p", `{"message":"b"}`)
	a.send("sentry", "p", `{"message":"c"}`)
	wait := func(order string, query ...string) (int, string) {
		code, body := a.get("/api/events/wait", append(query, "timeout", "50ms", "order", order)...)
		return code, text(body)
	}
	for _, order := range []string{"newest", "oldest"} {
		code, got := wait(order, "type", "sms", "type", "monolog", "count", "2")
		if code != 200 || !strings.Contains(got, `"a"`) || !strings.Contains(got, `"b"`) || strings.Contains(got, `"c"`) {
			t.Errorf("%s, any of two types: %d %s", order, code, got)
		}
		if code, got := wait(order, "type", "sms", "type", "*", "count", "3"); code != 200 {
			t.Errorf("%s, * among the types is any: %d %s", order, code, got)
		}
		if code, got := wait(order, "type", "*", "from", "1000", "count", "3"); code != 200 {
			t.Errorf("%s, from: %d %s", order, code, got)
		}
		if code, got := wait(order, "type", "*", "to", "2001-09-09T01:46:40Z"); code != 408 {
			t.Errorf("%s, to: %d %s", order, code, got)
		}
	}
}

type baseStore = event.Store // embedded under a name that is not its Store method

// storeDuringRead stores an event right after the wait has read the store and
// before it starts to listen for new ones.
type storeDuringRead struct {
	baseStore
	once  sync.Once
	store func()
}

func (s *storeDuringRead) Scan(ctx context.Context, opts event.FindOptions, stopAt time.Time, visit func(event.Event) bool) (event.Cursor, bool, error) {
	now, end, err := s.baseStore.Scan(ctx, opts, stopAt, visit)
	s.once.Do(s.store)
	return now, end, err
}

func TestEventsWait_EventStoredDuringRead(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	registry := module.NewRegistry()
	store := &storeDuringRead{baseStore: storage.NewSQLiteStore(db)}
	es := serverhttp.NewEventService(store, ws.NewHub(), registry, nil, db)
	if err := registry.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	if err := store.baseStore.(*storage.SQLiteStore).TrackChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.store = func() {
		if err := es.HandleIncoming(context.Background(), &event.Incoming{UUID: "e1", Type: "sms", Payload: []byte(`{}`)}); err != nil {
			t.Error(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	events, err := es.WaitEvents(ctx, event.FindOptions{Type: "sms"}, 1, nil)
	if err != nil || len(events) != 1 || events[0].UUID != "e1" {
		t.Fatalf("got %v, %v: the event was lost", events, err)
	}
}

// Parallel senders: every event counts once, whether the wait read it from
// the store, got it as a new one, or both.
func TestEventsWait_ParallelSenders(t *testing.T) {
	a := newFullTestingAPI(t)
	for round := range 30 {
		cursor := a.cursor()
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Go(func() { a.send("sms", "p", fmt.Sprintf(`{"message":"r%d-%d"}`, round, i)) })
		}
		code, body := a.get("/api/events/wait", "type", "*", "since", cursor, "count", "5", "timeout", "10s")
		wg.Wait()
		if code != 200 {
			t.Fatalf("round %d: %d %v", round, code, body)
		}
		seen := map[any]bool{}
		for _, ev := range body["data"].([]any) {
			seen[ev.(map[string]any)["uuid"]] = true
		}
		if len(seen) != 5 {
			t.Fatalf("round %d: %d different events, want 5", round, len(seen))
		}
	}
}

func TestEventsWait_CountIsOldestFirst(t *testing.T) {
	a := newFullTestingAPI(t)
	for i := range 3 {
		a.send("sms", "p", fmt.Sprintf(`{"message":"m%d"}`, i))
		time.Sleep(time.Millisecond)
	}
	_, body := a.get("/api/events/wait", "type", "sms", "count", "2")
	data := body["data"].([]any)
	if len(data) != 2 || !strings.Contains(fmt.Sprint(data[0]), "m1") || !strings.Contains(fmt.Sprint(data[1]), "m2") {
		t.Fatalf("got %v, want m1 then m2", data)
	}
}

// An event replaced while the wait is open counts as it is now.
func TestEventsWait_ChangedEvent(t *testing.T) {
	a := newFullTestingAPI(t)
	send := func(key, level string) {
		inc := &event.Incoming{Type: "monolog", Project: "p", ReplaceKey: key, Payload: json.RawMessage(`{"level_name":"` + level + `","message":"` + key + `"}`)}
		if err := a.es.HandleIncoming(context.Background(), inc); err != nil {
			t.Error(err)
		}
	}
	send("one", "ERROR")
	send("two", "INFO")
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(50 * time.Millisecond)
		send("one", "INFO") // matches no more
		time.Sleep(50 * time.Millisecond)
		send("two", "ERROR")
		time.Sleep(50 * time.Millisecond)
		send("three", "ERROR")
	}()
	code, body := a.get("/api/events/wait", "type", "monolog", "level", "error", "count", "2", "timeout", "5s")
	<-done
	if code != 200 || strings.Contains(text(body), `"one"`) || !strings.Contains(text(body), `"two"`) || !strings.Contains(text(body), `"three"`) {
		t.Fatalf("%d %v", code, body)
	}
}

func TestEventsOldestFirst(t *testing.T) {
	a := newFullTestingAPI(t)
	ids := func(body map[string]any) string {
		out := ""
		for _, ev := range body["data"].([]any) {
			out += ev.(map[string]any)["payload"].(map[string]any)["message"].(string)
		}
		return out
	}
	send := func(m string) { a.send("sms", "p", `{"message":"`+m+`"}`) }
	send("a")
	start := a.cursor()
	for _, m := range []string{"b", "c", "d"} {
		send(m)
		a.send("ray", "p", `{}`)
	}
	read := func(path, since string, query ...string) (string, string, any) {
		t.Helper()
		code, body := a.get(path, append(query, "type", "sms", "order", "oldest", "since", since)...)
		meta, _ := body["meta"].(map[string]any)
		if code != 200 || meta == nil {
			t.Fatalf("%s: %d %v", path, code, body)
		}
		return ids(body), meta["cursor"].(string), meta["has_more"]
	}
	for path, limit := range map[string]string{"/api/events": "limit", "/api/events/wait": "count"} {
		got, next, more := read(path, start, limit, "2")
		if got != "bc" || more != true {
			t.Errorf("%s: %q, has_more %v", path, got, more)
		}
		if got, _, more = read(path, next, limit, "1"); got != "d" || more != false {
			t.Errorf("%s, the rest: %q, has_more %v", path, got, more)
		}
	}
	_, body := a.get("/api/events", "limit", "1")
	if body["meta"].(map[string]any)["has_more"] != true {
		t.Errorf("newest first: %v", body["meta"])
	}

	// The wait gets what comes meanwhile; on timeout the answer has what came.
	_, end, _ := read("/api/events", start)
	go func() {
		time.Sleep(30 * time.Millisecond)
		send("e")
	}()
	if got, _, _ := read("/api/events/wait", end); got != "e" {
		t.Errorf("a new event: %q", got)
	}
	code, body := a.get("/api/events/wait", "type", "sms", "order", "oldest", "since", end, "count", "2", "timeout", "50ms")
	if code != 408 || ids(body) != "e" || body["message"] != "timeout: 1 of 2 matching events after 50ms" || body["meta"] == nil {
		t.Errorf("timeout: %d %v", code, body)
	}
	for _, bad := range [][]string{{"order", "oldest", "page", "1"}, {"order", "oldest", "offset", "0"}, {"order", "up"}, {"order", "oldest", "order", "oldest"}} {
		if code, _ := a.get("/api/events", bad...); code != 400 {
			t.Errorf("%v: %d", bad, code)
		}
	}
}

func TestEventsWait_Timeout(t *testing.T) {
	a := newFullTestingAPI(t)
	a.send("sms", "p", `{"message":"one"}`)
	code, body := a.get("/api/events/wait", "type", "sms", "count", "2", "timeout", "50ms")
	if code != http.StatusRequestTimeout || !strings.Contains(text(body), "1 of 2") {
		t.Fatalf("%d %v", code, body)
	}
}

func TestEventsWait_ClientGone(t *testing.T) {
	a := newFullTestingAPI(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequest("GET", "/api/events/wait?type=sms&timeout=60s", nil).WithContext(ctx)
		a.mux.ServeHTTP(httptest.NewRecorder(), r)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait goes on after its client left")
	}
}

func TestTestingAPI_BadParameters(t *testing.T) {
	a := newFullTestingAPI(t)
	for _, tt := range []struct {
		path  string
		query []string
	}{
		{"/api/events/wait", nil},
		{"/api/events/wait", []string{"type", "sms", "since", "yesterday"}},
		{"/api/events/wait", []string{"type", "sms", "timeout", "soon"}},
		{"/api/events/wait", []string{"type", "sms", "count", "0"}},
		{"/api/events/wait", []string{"type", "sms", "count", "101"}},
		{"/api/events/wait", []string{"type", "*", "tag", "novalue"}},
		{"/api/events/wait", []string{"type", "*", "not.tag", "name:"}},
		{"/api/events/wait", []string{"type", "*", "sinse", "1"}},
		{"/api/events/wait", []string{"type", "*", "since", ""}},
		{"/api/events/wait", []string{"type", "*", "from", "soon"}},
		{"/api/events/wait", []string{"type", "*", "to", "0"}},
		{"/api/events/wait", []string{"type", "*", "from", "1", "from", "2"}},
		{"/api/sms/messages/wait", []string{"phone", "1"}},
		{"/api/assert/no-errors", []string{"projet", "shop"}},
		{"/api/assert/no-errors", []string{"since", "yesterday"}},
		{"/api/assert/no-errors", []string{"since", "2099-01-01T00:00:00.000000Z~deadbeef.1.1.1"}},
		{"/api/events", []string{"since", "2099-01-01T00:00:00.000000Z~deadbeef.1.1.1"}},
		{"/api/events/wait", []string{"type", "*", "since", "2099-01-01T00:00:00.000000Z~deadbeef.1.1.1"}},
		{"/api/assert/no-errors", []string{"until", "yesterday"}},
		{"/api/assert/no-errors", []string{"include", "sentry,sentri"}},
		{"/api/assert/no-errors", []string{"fail_status", "200"}},
	} {
		if code, body := a.get(tt.path, tt.query...); code != http.StatusBadRequest {
			t.Errorf("%s %v: %d %v, want 400", tt.path, tt.query, code, body)
		}
	}
	// Read as absent, a parameter that cannot be decoded would widen the wait.
	for _, path := range []string{"/api/events/wait?type=*&project=%zz", "/api/events/wait?type=*&q=a;b", "/api/sms/messages/wait?to=%zz", "/api/assert/no-errors?include=%zz"} {
		w := httptest.NewRecorder()
		a.mux.ServeHTTP(w, httptest.NewRequest("GET", path+"&timeout=1ms", nil))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot be read") {
			t.Errorf("%s: %d %s, want 400", path, w.Code, w.Body)
		}
	}
	// A module that is off stores nothing: "no errors" would be a lie.
	if code, body := newTestingAPI(t, sms.New()).get("/api/assert/no-errors"); code != http.StatusBadRequest {
		t.Errorf("sentry module off: %d %v, want 400", code, body)
	}
}

func TestAssertNoErrors(t *testing.T) {
	a := newFullTestingAPI(t)
	a.send("sentry", "shop", `{"level":"error","message":"before the test"}`)
	cursor := a.cursor()

	check := func(name string, wantCode, wantCount int, wantText string, query ...string) {
		t.Helper()
		code, body := a.get("/api/assert/no-errors", append(query, "since", cursor)...)
		if code != wantCode || body["ok"] != (wantCount == 0) || body["error_count"] != float64(wantCount) ||
			!strings.Contains(text(body), wantText) {
			t.Errorf("%s: %d %v, want %d with %d violations and %q", name, code, body, wantCode, wantCount, wantText)
		}
	}
	all := "sentry, monolog_error, proxy_5xx"

	a.send("sentry", "shop", `{"level":"info","message":"hi"}`)
	a.send("monolog", "shop", `{"level_name":"WARNING","channel":"app","message":"slow"}`)
	a.send("http-dump", "shop", `{"host":"api","proxy":true,"request":{"method":"GET","uri":"x"},"response":{"status_code":404}}`)
	check("clean", 200, 0, `"violations":[]`, "include", all, "fail_status", "417")

	a.send("sentry", "shop", `{"exception":{"values":[{"type":"Cause","value":"a"},{"type":"RuntimeError","value":"boom"}]}}`)
	a.send("monolog", "shop", `{"level_name":"CRITICAL","channel":"app","message":"db down"}`)
	a.send("http-dump", "shop", `{"host":"api.test","proxy":true,"request":{"method":"GET","uri":"pay"},"response":{"status_code":503}}`)
	check("default is sentry only", 200, 1, "RuntimeError: boom")
	check("fail_status", 417, 1, "RuntimeError: boom", "fail_status", "417")
	check("all", 200, 3, "GET api.test pay: HTTP 503", "include", all)
	check("monolog", 200, 1, "app.CRITICAL: db down", "include", "monolog_error")
	check("other project", 200, 0, "", "include", all, "project", "blog")
	a.send("http-dump", "default", `{"host":"api.test","proxy":true,"request":{"method":"GET","uri":"ship"},"response":{"status_code":500}}`)
	a.send("http-dump", "default", `{"host":"api.test","request":{"method":"GET","uri":"mocked"},"response":{"status_code":500}}`)
	check("the proxy's calls have no project", 200, 1, "GET api.test ship: HTTP 500", "include", "proxy_5xx", "project", "blog")
	check("until", 200, 0, "", "include", all, "until", cursor)
	upTo := a.cursor()
	a.send("sentry", "shop", `{"level":"error","message":"after the test"}`)
	check("until a later cursor", 200, 1, "RuntimeError: boom", "until", upTo)

	for range 250 {
		a.send("sentry", "many", `{"level":"fatal","message":"x"}`)
	}
	_, body := a.get("/api/assert/no-errors", "project", "many")
	if body["error_count"] != 250.0 || len(body["violations"].([]any)) != 100 {
		t.Errorf("error_count = %v with %d listed, want 250 with 100", body["error_count"], len(body["violations"].([]any)))
	}
}

func TestSMSTestingAPI(t *testing.T) {
	a := newFullTestingAPI(t)
	cursor := a.cursor()
	a.send("sms", "p", `{"from":"Shop","to":"+15550001","message":"Your code is 4821, not 4821 or 99","gateway":"twilio"}`)
	time.Sleep(time.Millisecond)
	a.send("sms", "p", `{"from":"Shop","to":"+15550002","message":"Bye","gateway":"vonage"}`)

	code, body := a.get("/api/sms/messages/wait", "to", "+15550001", "from", "shop", "message_contains", "code",
		"gateway", "Twilio", "project", "p", "since", cursor)
	if code != 200 {
		t.Fatalf("%d %v", code, body)
	}
	uuid := body["uuid"].(string)
	if _, body = a.get("/api/sms/message/" + uuid + "/codes"); fmt.Sprint(body["data"]) != "[4821]" {
		t.Errorf("codes = %v, want [4821]", body["data"])
	}
	if _, body = a.get("/api/sms/message/"+uuid+"/codes", "pattern", `\b\d{2}\b`); fmt.Sprint(body["data"]) != "[99]" {
		t.Errorf("codes by pattern = %v, want [99]", body["data"])
	}
	for path, want := range map[string]int{
		"/api/sms/message/" + uuid + "/codes?pattern=(":           400,
		"/api/sms/message/nope/codes":                             404,
		"/api/sms/messages/wait?to=%2B1555&gateway=x&timeout=1ms": 408,
	} {
		w := httptest.NewRecorder()
		a.mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}
