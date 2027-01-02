package ws

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	pathpkg "path"
	"runtime/debug"
	"strings"

	"github.com/buggregator/server/v2/internal/apierror"
)

// rpcRefused are paths the RPC bridge never forwards. Any page can open the
// WebSocket (no CORS there) and the bridged request carries no Origin, so a
// same-origin check in the handler cannot tell it from curl. The UI calls the
// update and release APIs, whatever asks an MCP server, the rules and mocks and
// what sends MQTT messages over fetch only, and never calls /mcp.
var rpcRefused = []string{"/api/update", "/api/smtp/release", "/api/mcp/refresh", "/api/mcp/call", "/api/mcp/repeat", "/api/mcp/rules", "/api/mcp/mocks", "/api/mqtt/publish", "/mcp"}

// MuxRPCHandler routes Centrifugo RPC calls to the HTTP mux.
type MuxRPCHandler struct {
	mux *http.ServeMux
}

func NewMuxRPCHandler(mux *http.ServeMux) *MuxRPCHandler {
	return &MuxRPCHandler{mux: mux}
}

// HandleRPC converts an RPC call (e.g., DELETE api/event/{id}) into
// an HTTP request, executes it against the mux, and returns the response.
func (h *MuxRPCHandler) HandleRPC(method, uri string, data json.RawMessage) (json.RawMessage, error) {
	return h.HandleRPCFrom("", method, uri, data)
}

// HandleRPCFrom is HandleRPC for a call from the WebSocket peer remoteAddr:
// the bridged request carries it as RemoteAddr (the audit log's IP).
func (h *MuxRPCHandler) HandleRPCFrom(remoteAddr, method, uri string, data json.RawMessage) (json.RawMessage, error) {
	// Ensure URI starts with /.
	if !strings.HasPrefix(uri, "/") {
		uri = "/" + uri
	}
	badRequest := func(message string) (json.RawMessage, error) {
		return json.Marshal(map[string]any{
			"code": http.StatusBadRequest,
			"data": apierror.Body(message, http.StatusBadRequest),
		})
	}
	target, err := url.ParseRequestURI(uri)
	if err != nil {
		return badRequest("the address of a call cannot be read")
	}
	// The decoded, cleaned path, as the mux routes it (%75 is "u").
	path := pathpkg.Clean(target.Path)
	for _, p := range rpcRefused {
		if path == p || strings.HasPrefix(path, p+"/") {
			return json.Marshal(map[string]any{
				"code": http.StatusForbidden,
				"data": apierror.Body("not available over the WebSocket", http.StatusForbidden),
			})
		}
	}

	// Parse RPC payload — extract token and build request body.
	var payload map[string]any
	if len(data) > 0 {
		// Read as {}, unreadable data would delete everything on DELETE /api/events.
		if err := json.Unmarshal(data, &payload); err != nil {
			return badRequest("the data of a call is a JSON object")
		}
	}
	if payload == nil {
		payload = make(map[string]any)
	}

	// Extract auth token from payload.
	token, _ := payload["token"].(string)
	delete(payload, "token")

	var body io.Reader = http.NoBody
	if method == "GET" || method == "HEAD" {
		// For GET/HEAD, add payload as query params.
		if len(payload) > 0 {
			params := url.Values{}
			for k, v := range payload {
				params.Set(k, toString(v))
			}
			if target.RawQuery != "" {
				target.RawQuery += "&"
			}
			target.RawQuery += params.Encode()
		}
	} else {
		// For POST/PUT/DELETE, encode as JSON body.
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}

	// Not httptest.NewRequest: it panics on what it cannot parse, and the
	// caller would get no answer.
	req, err := http.NewRequest(method, "/", body)
	if err != nil {
		return badRequest("the method of a call cannot be read")
	}
	req.URL, req.RequestURI = target, target.RequestURI()
	req.Host, req.RemoteAddr = "example.com", "192.0.2.1:1234" // as httptest sets them
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}

	rec := httptest.NewRecorder()
	if !serveRecovered(h.mux, rec, req) {
		return json.Marshal(map[string]any{
			"code": http.StatusInternalServerError,
			"data": apierror.Body("internal server error", http.StatusInternalServerError),
		})
	}

	resp := rec.Result()
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	// Wrap response with status code as the frontend expects.
	var respData any
	_ = json.Unmarshal(respBody, &respData)

	result := map[string]any{
		"code": resp.StatusCode,
		"data": respData,
	}

	return json.Marshal(result)
}

// serveRecovered runs the request and reports false when a handler panicked.
// net/http recovers a handler panic per connection; here the call runs on the
// hub's goroutine, where an unrecovered panic would stop the whole server.
func serveRecovered(h http.Handler, w http.ResponseWriter, r *http.Request) (ok bool) {
	defer func() {
		if p := recover(); p != nil {
			ok = false
			slog.Error("ws rpc: handler panic", "method", r.Method, "path", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
		}
	}()
	h.ServeHTTP(w, r)
	return true
}

func toString(v any) string {
	switch val := v.(type) {
	case string:
		return val
	default:
		b, _ := json.Marshal(val)
		return string(b)
	}
}
