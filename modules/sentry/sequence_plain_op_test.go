package sentry

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An OpenTelemetry client span with a plain op ("queue", "db") that a span of
// another service names as its parent is a call to that service, as in 2.23.0.
func TestOTLP_PlainOpCallsTheServiceThatAnswered(t *testing.T) {
	for name, attrs := range map[string][]string{
		"queue, new name attribute": {"messaging.system=rabbitmq", "messaging.destination.name=orders", "messaging.operation.type=send"},
		"queue, old name attribute": {"messaging.system=rabbitmq", "messaging.destination=orders"},
		"db":                        {"db.system=clickhouse", "db.name=shop"},
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			for service, spans := range map[string][]string{
				"shop":   {otlpJSONSpan(1, 0, kindServer, "POST /orders", "http.request.method=POST"), otlpJSONSpan(2, 1, kindClient, "call", attrs...)},
				"mailer": {otlpJSONSpan(3, 2, kindInternal, "answer")},
			} {
				r := httptest.NewRequest("POST", "/v1/traces", strings.NewReader(fmt.Sprintf(
					`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":%q}}]},"scopeSpans":[{"spans":[%s]}]}]}`,
					service, strings.Join(spans, ","))))
				r.Header.Set("Content-Type", "application/json")
				if rec := serveOTLP(t, &handler{db: db}, r); rec.Code != http.StatusOK {
					t.Fatalf("OTLP answer %d: %s", rec.Code, rec.Body)
				}
			}
			_, body := apiGet(t, db, "/api/sentry/traces/"+testTrace+"/sequence")
			calls, _ := body["calls"].([]any)
			if len(calls) != 1 || calls[0].(map[string]any)["to"] != "mailer" {
				t.Errorf("calls %v, want one to mailer", calls)
			}
		})
	}
}
