package sentry

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const userQuery = "SELECT * FROM users WHERE id = %s"

// A service that calls itself, or handles its own messages, sends the inner
// requests in one batch with the outer one: they are no transactions.
func TestNPlusOne_RequestsInsideOneBatch(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		callKind, handlerKind  int
		callAttr, handlerAttrs []string
	}{
		{"http", kindClient, kindServer, []string{"http.request.method=GET", "url.full=http://shop-api/me"}, []string{"http.request.method=GET"}},
		{"queue", 4, 5, []string{"messaging.system=in_memory"}, []string{"messaging.system=in_memory"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupTestDB(t)
			spans := []string{otlpJSONSpan(1, 0, kindServer, "GET /all", "http.request.method=GET")}
			for i := range 6 {
				spans = append(spans,
					otlpJSONSpan(100+i, 1, tt.callKind, "call", tt.callAttr...),
					otlpJSONSpan(200+i, 100+i, tt.handlerKind, "handle", tt.handlerAttrs...),
					otlpJSONSpan(300+i, 200+i, kindClient, "SELECT", "db.system=postgresql", "db.statement="+userQuery))
			}
			postOTLP(t, db, spans...)
			if groups := nPlusOneOf(t, db); len(groups) != 0 {
				t.Errorf("groups %v, want none", groups)
			}
		})
	}
}

// opentelemetry-instrumentation-sqlalchemy and -psycopg2 together write two
// spans for each query, side by side.
func TestNPlusOne_TwoInstrumentations(t *testing.T) {
	for _, tt := range []struct{ queries, groups int }{{3, 0}, {6, 1}} {
		t.Run(fmt.Sprint(tt.queries), func(t *testing.T) {
			db := setupTestDB(t)
			scopes := []string{`{"spans":[` + otlpJSONSpan(1, 0, kindServer, "GET /", "http.request.method=GET") + `]}`}
			for s, scope := range []string{"sqlalchemy", "psycopg2"} {
				var spans []string
				for i := range tt.queries {
					spans = append(spans, otlpJSONSpan(100*(s+1)+i, 1, kindClient, "SELECT", "db.system=postgresql", "db.statement="+userQuery))
				}
				scopes = append(scopes, `{"scope":{"name":"`+scope+`"},"spans":[`+strings.Join(spans, ",")+`]}`)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(`{"resourceSpans":[{"scopeSpans":[`+strings.Join(scopes, ",")+`]}]}`))
			r.Header.Set("Content-Type", "application/json")
			serveOTLP(t, &handler{db: db}, r)
			groups := nPlusOneOf(t, db)
			if len(groups) != tt.groups {
				t.Fatalf("groups %v, want %d", groups, tt.groups)
			}
			if tt.groups == 1 && groups[0].(map[string]any)["count"] != float64(tt.queries) {
				t.Errorf("count %v, want %d", groups[0], tt.queries)
			}
		})
	}
}

// Every span under a span that is its own parent: each is walked once. Only the
// walk is timed; walking up from every span anew takes minutes here.
func TestNPlusOne_LoopOfParents(t *testing.T) {
	const n = 50000
	db := setupTestDB(t)
	if _, err := db.Exec(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < ?)
		INSERT INTO sentry_spans (id, span_id, trace_id, parent_span_id, op)
		SELECT 'id' || i, 's' || i, ?, 's1', 'db' FROM c`, n, testTrace); err != nil {
		t.Fatal(err)
	}
	spans := make([]nPlusOneSpan, n)
	for i := range spans {
		spans[i].SpanID = fmt.Sprintf("s%d", i+1)
	}
	start := time.Now()
	if err := setTransactions(db, spans, testTrace, "", nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
}
