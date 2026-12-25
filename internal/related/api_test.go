package related

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/profiler"
	"github.com/buggregator/server/v2/modules/sentry"
)

const (
	trace      = "aaaa0000000000000000000000000001"
	otherTrace = "bbbb0000000000000000000000000002"
)

// testDB holds one failed request of project shop at 1766000000 (transaction,
// exception, profile, a log in default) and, at the same moment, dumps of shop,
// default and another app and a request of another trace. It is a file, so
// that a test can open it once more.
func testDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "related.db")
	db, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	reg := module.NewRegistry()
	for _, m := range []module.Module{profiler.New(), sentry.New(), monolog.New("127.0.0.1:0")} {
		reg.Register(m)
	}
	if err := reg.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	store.SetFacetFunc(reg.Previews().Facets)

	exec := func(query string, args ...any) {
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const at = "2025-12-17T19:33:20Z" // 1766000000
	for _, tx := range [][]any{
		{"t1", "t1", trace, "POST /checkout", at, at, "{}", "shop", "prof1"},
		{"t2", "t2", otherTrace, "GET /health", at, at, "{}", "shop", nil},
	} {
		exec(`INSERT INTO sentry_transactions (id, event_id, trace_id, transaction_name, start_ts, end_ts, payload, project_id, profile_uuid)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, tx...)
	}
	exception := `{"level":"error","timestamp":1766000000,"exception":{"values":[{"type":"E","value":"boom"}]},"contexts":{"trace":{"trace_id":"` + trace + `"}}}`
	exec(`INSERT INTO sentry_error_events (id, event_id, project_id, trace_id, level, fingerprint, event_ts, payload)
		VALUES ('x1', 'exc1', 'shop', ?, 'error', 'f', ?, ?)`, trace, at, exception)

	for _, ev := range []event.Event{
		{UUID: "exc1", Type: "sentry", Project: "shop", Payload: json.RawMessage(exception)},
		{UUID: "prof1", Type: "profiler", Project: "shop", Payload: json.RawMessage(`{"app_name":"shop","trace_id":"` + trace + `"}`)},
		{UUID: "log1", Type: "monolog", Project: "default", Payload: json.RawMessage(`{"message":"charging","level_name":"INFO","extra":{"trace_id":"` + trace + `"}}`)},
		{UUID: "dump-shop", Type: "var-dump", Project: "shop", Payload: json.RawMessage(`{"payload":{"value":"x"}}`)},
		{UUID: "dump-default", Type: "var-dump", Project: "default", Payload: json.RawMessage(`{"payload":{"value":"x"}}`)},
		{UUID: "dump-other", Type: "var-dump", Project: "other", Payload: json.RawMessage(`{"payload":{"value":"x"}}`)},
	} {
		ev.Timestamp = 1766000000.5
		if err := store.Store(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	return db, dsn
}

type answer struct {
	TraceIDs   []string `json:"trace_ids"`
	Window     *struct{ From, To string }
	Items      []answerItem
	Nearby     []answerItem
	Counts     map[string]int
	Near       map[string]int       `json:"nearby_counts"`
	Cause      *struct{ ID string } `json:"likely_cause"`
	Omitted    int
	Others     int `json:"other_traces"`
	OtherHosts int `json:"other_hosts"`
}

type answerItem struct {
	ID, Kind, Type, Host string
	MatchedBy            string `json:"matched_by"`
}

func ids(items []answerItem) string {
	var out []string
	for _, it := range items {
		out = append(out, it.ID+":"+it.Type)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func get(t *testing.T, db *sql.DB, query string) (int, answer) {
	t.Helper()
	mux := http.NewServeMux()
	Register(mux, db, func(h http.Handler) http.Handler { return h })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/related?"+query, nil))
	var a answer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatalf("%s: %v in %s", query, err, rec.Body)
	}
	return rec.Code, a
}

func TestRelated(t *testing.T) {
	db, _ := testDB(t)
	const tied = "exc1:sentry log1:monolog prof1:profiler t1:"
	const inShop = "exc1:sentry prof1:profiler t1:"
	for name, tc := range map[string]struct {
		query, items, nearby string
		others               int
	}{
		"trace":                {"trace_id=" + trace, tied, "dump-default:var-dump dump-shop:var-dump", 1},
		"exception":            {"uuid=exc1", tied, "dump-default:var-dump dump-shop:var-dump", 1},
		"profile":              {"uuid=prof1", tied, "dump-default:var-dump dump-shop:var-dump", 1},
		"ids only":             {"uuid=exc1&window_sec=0", tied, "", 0},
		"one project":          {"trace_id=" + trace + "&project=shop", inShop, "dump-shop:var-dump", 1},
		"no trace, no mixing":  {"uuid=dump-default", "dump-default:var-dump", "log1:monolog", 0},
		"no trace, other apps": {"uuid=dump-other", "dump-other:var-dump", "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			code, a := get(t, db, tc.query)
			if code != 200 || ids(a.Items) != tc.items || ids(a.Nearby) != tc.nearby || a.Others != tc.others {
				t.Errorf("%d items %q nearby %q others %d\nwant items %q nearby %q others %d",
					code, ids(a.Items), ids(a.Nearby), a.Others, tc.items, tc.nearby, tc.others)
			}
			for _, it := range a.Nearby {
				if it.MatchedBy != ByTime {
					t.Errorf("nearby item %+v", it)
				}
			}
		})
	}

	_, a := get(t, db, "uuid=exc1&limit=1")
	if a.Omitted != 5 || ids(a.Items) != "exc1:sentry" || a.Counts["log"] != 1 || a.Near["dump"] != 2 || a.Cause == nil || a.Cause.ID != "exc1" || a.Window == nil {
		t.Errorf("limit=1: %+v", a)
	}
	if _, a := get(t, db, "uuid=exc1&window_sec=0"); a.Window != nil {
		t.Errorf("window_sec=0 has a window: %+v", a.Window)
	}

	for query, want := range map[string]int{
		"":                                    400,
		"uuid=exc1&trace_id=" + trace:         400,
		"uuid=exc1&window_sec=-1":             400,
		"uuid=exc1&window_sec=NaN":            400,
		"uuid=exc1&limit=0":                   400,
		"uuid=nope":                           404,
		"uuid=exc1&project=other":             404,
		"trace_id=" + strings.Repeat("c", 32): 404,
	} {
		if code, _ := get(t, db, query); code != want {
			t.Errorf("%q: %d, want %d", query, code, want)
		}
	}
}

// The Sentry module is off: its tables are missing, or older than the reads.
func TestRelated_WithoutSentry(t *testing.T) {
	for name, tables := range map[string]string{
		"never on":    "",
		"on long ago": `CREATE TABLE sentry_transactions (id TEXT PRIMARY KEY, trace_id TEXT, start_ts TEXT)`,
	} {
		t.Run(name, func(t *testing.T) {
			db, err := storage.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			store := storage.NewSQLiteStore(db)
			reg := module.NewRegistry()
			reg.Register(profiler.New())
			reg.Register(monolog.New("127.0.0.1:0"))
			if err := reg.Init(db, http.NewServeMux(), store); err != nil {
				t.Fatal(err)
			}
			store.SetFacetFunc(reg.Previews().Facets)
			if tables != "" {
				if _, err := db.Exec(tables); err != nil {
					t.Fatal(err)
				}
			}
			// A profile over 1 MB is not loaded, and this one is not indexed by
			// trace yet: EventTraceID reads its trace.
			big := strings.Repeat("x", 1<<20)
			for _, ev := range []event.Event{
				{UUID: "mail1", Type: "smtp", Project: "shop", Payload: json.RawMessage(`{"subject":"Hi"}`)},
				{UUID: "prof1", Type: "profiler", Project: "shop", Payload: json.RawMessage(`{"app_name":"shop","trace_id":"` + trace + `","pad":"` + big + `"}`)},
				{UUID: "log1", Type: "monolog", Project: "shop", Payload: json.RawMessage(`{"message":"charging","level_name":"INFO","extra":{"trace_id":"` + trace + `"}}`)},
			} {
				ev.Timestamp = 1766000000.5
				if err := store.Store(context.Background(), ev); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(`DELETE FROM event_facets WHERE uuid = 'prof1'`); err != nil {
				t.Fatal(err)
			}
			for query, want := range map[string][2]string{
				"uuid=mail1":        {"mail1:smtp", "log1:monolog prof1:profiler"},
				"uuid=prof1":        {"log1:monolog prof1:profiler", "mail1:smtp"},
				"trace_id=" + trace: {"log1:monolog", "mail1:smtp prof1:profiler"},
			} {
				code, a := get(t, db, query)
				if code != 200 || ids(a.Items) != want[0] || ids(a.Nearby) != want[1] {
					t.Errorf("%s: %d items %q nearby %q, want %q", query, code, ids(a.Items), ids(a.Nearby), want)
				}
			}
			if _, err := Find(context.Background(), db, Input{RequestID: "charging"}); err != nil {
				t.Errorf("request_id: %v", err)
			}
		})
	}
}

// Every read goes by a trace, a uuid or a time, never through all events or
// a whole project.
func TestRelated_ReadsNoWholeTable(t *testing.T) {
	db, dsn := testDB(t)
	var queries []recorded
	rec := sql.OpenDB(recordingDriver{db.Driver(), dsn, &queries})
	rec.SetMaxOpenConns(1)
	t.Cleanup(func() { rec.Close() })

	for _, query := range []string{
		"trace_id=" + trace, "trace_id=" + trace + "&project=shop",
		"uuid=exc1", "uuid=prof1&project=shop", "uuid=dump-default&project=default",
	} {
		queries = nil
		if code, _ := get(t, rec, query); code != 200 || len(queries) == 0 {
			t.Fatalf("%s: %d, %d queries", query, code, len(queries))
		}
		for _, q := range queries {
			rows, err := db.Query("EXPLAIN QUERY PLAN "+q.sql, q.args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id, parent, unused int
				var step string
				if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
					t.Fatal(err)
				}
				whole := false
				for _, table := range []string{"e", "x", "events", "sentry_transactions", "sentry_error_events"} {
					whole = whole || step == "SCAN "+table || strings.HasPrefix(step, "SCAN "+table+" ")
				}
				if whole || strings.Contains(step, "(project=?") || strings.Contains(step, "(project_id=?") {
					t.Errorf("%s: %q in\n%s", query, step, q.sql)
				}
			}
			rows.Close()
		}
	}
}

// recordingDriver opens SQLite connections that note every query they run.
type recordingDriver struct {
	sqlite  driver.Driver
	dsn     string
	queries *[]recorded
}

type recorded struct {
	sql  string
	args []any
}

func (d recordingDriver) Connect(context.Context) (driver.Conn, error) {
	c, err := d.sqlite.Open(d.dsn)
	return recordingConn{c, d.queries}, err
}

func (d recordingDriver) Driver() driver.Driver { return d.sqlite }

type recordingConn struct {
	driver.Conn
	queries *[]recorded
}

func (c recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := recorded{sql: query}
	for _, a := range args {
		q.args = append(q.args, a.Value)
	}
	*c.queries = append(*c.queries, q)
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, fmt.Errorf("%T cannot query", c.Conn)
	}
	return qc.QueryContext(ctx, query, args)
}
