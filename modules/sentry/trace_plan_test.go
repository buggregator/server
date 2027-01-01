package sentry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"regexp"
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

func (c recordingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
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
	payload := []byte(`{"event_id": "job", "type": "transaction", "transaction": "SendReport",
		"start_timestamp": 1.0, "timestamp": 2.0,
		"contexts": {"trace": {"trace_id": "` + trace + `", "span_id": "job", "op": "queue.process",
			"data": {"messaging.message.id": "job-1"}}}}`)
	var job Transaction
	if err := json.Unmarshal(payload, &job); err != nil {
		t.Fatal(err)
	}
	if _, err := storeTransaction(db, &job, payload, "default"); err != nil {
		t.Fatal(err)
	}

	// A trace whose root has not come: has_root looks it up in the other projects.
	const child = "cccc0000000000000000000000000002"
	if err := storeSpansV2(db, []RawSpan{{SpanID: "c", ParentSpanID: "p", TraceID: child, IsSegment: true}}, nil, "worker"); err != nil {
		t.Fatal(err)
	}

	var queries []recordedQuery
	rec := sql.OpenDB(recordingDriver{db.Driver(), dsn, &queries})
	rec.SetMaxOpenConns(1)
	t.Cleanup(func() { rec.Close() })

	calls := map[string]func(){
		"MCP traces": func() {
			if res, err := TracesForAgent(t.Context(), rec, TracesQuery{Project: "default"}); err != nil || len(res["data"].([]map[string]any)) != 1 {
				t.Errorf("TracesForAgent: %v %v", res, err)
			}
		},
		"MCP trace": func() {
			if res, err := TraceForAgent(rec, trace, "default", 0); err != nil || res == nil {
				t.Errorf("TraceForAgent: %v %v", res, err)
			}
		},
		"signals": func() {
			if res, _, err := TraceSignals(context.Background(), rec, trace, "default", 0, nil); err != nil || len(res) == 0 {
				t.Errorf("TraceSignals: %v %v", res, err)
			}
			tree, err := ReadTraceTree(context.Background(), rec, trace)
			if err != nil || len(tree.Rows) == 0 {
				t.Fatalf("ReadTraceTree: %v %v", tree, err)
			}
			if res, _, err := TraceSignals(context.Background(), rec, trace, "", 0, []string{tree.Rows[0].ID}); err != nil || len(res) != 1 {
				t.Errorf("TraceSignals of one: %v %v", res, err)
			}
		},
	}
	for _, url := range []string{
		"/api/sentry/traces?project=default",
		"/api/sentry/traces?project=default&has_errors=1&service=&sort=duration",
		"/api/traces?project=default&ids=" + trace,
		"/api/sentry/traces/" + trace + "?project=default",
		"/api/sentry/traces?project=worker",
		"/api/sentry/traces/" + child + "?project=worker",
		"/api/sentry/traces/" + trace + "/sequence?project=default",
		"/api/sentry/traces/known?project=default&ids=" + trace,
		"/api/traces/" + trace + "/related?project=default",
		"/api/sentry/logs?project=default&trace_id=" + trace,
		"/api/logs?project=default&trace_id=" + trace,
		"/api/sentry/metrics?project=default&trace_id=" + trace,
		"/api/sentry/metrics/names?project=default&trace_id=" + trace,
		"/api/sentry/queues/jobs/job-1?project=default",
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
			// The list itself reads the project's transactions, once; with
			// ?ids it has no need to.
			list := !strings.HasPrefix(name, "/api/traces?") &&
				(strings.Contains(q.sql, "JOIN sentry_traces tr") || strings.Contains(q.sql, "COUNT(DISTINCT t.trace_id)"))
			for _, step := range queryPlan(t, db, q) {
				if strings.Contains(step, "(project_id=?") && !(list && strings.HasPrefix(step, "SEARCH t USING")) {
					t.Errorf("%s: %q reads the whole project in\n%s", name, step, q.sql)
				}
				if table := scannedTable(step, q.sql); table != "" && table != "sentry_queue_jobs" {
					t.Errorf("%s: %q reads all of %s in\n%s", name, step, table, q.sql)
				}
			}
		}
	}
}

// A metric asked by name goes by the index on name and time with ?project too:
// by the project's, a chart of one metric read every metric of the project.
func TestMetricQueries_NameDoesNotReadTheProject(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "plan.db")
	db, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("sentry", migrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	var queries []recordedQuery
	rec := sql.OpenDB(recordingDriver{db.Driver(), dsn, &queries})
	rec.SetMaxOpenConns(1)
	t.Cleanup(func() { rec.Close() })

	const period = "&from=2025-12-10T00:00:00Z&to=2025-12-20T00:00:00Z"
	for _, url := range []string{
		"/api/sentry/metrics?project=shop&name=m1",
		"/api/sentry/metrics?project=shop&name=m1" + period,
		"/api/sentry/metrics/names?project=shop&name=m1" + period,
		"/api/sentry/metrics/series?project=shop&name=m1" + period,
		"/api/sentry/metrics/series?project=shop&name=m1&name=m2" + period,
	} {
		queries = nil
		if code, body := apiGet(t, rec, url); code != 200 {
			t.Errorf("%s: %d %v", url, code, body)
		}
		read := false
		for _, q := range queries {
			for _, step := range queryPlan(t, db, q) {
				if !strings.Contains(step, " sentry_metrics") {
					continue
				}
				read = true
				if !strings.Contains(step, "idx_sentry_metrics_name_ts (name=?") {
					t.Errorf("%s: %q in\n%s", url, step, q.sql)
				}
			}
		}
		if !read {
			t.Errorf("%s: no metric was looked up", url)
		}
	}
}

var sentryTableRef = regexp.MustCompile(`(?i)\b(sentry_\w+)(?:\s+(?:AS\s+)?(\w+))?`)

// scannedTable is the sentry_ table a plan step reads from end to end, by an
// index or not, or "". A plan names a table by its alias in the query.
// sentry_queue_jobs has no trace index: a trace reads it whole, and it holds
// one row per attempt of a job.
func scannedTable(step, query string) string {
	rest, ok := strings.CutPrefix(step, "SCAN ")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, " ")
	if strings.HasPrefix(name, "sentry_") {
		return name
	}
	for _, ref := range sentryTableRef.FindAllStringSubmatch(query, -1) {
		if ref[2] == name {
			return ref[1]
		}
	}
	return ""
}

func TestScannedTable(t *testing.T) {
	const query = `SELECT 1 FROM sentry_logs l JOIN sentry_spans AS s ON s.trace_id = l.trace_id, j`
	for step, want := range map[string]string{
		"SCAN sentry_logs": "sentry_logs",
		"SCAN l":           "sentry_logs",
		"SCAN s USING COVERING INDEX idx_sentry_spans_trace": "sentry_spans",
		"SCAN j": "",
		"SEARCH l USING INDEX idx_sentry_logs_trace (trace_id=?)": "",
	} {
		if got := scannedTable(step, query); got != want {
			t.Errorf("%s: %q, want %q", step, got, want)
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
