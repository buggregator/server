// Package luaplugins turns JSON that no built-in module knows into event
// cards with the user's own Lua files (a trial, off unless plugins.dir is set).
package luaplugins

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
)

// Type is the event type of every plugin's cards.
const Type = "plugin"

// maxBody: a larger body stays an HTTP dump.
const maxBody = 1 << 20

type Module struct {
	module.BaseModule
	runner *runner
	dump   module.HTTPIngestionHandler
}

// New makes the module for the *.lua files in dir. dump stores a request
// whose plugin failed; nil when HTTP dumps are off.
func New(dir string, dump module.HTTPIngestionHandler) *Module {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		slog.Warn("plugins: the folder cannot be read; its plugins work once it is there", "dir", dir, "err", err)
	}
	return &Module{runner: newRunner(dir), dump: dump}
}

func (m *Module) Name() string { return "Lua plugins" }
func (m *Module) Type() string { return Type }

// Close stops the helper process.
func (m *Module) Close() { m.runner.close() }

func (m *Module) HTTPHandler() module.HTTPIngestionHandler { return &handler{m} }
func (m *Module) PreviewMapper() event.PreviewMapper       { return previewMapper{} }

type handler struct{ m *Module }

// Priority: after every built-in module, before the HTTP dump (9999).
func (h *handler) Priority() int { return 9998 }

// Match leaves alone what a client sent to a named type, http-dump included.
func (h *handler) Match(r *http.Request) bool {
	return r.Header.Get("X-Buggregator-Detected-Type") == "" && r.ContentLength <= maxBody
}

type payload struct {
	Plugin string `json:"plugin"`
	Card
	Request requestInfo `json:"request"`
}

type requestInfo struct {
	Method  string              `json:"method"`
	URI     string              `json:"uri"`
	Host    string              `json:"host"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"`
}

// Handle returns nil when no plugin takes the request, with the body put
// back for the HTTP dump.
func (h *handler) Handle(r *http.Request) (*event.Incoming, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	rest := r.Body
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), rest), rest}
	if err != nil || len(body) > maxBody || !isJSONDocument(body) {
		return nil, nil
	}

	req := request{Method: r.Method, Path: r.URL.Path, Project: r.Header.Get("X-Buggregator-Project"),
		Query: map[string]string{}, Headers: map[string]string{}, Body: body}
	for k, v := range r.URL.Query() {
		req.Query[k] = v[0]
	}
	for k, v := range r.Header {
		req.Headers[strings.ToLower(k)] = v[0]
	}

	res := h.m.runner.run(req)
	switch {
	case res.Error != "":
		slog.Warn("plugins: a plugin failed, the request stays an HTTP dump", "plugin", res.Plugin, "err", res.Error)
		return h.dumpWithError(r, res)
	case res.Card == nil:
		return nil, nil
	}

	raw, err := json.Marshal(payload{Plugin: res.Plugin, Card: *res.Card,
		Request: requestInfo{Method: r.Method, URI: r.URL.Path, Host: r.Host, Headers: r.Header, Body: string(body)}})
	if err != nil {
		return nil, err
	}
	return &event.Incoming{UUID: event.GenerateUUID(), Type: Type, Payload: raw, Project: req.Project}, nil
}

func isJSONDocument(b []byte) bool {
	t := bytes.TrimLeft(b, " \t\r\n")
	return len(t) > 0 && (t[0] == '{' || t[0] == '[') && json.Valid(b)
}

// dumpWithError stores the request as the HTTP dump it would be without
// plugins, plus plugin_error.
func (h *handler) dumpWithError(r *http.Request, res frame) (*event.Incoming, error) {
	if h.m.dump == nil {
		return nil, nil
	}
	inc, err := h.m.dump.Handle(r)
	if err != nil || inc == nil {
		return inc, err
	}
	inc.Project = r.Header.Get("X-Buggregator-Project") // as the card would have
	var p map[string]json.RawMessage
	if err := json.Unmarshal(inc.Payload, &p); err != nil {
		return inc, nil
	}
	p["plugin_error"], _ = json.Marshal(map[string]string{"plugin": res.Plugin, "message": res.Error})
	if raw, err := json.Marshal(p); err == nil {
		inc.Payload = raw
	}
	return inc, nil
}

type previewMapper struct{}

// ToPreview is the card without the request.
func (previewMapper) ToPreview(raw json.RawMessage) (json.RawMessage, error) {
	var p map[string]json.RawMessage
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	delete(p, "request")
	return json.Marshal(p)
}

func (previewMapper) ToSearchableText(raw json.RawMessage) string {
	var p payload
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	parts := []string{p.Plugin, p.Title}
	for _, l := range p.Labels {
		parts = append(parts, l.Text)
	}
	return strings.Join(append(parts, p.Request.URI), " ")
}
