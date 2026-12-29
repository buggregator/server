package sentry

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Spans whose op is plain "db", "cache" or "queue" (GitHub issue #621). The
// attributes are what opentelemetry-python 1.46 (psycopg2, sqlalchemy,
// sqlite3, redis instrumentations) and sentry-python 2.78 send.

func TestClassifySpan_PlainOps(t *testing.T) {
	for _, tt := range []struct {
		name          string
		span          RawSpan
		peer, address string
	}{
		{"sentry-python", RawSpan{Op: "db", Data: SpanData{"db.system": "postgresql", "db.name": "shop", "server.address": "pg"}}, "db", "pg"},
		{"otel", RawSpan{Op: "db", Data: SpanData{"db.system": "postgresql", "db.name": "shop", "net.peer.name": "pg"}}, "db", "shop"},
		{"otel, no database name", RawSpan{Op: "db", Data: SpanData{"db.system": "redis", "net.peer.name": "cache-1"}}, "db", "cache-1"},
		{"otel, new names", RawSpan{Op: "db", Data: SpanData{"db.system.name": "postgresql", "db.namespace": "shop", "server.address": "pg"}}, "db", "pg"},
		{"otel, new names without a host", RawSpan{Op: "db", Data: SpanData{"db.system.name": "postgresql", "db.namespace": "shop"}}, "db", "shop"},
		{"otel sqlite", RawSpan{Op: "db", Data: SpanData{"db.system": "sqlite"}}, "db", "sqlite"},
		{"nothing named", RawSpan{Op: "db"}, "db", ""},
		{"cache", RawSpan{Op: "cache", Data: SpanData{"server.address": "redis"}}, "cache", "redis"},
		{"queue", RawSpan{Op: "queue", Data: SpanData{"messaging.destination.name": "orders"}}, "queue", "orders"},
		{"another word", RawSpan{Op: "dbt", Data: SpanData{"server.address": "x"}}, "unknown", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if peer, address := classifySpan(tt.span); peer != tt.peer || address != tt.address {
				t.Errorf("got %q %q, want %q %q", peer, address, tt.peer, tt.address)
			}
		})
	}
}

func TestSpanQuery(t *testing.T) {
	const q = "SELECT * FROM items WHERE order_id = %s"
	for _, tt := range []struct{ name, op, source, desc, attrs, want string }{
		{"db.* keeps its description", "db.sql.query", "sentry", "COMMIT", `{"db.statement":"other text"}`, "COMMIT"},
		{"sentry description", "db", "sentry", q, `{"db.system":"postgresql"}`, q},
		{"sentry connect", "db", "sentry", "connect", ``, ""},
		{"otel statement", "db", "otel", "SELECT", `{"db.system":"postgresql","db.statement":"` + q + `"}`, q},
		{"otel query text", "db", "otel", "SELECT shop", `{"db.system.name":"postgresql","db.query.text":"` + q + `"}`, q},
		{"otel name alone", "db", "otel", "SELECT shop", `{"db.system":"postgresql"}`, ""},
		{"start transaction", "db", "otel", "START", `{"db.system":"mysql","db.statement":"START TRANSACTION"}`, ""},
		{"named savepoint", "db", "sentry", "SAVEPOINT s1_x1", ``, ""},
		{"rollback to savepoint", "db", "sentry", "rollback to savepoint s1", ``, ""},
		{"commit;", "db", "sentry", "COMMIT ;", ``, ""},
		{"column that starts like one", "db", "sentry", "select commit from builds", ``, "select commit from builds"},
		{"otel masked key", "db", "otel", "GET", `{"db.system":"redis","db.statement":"GET ?"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := spanQuery(tt.op, tt.source, tt.desc, tt.attrs); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

const testTrace = "0af7651916cd43dd8448eb211c80319c"

// otlpJSONSpan is one span; attrs are "key=value".
func otlpJSONSpan(id, parent int, kind int, name string, attrs ...string) string {
	var list []string
	for _, a := range attrs {
		k, v, _ := strings.Cut(a, "=")
		list = append(list, fmt.Sprintf(`{"key":%q,"value":{"stringValue":%q}}`, k, v))
	}
	p := ""
	if parent != 0 {
		p = fmt.Sprintf(`"parentSpanId":"%016x",`, parent)
	}
	return fmt.Sprintf(`{"traceId":%q,"spanId":"%016x",%s"kind":%d,"name":%q,"startTimeUnixNano":"%d","endTimeUnixNano":"%d","attributes":[%s]}`,
		testTrace, id, p, kind, name, 1795195095000000000+id*1000000, 1795195095000500000+id*1000000, strings.Join(list, ","))
}

func postOTLP(t *testing.T, db *sql.DB, spans ...string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(
		`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"shop-api"}}]},"scopeSpans":[{"spans":[`+strings.Join(spans, ",")+`]}]}]}`))
	r.Header.Set("Content-Type", "application/json")
	if rec := serveOTLP(t, &handler{db: db}, r); rec.Code != http.StatusOK {
		t.Fatalf("OTLP answer %d: %s", rec.Code, rec.Body)
	}
}

func nPlusOneOf(t *testing.T, db *sql.DB) []any {
	t.Helper()
	code, body := apiGet(t, db, "/api/sentry/traces/"+testTrace)
	if code != http.StatusOK {
		t.Fatalf("trace: %d", code)
	}
	return body["n_plus_one"].([]any)
}

const kindInternal, kindServer, kindClient = 1, 2, 3

func TestOTLP_DatabaseSpans(t *testing.T) {
	pg := []string{"db.system=postgresql", "db.name=shop"}
	query := func(id, parent int, text string) string {
		return otlpJSONSpan(id, parent, kindClient, "SELECT", append(pg, "db.statement="+text)...)
	}

	t.Run("a repeated query", func(t *testing.T) {
		db := setupTestDB(t)
		// The queries run inside a span of the application.
		spans := []string{
			otlpJSONSpan(1, 0, kindServer, "GET /orders", "http.request.method=GET"),
			otlpJSONSpan(2, 1, kindInternal, "load items"),
		}
		for i := range 6 {
			spans = append(spans, query(10+i, 2, "SELECT * FROM items WHERE order_id = %s"))
		}
		postOTLP(t, db, spans...)

		groups := nPlusOneOf(t, db)
		if len(groups) != 1 {
			t.Fatalf("groups %v, want 1", groups)
		}
		g := groups[0].(map[string]any)
		if g["query"] != "SELECT * FROM items WHERE order_id = %s" || g["count"] != 6.0 || g["transaction_id"] == nil {
			t.Errorf("group %v", g)
		}
		_, m := apiGet(t, db, "/api/sentry/service-map?window=all")
		edges := m["edges"].([]any)
		if len(edges) != 1 {
			t.Fatalf("edges %v, want 1", edges)
		}
		if e := edges[0].(map[string]any); e["source"] != "shop-api" || e["target"] != "shop" || e["op_type"] != "db" || e["request_count"] != 6.0 {
			t.Errorf("edge %v", e)
		}
	})

	t.Run("different queries with one span name", func(t *testing.T) {
		db := setupTestDB(t)
		spans := []string{otlpJSONSpan(1, 0, kindServer, "GET /report", "http.request.method=GET")}
		for i := range 6 {
			spans = append(spans, query(10+i, 1, fmt.Sprintf("SELECT col_%c FROM items", 'a'+i)),
				otlpJSONSpan(20+i, 1, kindClient, "connect", pg...))
		}
		postOTLP(t, db, spans...)
		if groups := nPlusOneOf(t, db); len(groups) != 0 {
			t.Errorf("groups %v, want none", groups)
		}
	})

	t.Run("one query in each request of a trace", func(t *testing.T) {
		db := setupTestDB(t)
		spans := []string{otlpJSONSpan(1, 0, kindInternal, "nightly job")}
		for i := range 6 {
			spans = append(spans, query(20+i, 10+i, "SELECT * FROM users WHERE id = %s"))
			// Another process: its server span comes in a batch of its own.
			postOTLP(t, db, otlpJSONSpan(10+i, 1, kindServer, "GET /me", "http.request.method=GET"))
		}
		postOTLP(t, db, spans...)
		if groups := nPlusOneOf(t, db); len(groups) != 0 {
			t.Errorf("groups %v, want none", groups)
		}
	})
}

// A client span that reads or acknowledges a message is no call to the queue.
func TestOTLP_QueueReadIsNoCall(t *testing.T) {
	db := setupTestDB(t)
	q := []string{"messaging.system=rabbitmq", "messaging.destination.name=orders"}
	postOTLP(t, db,
		otlpJSONSpan(1, 0, kindInternal, "worker"),
		otlpJSONSpan(2, 1, kindClient, "receive orders", append(q, "messaging.operation.type=receive")...),
		otlpJSONSpan(3, 1, kindClient, "ack orders", append(q, "messaging.operation.type=settle")...),
		otlpJSONSpan(4, 1, kindClient, "send orders", append(q, "messaging.operation.type=send")...),
	)
	_, body := apiGet(t, db, "/api/sentry/traces/"+testTrace+"/sequence")
	calls, _ := body["calls"].([]any)
	if len(calls) != 1 || calls[0].(map[string]any)["description"] != "send orders" {
		t.Errorf("calls %v, want the send only", calls)
	}
}
