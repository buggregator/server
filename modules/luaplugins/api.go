package luaplugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// The page of plugins: what is loaded, what failed, a dry run, saving and
// switching. The MCP tools call the same functions.

type listing struct {
	Enabled bool   `json:"enabled"`
	Dir     string `json:"dir"`
	API     int    `json:"api"`
	Kept    *bool  `json:"kept,omitempty"`  // plugins survive a new container; not known: left out
	Error   string `json:"error,omitempty"` // the folder cannot be read
	Plugins []view `json:"plugins"`
}

type view struct {
	Name    string `json:"name"`
	State   string `json:"state"` // ok, error, paused, stopped, off
	Error   string `json:"error"`
	Process string `json:"process"` // asleep, idle, running
	info
	Listen      *listenView `json:"listen,omitempty"`
	PausedUntil *time.Time  `json:"paused_until,omitempty"`
	ModifiedAt  time.Time   `json:"modified_at"`
	Taken       int         `json:"taken"`
	Failed      int         `json:"failed"`
	LastTakenAt *time.Time  `json:"last_taken_at"`
	LastError   *lastError  `json:"last_error"`
	// Of one plugin only.
	Source   *string    `json:"source,omitempty"`
	Versions *[]version `json:"versions,omitempty"`
}

func (m *Module) view(e *entry) view {
	v := view{Name: e.name, State: "ok", Process: e.doing.Load().(string), info: e.info, ModifiedAt: e.modified.UTC()}
	if v.Warnings == nil {
		v.Warnings = []string{}
	}
	why, until := e.halted()
	port, notOpen := m.ports.status(e)
	v.Listen = port
	switch {
	case e.off:
		v.State, v.Error = "off", e.err
	case e.err != "":
		v.State, v.Error = "error", e.err
	case notOpen != "":
		v.State, v.Error = "error", notOpen
	case why != "" && until.IsZero():
		v.State, v.Error = "stopped", why
	case why != "":
		until = until.UTC()
		v.State, v.Error, v.PausedUntil = "paused", why, &until
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	v.Taken, v.Failed, v.LastError = e.taken, e.failed, e.lastError
	if !e.lastTaken.IsZero() {
		at := e.lastTaken.UTC()
		v.LastTakenAt = &at
	}
	return v
}

func (m *Module) list() listing {
	out := listing{API: apiVersion, Plugins: []view{}}
	if m.folder == nil {
		return out
	}
	entries, dirErr := m.folder.current()
	out.Kept = m.kept()
	out.Enabled, out.Dir, out.Error = true, m.folder.dir, dirErr
	for _, e := range entries {
		out.Plugins = append(out.Plugins, m.view(e))
	}
	return out
}

// apiError is a refusal with its HTTP status.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func refuse(status int, format string, args ...any) error {
	return &apiError{status, fmt.Sprintf(format, args...)}
}

func (m *Module) find(name string) (*entry, error) {
	if m.folder != nil {
		entries, _ := m.folder.current()
		for _, e := range entries {
			if e.name == name {
				return e, nil
			}
		}
	}
	return nil, refuse(http.StatusNotFound, "no plugin %q", name)
}

// get is one plugin with its text, or the text of an earlier version.
func (m *Module) get(name, version string) (view, error) {
	e, err := m.find(name)
	if err != nil {
		return view{}, err
	}
	v := m.view(e)
	versions := m.folder.versions(name)
	v.Source, v.Versions = &e.source, &versions
	if version != "" {
		src, err := m.folder.versionSource(name, version)
		if err != nil {
			return view{}, refuse(http.StatusNotFound, "the plugin %q has no version %q", name, version)
		}
		v.Source = &src
	}
	return v, nil
}

var errOff = refuse(http.StatusConflict, "plugins are switched off (plugins.enabled, PLUGINS_ENABLED)")

type tryInput struct {
	Source string `json:"source,omitempty" jsonschema:"Text of the plugin file to try"`
	Name   string `json:"name,omitempty" jsonschema:"Instead of source: try this saved plugin. With source: the name it runs under"`
	Event  string `json:"event" jsonschema:"uuid of a stored http-dump or plugin event whose request the plugin gets (http_list, events_list)"`
}

type tryResult struct {
	Taken      bool      `json:"taken"`
	Why        string    `json:"why"` // what did not hold
	Card       *Card     `json:"card"`
	Error      string    `json:"error"`
	Warnings   []string  `json:"warnings"`
	Reply      *tryReply `json:"reply,omitempty"`
	DurationMs float64   `json:"duration_ms"`
}

// tryReply is what the sender of a request would get; Body is shown as text.
type tryReply struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

var errTryPort = refuse(http.StatusUnprocessableEntity, "a plugin with listen cannot be tried yet: save it and send something to its port")

// try runs a plugin on a stored request and stores nothing. Its text comes
// from outside, so it gets a process of its own that ends with it.
func (m *Module) try(ctx context.Context, in tryInput) (*tryResult, error) {
	if m.folder == nil {
		return nil, errOff
	}
	switch {
	case in.Source == "" && in.Name == "":
		return nil, refuse(http.StatusUnprocessableEntity, "give source or name")
	case len(in.Source) > maxFile:
		return nil, refuse(http.StatusUnprocessableEntity, "source is over %d KB", maxFile>>10)
	case in.Name != "" && checkName(in.Name) != nil:
		return nil, refuse(http.StatusUnprocessableEntity, "%v", checkName(in.Name))
	case in.Source == "":
		e, err := m.find(in.Name)
		if err != nil {
			return nil, err
		}
		in.Source = e.source
	case in.Name == "":
		in.Name = "plugin"
	}
	ev, err := m.store.FindByUUID(ctx, in.Event)
	if err != nil && !errors.Is(err, event.ErrNotFound) {
		return nil, err
	}
	if ev == nil {
		return nil, refuse(http.StatusNotFound, "no event %q", in.Event)
	}
	req, err := storedRequest(ev)
	if err != nil {
		return nil, err
	}

	out := &tryResult{Warnings: []string{}}
	refused := false
	if err := m.trial(ctx, func(w *process) { refused = !out.run(w, in, req, m.workers.limit) }); err != nil {
		return nil, err
	}
	if refused {
		return nil, errTryPort
	}
	return out, nil
}

// trial runs f with a process of its own, a few at a time.
func (m *Module) trial(ctx context.Context, f func(w *process)) error {
	select {
	case m.trying <- struct{}{}:
		defer func() { <-m.trying }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return m.workers.once(f)
}

// run is false for a plugin that reads a port, not requests.
func (out *tryResult) run(w *process, in tryInput, req *request, limit time.Duration) bool {
	res := w.do(job{Name: in.Name, Source: in.Source}, limit)
	if out.Error = res.Error; res.Info == nil {
		return true
	}
	if res.Info.Listen != nil {
		return false
	}
	out.Warnings = append(out.Warnings, res.Info.Warnings...)
	if out.Why = res.Info.Takes.miss(req.Method, req.Path, req.Headers, func() any { return decodeBody(req.Body) }); out.Why != "" {
		return true
	}
	start := time.Now()
	res = w.do(job{Name: in.Name, Source: in.Source, Request: req}, limit)
	out.DurationMs = float64(time.Since(start).Microseconds()) / 1000
	out.Taken, out.Card, out.Error = res.parsing, res.Card, res.Error
	out.Warnings = append(out.Warnings, res.Warnings...)
	if !out.Taken && out.Error == "" {
		out.Why = "match"
	}
	if r := res.HTTPReply; r != nil {
		out.Reply = &tryReply{r.Status, r.Headers, strings.ToValidUTF8(string(r.Body), "\uFFFD")}
	}
	return true
}

// storedRequest is the request of a stored event as a plugin would get it.
func storedRequest(ev *event.Event) (*request, error) {
	var p struct {
		Request *struct {
			Method  string                     `json:"method"`
			URI     string                     `json:"uri"`
			Query   map[string]json.RawMessage `json:"query"`
			Headers http.Header                `json:"headers"`
			Body    string                     `json:"body"`
		} `json:"request"`
	}
	if ev.Type != Type && ev.Type != "http-dump" {
		return nil, refuse(http.StatusUnprocessableEntity, "the event is a %s, not an http-dump or plugin event", ev.Type)
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.Request == nil {
		return nil, refuse(http.StatusUnprocessableEntity, "the event holds no readable request")
	}
	body := []byte(p.Request.Body)
	if len(body) > maxBody || !isJSONDocument(body) {
		return nil, refuse(http.StatusUnprocessableEntity, "the event's body is not a JSON object or list of at most %d KB", maxBody>>10)
	}
	path, _, _ := strings.Cut(p.Request.URI, "?")
	req := &request{Method: p.Request.Method, Path: path, Project: ev.Project,
		Query: map[string]string{}, Headers: headerMap(p.Request.Headers), Body: body}
	for k, raw := range p.Request.Query { // one value, or a list of them
		var one string
		var many []string
		if json.Unmarshal(raw, &one) == nil {
			req.Query[k] = one
		} else if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
			req.Query[k] = many[0]
		}
	}
	return req, nil
}

type saveInput struct {
	Name      string `json:"name" jsonschema:"Small letters, digits, - and _, at most 64; the file becomes <name>.lua"`
	Source    string `json:"source" jsonschema:"Text of the plugin file"`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"Replace the plugin of this name; its old text stays among its versions. Default false"`
}

// saved is the answer to a save.
type saved struct {
	view
	Kept *bool  `json:"kept,omitempty"`
	Note string `json:"note,omitempty"`
}

// save checks a plugin and writes it into the folder: one that does not load
// never replaces one that works.
func (m *Module) save(ctx context.Context, in saveInput) (saved, error) {
	if m.folder == nil {
		return saved{}, errOff
	}
	if err := checkName(in.Name); err != nil {
		return saved{}, refuse(http.StatusUnprocessableEntity, "%v", err)
	}
	if len(in.Source) > maxFile {
		return saved{}, refuse(http.StatusUnprocessableEntity, "source is over %d KB", maxFile>>10)
	}
	var res result
	if err := m.trial(ctx, func(w *process) { res = w.do(job{Name: in.Name, Source: in.Source}, m.workers.limit) }); err != nil {
		return saved{}, err
	}
	if res.Info == nil {
		return saved{}, refuse(http.StatusUnprocessableEntity, "not saved, the plugin does not load: %s", res.Error)
	}
	if err := m.written(m.folder.save(in.Name, in.Source, in.Overwrite)); err != nil {
		return saved{}, err
	}
	slog.Info("plugins: saved", "plugin", in.Name)
	v, err := m.now(in.Name)
	out := saved{view: v, Kept: m.kept()}
	if out.Kept != nil && !*out.Kept {
		out.Note = notKept
	}
	return out, err
}

func (m *Module) now(name string) (view, error) {
	e, err := m.find(name)
	if err != nil {
		return view{}, err
	}
	return m.view(e), nil
}

// written takes in a change of the folder; a failed one gets its status.
func (m *Module) written(err error) error {
	m.folder.changed()
	m.ports.sync()
	switch {
	case errors.Is(err, errExists):
		return refuse(http.StatusConflict, "%v", err)
	case errors.Is(err, fs.ErrNotExist):
		return refuse(http.StatusNotFound, "the plugin is not there any more")
	case errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS):
		return refuse(http.StatusForbidden, "the plugins folder %s cannot be written: %v", m.folder.dir, err)
	}
	return err
}

func (m *Module) turn(name string, on bool) (view, error) {
	e, err := m.find(name)
	if err != nil {
		return view{}, err
	}
	if err := m.written(m.folder.turn(e, on)); err != nil {
		return view{}, err
	}
	slog.Info("plugins: switched", "plugin", name, "on", on)
	return m.now(name)
}

func (m *Module) remove(name string) error {
	e, err := m.find(name)
	if err != nil {
		return err
	}
	return m.written(m.folder.remove(e))
}

// RegisterRoutes keeps the store; the routes need the API's auth.
func (m *Module) RegisterRoutes(_ *http.ServeMux, store event.Store) { m.store = store }

// RegisterProtectedRoutes adds the API behind the API auth.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	h := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.Handle(pattern, protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v, err := fn(r)
			status := http.StatusOK
			if err != nil {
				status = http.StatusInternalServerError
				var refused *apiError
				if errors.As(err, &refused) {
					status = refused.status
				}
				v = map[string]string{"error": err.Error()}
			}
			if v == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		})))
	}
	h("GET /api/plugins", func(*http.Request) (any, error) { return m.list(), nil })
	h("GET /api/plugins/{name}", func(r *http.Request) (any, error) { return m.get(r.PathValue("name"), r.URL.Query().Get("version")) })
	h("POST /api/plugins/try", func(r *http.Request) (any, error) {
		var in tryInput
		if err := readInput(r, &in); err != nil {
			return nil, err
		}
		return m.try(r.Context(), in)
	})
	h("POST /api/plugins", func(r *http.Request) (any, error) {
		var in saveInput
		if err := readInput(r, &in); err != nil {
			return nil, err
		}
		return m.save(r.Context(), in)
	})
	h("POST /api/plugins/{name}/on", func(r *http.Request) (any, error) { return m.turn(r.PathValue("name"), true) })
	h("POST /api/plugins/{name}/off", func(r *http.Request) (any, error) { return m.turn(r.PathValue("name"), false) })
	h("DELETE /api/plugins/{name}", func(r *http.Request) (any, error) { return nil, m.remove(r.PathValue("name")) })
}

func readInput(r *http.Request, in any) error {
	// Escaped, a file of the largest size takes more than its size.
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*maxFile)).Decode(in); err != nil {
		return refuse(http.StatusBadRequest, "the request is not readable JSON: %v", err)
	}
	return nil
}
