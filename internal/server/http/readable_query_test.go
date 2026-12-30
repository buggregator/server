package http_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/genai"
	"github.com/buggregator/server/v2/modules/sentry"
	"github.com/buggregator/server/v2/modules/sms"
)

// Every route behind the API's middleware refuses a query it cannot read;
// ingestion and the one route the web UI calls unescaped do not.
func TestReadableQuery(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	registry := module.NewRegistry()
	for _, m := range []module.Module{sentry.New(), genai.New(nil), sms.New()} {
		registry.Register(m)
	}
	mux := http.NewServeMux()
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	es := serverhttp.NewEventService(store, ws.NewHub(), registry, nil, db)
	registry.RegisterProtectedRoutes(mux, serverhttp.ReadableQuery)
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, nil, serverhttp.AuthSettings{}, serverhttp.ReadableQuery, serverhttp.ListLimits{}, nil, nil, serverhttp.MCPSettings{})

	do := func(method, target string) (int, string) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, target, nil))
		return w.Code, w.Body.String()
	}
	for _, path := range []string{
		"/api/traces", "/api/sentry/traces", "/api/sentry/exceptions", "/api/sentry/logs", "/api/sentry/metrics",
		"/api/sentry/service-map", "/api/sentry/queues/jobs", "/api/sentry/counts", "/api/sentry/feedback",
		"/api/crons", "/api/genai/calls", "/api/genai/chats", "/api/genai/stats",
	} {
		for _, query := range []string{"project=%zz", "project=a;b"} {
			if code, body := do("GET", path+"?"+query); code != http.StatusBadRequest || !strings.Contains(body, "cannot be read") {
				t.Errorf("GET %s?%s: %d %s, want 400", path, query, code, body)
			}
		}
		// As the web UI writes them (URLSearchParams).
		if code, body := do("GET", path+"?project=100%25+a%3Bb%26c"); code != http.StatusOK {
			t.Errorf("GET %s, escaped: %d %s, want 200", path, code, body)
		}
	}
	if code, _ := do("GET", "/api/sms/message/m1/codes?pattern=%zz"); code != http.StatusBadRequest {
		t.Errorf("codes of an SMS: %d, want 400", code)
	}
	// Without the project these would act on the monitor of "default".
	for _, method := range []string{"PUT", "DELETE"} {
		if code, _ := do(method, "/api/crons/nightly?project=%zz"); code != http.StatusBadRequest {
			t.Errorf("%s of a cron: %d, want 400", method, code)
		}
	}
	if code, body := do("GET", "/api/event/none?project=100%"); code != http.StatusNotFound {
		t.Errorf("an event, project unescaped: %d %s, want 404", code, body)
	}
	if code, body := do("GET", "/ping/nightly?msg=100%"); code >= 400 {
		t.Errorf("a cron ping: %d %s, want it taken", code, body)
	}
}
