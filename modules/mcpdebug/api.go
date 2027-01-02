package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
	"github.com/buggregator/server/v2/internal/waitapi"
)

const (
	// searchIn is how many of the newest calls a search looks at.
	searchIn    = 20_000
	callsPerRun = 50
)

func (m *Module) registerAPI(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	answer := func(f func(r *http.Request) (any, error)) http.Handler {
		return protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v, err := f(r)
			if err != nil {
				writeError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if goesOn, ok := v.(accepted); ok {
				w.WriteHeader(http.StatusAccepted)
				v = map[string]any(goesOn)
			}
			_, _ = w.Write(append(marshal(v), '\n'))
		}))
	}
	mux.Handle("GET /api/mcp/status", answer(m.status))
	mux.Handle("GET /api/mcp/runs", answer(m.listRuns))
	mux.Handle("GET /api/mcp/calls", answer(m.listCalls))
	mux.Handle("GET /api/mcp/calls/{id}", answer(m.getCall))
	mux.Handle("GET /api/mcp/calls/{id}/inside", answer(m.getInside))
	mux.Handle("GET /api/mcp/runs/{id}/timeline", answer(m.getTimeline))
	mux.Handle("DELETE /api/mcp/calls", answer(m.clearCalls))
	mux.Handle("GET /api/mcp/servers", answer(m.listServers))
	mux.Handle("GET /api/mcp/servers/{id}", answer(m.getServer))
	mux.Handle("GET /api/mcp/servers/{id}/starts", answer(m.listStarts))
	mux.Handle("GET /api/mcp/servers/{id}/signins", answer(m.listSignIns))
	mux.Handle("PUT /api/mcp/servers/{id}", answer(m.putServer))
	mux.Handle("DELETE /api/mcp/servers/{id}", answer(m.deleteServer))
	mux.Handle("GET /api/mcp/servers/{id}/tools", answer(m.getList(tools)))
	mux.Handle("GET /api/mcp/servers/{id}/resources", answer(m.getList(resources)))
	mux.Handle("GET /api/mcp/servers/{id}/prompts", answer(m.getList(prompts)))
	mux.Handle("GET /api/mcp/servers/{id}/versions", answer(m.listVersions))
	mux.Handle("GET /api/mcp/servers/{id}/compare", answer(m.compareVersions))
	mux.Handle("POST /api/mcp/refresh", answer(m.refresh))
	mux.Handle("POST /api/mcp/call", answer(m.stored(m.callTool)))
	mux.Handle("POST /api/mcp/repeat", answer(m.stored(m.repeat)))
	mux.Handle("POST /api/mcp/repeat/stop", answer(m.stored(m.stopCall)))
	mux.Handle("POST /api/mcp/repeat/reply", answer(m.stored(m.replyTo)))
	mux.Handle("GET /api/mcp/problems", answer(m.listProblems))
	mux.Handle("POST /api/mcp/problems/mute", answer(m.muteProblem))
	mux.Handle("GET /api/mcp/rules", answer(m.listRules))
	mux.Handle("POST /api/mcp/rules", answer(m.addRule))
	mux.Handle("PUT /api/mcp/rules/{id}", answer(m.putRule))
	mux.Handle("DELETE /api/mcp/rules/{id}", answer(m.deleteRule))
	mux.Handle("GET /api/mcp/mocks", answer(m.listMocks))
	mux.Handle("POST /api/mcp/mocks", answer(m.addMock))
	mux.Handle("GET /api/mcp/mocks/{name}", answer(m.getMock))
	mux.Handle("PUT /api/mcp/mocks/{name}", answer(m.putMock))
	mux.Handle("DELETE /api/mcp/mocks/{name}", answer(m.deleteMock))
	mux.Handle("GET /api/mcp/wait", protect(http.HandlerFunc(m.waitCall)))
	mux.Handle("GET /api/mcp/calls/{id}/answer", protect(http.HandlerFunc(m.downloadAnswer)))
}

// accepted is an answer about something that goes on.
type accepted map[string]any

// stored answers when what f did is in the database: a page asks for the call
// at once.
func (m *Module) stored(f func(r *http.Request) (any, error)) func(r *http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		v, err := f(r)
		m.rec.queue.Flush()
		return v, err
	}
}

// inputError is a query that cannot be read.
type inputError string

func (e inputError) Error() string { return string(e) }

type notFoundError string

func (e notFoundError) Error() string { return string(e) }

// conflictError is a change that what there is does not allow.
type conflictError string

func (e conflictError) Error() string { return string(e) }

func writeError(w http.ResponseWriter, err error) {
	var bad inputError
	var missing notFoundError
	var conflict conflictError
	var asked *askError
	code := http.StatusInternalServerError
	switch {
	case errors.As(err, &asked):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(asked.status())
		_, _ = w.Write(append(marshal(apierror.With(asked.text, asked.status(), "reason", asked.reason)), '\n'))
		return
	case errors.As(err, &bad):
		code = http.StatusBadRequest
	case errors.As(err, &missing):
		code = http.StatusNotFound
	case errors.As(err, &conflict):
		code = http.StatusConflict
	}
	apierror.Write(w, err.Error(), code)
}

// stamp is a time as the API writes it: RFC 3339 with milliseconds.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

// orNull is null for "".
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (m *Module) status(r *http.Request) (any, error) {
	var calls, persons, servers int
	var last sql.NullInt64
	if err := m.db.QueryRowContext(r.Context(), `SELECT (SELECT COUNT(*) FROM mcp_calls WHERE service = 0 AND source = 'agent'),
		(SELECT COUNT(*) FROM mcp_calls WHERE service = 0 AND source != 'agent'), (SELECT COUNT(*) FROM mcp_servers),
		(SELECT started_at FROM mcp_calls WHERE service = 0 AND source = 'agent' ORDER BY started_at DESC LIMIT 1)`).Scan(&calls, &persons, &servers, &last); err != nil {
		return nil, err
	}
	_, on, err := m.ruleItems(r.Context())
	if err != nil {
		return nil, err
	}
	content, forward := "keep", m.cfg.Forward
	if m.cfg.Names {
		content = "names"
	}
	if forward == "" {
		forward = "any"
	}
	var lastCall any
	if last.Valid {
		lastCall = stamp(time.UnixMilli(last.Int64))
	}
	return map[string]any{
		"enabled": true, "content": content, "calls": calls, "person_calls": persons, "servers": servers, "dropped": m.rec.queue.Dropped(),
		"last_call_at": lastCall, "slow_ms": m.cfg.SlowMs, "forward": forward,
		"repeat": !m.cfg.NoRepeat && m.client != nil, "rules_on": on,
		"base_url": baseURL(r),
	}, nil
}

// baseURL and a name are the address of a server for agents.
func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/mcp/"
}

func callJSON(c *callRow) map[string]any {
	kept := func(s string) any {
		if !c.Content {
			return nil
		}
		return orNull(s)
	}
	var failure, progress any
	if c.Error != "" || c.ErrorCode != nil || isFailed(c.State) {
		failure = map[string]any{"code": c.ErrorCode, "text": kept(c.Error)}
	}
	if c.Progress != nil {
		progress = map[string]any{"done": c.Progress, "total": c.ProgressTotal, "message": kept(c.ProgressText)}
	}
	return map[string]any{
		"id": c.ID, "run_id": orNull(c.RunID), "project": c.Project,
		"server": map[string]any{"id": c.ServerID, "name": c.ServerName, "transport": c.Transport},
		"method": c.Method, "name": orNull(c.Name), "source": c.Source, "service": c.Service,
		"state": c.State, "error": failure, "http_status": c.HTTPStatus,
		"started_at": stamp(c.Started), "duration_ms": c.DurationMs, "bytes_in": c.BytesIn, "bytes_out": c.BytesOut,
		"rounds": c.Rounds, "progress": progress, "args_start": kept(c.ArgsStart), "answer_start": kept(c.AnswerStart),
		"changed": raw(c.Changed), "content": c.Content,
	}
}

func clientJSON(name, title, version string) any {
	if name == "" && version == "" {
		return nil
	}
	return map[string]any{"name": name, "title": orNull(title), "version": orNull(version)}
}

func runJSON(r *runRow) map[string]any {
	servers := r.Servers
	if servers == nil {
		servers = []string{}
	}
	return map[string]any{
		"id": r.ID, "title": r.Title, "by": r.By, "client": clientJSON(r.Client, r.ClientTitle, r.ClientVersion),
		"project": r.Project, "started_at": stamp(r.Started), "duration_ms": r.Last.Sub(r.Started).Milliseconds(),
		"calls_total": r.Calls, "failed": r.Failed, "servers": servers, "trace_id": orNull(r.TraceID), "chat_id": orNull(r.ChatID),
	}
}

const callSelect = `SELECT c.id, c.project, c.server_id, COALESCE(s.name, ''), COALESCE(s.transport, ''), c.run_id, c.service, c.source, c.method, c.name, c.state,
	c.error_code, c.error, c.http_status, c.started_at, c.duration_ms, c.bytes_in, c.bytes_out, c.rounds, c.progress, c.progress_total, c.progress_text,
	c.client, c.client_title, c.client_version, c.protocol, c.trace_id, c.span_id, c.trace_by, c.tool_use_id, c.args_hash, c.content, c.args_start, c.answer_start, c.ended_us, c.end_seq, c.answer_chars, c.answer_twice, c.changed
	FROM mcp_calls c LEFT JOIN mcp_servers s ON s.id = c.server_id`

func scanCall(row interface{ Scan(...any) error }) (*callRow, error) {
	c := &callRow{}
	var started int64
	var ended, seq sql.NullInt64
	err := row.Scan(&c.ID, &c.Project, &c.ServerID, &c.ServerName, &c.Transport, &c.RunID, &c.Service, &c.Source, &c.Method, &c.Name, &c.State,
		&c.ErrorCode, &c.Error, &c.HTTPStatus, &started, &c.DurationMs, &c.BytesIn, &c.BytesOut, &c.Rounds, &c.Progress, &c.ProgressTotal, &c.ProgressText,
		&c.Client, &c.ClientTitle, &c.ClientVersion, &c.Protocol, &c.TraceID, &c.SpanID, &c.TraceBy, &c.ToolUseID, &c.ArgsHash, &c.Content, &c.ArgsStart, &c.AnswerStart, &ended, &seq, &c.AnswerChars, &c.AnswerTwice, &c.Changed)
	c.Started = time.UnixMilli(started)
	if ended.Valid {
		c.Ended = time.UnixMicro(ended.Int64)
	}
	c.EndSeq = seq.Int64
	return c, err
}

func (m *Module) calls(ctx context.Context, query string, args ...any) ([]*callRow, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []*callRow{}
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

// conditions are parts of a WHERE with their arguments.
type conditions struct {
	list []string
	args []any
}

func (c *conditions) add(cond string, args ...any) {
	c.list, c.args = append(c.list, cond), append(c.args, args...)
}

func (c *conditions) and() string { return strings.Join(c.list, " AND ") }

// callFilters are the filters on calls that both lists share: server, client,
// state, tool, trace_id and q. The table of the calls is c.
func (m *Module) callFilters(q url.Values) (*conditions, error) {
	f := &conditions{}
	if v := strings.TrimSpace(q.Get("server")); v != "" {
		f.add(`c.server_id IN (SELECT id FROM mcp_servers WHERE id = ? OR name = ?)`, v, v)
	}
	if v := strings.TrimSpace(q.Get("client")); v != "" {
		f.add(`c.client = ?`, v)
	}
	if v := strings.TrimSpace(q.Get("tool")); v != "" {
		f.add(`c.name = ?`, v)
	}
	if v := strings.ToLower(strings.TrimSpace(q.Get("trace_id"))); v != "" {
		f.add(`c.trace_id = ? AND c.trace_id != ''`, v)
	}
	switch v := q.Get("state"); v {
	case "":
	case "failed":
		f.add(`c.state IN ` + failedStates)
	case "slow":
		f.add(`(c.duration_ms >= ? OR c.state = 'running' AND c.started_at <= ?)`, m.cfg.SlowMs, time.Now().UnixMilli()-int64(m.cfg.SlowMs))
	default:
		return nil, inputError("state must be failed or slow")
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		text := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v) + "%"
		f.add(`c.started_at >= COALESCE((SELECT started_at FROM mcp_calls WHERE service = 0 ORDER BY started_at DESC LIMIT 1 OFFSET ?), 0)`, searchIn)
		f.add(`(c.name LIKE ? ESCAPE '\' OR c.error LIKE ? ESCAPE '\' OR c.args_start LIKE ? ESCAPE '\' OR c.answer_start LIKE ? ESCAPE '\')`, text, text, text, text)
	}
	return f, nil
}

// cursor is a place in a list, newest first: the time and the id.
type cursor struct {
	T int64  `json:"t"`
	I string `json:"i"`
}

func (c cursor) String() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func page(q url.Values) (limit int, before *cursor, err error) {
	limit = 20
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 {
			return 0, nil, inputError("limit must be a number from 1 to 100")
		}
		limit = min(limit, 100)
	}
	if v := q.Get("before"); v != "" {
		before = &cursor{}
		raw, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil || json.Unmarshal(raw, before) != nil {
			return 0, nil, inputError("before must be meta.next of the page before")
		}
	}
	return limit, before, nil
}

func pageMeta(more bool, next cursor) map[string]any {
	meta := map[string]any{"next": nil, "has_more": more}
	if more {
		meta["next"] = next.String()
	}
	return meta
}

func (m *Module) listCalls(r *http.Request) (any, error) {
	q := r.URL.Query()
	limit, before, err := page(q)
	if err != nil {
		return nil, err
	}
	f, err := m.callFilters(q)
	if err != nil {
		return nil, err
	}
	switch q.Get("service") {
	case "", "0":
		f.add(`c.service = 0`)
	case "1":
		f.add(`c.service = 1`)
	default:
		return nil, inputError("service must be 0 or 1")
	}
	if v := strings.TrimSpace(q.Get("project")); v != "" {
		f.add(`c.project = ?`, v)
	}
	if v := strings.TrimSpace(q.Get("run")); v != "" {
		f.add(`c.run_id = ? AND c.run_id != ''`, v)
	}
	if before != nil {
		f.add(`(c.started_at, c.id) < (?, ?)`, before.T, before.I)
	}
	list, err := m.calls(r.Context(), callSelect+` WHERE `+f.and()+` ORDER BY c.started_at DESC, c.id DESC LIMIT ?`, append(f.args, limit+1)...)
	if err != nil {
		return nil, err
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	var next cursor
	data := make([]any, len(list))
	for i, c := range list {
		data[i], next = callJSON(c), cursor{c.Started.UnixMilli(), c.ID}
	}
	return map[string]any{"data": data, "meta": pageMeta(more, next)}, nil
}

func (m *Module) listRuns(r *http.Request) (any, error) {
	q := r.URL.Query()
	limit, before, err := page(q)
	if err != nil {
		return nil, err
	}
	filter, err := m.callFilters(q)
	if err != nil {
		return nil, err
	}
	f := &conditions{}
	f.add(`1 = 1`)
	if v := strings.TrimSpace(q.Get("project")); v != "" {
		f.add(`r.project = ?`, v)
	}
	if before != nil {
		f.add(`(r.last_at, r.id) < (?, ?)`, before.T, before.I)
	}
	filtered := len(filter.list) > 0
	if filtered {
		f.add(`EXISTS (SELECT 1 FROM mcp_calls c WHERE c.run_id = r.id AND c.run_id != '' AND `+filter.and()+`)`, filter.args...)
	}
	rows, err := m.db.QueryContext(r.Context(), `SELECT `+runColumns+` FROM mcp_runs r WHERE `+f.and()+` ORDER BY r.last_at DESC, r.id DESC LIMIT ?`, append(f.args, limit+1)...)
	if err != nil {
		return nil, err
	}
	runs, err := scanRuns(rows)
	if err != nil {
		return nil, err
	}
	more := len(runs) > limit
	if more {
		runs = runs[:limit]
	}
	var next cursor
	data := make([]any, len(runs))
	filter.add(`c.run_id = ? AND c.run_id != ''`)
	for i, run := range runs {
		item := runJSON(run)
		next = cursor{run.Last.UnixMilli(), run.ID}
		data[i] = item
		if q.Get("calls") == "0" {
			continue
		}
		args := append(append([]any{}, filter.args...), run.ID)
		calls, err := m.calls(r.Context(), callSelect+` WHERE `+filter.and()+` ORDER BY c.started_at DESC, c.id DESC LIMIT ?`, append(args, callsPerRun)...)
		if err != nil {
			return nil, err
		}
		// Not by calls_total: the oldest may be deleted.
		left := 0
		if len(calls) == callsPerRun {
			if err := m.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mcp_calls c WHERE `+filter.and(), args...).Scan(&left); err != nil {
				return nil, err
			}
			left -= len(calls)
		}
		inside := make([]any, len(calls))
		for j, c := range calls {
			inside[j] = callJSON(c)
		}
		item["calls"], item["calls_more"] = inside, left
	}
	return map[string]any{"data": data, "meta": pageMeta(more, next)}, nil
}

func (m *Module) clearCalls(r *http.Request) (any, error) {
	// Without a project it cannot read, it would delete the calls of all.
	q, err := waitapi.Query(r)
	if err != nil {
		return nil, inputError(err.Error())
	}
	project := strings.TrimSpace(q.Get("project"))
	m.forgetSignIns(project)
	m.rec.forget(project)
	m.own.leave(func(o *ownCall) bool { return o.waiting && (project == "" || o.c.Project == project) })
	m.rec.queue.Flush()
	return map[string]any{"status": true}, nil
}
