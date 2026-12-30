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
