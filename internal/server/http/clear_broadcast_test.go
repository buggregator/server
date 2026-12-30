package http_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

// clearedChannels runs DELETE /api/events with body and returns the channels
// a connected WebSocket page got "events.cleared" on. Projects: default, shop.
func clearedChannels(t *testing.T, body string) []string {
	t.Helper()
	channels, _ := clearedPushes(t, body)
	return channels
}

// clearedPushes is clearedChannels with the data of each push.
func clearedPushes(t *testing.T, body string) (got, payloads []string) {
	t.Helper()
	return clearedPushesOf(t, body, http.StatusOK)
}

// clearedPushesOf is clearedPushes for a clear that answers code, on a
// database prepared with setup.
func clearedPushesOf(t *testing.T, body string, code int, setup ...string) (got, payloads []string) {
	t.Helper()
	return clearedPushesAt(t, "/api/events", body, code, setup...)
}

// clearedPushesAt is clearedPushesOf for a clear with a query.
func clearedPushesAt(t *testing.T, target, body string, code int, setup ...string) (got, payloads []string) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range append([]string{
		`CREATE TABLE IF NOT EXISTS events (
			uuid TEXT PRIMARY KEY, type TEXT NOT NULL, payload TEXT NOT NULL,
			timestamp TEXT NOT NULL, project TEXT, is_pinned INTEGER NOT NULL DEFAULT 0, replace_key TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS projects (key TEXT PRIMARY KEY, name TEXT NOT NULL)`,
		`INSERT INTO projects (key, name) VALUES ('default', 'Default'), ('shop', 'Shop API')`,
		`INSERT INTO events (uuid, type, payload, timestamp, project, is_pinned) VALUES
			('a', 'sentry', '{}', '1767323000.000000', 'shop', 0),
			('pinned', 'sentry', '{}', '1767323000.000000', 'shop', 1),
			('newer', 'sentry', '{}', '1767323046.000000', 'shop', 0)`,
	}, setup...) {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	store := storage.NewSQLiteStore(db)
	hub := ws.NewHub()
	hub.SetProjectProvider(func() []string { return projectKeys(t, db) })
	es := serverhttp.NewEventService(store, hub, module.NewRegistry(), nil, db)
	mux := http.NewServeMux()
	noop := func(next http.Handler) http.Handler { return next }
	serverhttp.RegisterAPI(mux, store, event.NewPreviewRegistry(), es, "test-version", db, nil, serverhttp.AuthSettings{}, noop, serverhttp.ListLimits{}, nil, map[string]int{"http": 8000}, serverhttp.MCPSettings{})

	wsSrv := httptest.NewServer(http.HandlerFunc(hub.HandleUpgrade))
	t.Cleanup(wsSrv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "") })
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"id":1,"connect":{}}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err != nil { // connect reply
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, target, strings.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != code {
		t.Fatalf("DELETE /api/events: %d %s", w.Code, w.Body.String())
	}

	for {
		rctx, rcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, data, err := conn.Read(rctx)
		rcancel()
		if err != nil {
			return got, payloads
		}
		var frame struct {
			Push struct {
				Channel string `json:"channel"`
				Pub     *struct {
					Data struct {
						Event string          `json:"event"`
						Data  json.RawMessage `json:"data"`
					} `json:"data"`
				} `json:"pub"`
			} `json:"push"`
		}
		json.Unmarshal(data, &frame)
		if frame.Push.Pub != nil && frame.Push.Pub.Data.Event == "events.cleared" {
			got = append(got, frame.Push.Channel)
			payloads = append(payloads, string(frame.Push.Pub.Data.Data))
		}
	}
}

func projectKeys(t *testing.T, db *sql.DB) []string {
	rows, err := db.Query(`SELECT key FROM projects ORDER BY key`)
	if err != nil {
		t.Error(err)
		return nil
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		rows.Scan(&k)
		keys = append(keys, k)
	}
	return keys
}

// A clear without a project deletes every project's events: a page on any
// project must hear it, not only one on "default" (frontend#455 «All projects»).
func TestAPI_DeleteAll_NoProject_AnnouncedOnEveryProject(t *testing.T) {
	got := clearedChannels(t, `{}`)
	want := []string{"events.project.default", "events.project.shop"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("events.cleared on %v, want %v", got, want)
	}
}

// A clear of one project is announced on that project's channel only.
func TestAPI_DeleteAll_WithProject_AnnouncedOnItsChannelOnly(t *testing.T) {
	got := clearedChannels(t, `{"project":"shop"}`)
	if strings.Join(got, ",") != "events.project.shop" {
		t.Errorf("events.cleared on %v, want only events.project.shop", got)
	}
}

// A bounded clear says its bound and what else narrowed it, on every channel;
// a clear without one has no data, as before. uuids are the events that went,
// not those asked for.
func TestAPI_DeleteAll_Until_Announced(t *testing.T) {
	for body, want := range map[string]string{
		`{}`: "null,null",
		`{"until":1767323045.25,"type":"sentry","keep_pinned":true}`:                                        `{"keep_pinned":true,"type":"sentry","until":1767323045.25},{"keep_pinned":true,"type":"sentry","until":1767323045.25}`,
		`{"until":1767323045.25,"project":"shop"}`:                                                          `{"until":1767323045.25}`,
		`{"until":1767323045.25,"project":"shop","uuids":["a"]}`:                                            `{"until":1767323045.25,"uuids":["a"]}`,
		`{"until":1767323045.25,"project":"shop","uuids":["a","pinned","newer","gone"],"keep_pinned":true}`: `{"keep_pinned":true,"until":1767323045.25,"uuids":["a"]}`,
		`{"until":1767323045.25,"project":"shop","uuids":["pinned"],"keep_pinned":true}`:                    `{"keep_pinned":true,"until":1767323045.25,"uuids":[]}`,
		`{"project":"shop","uuids":["a"]}`:                                                                  "null",
	} {
		if _, got := clearedPushes(t, body); strings.Join(got, ",") != want {
			t.Errorf("%s: data %v, want %s", body, got, want)
		}
	}
}

// A clear that fails halfway names the events that are gone: the open pages
// kept their cards.
func TestAPI_DeleteAll_FailsHalfway_NamesWhatIsGone(t *testing.T) {
	channels, payloads := clearedPushesOf(t, `{"project":"shop"}`, http.StatusInternalServerError,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 60)
			INSERT INTO events (uuid, type, payload, timestamp, project) SELECT 'old-' || i, 'ray', '{}', '1767322000.000000', 'shop' FROM n`,
		`CREATE TRIGGER stop_here BEFORE DELETE ON events WHEN old.uuid = 'newer' BEGIN SELECT RAISE(ABORT, 'stop'); END`)
	if strings.Join(channels, ",") != "events.project.shop" {
		t.Fatalf("events.cleared on %v, want events.project.shop", channels)
	}
	var notice struct {
		Until float64
		UUIDs []string
	}
	if err := json.Unmarshal([]byte(payloads[0]), &notice); err != nil {
		t.Fatal(err)
	}
	if notice.Until == 0 || len(notice.UUIDs) == 0 || len(notice.UUIDs) >= 63 || !strings.HasPrefix(notice.UUIDs[0], "old-") {
		t.Errorf("notice %s, want a bound and the uuids of the batches done", payloads[0])
	}
}

// The filters of the query are not in the notice, so it names what went; when
// nothing did there is none.
func TestAPI_DeleteEvents_Filters_NameWhatWent(t *testing.T) {
	changes := `CREATE TABLE change_seq (id INTEGER PRIMARY KEY, seq INTEGER NOT NULL, store TEXT NOT NULL);
		INSERT INTO change_seq (id, seq, store) VALUES (1, 0, 'test');
		CREATE TABLE event_changes (seq INTEGER PRIMARY KEY, uuid TEXT NOT NULL UNIQUE, at INTEGER NOT NULL)`
	got, payloads := clearedPushesAt(t, "/api/events?project=shop&to=1767323001", `{"keep_pinned":true}`, http.StatusOK, changes)
	if len(got) != 1 || got[0] != "events.project.shop" || !strings.Contains(payloads[0], `"uuids":["a"]`) || !strings.Contains(payloads[0], `"until":`) {
		t.Errorf("pushes %v %v", got, payloads)
	}
	if got, _ := clearedPushesAt(t, "/api/events?type=ray", "", http.StatusOK, changes); len(got) != 0 {
		t.Errorf("nothing went, pushes on %v", got)
	}
}
