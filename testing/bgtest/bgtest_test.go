package bgtest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/sentry"
	"github.com/buggregator/server/v2/modules/sms"
	"github.com/buggregator/server/v2/modules/smtp"
	"github.com/buggregator/server/v2/testing/bgtest"
)

// startServer serves the real API; send stores an event as an SDK would.
func startServer(t *testing.T) (addr string, send func(eventType, payload string)) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	registry := module.NewRegistry()
	for _, m := range []module.Module{sentry.New(), sms.New(), monolog.New(":0"), smtp.New(":0", storage.NewAttachmentStore("memory", ""), db)} {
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
	auth := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Auth-Token") != "secret" {
				http.Error(w, "no token", http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	registry.RegisterProtectedRoutes(mux, auth)
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, nil, serverhttp.AuthSettings{}, auth, serverhttp.ListLimits{}, nil, nil, serverhttp.MCPSettings{})
	// What the ingestion does with a Sentry envelope: a trace makes no event.
	mux.HandleFunc("POST /api/shop/envelope/", func(w http.ResponseWriter, r *http.Request) {
		for _, h := range registry.Handlers() {
			if h.Match(r) {
				if _, err := h.Handle(r); err != nil {
					t.Error(err)
				}
				return
			}
		}
		t.Error("no handler takes the envelope")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, func(eventType, payload string) {
		if err := es.HandleIncoming(context.Background(), &event.Incoming{Type: eventType, Payload: json.RawMessage(payload)}); err != nil {
			t.Error(err)
		}
	}
}

func TestClient(t *testing.T) {
	addr, send := startServer(t)
	send("sms", `{"to":"+100","message":"old 1111"}`)
	time.Sleep(time.Millisecond)
	bg := bgtest.New(t, bgtest.WithURL(addr+"/"), bgtest.WithToken("secret"))

	go func() {
		time.Sleep(30 * time.Millisecond)
		send("sms", `{"to":"+100","message":"code 2222","gateway":"twilio"}`)
		send("smtp", `{"subject":"Welcome","to":[{"email":"user@example.com"}],"text":"Code 3333, http://app.test/confirm"}`)
		send("monolog", `{"message":"order.paid","level_name":"INFO"}`)
	}()
	if codes := bg.Codes(bg.WaitForSMS(bgtest.SMS{To: "+100"})); !slices.Equal(codes, []string{"2222"}) {
		t.Errorf("sms codes = %v", codes)
	}
	mail := bg.WaitForEmail(bgtest.Email{To: "USER@example.com", SubjectContains: "Wel"})
	if codes := bg.Codes(mail); !slices.Equal(codes, []string{"3333"}) {
		t.Errorf("mail codes = %v", codes)
	}
	if links := bg.Links(mail); !slices.Equal(links, []string{"http://app.test/confirm"}) {
		t.Errorf("links = %v", links)
	}
	ev := bg.WaitForEvent(bgtest.Query{Q: "order.paid", Filters: url.Values{"level": {"info"}}})
	if ev.Type != "monolog" || !strings.Contains(string(ev.Payload), "order.paid") {
		t.Errorf("event = %+v", ev)
	}
	if n := len(bg.WaitForEvents(3, bgtest.Query{})); n != 3 {
		t.Errorf("%d events, want 3", n)
	}
	bg.AssertNoErrors()
}

func TestClient_Conditions(t *testing.T) {
	addr, send := startServer(t)
	bg := bgtest.New(t, bgtest.WithURL(addr), bgtest.WithToken("secret"))
	send("monolog", `{"message":"order 17 paid","level_name":"INFO","channel":"shop"}`)
	send("monolog", `{"message":"card declined","level_name":"ERROR","channel":"shop"}`)

	for name, q := range map[string]bgtest.Query{
		"where":            {Where: url.Values{"level": {"info", "debug"}, "channel": {"SH*"}}},
		"where in filters": {Filters: url.Values{"where[level]": {"info"}}},
		"search":           {Search: "paid order"},
		"match":            {Match: `order \d+ paid`},
	} {
		if ev := bg.WaitForEvent(q); !strings.Contains(string(ev.Payload), "order 17 paid") {
			t.Errorf("%s: %s", name, ev.Payload)
		}
	}
	f := &fakeT{TB: t}
	refused := bgtest.New(f, bgtest.WithURL(addr), bgtest.WithToken("secret"))
	f.run(func() { refused.WaitForEvent(bgtest.Query{Where: url.Values{"level": nil}}) })
	if len(f.msgs) != 1 || !strings.Contains(f.msgs[0], "HTTP 400") {
		t.Errorf("a field without values: %v", f.msgs)
	}

	if line := bg.WaitForLog(bgtest.LogQuery{Level: "error,fatal", Channel: "shop"}); line.Body != "card declined" || line.Level != "error" || line.Source != "monolog" {
		t.Errorf("log = %+v", line)
	}
	if lines := bg.WaitForLogs(2, bgtest.LogQuery{}); len(lines) != 2 || lines[0].Body != "order 17 paid" {
		t.Errorf("logs = %+v", lines)
	}
	if line := bg.WaitForLog(bgtest.LogQuery{Match: "^order"}); line.Body != "order 17 paid" {
		t.Errorf("log by match = %+v", line)
	}
}

func TestClient_Trace(t *testing.T) {
	addr, _ := startServer(t)
	bg := bgtest.New(t, bgtest.WithURL(addr), bgtest.WithToken("secret"))
	const id = "0af7651916cd43dd8448eb211c80319c"
	go func() {
		time.Sleep(30 * time.Millisecond)
		body := `{"event_id":"9ec79c33ec9942ab8353589fcb2e04dc"}
{"type":"transaction"}
{"type":"transaction","event_id":"9ec79c33ec9942ab8353589fcb2e04dc","transaction":"POST /checkout","start_timestamp":1000,"timestamp":1000.5,"contexts":{"trace":{"trace_id":"` + id + `","span_id":"aaaaaaaaaaaaaaaa","op":"http.server","status":"ok"}},"spans":[{"trace_id":"` + id + `","span_id":"bbbbbbbbbbbbbbbb","parent_span_id":"aaaaaaaaaaaaaaaa","op":"db.sql.query","description":"SELECT 1","start_timestamp":1000,"timestamp":1000.1,"data":{"db.system":"mysql"}}]}`
		resp, err := http.Post(addr+"/api/shop/envelope/", "application/x-sentry-envelope", strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	}()
	trace := bg.WaitForTrace(bgtest.TraceQuery{
		Name: "post /check*", HasRoot: true, MinDuration: 500 * time.Millisecond, MinSpans: 2,
		Spans: []bgtest.Span{{Op: "http.server"}, {Op: "db*", Attributes: map[string]any{"db.system": "mysql"}}},
	})
	if trace.TraceID != id || trace.Name != "POST /checkout" || trace.SpanCount != 2 || trace.DurationMS != 500 || trace.TransactionID == "" {
		t.Errorf("trace = %+v", trace)
	}
}

// fakeT records failures instead of failing the real test.
type fakeT struct {
	testing.TB
	msgs    []string
	cleanup []func()
}

type fatal struct{}

func (f *fakeT) Helper()           {}
func (f *fakeT) Cleanup(fn func()) { f.cleanup = append(f.cleanup, fn) }
func (f *fakeT) Errorf(format string, args ...any) {
	f.msgs = append(f.msgs, fmt.Sprintf(format, args...))
}
func (f *fakeT) Fatalf(format string, args ...any) {
	f.Errorf(format, args...)
	panic(fatal{})
}

func (f *fakeT) run(fn func()) {
	defer func() {
		if r := recover(); r != nil && r != (fatal{}) {
			panic(r)
		}
	}()
	fn()
}

func TestClient_OldServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/events/cursor" {
			fmt.Fprint(w, `{"cursor":"1"}`)
			return
		}
		fmt.Fprint(w, "<html></html>")
	}))
	t.Cleanup(srv.Close)
	f := &fakeT{TB: t}
	bg := bgtest.New(f, bgtest.WithURL(srv.URL))
	for want, call := range map[string]func(){
		"/api/logs/wait: not Buggregator's answer (needs v2.25.0":        func() { bg.WaitForLog(bgtest.LogQuery{}) },
		"/api/traces/find/wait: not Buggregator's answer (needs v2.25.0": func() { bg.WaitForTrace(bgtest.TraceQuery{}) },
		"/api/events/wait: not Buggregator's answer (needs v2.23.0":      func() { bg.WaitForEvent(bgtest.Query{}) },
	} {
		f.msgs = nil
		f.run(call)
		if got := strings.Join(f.msgs, "\n"); !strings.Contains(got, want) {
			t.Errorf("%q does not say %q", got, want)
		}
	}
}

func TestClient_Failures(t *testing.T) {
	addr, send := startServer(t)
	f := &fakeT{TB: t}
	expect := func(want string, fn func()) {
		t.Helper()
		f.msgs = nil
		f.run(fn)
		if got := strings.Join(f.msgs, "\n"); !strings.Contains(got, want) {
			t.Errorf("failure %q does not say %q", got, want)
		}
	}

	expect("HTTP 401", func() { bgtest.New(f, bgtest.WithURL(addr), bgtest.WithToken("wrong")) })

	bg := bgtest.New(f, bgtest.WithURL(addr), bgtest.WithToken("secret"))
	expect("timeout: 0 of 1", func() { bg.WaitForSMS(bgtest.SMS{Timeout: 20 * time.Millisecond}) })

	bg.FailOnErrors()
	send("sentry", `{"level":"error","message":"boom"}`)
	expect("1 error(s):\n  [sentry] boom", func() { f.cleanup[0]() })

	time.Sleep(time.Millisecond)
	bg.Reset()
	f.msgs = nil
	bg.AssertNoErrors()
	if len(f.msgs) != 0 {
		t.Errorf("after Reset: %v", f.msgs)
	}
}
