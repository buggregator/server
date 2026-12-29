// Package luaplugins turns JSON that no built-in module knows into event
// cards with the user's own Lua files. Every plugin runs in
// a process of its own.
package luaplugins

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
)

// Type is the event type of every plugin's cards.
const Type = "plugin"

// maxBody: a larger body stays an HTTP dump.
const maxBody = 1 << 20

type Module struct {
	module.BaseModule
	folder  *folder // nil: plugins are off
	workers *workers
	dump    module.HTTPIngestionHandler
	store   event.Store
	trying  chan struct{} // holds one per try-out or check at a time

	mcpWrite  bool // mcp.plugin_write
	container bool // the server runs in one
}

// New makes the module for the *.lua files in dir; "" is off: stored cards
// still show and the API says so. dump stores a request whose plugin failed;
// nil when HTTP dumps are off.
func New(dir string, dump module.HTTPIngestionHandler) *Module {
	m := &Module{dump: dump, workers: newWorkers(), trying: make(chan struct{}, 2), mcpWrite: true}
	if dir != "" {
		m.folder = newFolder(dir, m.workers)
		if _, err := m.folder.scan(); err != nil {
			slog.Warn("plugins: the folder cannot be read; its plugins work once it can", "dir", dir, "err", err)
		}
	}
	return m
}

func (m *Module) Name() string { return "Lua plugins" }
func (m *Module) Type() string { return Type }

// SetMCPWrite turns the MCP tools that change plugins on or off. Default: on.
func (m *Module) SetMCPWrite(on bool) { m.mcpWrite = on }

// SetContainer tells that the server runs in a container.
func (m *Module) SetContainer(on bool) { m.container = on }

// Close stops the helper processes.
func (m *Module) Close() { m.workers.close() }

func (m *Module) HTTPHandler() module.HTTPIngestionHandler {
	if m.folder == nil {
		return nil
	}
	return &handler{m}
}

func (m *Module) PreviewMapper() event.PreviewMapper { return previewMapper{} }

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
	Query   map[string]string   `json:"query"`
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
		Query: map[string]string{}, Headers: headerMap(r.Header), Body: body}
	if req.Project == "" {
		req.Project = "default"
	}
	for k, v := range r.URL.Query() {
		req.Query[k] = v[0]
	}

	entries, _ := h.m.folder.current()
	decoded := sync.OnceValue(func() any { return decodeBody(body) })
	for _, e := range entries {
		if e.off || e.err != "" || e.Takes.miss(req.Method, req.Path, req.Headers, decoded) != "" {
			continue
		}
		res := e.call(&req)
		switch {
		case res.Error != "" && (e.Takes != nil || res.parsing):
			slog.Warn("plugins: a plugin failed, the request stays an HTTP dump", "plugin", e.name, "err", res.Error)
			inc, err := h.dumpWithError(r, e.name, res.Error)
			uuid := ""
			if inc != nil {
				uuid = inc.UUID
			}
			e.fail(res, true, uuid)
			return inc, err
		case res.Error != "":
			e.fail(res, false, "")
			continue
		}
		e.ok(res.Card != nil)
		if res.Card == nil {
			continue
		}
		raw, err := json.Marshal(payload{Plugin: e.name, Card: *res.Card, Request: requestInfo{Method: r.Method,
			URI: r.URL.Path, Host: r.Host, Query: req.Query, Headers: r.Header, Body: string(body)}})
		if err != nil {
			return nil, err
		}
		return &event.Incoming{UUID: event.GenerateUUID(), Type: Type, Payload: raw, Project: req.Project}, nil
	}
	return nil, nil
}

// decodeBody reads JSON with exact numbers.
func decodeBody(b []byte) any {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	_ = d.Decode(&v)
	return v
}

func isJSONDocument(b []byte) bool {
	t := bytes.TrimLeft(b, " \t\r\n")
	return len(t) > 0 && (t[0] == '{' || t[0] == '[') && json.Valid(b)
}

// dumpWithError stores the request as the HTTP dump it would be without
// plugins, plus plugin_error.
func (h *handler) dumpWithError(r *http.Request, plugin, message string) (*event.Incoming, error) {
	if h.m.dump == nil {
		return nil, nil
	}
	// In the project the card would have. The dump looks there for an event
	// with the same replace key, and leaves this header out of the event.
	project := r.Header.Get("X-Buggregator-Project")
	r.Header.Set("X-Buggregator-Detected-Project", project)
	inc, err := h.m.dump.Handle(r)
	if err != nil || inc == nil {
		return inc, err
	}
	inc.Project = project
	var p map[string]json.RawMessage
	if err := json.Unmarshal(inc.Payload, &p); err != nil {
		return inc, nil
	}
	p["plugin_error"], _ = json.Marshal(map[string]string{"plugin": plugin, "message": message})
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
