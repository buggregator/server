package ws

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// A handler panic over the RPC bridge answers that call with 500; the bridge
// and the next call keep working.
func TestHandleRPC_RecoversHandlerPanic(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/boom", func(http.ResponseWriter, *http.Request) {
		var s []int
		_ = s[5] // index out of range, as a makeslice/len bug would
	})
	mux.HandleFunc("GET /api/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	h := NewMuxRPCHandler(mux)

	var resp struct {
		Code int `json:"code"`
		Data struct {
			Message string `json:"message"`
			OK      bool   `json:"ok"`
		} `json:"data"`
	}
	raw, err := h.HandleRPC("GET", "api/boom", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Code != http.StatusInternalServerError || resp.Data.Message != "internal server error" {
		t.Errorf("panicking route = %s", raw)
	}

	raw, err = h.HandleRPC("GET", "api/ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Data.Message = ""
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Code != http.StatusOK || !resp.Data.OK {
		t.Errorf("next call = %s", raw)
	}
}

// Any page can open the WebSocket: the bridge must not reach the release of
// a caught email (sends to a real mailbox), however the path is spelled.
func TestHandleRPC_RefusesRelease(t *testing.T) {
	reached := false
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/smtp/release/{uuid}", func(http.ResponseWriter, *http.Request) { reached = true })
	h := NewMuxRPCHandler(mux)
	for _, uri := range []string{"api/smtp/release/m1", "/api/smtp/./release/m1", "/api/smtp/%72elease/m1"} {
		raw, err := h.HandleRPC("POST", uri, json.RawMessage(`{"to":["a@example.com"]}`))
		if err != nil {
			t.Fatal(err)
		}
		var resp struct {
			Code int `json:"code"`
		}
		json.Unmarshal(raw, &resp)
		if resp.Code != http.StatusForbidden {
			t.Errorf("%s: code %d, want 403", uri, resp.Code)
		}
	}
	if reached {
		t.Error("the release handler was reached over RPC")
	}
}

// Nor what asks an MCP server with the person's key.
func TestHandleRPC_RefusesAskingMCP(t *testing.T) {
	reached := false
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/mcp/", func(http.ResponseWriter, *http.Request) { reached = true })
	for _, uri := range []string{"api/mcp/%72efresh", "api/mcp/call", "/api/mcp/./c%61ll", "api/mcp/repeat", "api/mcp/repeat/stop", "api/mcp/repeat/reply", "api/mcp/rules", "api/mcp/mocks"} {
		raw, err := NewMuxRPCHandler(mux).HandleRPC("POST", uri, json.RawMessage(`{"server":"s"}`))
		if err != nil || reached || !strings.Contains(string(raw), "403") {
			t.Errorf("%s: %s %v, reached %v", uri, raw, err, reached)
		}
	}
}

// Nor what sends a message to the person's MQTT broker.
func TestHandleRPC_RefusesMQTTPublish(t *testing.T) {
	reached := false
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/mqtt/", func(http.ResponseWriter, *http.Request) { reached = true })
	for _, uri := range []string{"api/mqtt/publish", "/api/mqtt/%70ublish", "api/mqtt/publish/clear"} {
		raw, err := NewMuxRPCHandler(mux).HandleRPC("POST", uri, json.RawMessage(`{"topic":"a"}`))
		if err != nil || reached || !strings.Contains(string(raw), "403") {
			t.Errorf("%s: %s %v, reached %v", uri, raw, err, reached)
		}
	}
}

// /mcp is not reachable through the RPC bridge: the bridged request has no
// Origin, so its checks would not see the page behind it.
func TestRPC_RefusesMCP(t *testing.T) {
	reached := false
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(http.ResponseWriter, *http.Request) { reached = true })
	h := NewMuxRPCHandler(mux)
	for _, uri := range []string{"mcp", "/mcp", "/./mcp", "/%6dcp"} {
		if _, err := h.HandleRPC("POST", uri, nil); err != nil {
			t.Fatal(err)
		}
		if reached {
			t.Fatalf("%s reached the handler", uri)
		}
	}
}

// Data that is no JSON object must not reach a handler as {}: DELETE
// /api/events takes {} as "delete everything".
func TestHandleRPC_RefusesUnreadableData(t *testing.T) {
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("DELETE /api/events", func(http.ResponseWriter, *http.Request) { calls++ })
	h := NewMuxRPCHandler(mux)
	for data, want := range map[string]int{`["e1"]`: 400, `"e1"`: 400, `5`: 400, `true`: 400, `{"type":`: 400, `null`: 200, ``: 200, `{}`: 200} {
		calls = 0
		raw, err := h.HandleRPC("DELETE", "api/events", json.RawMessage(data))
		var resp struct {
			Code int `json:"code"`
		}
		if err != nil || json.Unmarshal(raw, &resp) != nil || resp.Code != want || calls != 0 != (want == 200) {
			t.Errorf("data %q: %s %v, %d calls, want %d", data, raw, err, calls, want)
		}
	}
}

// The values of a GET reach the handler as they were given, and a call that
// makes no request is answered, not a panic.
func TestHandleRPC_GetValues(t *testing.T) {
	mux := http.NewServeMux()
	var got url.Values
	mux.HandleFunc("GET /api/events", func(_ http.ResponseWriter, r *http.Request) {
		var err error
		if got, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			t.Errorf("query %q: %v", r.URL.RawQuery, err)
		}
	})
	h := NewMuxRPCHandler(mux)
	call := func(method, uri, data string) int {
		t.Helper()
		got = nil
		raw, err := h.HandleRPC(method, uri, json.RawMessage(data))
		var resp struct {
			Code int `json:"code"`
		}
		if err != nil || json.Unmarshal(raw, &resp) != nil {
			t.Fatalf("%s %s %s: %s %v", method, uri, data, raw, err)
		}
		return resp.Code
	}
	for _, q := range []string{"100%", "a b", "a&b=c", "a;b", "a+b", "#1", "%7a", "ошибка"} {
		data, _ := json.Marshal(map[string]any{"q": q, "limit": 5, "token": "t"})
		want := url.Values{"q": {q}, "limit": {"5"}}
		if code := call("GET", "api/events", string(data)); code != http.StatusOK || !reflect.DeepEqual(got, want) {
			t.Errorf("q %q: %d %v", q, code, got)
		}
	}
	want := url.Values{"type": {"sentry"}, "q": {"a&b"}}
	if code := call("GET", "api/events?type=sentry", `{"q":"a&b"}`); code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Errorf("query in the address and in the data: %d %v", code, got)
	}
	for _, c := range [][2]string{{"GET", "api/%zz"}, {"G ET", "api/events"}} {
		if code := call(c[0], c[1], ""); code != http.StatusBadRequest || got != nil {
			t.Errorf("%s %s: %d, want 400", c[0], c[1], code)
		}
	}
}
