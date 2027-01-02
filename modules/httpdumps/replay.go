package httpdumps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/proxy"
)

// Replay sends a captured request again, with changes if asked, and stores
// the exchange as a new HTTP dump with "replayed_from". Where it may connect
// to is the http_replay option, the same any/public/off modes and dial-time
// address check as mocks_proxy_to.

const (
	replayTimeout = 60 * time.Second
	maxReplayBody = 10 << 20
)

var errReplayOff = errors.New("replay is off (http_replay: off)")

// ReplayInput is what to change in the captured request. A field left out
// keeps the captured value.
type ReplayInput struct {
	URL    string `json:"url,omitempty" jsonschema:"Send to this URL instead: a full http(s) URL with path and query. Required for a request that was sent to Buggregator itself (not through its proxy)"`
	Method string `json:"method,omitempty" jsonschema:"Send with this method instead"`
	// A null value removes the header.
	Headers map[string]*string `json:"headers,omitempty" jsonschema:"Headers to set over the captured ones; null removes a header"`
	Body    *string            `json:"body,omitempty" jsonschema:"Send this body instead"`
}

// ReplayResult is the answer to a replayed request. Error is set, and the
// status is 0, when there was no answer.
type ReplayResult struct {
	UUID       string              `json:"uuid"` // the new HTTP dump
	StatusCode int                 `json:"status_code"`
	Headers    map[string][]string `json:"headers"`
	Body       string              `json:"body"`
	DurationMs float64             `json:"duration_ms"`
	Error      string              `json:"error,omitempty"`
}

// ReplayError lists what is wrong with a replay: field → message.
type ReplayError map[string]string

func (e ReplayError) Error() string {
	for _, k := range []string{"url", "method", "headers", "body"} {
		if v, ok := e[k]; ok {
			return "cannot replay: " + k + ": " + v
		}
	}
	return "cannot replay"
}

// SetReplayTo sets where a replay may connect to: MockProxyAny (default),
// MockProxyPublic or MockProxyOff.
func (m *Module) SetReplayTo(mode string) { m.replayClient = newMockProxyClient(mode) }

// replayRequest applies in to the dump.
func replayRequest(ctx context.Context, d *dumpRequest, in ReplayInput) (*http.Request, string, error) {
	target := strings.TrimSpace(in.URL)
	if target == "" {
		if d.Direct {
			return nil, "", ReplayError{"url": "is required: this request was sent to Buggregator itself, not through its proxy"}
		}
		target = d.URL
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", ReplayError{"url": "must be a full http or https URL, like https://api.example.com/users?page=2"}
	}
	if u.User != nil {
		return nil, "", ReplayError{"url": "must not hold credentials: set the Authorization header"}
	}
	u.Fragment = ""

	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = d.Method
	}
	body := d.Body
	if in.Body != nil {
		body = *in.Body
	} else if d.BodyLost != "" {
		return nil, "", ReplayError{"body": d.BodyLost + "; give the body to send"}
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(body))
	if err != nil {
		return nil, "", ReplayError{"method": err.Error()}
	}
	if body == "" {
		req.Body = http.NoBody
	}
	req.Header = sendable(withoutOwnHeaders(d.Headers))
	for k, v := range in.Headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, " :\r\n") {
			return nil, "", ReplayError{"headers": fmt.Sprintf("invalid header name %q", k)}
		}
		switch {
		case v == nil:
			req.Header.Del(k)
		case strings.ContainsAny(*v, "\r\n"):
			return nil, "", ReplayError{"headers": fmt.Sprintf("header %s: value has a line break", k)}
		case strings.EqualFold(k, "Host"):
			req.Host = *v
		default:
			req.Header.Set(k, *v)
		}
	}
	if where := proxy.MaskedKey(req.Header, req.URL, d.URLMasked); where != "" {
		return nil, "", ReplayError{"headers": "the API key of a request to a model provider is stored masked: give the key again (" + where + "), or remove it"}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "") // keep Go from adding its own
	}
	return req, body, nil
}

// replay sends the stored request again.
func (m *Module) replay(ctx context.Context, uuid string, in ReplayInput) (*ReplayResult, error) {
	if m.replayClient == nil {
		return nil, errReplayOff
	}
	d, err := loadDump(ctx, m.db, uuid)
	if err != nil {
		return nil, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, replayTimeout)
	defer cancel()
	req, body, err := replayRequest(sendCtx, d, in)
	if err != nil {
		return nil, err
	}

	headers := req.Header.Clone()
	if v, ok := headers["User-Agent"]; ok && len(v) == 1 && v[0] == "" {
		delete(headers, "User-Agent")
	}
	captured := &proxy.CapturedRequest{
		Method: req.Method, URL: req.URL.String(), URI: req.URL.Path, Host: req.URL.Host,
		Scheme: req.URL.Scheme, Headers: headers, Query: req.URL.Query(), Body: []byte(body),
	}

	start := time.Now()
	res := &ReplayResult{Headers: map[string][]string{}}
	var answer *proxy.CapturedResponse
	resp, err := m.replayClient.Do(req)
	if err == nil {
		defer resp.Body.Close()
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, proxy.MaxCapturedBody+1))
		if readErr != nil {
			res.Error = "reading the answer: " + readErr.Error()
		}
		answer = &proxy.CapturedResponse{StatusCode: resp.StatusCode, Headers: resp.Header, Body: raw}
	} else {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		res.Error = err.Error()
	}
	res.DurationMs = float64(time.Since(start).Milliseconds())

	// The caller gives the key again: it is masked here too.
	proxy.MaskKeysLike(captured, d.Headers, d.URL, d.ModelCall)
	payload := proxy.DumpPayload(captured, answer, res.DurationMs, res.Error)
	// It did not go through the proxy.
	delete(payload, "proxy")
	payload["replayed_from"] = uuid
	if answer != nil {
		stored := payload["response"].(map[string]any)
		res.StatusCode, res.Headers, res.Body = answer.StatusCode, stored["headers"].(map[string][]string), stored["body"].(string)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	inc := &event.Incoming{UUID: event.GenerateUUID(), Type: "http-dump", Project: d.Project, Payload: raw}
	// Stored even when the caller has gone: the request was sent.
	if err := m.HandleIncoming(context.WithoutCancel(ctx), inc); err != nil {
		slog.Warn("http replay: failed to store the exchange", "err", err)
	} else {
		res.UUID = inc.UUID
	}
	return res, nil
}

// registerReplayAPI adds replay and export behind the API auth.
func (m *Module) registerReplayAPI(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	mux.Handle("POST /api/http-dump/{uuid}/replay", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// JSON only: a cross-site form or text/plain POST (no preflight) must
		// not make the server send requests.
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			mockJSON(w, http.StatusUnsupportedMediaType, apierror.Body("Content-Type must be application/json", 415))
			return
		}
		var in ReplayInput
		// An empty body repeats the request as it was.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReplayBody)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			mockJSON(w, http.StatusBadRequest, apierror.Body("invalid JSON body", 400))
			return
		}
		res, err := m.replay(r.Context(), r.PathValue("uuid"), in)
		if err != nil {
			dumpFail(w, err)
			return
		}
		mockJSON(w, http.StatusOK, res)
	})))
	mux.Handle("GET /api/http-dumps/export", protect(http.HandlerFunc(m.serveExport)))
}

func dumpFail(w http.ResponseWriter, err error) {
	var rerr ReplayError
	code := http.StatusInternalServerError
	switch {
	case errors.As(err, &rerr):
		mockJSON(w, http.StatusUnprocessableEntity, apierror.With(err.Error(), 422, "errors", rerr))
		return
	case errors.Is(err, errDumpNotFound):
		code = http.StatusNotFound
	case errors.Is(err, errReplayOff):
		code = http.StatusForbidden
	case errors.Is(err, errExportInput):
		code = http.StatusBadRequest
	}
	mockJSON(w, code, apierror.Body(err.Error(), code))
}
