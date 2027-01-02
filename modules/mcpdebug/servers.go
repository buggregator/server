package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

// find is the server behind /mcp/{name}: its address, and the address as it
// may be shown.
func (m *Module) find(name string) (s *server, address *url.URL, shown string) {
	m.rec.mu.Lock()
	defer m.rec.mu.Unlock()
	if s = m.servers[name]; s == nil {
		return nil, nil, ""
	}
	return s, s.url, s.row.Target
}

// restoreAdded puts the servers added over the API back behind /mcp/{name}. A
// name the file has is the file's; the address waits until it is not.
func (m *Module) restoreAdded(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT project, name, url FROM mcp_servers WHERE url != '' ORDER BY first_seen, id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var added []*server
	for rows.Next() {
		var c ServerConfig
		if err := rows.Scan(&c.Project, &c.Name, &c.URL); err != nil {
			return err
		}
		if m.servers[c.Name] != nil {
			slog.Warn("mcp-debug: an added server is left out, its name is taken", "name", c.Name, "project", c.Project)
			continue
		}
		s, err := newAdded(c, m.cfg.Names)
		if err != nil {
			slog.Warn("mcp-debug: an added server is left out", "name", c.Name, "err", err)
			continue
		}
		added = append(added, s)
		m.servers[c.Name] = s
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close() // the database may have one connection
	for _, s := range added {
		if _, err := m.loadServer(ctx, &s.row); err != nil {
			return err
		}
		s.told = s.row.face
		if err := saveServer(ctx, m.db, &s.row); err != nil {
			return err
		}
	}
	return nil
}

func newAdded(c ServerConfig, names bool) (*server, error) {
	s, err := newServer(c, names)
	if err == nil {
		s.row.Source, s.row.URL, s.row.ID = "api", c.URL, newID()
	}
	return s, err
}

// loadServer reads what is stored of a server into its row, and the transport
// it is stored with, "" when it is not. What was learnt at another address is
// not about this one.
func (m *Module) loadServer(ctx context.Context, row *serverRow) (transport string, err error) {
	var seen sql.NullInt64
	var target, added string
	old := *row
	err = m.db.QueryRowContext(ctx, `SELECT id, transport, target, title, version, protocol, instructions, capabilities, last_seen, state, tools, resources, prompts, url, state_call
		FROM mcp_servers WHERE project = ? AND name = ?`, row.Project, row.Name).Scan(&old.ID, &transport, &target, &old.Title, &old.Version, &old.Protocol,
		&old.Instructions, &old.Capabilities, &seen, &old.State, &old.Tools, &old.Resources, &old.Prompts, &added, &old.StateCall)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if seen.Valid {
		old.Seen = time.UnixMilli(seen.Int64)
	}
	if old.URL == "" {
		old.URL = added
	}
	if transport == "sse" && row.Transport == "http" {
		old.Transport = transport
	}
	if target != row.Target {
		old.unlearn()
	}
	*row = old
	return transport, nil
}

const fromTheFile = "the server «%s» is set in buggregator.yaml (mcp_debug.servers): change it there"

// putServer adds an HTTP server or changes one that was added so. The id in the
// path is its name: OpenAPI wants one name for the place.
func (m *Module) putServer(r *http.Request) (any, error) {
	var in struct {
		URL     string `json:"url"`
		Project string `json:"project"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&in); err != nil {
		return nil, inputError(`the body must be JSON: {"url": "http://127.0.0.1:3000/mcp", "project": "default"}`)
	}
	m.edit.Lock()
	defer m.edit.Unlock()
	name := r.PathValue("id")
	c := ServerConfig{Name: name, URL: strings.TrimSpace(in.URL), Project: strings.TrimSpace(in.Project)}

	m.rec.mu.Lock()
	cur := m.servers[name]
	var was serverRow
	if cur != nil {
		was = cur.row
	}
	m.rec.mu.Unlock()
	if cur != nil {
		if was.Source == "config" {
			return nil, conflictError(fmt.Sprintf(fromTheFile, name))
		}
		if c.URL == was.Target { // as it is shown: its keys are hidden there
			c.URL = was.URL
		}
		if c.Project == "" {
			c.Project = was.Project
		}
	}
	if plain, err := url.QueryUnescape(c.URL); c.URL != was.URL && (strings.Contains(c.URL, secrets.Mark) || err == nil && strings.Contains(plain, secrets.Mark)) {
		return nil, inputError("url: " + secrets.Mark + " stands for a hidden key: give the whole address with its key again")
	}
	s, err := newAdded(c, m.cfg.Names)
	if err != nil {
		return nil, inputError(err.Error())
	}
	// A name is checked when it is dialled.
	if ip := net.ParseIP(s.url.Hostname()); ip != nil {
		if err := addressPolicy(m.cfg.Forward).Check(ip); err != nil {
			return nil, inputError("url: address not allowed: " + err.Error())
		}
	}
	m.rec.queue.Flush() // what others stored under this name
	transport, err := m.loadServer(r.Context(), &s.row)
	switch {
	case err != nil:
		return nil, err
	case transport == "stdio":
		return nil, conflictError(fmt.Sprintf("«%s» is a server that runs as a program in the project %s: take another name", name, s.row.Project))
	case cur != nil && transport != "" && s.row.ID != was.ID:
		return nil, conflictError(fmt.Sprintf("the project %s had a server «%s» already: delete that one first", s.row.Project, name))
	}

	m.rec.mu.Lock()
	if cur == nil {
		cur = s
		m.servers[name] = cur
	} else {
		// Calls that go on keep the server they began with.
		if cur.url.String() != s.url.String() {
			cur.row.unlearn()
		}
		cur.url = s.url
		cur.row.URL, cur.row.Target, cur.row.Project = s.row.URL, s.row.Target, s.row.Project
	}
	cur.told = face{}
	id := cur.row.ID
	m.rec.queue.Put(cur.written(), 0, true)
	m.rec.mu.Unlock()
	m.rec.queue.Flush()
	if was.Project != "" && was.Project != s.row.Project {
		m.live.changed(was.Project)
	}
	var stored string
	if err := m.db.QueryRowContext(r.Context(), `SELECT url FROM mcp_servers WHERE id = ?`, id).Scan(&stored); err != nil || stored != c.URL {
		return nil, fmt.Errorf("the server works, but is not stored: it is gone after a restart")
	}
	return m.server(r, id)
}

func (m *Module) deleteServer(r *http.Request) (any, error) {
	r = r.WithContext(context.WithoutCancel(r.Context())) // who asked may leave
	m.edit.Lock()
	defer m.edit.Unlock()
	id := r.PathValue("id")
	m.rec.queue.Flush()
	row := serverRow{ID: id}
	err := m.db.QueryRowContext(r.Context(), `SELECT project, name FROM mcp_servers WHERE id = ?`, id).Scan(&row.Project, &row.Name)
	if err == sql.ErrNoRows {
		return nil, notFoundError("no such server")
	}
	if err != nil {
		return nil, err
	}
	var rules int // also those that are off: the pages show them
	if err := m.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mcp_rules WHERE server_id = ?`, id).Scan(&rules); err != nil {
		return nil, err
	}
	m.taps.forget(m.rec, id)
	m.rec.mu.Lock()
	if s := m.servers[row.Name]; s != nil && s.row.ID == id {
		if s.row.Source == "config" {
			m.rec.mu.Unlock()
			return nil, conflictError(fmt.Sprintf(fromTheFile, row.Name))
		}
		s.gone = true
		delete(m.servers, row.Name)
	}
	m.rec.mu.Unlock()
	m.rec.dropServer(row)
	m.own.leave(func(o *ownCall) bool { return o.c.ServerID == id })
	m.rec.queue.Flush()
	var left int
	if err := m.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mcp_servers WHERE id = ?`, id).Scan(&left); err != nil {
		return nil, err
	}
	if left > 0 {
		return nil, fmt.Errorf("the server is not deleted, the reason is in the log of Buggregator")
	}
	if rules > 0 {
		if err := m.loadRules(r.Context()); err != nil {
			return nil, err
		}
		if err := m.tellRules(r.Context(), row.Project); err != nil {
			return nil, err
		}
	}
	return map[string]any{"status": true}, nil
}

func (m *Module) listServers(r *http.Request) (any, error) {
	where, args := "1 = 1", []any{}
	if v := strings.TrimSpace(r.URL.Query().Get("project")); v != "" {
		where, args = "project = ?", []any{v}
	}
	rows, items, err := m.serverItems(r, where, args...)
	if err != nil {
		return nil, err
	}
	data := make([]any, len(rows))
	for i := range rows {
		data[i] = items[i]
	}
	return map[string]any{"data": data}, nil
}

func (m *Module) getServer(r *http.Request) (any, error) { return m.server(r, r.PathValue("id")) }

// server is the card of one: as in the list, and more.
func (m *Module) server(r *http.Request, id string) (any, error) {
	rows, items, err := m.serverItems(r, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, notFoundError("no such server")
	}
	row, card := rows[0], items[0]
	starts, err := m.starts(r.Context(), id)
	if err != nil {
		return nil, err
	}
	var capabilities any
	if json.Valid([]byte(row.Capabilities)) {
		capabilities = json.RawMessage(row.Capabilities)
	}
	card["instructions"], card["capabilities"], card["starts"] = orNull(row.Instructions), capabilities, starts
	card["counts"] = map[string]any{"resources": countOrNull(row.Resources), "prompts": countOrNull(row.Prompts)}
	return card, nil
}

func countOrNull(n sql.NullInt64) any {
	if !n.Valid {
		return nil
	}
	return n.Int64
}

// serverItems reads servers and makes the entries of the list of them.
func (m *Module) serverItems(r *http.Request, where string, args ...any) ([]serverRow, []map[string]any, error) {
	ctx := r.Context()
	list, err := m.serverRows(ctx, where, args...)
	if err != nil {
		return nil, nil, err
	}
	calls, clients, err := m.serverUse(ctx, where, args...)
	if err != nil {
		return nil, nil, err
	}
	m.rec.mu.Lock()
	defer m.rec.mu.Unlock()
	items := make([]map[string]any, len(list))
	for i, s := range list {
		var address, seen any
		readOnly := false
		if here := m.servers[s.Name]; here != nil && here.row.ID == s.ID {
			address, readOnly = baseURL(r)+s.Name, here.row.Source == "config"
		}
		if !s.Seen.IsZero() {
			seen = stamp(s.Seen)
		}
		by := clients[s.ID]
		if by == nil {
			by = []string{}
		}
		items[i] = map[string]any{
			"id": s.ID, "name": s.Name, "project": s.Project, "transport": s.Transport, "source": s.Source, "target": s.Target,
			"state": s.State, "last_seen": seen, "info": map[string]any{"title": orNull(s.Title), "version": orNull(s.Version)},
			"protocol": orNull(s.Protocol), "tools": countOrNull(s.Tools), "calls": calls[s.ID].agents, "person_calls": calls[s.ID].persons, "clients": by,
			"address": address, "read_only": readOnly,
		}
	}
	return list, items, nil
}

func (m *Module) serverRows(ctx context.Context, where string, args ...any) ([]serverRow, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, project, name, transport, source, target, title, version, protocol, instructions, capabilities, last_seen,
		state, tools, resources, prompts, state_call FROM mcp_servers WHERE `+where+` ORDER BY name, project`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []serverRow
	for rows.Next() {
		var s serverRow
		var seen sql.NullInt64
		if err := rows.Scan(&s.ID, &s.Project, &s.Name, &s.Transport, &s.Source, &s.Target, &s.Title, &s.Version, &s.Protocol, &s.Instructions, &s.Capabilities, &seen,
			&s.State, &s.Tools, &s.Resources, &s.Prompts, &s.StateCall); err != nil {
			return nil, err
		}
		if seen.Valid {
			s.Seen = time.UnixMilli(seen.Int64)
		}
		list = append(list, s)
	}
	return list, rows.Err()
}

// served is how many calls a server got, by who made them.
type served struct{ agents, persons int }

// serverUse is how many calls each server has, and of which agents.
func (m *Module) serverUse(ctx context.Context, where string, args ...any) (calls map[string]served, clients map[string][]string, err error) {
	rows, err := m.db.QueryContext(ctx, `SELECT server_id, client, SUM(service = 0 AND source = 'agent'), SUM(service = 0 AND source != 'agent') FROM mcp_calls
		WHERE server_id IN (SELECT id FROM mcp_servers WHERE `+where+`) GROUP BY server_id, client ORDER BY server_id, client`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	calls, clients = map[string]served{}, map[string][]string{}
	for rows.Next() {
		var id, client string
		var n served
		if err := rows.Scan(&id, &client, &n.agents, &n.persons); err != nil {
			return nil, nil, err
		}
		all := calls[id]
		calls[id] = served{all.agents + n.agents, all.persons + n.persons}
		if client != "" {
			clients[id] = append(clients[id], client)
		}
	}
	return calls, clients, rows.Err()
}
