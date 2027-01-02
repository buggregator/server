package kinds

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/genai"
	"github.com/buggregator/server/v2/modules/mcpdebug"
	"github.com/buggregator/server/v2/modules/mqtt"
	"github.com/buggregator/server/v2/modules/sentry"
)

func openDB(t *testing.T, modules ...module.Module) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reg := module.NewRegistry()
	for _, m := range modules {
		reg.Register(m)
	}
	if err := reg.Init(db, http.NewServeMux(), storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	return db
}

func exec(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v in %s", err, q)
		}
	}
}

// get is the answer as lines "project kind count last_at".
func get(t *testing.T, db *sql.DB, query string, off ...string) string {
	t.Helper()
	enabled := func(module string) bool { return !slices.Contains(off, module) }
	mux := http.NewServeMux()
	Register(mux, db, enabled, func(h http.Handler) http.Handler { return h })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/kinds"+query, nil))
	var body struct{ Data []Kind }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 || body.Data == nil {
		t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
	}
	var lines []string
	for _, k := range body.Data {
		last := "-"
		if k.LastAt != nil {
			last = *k.LastAt
		}
		lines = append(lines, fmt.Sprintf("%s %s %d %s", k.Project, k.Kind, k.Count, last))
	}
	return strings.Join(lines, "\n")
}

const feedRows = `INSERT INTO events (uuid, type, payload, timestamp, project) VALUES
	('a', 'monolog', '{}', '1766000000.500000', 'shop'), ('b', 'monolog', '{}', '1766000001.000000', 'shop'),
	('c', 'smtp', '{}', '1766000002.000000', 'default')`

func TestKinds(t *testing.T) {
	mcp := mcpdebug.New(mcpdebug.Config{})
	t.Cleanup(mcp.Close)
	talks := mqtt.New(mqtt.Config{})
	t.Cleanup(talks.Close)
	db := openDB(t, sentry.New(), genai.New(nil), mcp, talks)
	if got := get(t, db, ""); got != "" {
		t.Errorf("empty database: %q", got)
	}
	exec(t, db, feedRows,
		`INSERT INTO events (uuid, type, payload, timestamp, project) VALUES ('d', 'mcp', '{}', '1766000009.000000', 'default')`,
		`INSERT INTO events (uuid, type, payload, timestamp, project) VALUES ('q', 'mqtt', '{}', '1766000009.000000', 'default')`,
		`INSERT INTO sentry_transactions (id, event_id, trace_id, transaction_name, start_ts, payload, project_id) VALUES
			('t1', 't1', 'tr1', 'x', '2025-12-17T19:33:20Z', '{}', 'shop'), ('t2', 't2', 'tr1', 'x', '2025-12-17T19:33:21.25Z', '{}', 'shop')`,
		`INSERT INTO sentry_logs (id, level, body, log_ts, project_id) VALUES
			('l1', 'info', 'x', '2025-12-17T19:33:30Z', 'shop'), ('l2', 'info', 'x', '2025-12-17T19:33:20Z', 'other')`,
		`INSERT INTO sentry_metrics (id, name, type, value, metric_ts, project_id) VALUES ('m1', 'n', 'gauge', 1, '2025-12-17T19:33:20Z', 'shop')`,
		`INSERT INTO sentry_feedback (id, project_id, source, received_at) VALUES ('f1', 'shop', 'feedback', '2025-12-17 19:33:20')`,
		`INSERT INTO sentry_queue_jobs (transaction_id, message_id, trace_id, project_id, finished_at) VALUES
			('t1', 'job', 'tr1', 'shop', '2025-12-17T19:33:20Z'), ('t2', 'job', 'tr1', 'shop', '2025-12-17T19:33:22Z')`,
		`INSERT INTO cron_monitors (project_id, slug, source, created_at) VALUES ('shop', 'nightly', 'ping', '2025-12-17T19:33:20.000Z')`,
		`INSERT INTO genai_calls (id, chat_id, source, project, started_at) VALUES ('g1', 'g1', 'proxy', 'default', 1766000000250)`,
		`INSERT INTO mcp_calls (id, project, server_id, source, method, state, started_at, service) VALUES
			('m1', 'default', 's', 'agent', 'tools/call', 'ok', 1766000000250, 0), ('m2', 'other', 's', 'agent', 'ping', 'ok', 1766000000250, 1)`,
		`INSERT INTO mqtt_clients (project, name, transport, source, since, first_at, last_at) VALUES
			('default', 'a', 'tcp', 'app', 1, 1, 1766000000250), ('default', 'b', 'tcp', 'app', 1, 1, 1766000000150)`)

	const shop = `shop crons 1 -
shop feedback 1 2025-12-17T19:33:20.000Z
shop logs 3 2025-12-17T19:33:30.000Z
shop metrics 1 2025-12-17T19:33:20.000Z
shop monolog 2 2025-12-17T19:33:21.000Z
shop queues 1 2025-12-17T19:33:22.000Z
shop traces 1 2025-12-17T19:33:21.250Z`
	const all = `default llm 1 2025-12-17T19:33:20.250Z
default mcp 1 2025-12-17T19:33:20.250Z
default mqtt 2 2025-12-17T19:33:20.250Z
default smtp 1 2025-12-17T19:33:22.000Z
other logs 1 2025-12-17T19:33:20.000Z
` + shop
	for query, want := range map[string]string{"": all, "?project=shop": shop, "?project=nope": ""} {
		if got := get(t, db, query); got != want {
			t.Errorf("%q:\n%s\nwant\n%s", query, got, want)
		}
	}

	// Counting reads indexes only: payloads can be hundreds of megabytes.
	for _, q := range []string{
		`SELECT project, type, COUNT(*), MAX(timestamp) FROM events WHERE type NOT IN ('mcp', 'mqtt') GROUP BY project, type`,
		`SELECT project_id, COUNT(DISTINCT trace_id), MAX(start_ts) FROM sentry_transactions GROUP BY project_id`,
		`SELECT project_id, COUNT(*), MAX(log_ts) FROM sentry_logs GROUP BY project_id`,
		`SELECT project_id, COUNT(*), MAX(metric_ts) FROM sentry_metrics GROUP BY project_id`,
		`SELECT project, COUNT(*), MAX(started_at) FROM genai_calls GROUP BY project`,
		`SELECT project, COUNT(*), MAX(started_at) FROM mcp_calls WHERE service = 0 GROUP BY project`,
		`SELECT project, COUNT(*), MAX(last_at) FROM mqtt_clients GROUP BY project`,
	} {
		var id, parent, unused int
		var step string
		if err := db.QueryRow("EXPLAIN QUERY PLAN "+q).Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(step, "COVERING INDEX") {
			t.Errorf("%q in %s", step, q)
		}
	}
}

// Modules that are off have no tables, or old ones with rows still in them.
func TestKinds_FeedOnly(t *testing.T) {
	db := openDB(t)
	exec(t, db, feedRows,
		`CREATE TABLE sentry_transactions (id TEXT PRIMARY KEY, trace_id TEXT, start_ts TEXT)`,
		`INSERT INTO sentry_transactions VALUES ('t1', 'a', '2025-12-17T19:33:20Z')`)
	const want = `default smtp 1 2025-12-17T19:33:22.000Z
shop monolog 2 2025-12-17T19:33:21.000Z`
	if got := get(t, db, "", "sentry", "genai", "mcp-debug", "mqtt"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
