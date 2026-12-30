package http_test

import (
	"context"
	"encoding/json"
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
	"github.com/buggregator/server/v2/modules/ray"
)

// deleteAPI is the API over a store of five events: errors e1 (pinned), e2 and
// e3, i1 of the level info, and r1, a Ray event of the project shop. afterScan
// runs between the check of the events and their delete.
func deleteAPI(t *testing.T, afterScan ...func(event.Store)) (do func(method, target, body string) (int, map[string]any), left func() string, es *serverhttp.EventService) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	store := storage.NewSQLiteStore(db)
	registry := module.NewRegistry()
	registry.Register(monolog.New(":0"))
	registry.Register(ray.New())
	mux := http.NewServeMux()
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackChanges(ctx); err != nil {
		t.Fatal(err)
	}
	store.SetFacetFunc(registry.Previews().Facets)
	store.SetSearchFunc(registry.Previews().SearchText)
	es = serverhttp.NewEventService(scanHook{store, afterScan}, ws.NewHub(), registry, nil, db)
	open := func(h http.Handler) http.Handler { return h }
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, nil, serverhttp.AuthSettings{}, open, serverhttp.ListLimits{}, nil, nil, serverhttp.MCPSettings{})

	for i, ev := range []event.Event{
		{UUID: "e1", Type: "monolog", Project: "default", IsPinned: true, Payload: json.RawMessage(`{"message":"card declined","level_name":"ERROR","channel":"app"}`)},
		{UUID: "e2", Type: "monolog", Project: "default", Payload: json.RawMessage(`{"message":"card declined","level_name":"ERROR","channel":"app"}`)},
		{UUID: "e3", Type: "monolog", Project: "shop", Payload: json.RawMessage(`{"message":"no stock","level_name":"ERROR","channel":"stock"}`)},
		{UUID: "i1", Type: "monolog", Project: "default", Payload: json.RawMessage(`{"message":"card paid","level_name":"INFO","channel":"app"}`)},
		{UUID: "r1", Type: "ray", Project: "shop", Payload: json.RawMessage(`{"payloads":[]}`)},
	} {
		ev.Timestamp = 1767323000 + float64(i)
		if err := store.Store(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	do = func(method, target, body string) (int, map[string]any) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
		var res map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatalf("%s %s: %v %s", method, target, err, w.Body)
		}
		return w.Code, res
	}
	left = func() string {
		t.Helper()
		all, err := store.FindAll(ctx, event.FindOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var uuids []string
		for _, ev := range all {
			uuids = append(uuids, ev.UUID)
		}
		slices.Sort(uuids)
		return strings.Join(uuids, " ")
	}
	return do, left, es
}

type eventStore = event.Store // its embedded name must not hide the method Store

type scanHook struct {
	eventStore
	after []func(event.Store)
}

func (s scanHook) Scan(ctx context.Context, opts event.FindOptions, stopAt time.Time, visit func(event.Event) bool) (event.Cursor, bool, error) {
	at, end, err := s.eventStore.Scan(ctx, opts, stopAt, visit)
	for _, f := range s.after {
		f(s.eventStore)
	}
	return at, end, err
}

func TestDeleteEvents(t *testing.T) {
	for _, tt := range []struct {
		query, body   string
		removed, kept float64
		left          string
	}{
		{"", "", 5, 0, ""},
		{"window=all", "", 5, 0, ""},
		{"", `{"keep_pinned":true,"type":null,"project":""}`, 4, 1, "e1"},
		{"window=all", `{"uuids":["e1","e2","e2","none"],"keep_pinned":true}`, 1, 1, "e1 e3 i1 r1"},
		{"", `{"type":"monolog","project":"default","keep_pinned":true}`, 2, 1, "e1 e3 r1"},
		{"", `{"until":1767323001.5,"keep_pinned":true}`, 1, 1, "e1 e3 i1 r1"},
		{"where[level]=error", "", 3, 0, "i1 r1"},
		{"where[level]=error", `{"keep_pinned":true}`, 2, 1, "e1 i1 r1"},
		{"where[level]=error", `{"project":"shop"}`, 1, 0, "e1 e2 i1 r1"},
		{"where[level]=error", `{"type":"ray"}`, 0, 0, "e1 e2 e3 i1 r1"},
		{"where[level]=error", `{"until":1767323001}`, 2, 0, "e3 i1 r1"},
		{"where[level]=error&type=ray", "", 0, 0, "e1 e2 e3 i1 r1"},
		{"type=ray&type=sentry", "", 1, 0, "e1 e2 e3 i1"},
		{"type=ray", `{"type":"monolog"}`, 0, 0, "e1 e2 e3 i1 r1"},
		{"type=ray&type=monolog", `{"type":"ray"}`, 1, 0, "e1 e2 e3 i1"},
		{"project=shop", `{"project":"default"}`, 0, 0, "e1 e2 e3 i1 r1"},
		{"level=error&not.channel=stock", "", 2, 0, "e3 i1 r1"},
		{"q=card", "", 3, 0, "e3 r1"},
		{"search=declined", "", 2, 0, "e3 i1 r1"},
		{"match=^info", "", 1, 0, "e1 e2 e3 r1"},
		{"from=1767323002&to=1767323003", "", 2, 0, "e1 e2 r1"},
		{"window=1h", "", 0, 0, "e1 e2 e3 i1 r1"},
	} {
		t.Run(tt.query+tt.body, func(t *testing.T) {
			do, left, _ := deleteAPI(t)
			code, res := do("DELETE", "/api/events?"+tt.query, tt.body)
			if code != 200 || res["status"] != true || res["removed"] != tt.removed || res["kept_pinned"] != tt.kept {
				t.Errorf("%d %v, want removed %v and kept_pinned %v", code, res, tt.removed, tt.kept)
			}
			if got := left(); got != tt.left {
				t.Errorf("left %q, want %q", got, tt.left)
			}
		})
	}
}

// What a delete cannot read is refused, and nothing goes.
func TestDeleteEvents_Strict(t *testing.T) {
	do, left, _ := deleteAPI(t)
	for _, query := range []string{
		"not.type=monolog", "levle=error", "limit=1", "offset=1", "page=2", "order=oldest", "timeout=1s", "0=e1", "=x",
		"type=", "project=%20", "level=", "since=", "since=soon", "since=2999-01-01", "since=1&since=2", "level=%ff", "level=%zz", "level=a;b",
		"tag=release", "tag=:x", "q=", "q=%00", "q=a&q=b", "window=", "window=24hours", "window=0", "window=-1h", "window=1h&window=2h", "window=1h&from=1",
		"from=soon", "from=1&from=2", "to=soon", "to=inf", "to=1767323001000",
		"where=error", "where[levle]=error", "where[level]=", "search=", "search=a&match=b", "match=(", "match=a&match=b",
	} {
		if code, res := do("DELETE", "/api/events?"+query, ""); code != 400 || res["message"] == "" {
			t.Errorf("%s: %d %v", query, code, res)
		}
	}
	if code, res := do("DELETE", "/api/events?type=ray", `{"uuids":["r1"]}`); code != 400 {
		t.Errorf("uuids with a filter: %d %v", code, res)
	}
	if got := left(); got != "e1 e2 e3 i1 r1" {
		t.Errorf("left %q", got)
	}
}

// An event changed between its check and the delete was not checked: it stays.
func TestDeleteEvents_ChangedMeanwhile(t *testing.T) {
	do, left, _ := deleteAPI(t, func(store event.Store) {
		if err := store.UpdatePayload(context.Background(), "e2", json.RawMessage(`{"message":"paid after all","level_name":"INFO","channel":"app"}`)); err != nil {
			t.Error(err)
		}
	})
	code, res := do("DELETE", "/api/events?where[level]=error", "")
	if got := left(); code != 200 || res["removed"] != 2.0 || got != "e2 i1 r1" {
		t.Errorf("%d %v, left %q", code, res, got)
	}
}

func TestDeleteEvents_Since(t *testing.T) {
	do, left, es := deleteAPI(t)
	_, cursor := do("GET", "/api/events/cursor", "")
	for _, uuid := range []string{"n1", "n2"} {
		inc := event.Incoming{UUID: uuid, Type: "monolog", Payload: json.RawMessage(`{"message":"` + uuid + `","level_name":"ERROR"}`)}
		if err := es.HandleIncoming(context.Background(), &inc); err != nil {
			t.Fatal(err)
		}
	}
	since := "since=" + url.QueryEscape(cursor["cursor"].(string))
	if code, res := do("DELETE", "/api/events?where[level]=error&search=n1&"+since, ""); code != 200 || res["removed"] != 1.0 {
		t.Errorf("%d %v", code, res)
	}
	if code, res := do("DELETE", "/api/events?"+since, ""); code != 200 || res["removed"] != 1.0 {
		t.Errorf("%d %v", code, res)
	}
	if got := left(); got != "e1 e2 e3 i1 r1" {
		t.Errorf("left %q", got)
	}
}

// Pin and delete say which event they met, also when it is named by the uuid
// of the event that replaced it by key.
func TestPinAndDelete_Answers(t *testing.T) {
	do, left, es := deleteAPI(t)
	for _, uuid := range []string{"first", "second"} {
		inc := event.Incoming{UUID: uuid, Type: "monolog", ReplaceKey: "job", Payload: json.RawMessage(`{"message":"` + uuid + `"}`)}
		if err := es.HandleIncoming(context.Background(), &inc); err != nil {
			t.Fatal(err)
		}
	}
	for _, uuid := range []string{"first", "second"} {
		if code, res := do("POST", "/api/event/"+uuid+"/pin", ""); code != 200 || res["status"] != "pinned" || res["uuid"] != "first" || res["is_pinned"] != true {
			t.Errorf("pin %s: %d %v", uuid, code, res)
		}
		if code, res := do("DELETE", "/api/event/"+uuid+"/pin", ""); code != 200 || res["status"] != "unpinned" || res["uuid"] != "first" || res["is_pinned"] != false {
			t.Errorf("unpin %s: %d %v", uuid, code, res)
		}
	}
	for _, method := range []string{"POST", "DELETE"} {
		if code, _ := do(method, "/api/event/none/pin", ""); code != 404 {
			t.Errorf("%s of a missing event: %d", method, code)
		}
	}
	if code, res := do("DELETE", "/api/events", `{"uuids":["second","first","e2"]}`); code != 200 || res["removed"] != 2.0 {
		t.Errorf("delete by uuids: %d %v", code, res)
	}
	for _, deleted := range []float64{1, 0} {
		if code, res := do("DELETE", "/api/event/e3", ""); code != 200 || res["status"] != true || res["deleted"] != deleted {
			t.Errorf("delete: %d %v, want deleted %v", code, res, deleted)
		}
	}
	if got := left(); got != "e1 i1 r1" {
		t.Errorf("left %q", got)
	}
}
