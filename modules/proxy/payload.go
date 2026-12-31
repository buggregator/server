package proxy

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

const maxBodySize = 512 * 1024 // 512KB

// buildHTTPDumpEvent creates an http-dump event from a proxied request/response pair.
// The payload matches the http-dump format with additional "response", "proxy",
// "url" (the whole URL as sent), "proxy_rule" (when a rule matched) and
// "scheme" fields. "scheme" ("http" or "https") is the scheme the client
// used; dumps stored before it was added have none (read them as "http").
func buildHTTPDumpEvent(req *capturedRequest, resp *capturedResponse, durationMs float64, proxyErr string) *event.Incoming {
	b, _ := json.Marshal(DumpPayload(req, resp, durationMs, proxyErr))
	return &event.Incoming{
		UUID:    event.GenerateUUID(),
		Type:    "http-dump",
		Payload: json.RawMessage(b),
	}
}

// CapturedRequest and CapturedResponse are the two sides of an exchange.
type (
	CapturedRequest  = capturedRequest
	CapturedResponse = capturedResponse
)

// DumpPayload is the payload of buildHTTPDumpEvent; the replay of a dump
// stores its exchange the same way. resp is nil when there was no answer.
func DumpPayload(req *capturedRequest, resp *capturedResponse, durationMs float64, proxyErr string) map[string]any {
	headers := make(map[string][]string)
	for k, v := range req.Headers {
		headers[k] = v
	}

	query := make(map[string]any)
	for k, v := range req.Query {
		if len(v) == 1 {
			query[k] = v[0]
		} else {
			query[k] = v
		}
	}

	payload := map[string]any{
		"received_at": time.Now().Format("2006-01-02 15:04:05"),
		"host":        req.Host,
		"scheme":      req.Scheme,
		"proxy":       true,
		"duration_ms": durationMs,
		"request": map[string]any{
			"method":  req.Method,
			"uri":     req.URI,
			"headers": headers,
			"body":    truncateBody(decodedBody(req.Body, req.Headers)),
			"query":   query,
			"post":    map[string]any{},
			"cookies": map[string]string{},
			"files":   []any{},
		},
	}

	if req.URL != "" {
		payload["url"] = req.URL
	}
	if req.Rule != nil {
		payload["proxy_rule"] = req.Rule
	}

	if proxyErr != "" {
		payload["error"] = proxyErr
	}

	if resp != nil {
		response := ResponsePayload(resp.StatusCode, resp.Headers, resp.Body)
		if resp.Cut != nil {
			response["cut"] = resp.Cut
		}
		payload["response"] = response
	}

	return payload
}

type capturedRequest struct {
	Method  string
	URL     string // the whole URL as sent, "" = unknown
	URI     string
	Host    string
	Scheme  string
	Headers http.Header
	Query   map[string][]string
	Body    []byte
	Rule    map[string]any // the proxy rule that matched, nil = none
}

// requestURL is u as the client wrote it, without the default port CONNECT
// adds and without credentials.
func requestURL(u *url.URL) string {
	c := *u
	c.User = nil
	if (c.Scheme == "https" && c.Port() == "443") || (c.Scheme == "http" && c.Port() == "80") {
		c.Host = strings.TrimSuffix(c.Host, ":"+c.Port())
	}
	return c.String()
}

type capturedResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	Cut        *Cut // nil = the whole answer reached the client
}

// Who cut an answer.
const (
	CutByServer = "server" // the real API broke off
	CutByClient = "client" // the client left
)

// Cut is the "cut" field of a dump's "response": the answer broke off in the
// middle, and "body" is the part that had arrived.
type Cut struct {
	By    string `json:"by"`
	Error string `json:"error"`
}

// ResponsePayload is the "response" field of a dump: the status, the
// headers and the body decoded for reading (see decodedBody), capped. The
// mock server's proxy_to rules store forwarded answers the same way.
func ResponsePayload(status int, headers http.Header, body []byte) map[string]any {
	h := make(map[string][]string, len(headers))
	for k, v := range headers {
		h[k] = v
	}
	return map[string]any{
		"status_code": status,
		"headers":     h,
		"body":        truncateBody(decodedBody(body, headers)),
	}
}

// MaxCapturedBody is how much of a body a dump keeps (more is marked
// truncated).
const MaxCapturedBody = maxBodySize

// truncateBody caps body at maxBodySize and marks it as truncated.
func truncateBody(body []byte) string {
	if len(body) <= maxBodySize {
		return string(body)
	}
	return string(body[:maxBodySize]) + "\n[truncated]"
}
