package mcp_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sentry_event lists a chained error thrown first, then its cause, though
// Sentry sends the chain oldest first.
func TestMCP_SentryEventChainOrder(t *testing.T) {
	db, store, reg := setupDB(t)
	body := `{"event_id":"chain-mcp-1","level":"error","platform":"php","exception":{"values":[
		{"type":"RuntimeException","value":"Gateway timeout","mechanism":{"type":"chained","handled":true}},
		{"type":"PaymentDeclinedException","value":"Card declined","mechanism":{"type":"generic","handled":false}}]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/default/store", io.NopCloser(strings.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	uuid := ingestViaHandler(t, reg, store, req)
	session := connectMCP(t, db, store)

	var ev struct {
		Exceptions []struct {
			Type string `json:"type"`
		} `json:"exceptions"`
	}
	if err := json.Unmarshal([]byte(callTool(t, session, "sentry_event", map[string]any{"uuid": uuid})), &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Exceptions) != 2 || ev.Exceptions[0].Type != "PaymentDeclinedException" || ev.Exceptions[1].Type != "RuntimeException" {
		t.Errorf("exceptions %+v, want the thrown one first", ev.Exceptions)
	}
}
