// Package luaplugins turns JSON and XML that no built-in module knows into event
// cards with the user's own Lua files. Every plugin runs in
// a process of its own.
package luaplugins

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/modules/httpdumps"
)

// Type is the event type of every plugin's cards.
const Type = "plugin"

// Of a larger body no plugin hears, it stays an HTTP dump.
const (
	maxBody   = 1 << 20 // JSON
	maxReport = 4 << 20 // XML, and JSON for takes.format "any": a report of many tests, SARIF with its rules
)

const defaultProject = "default"

type Module struct {
	module.BaseModule
	folder  *folder // nil: plugins are off
	workers *workers
	ports   *ports // nil: plugins are off
	dump    module.HTTPIngestionHandler
	store   event.Store
	trying  chan struct{} // holds one per try-out or check at a time

	mcpWrite  bool // mcp.plugin_write
	container bool // the server runs in one

	db          *sql.DB // the history of series, see runs.go
	broadcaster module.Broadcaster
}

// New makes the module for the *.lua files in dir; "" is off: stored cards
// still show and the API says so. dump stores a request whose plugin failed;
// nil when HTTP dumps are off.
func New(dir string, dump module.HTTPIngestionHandler) *Module {
	m := &Module{dump: dump, workers: newWorkers(), trying: make(chan struct{}, 2), mcpWrite: true}
	if dir != "" {
		m.folder = newFolder(dir, m.workers)
		m.ports = newPorts(m.folder)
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

// SetAddress tells the main address of the server, whose interface the ports
// of plugins open on, and the server's own ports, which no plugin gets.
func (m *Module) SetAddress(addr string, own map[string]int) {
	if m.ports != nil {
		m.ports.host, _, _ = net.SplitHostPort(addr)
		m.ports.own = own
	}
}

// Listens reports whether the port of a plugin is open there.
func (m *Module) Listens(port int) bool {
	if m.ports == nil {
		return false
	}
	m.ports.mu.Lock()
	defer m.ports.mu.Unlock()
	for _, p := range m.ports.all {
		if p.ln != nil && p.ln.Addr().(*net.TCPAddr).Port == port {
			return true
		}
	}
	return false
}

// SetEventService: what comes over the ports of plugins is stored with it.
func (m *Module) SetEventService(es module.EventStorer) {
	if m.ports != nil {
		m.ports.events = es
	}
}

// TCPServers opens the ports plugins ask for, after those of the server.
func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.ports == nil || m.ports.events == nil {
		return nil
	}
	return []tcp.ServerConfig{{Name: "plugin ports", Address: "as the plugins say", Starter: m.ports, Optional: true}}
}

// Close closes the ports, stops the helper processes and waits for what is
// being stored.
func (m *Module) Close() {
	if m.ports != nil {
		_ = m.ports.Stop()
		defer m.ports.serving.Wait()
	}
	m.workers.close()
}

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
	return r.Header.Get("X-Buggregator-Detected-Type") == "" && r.ContentLength <= maxReport
}

type payload struct {
	Plugin string `json:"plugin"`
	Error  string `json:"error,omitempty"` // of a message on a port the plugin failed on
	Card
	Request requestInfo `json:"request"`
}

// methodTCP stands for the method in the event of a message on a port.
const methodTCP = "TCP"

type requestInfo struct {
	Method  string              `json:"method"`
	URI     string              `json:"uri"`
	Host    string              `json:"host"`
	Query   map[string]string   `json:"query"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"`
	Bytes   []byte              `json:"bytes,omitempty"` // of a message on a port: exact
}

// Handle returns nil when no plugin takes the request, with the body put
// back for the HTTP dump.
func (h *handler) Handle(r *http.Request) (*event.Incoming, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxReport+1))
	rest := r.Body
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), rest), rest}
	format := bodyFormat(body)
	if err != nil || format == "" {
		return nil, nil
	}

	req := request{Method: r.Method, Path: r.URL.Path, Project: r.Header.Get("X-Buggregator-Project"),
		Query: map[string]string{}, Headers: headerMap(r.Header)}
	req.setBody(format, body)
	if req.Project == "" {
		req.Project = defaultProject
	}
	for k, v := range r.URL.Query() {
		req.Query[k] = v[0]
	}

	entries, _ := h.m.folder.current()
	decoded := sync.OnceValue(func() any { return req.decoded() })
	for _, e := range entries {
		if e.off || e.err != "" || !e.reads(format, len(body)) || e.Takes.miss(req.Method, req.Path, req.Headers, decoded) != "" {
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
			e.fail(res, true, uuid, viaHTTP)
			return inc, err
		case res.Error != "":
			e.fail(res, false, "", viaHTTP)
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
		inc := &event.Incoming{UUID: event.GenerateUUID(), Type: Type, Payload: raw, Project: req.Project}
		if res.HTTPReply != nil {
			inc.Respond = res.HTTPReply.write
		}
		return inc, nil
	}
	return nil, nil
}

// write answers the request. A page a plugin sends must not act as the
// Buggregator page, so it gets the headers of a mock.
func (r *httpReply) write(w http.ResponseWriter) {
	for k, v := range r.Headers {
		w.Header().Set(k, v)
	}
	httpdumps.SetMockSecurityHeaders(w.Header())
	w.WriteHeader(r.Status)
	_, _ = w.Write(r.Body)
}

// decodeBody reads JSON with exact numbers.
func decodeBody(b []byte) any {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	_ = d.Decode(&v)
	return v
}

// bodyFormat says how plugins read a body, of those that may have its size
// (info.reads); "" is not at all. XML is known by its first letter only: a
// broken one is the plugin's, with the reason.
func bodyFormat(b []byte) string {
	t := bytes.TrimLeft(bytes.TrimPrefix(b, bom), " \t\r\n")
	switch {
	case len(b) > maxReport:
		return ""
	case len(t) > 0 && t[0] == '<':
		return formatXML
	case isJSONDocument(b):
		return formatJSON
	}
	return ""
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
