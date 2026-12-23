package sentry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/storage"
)

// recordingDriver opens SQLite connections that note every query they run.
type recordingDriver struct {
	sqlite  driver.Driver
	dsn     string
	queries *[]recordedQuery
}

type recordedQuery struct {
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
	queries *[]recordedQuery
}

func (c recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := recordedQuery{sql: query}
	for _, a := range args {
		q.args = append(q.args, a.Value)
	}
	*c.queries = append(*c.queries, q)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// A look-up of one trace goes by the trace index with ?project too. SQLite
// preferred the project index, so each look-up read the whole project: the
// list with ?project&has_errors=1 took 10 s over 9000 traces.
func TestTraceQueries_ProjectDoesNotScanTheProject(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "plan.db")
	db, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.AddFromFS("sentry", migrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}

	const trace = "cccc0000000000000000000000000001"
	seedProject(t, db, "default", "e1", trace)

	var queries []recordedQuery
	rec := sql.OpenDB(recordingDriver{db.Driver(), dsn, &queries})
	rec.SetMaxOpenConns(1)
	t.Cleanup(func() { rec.Close() })

	calls := map[string]func(){
		"MCP traces": func() {
			if res, err := TracesForAgent(rec, TracesQuery{Project: "default"}); err != nil || len(res["data"].([]map[string]any)) != 1 {
				t.Errorf("TracesForAgent: %v %v", res, err)
			}
		},
		"MCP trace": func() {
			if res, err := TraceForAgent(rec, trace, "default", 0); err != nil || res == nil {
				t.Errorf("TraceForAgent: %v %v", res, err)
			}
		},
		"signals": func() {
			if res, _, err := TraceSignals(context.Background(), rec, trace, "default", 0); err != nil || len(res) == 0 {
				t.Errorf("TraceSignals: %v %v", res, err)
			}
		},
	}
	for _, url := range []string{
		"/api/sentry/traces?project=default",
		"/api/sentry/traces?project=default&has_errors=1&service=&sort=duration",
		"/api/sentry/traces/" + trace + "?project=default",
		"/api/sentry/traces/" + trace + "/sequence?project=default",
		"/api/sentry/traces/known?project=default&ids=" + trace,
		"/api/traces/" + trace + "/related?project=default",
		"/api/sentry/logs?project=default&trace_id=" + trace,
		"/api/logs?project=default&trace_id=" + trace,
	} {
		calls[url] = func() {
			if code, body := apiGet(t, rec, url); code != 200 {
				t.Errorf("%s: %d %v", url, code, body)
			}
		}
	}

	for name, call := range calls {
		queries = nil
		call()
		if len(queries) == 0 {
			t.Errorf("%s: no query recorded", name)
		}
		for _, q := range queries {
			// The list itself reads the project's transactions, once.
			list := strings.Contains(q.sql, "JOIN sentry_traces tr") || strings.Contains(q.sql, "COUNT(DISTINCT t.trace_id)")
			for _, step := range queryPlan(t, db, q) {
				if strings.Contains(step, "(project_id=?") && !(list && strings.HasPrefix(step, "SEARCH t USING")) {
					t.Errorf("%s: %q reads the whole project in\n%s", name, step, q.sql)
				}
			}
		}
	}
}

func queryPlan(t *testing.T, db *sql.DB, q recordedQuery) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+q.sql, q.args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, q.sql)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, step)
	}
	return plan
}
