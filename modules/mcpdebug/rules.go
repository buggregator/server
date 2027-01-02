package mcpdebug

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// What a rule does to a message is in package mcpwire, to an exchange over HTTP
// in spoil.go. A program is spoiled by its mcp-tap, which asks for the rules
// with tapRules.

const doHide = mcpwire.DoHide

var ruleActions = []string{mcpwire.DoDelay, mcpwire.DoError, mcpwire.DoCut, mcpwire.DoDrop, doHide}

const (
	maxRules     = 200
	maxRuleDelay = 10 * 60 * 1000 // ms
	maxRuleText  = 10_000         // characters
	maxRuleName  = 100
)

// RulesEvent tells the pages that the rules are others now.
const RulesEvent = "mcp.rules"

type rule struct {
	mcpwire.Rule
	Server  string `json:"server"` // its id; the API also takes the name
	Enabled bool   `json:"enabled"`
}

// ruleSet are the rules that are on, by the id of their server, the one that
// wins first.
type ruleSet struct {
	mu     sync.RWMutex
	on     map[string][]*mcpwire.Rule
	others chan struct{} // closed when they are others
}

func (s *ruleSet) of(srv *server) []*mcpwire.Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.on[srv.row.ID]
}

// watch is of, with a channel that closes when the rules are read again.
func (s *ruleSet) watch(srv *server) ([]*mcpwire.Rule, <-chan struct{}) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.on[srv.row.ID], s.others
}

func (s *ruleSet) set(on map[string][]*mcpwire.Rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.others != nil {
		close(s.others)
	}
	s.on, s.others = on, make(chan struct{})
}

// loadRules reads the rules that are on. A hidden tool stays hidden whatever
// else there is for it, a rule for a tool wins over one for the server, then
// the older one.
func (m *Module) loadRules(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT `+ruleColumns+` FROM mcp_rules r WHERE r.enabled = 1 ORDER BY r.action != 'hide', r.tool = '', r.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	on := map[string][]*mcpwire.Rule{}
	for rows.Next() {
		r := &rule{}
		if err := rows.Scan(r.columns()...); err != nil {
			return err
		}
		on[r.Server] = append(on[r.Server], &r.Rule)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	m.rules.set(on)
	return nil
}

const ruleColumns = `r.id, r.name, r.server_id, r.tool, r.action, r.delay_ms, r.text, r.enabled`

func (r *rule) columns() []any {
	return []any{&r.ID, &r.Name, &r.Server, &r.Tool, &r.Action, &r.DelayMs, &r.Text, &r.Enabled}
}

// ruleItems are the rules as the API shows them, the newest first. on is how
// many of them spoil answers now.
func (m *Module) ruleItems(ctx context.Context) (items []map[string]any, on int, err error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+ruleColumns+`, r.hits, r.created_at, s.name, s.project, s.transport
		FROM mcp_rules r JOIN mcp_servers s ON s.id = r.server_id ORDER BY r.id DESC`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	type row struct {
		rule
		of            serverRow
		hits, created int64
	}
	var list []*row
	for rows.Next() {
		r := &row{}
		if err := rows.Scan(append(r.columns(), &r.hits, &r.created, &r.of.Name, &r.of.Project, &r.of.Transport)...); err != nil {
			return nil, 0, err
		}
		r.of.ID = r.Server
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	items = make([]map[string]any, 0, len(list))
	for _, r := range list {
		of := &r.of
		var whyNot any
		if no := m.cannotSpoil(of); no != nil {
			whyNot = no.reason
		} else if r.Enabled {
			on++
		}
		items = append(items, map[string]any{"id": r.ID, "name": r.Name, "server": r.Server, "server_name": of.Name, "project": of.Project, "tool": r.Tool,
			"action": r.Action, "delay_ms": r.DelayMs, "text": r.Text, "enabled": r.Enabled, "why_not": whyNot, "hits": r.hits, "created_at": stamp(time.UnixMilli(r.created))})
	}
	return items, on, nil
}

func (m *Module) listRules(r *http.Request) (any, error) {
	m.rec.queue.Flush() // the hits
	items, on, err := m.ruleItems(r.Context())
	return map[string]any{"data": items, "on": on}, err
}

// oneRule is the rule as the list shows it.
func (m *Module) oneRule(ctx context.Context, id string) (map[string]any, int, error) {
	items, on, err := m.ruleItems(ctx)
	if err != nil {
		return nil, 0, err
	}
	i := slices.IndexFunc(items, func(one map[string]any) bool { return one["id"] == id })
	if i < 0 {
		return nil, 0, notFoundError("no such rule")
	}
	return items[i], on, nil
}

func (m *Module) addRule(r *http.Request) (any, error) {
	r = r.WithContext(context.WithoutCancel(r.Context())) // who asked may leave: what is stored comes into force
	m.edit.Lock()
	defer m.edit.Unlock()
	var n int
	if err := m.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mcp_rules`).Scan(&n); err != nil {
		return nil, err
	}
	if n >= maxRules {
		return nil, conflictError(fmt.Sprintf("there are %d rules already: delete one first", n))
	}
	in := &rule{Enabled: true}
	if err := m.readRule(r, in, true); err != nil {
		return nil, err
	}
	in.ID = newID()
	now := time.Now().UnixMilli()
	if _, err := m.db.ExecContext(r.Context(), `INSERT INTO mcp_rules (id, name, server_id, tool, action, delay_ms, text, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, in.ID, in.Name, in.Server, in.Tool, in.Action, in.DelayMs, in.Text, in.Enabled, now, now); err != nil {
		return nil, err
	}
	return m.ruleChanged(r.Context(), in.ID)
}

// putRule changes the fields that are given: {"enabled": false} switches it off.
func (m *Module) putRule(r *http.Request) (any, error) {
	r = r.WithContext(context.WithoutCancel(r.Context())) // who asked may leave: what is stored comes into force
	m.edit.Lock()
	defer m.edit.Unlock()
	in, id := &rule{}, r.PathValue("id")
	err := m.db.QueryRowContext(r.Context(), `SELECT `+ruleColumns+` FROM mcp_rules r WHERE r.id = ?`, id).Scan(in.columns()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFoundError("no such rule")
	}
	if err != nil {
		return nil, err
	}
	was := in.Server
	if err := m.readRule(r, in, false); err != nil {
		return nil, err
	}
	if _, err := m.db.ExecContext(r.Context(), `UPDATE mcp_rules SET name = ?, server_id = ?, tool = ?, action = ?, delay_ms = ?, text = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		in.Name, in.Server, in.Tool, in.Action, in.DelayMs, in.Text, in.Enabled, time.Now().UnixMilli(), id); err != nil {
		return nil, err
	}
	return m.ruleChanged(r.Context(), id, was)
}

func (m *Module) deleteRule(r *http.Request) (any, error) {
	r = r.WithContext(context.WithoutCancel(r.Context())) // who asked may leave: what is stored comes into force
	m.edit.Lock()
	defer m.edit.Unlock()
	ctx, id := r.Context(), r.PathValue("id")
	var server string
	err := m.db.QueryRowContext(ctx, `DELETE FROM mcp_rules WHERE id = ? RETURNING server_id`, id).Scan(&server)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFoundError("no such rule")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": true}, m.rulesChanged(ctx, server)
}

// ruleChanged puts a stored rule into force. was is the server it was for.
func (m *Module) ruleChanged(ctx context.Context, id string, was ...string) (any, error) {
	m.rec.queue.Flush()
	item, _, err := m.oneRule(ctx, id)
	if err != nil {
		return nil, err
	}
	return item, m.rulesChanged(ctx, append(was, item["server"].(string))...)
}

// rulesChanged reads the rules again and tells the pages of the projects of
// these servers.
func (m *Module) rulesChanged(ctx context.Context, servers ...string) error {
	if err := m.loadRules(ctx); err != nil {
		return err
	}
	projects, err := m.texts(ctx, `SELECT DISTINCT project FROM mcp_servers WHERE id IN (SELECT value FROM json_each(?))`, string(marshal(servers)))
	if err != nil {
		return err
	}
	return m.tellRules(ctx, projects...)
}

func (m *Module) tellRules(ctx context.Context, projects ...string) error {
	_, on, err := m.ruleItems(ctx)
	if to := m.live.to(); err == nil && to != nil {
		for _, p := range projects {
			to.Broadcast("events.project."+p, RulesEvent, map[string]int{"on": on})
		}
	}
	return err
}

// readRule reads the body over the rule and checks the whole.
func (m *Module) readRule(req *http.Request, r *rule, isNew bool) error {
	if err := json.NewDecoder(http.MaxBytesReader(nil, req.Body, 256<<10)).Decode(r); err != nil {
		return inputError(`the body must be JSON: {"server": "<id>", "tool": "find_orders", "action": "delay", "delay_ms": 3000}`)
	}
	r.Name, r.Server = strings.TrimSpace(r.Name), strings.TrimSpace(r.Server)
	switch {
	case r.Server == "":
		return inputError("server: the id or the name of the server the rule is for")
	case !slices.Contains(ruleActions, r.Action):
		return inputError("action must be one of " + strings.Join(ruleActions, ", "))
	case r.Action == doHide && r.Tool == "":
		return inputError("tool: which one to hide")
	case utf8.RuneCountInString(r.Tool) > startLen:
		return inputError(fmt.Sprintf("tool: up to %d characters", startLen))
	case r.DelayMs < 0 || r.DelayMs > maxRuleDelay || r.Action == mcpwire.DoDelay && r.DelayMs == 0:
		return inputError(fmt.Sprintf("delay_ms must be from 1 to %d", maxRuleDelay))
	case r.Action == mcpwire.DoError && strings.TrimSpace(r.Text) == "":
		return inputError("text: the error the agent gets")
	case utf8.RuneCountInString(r.Text) > maxRuleText:
		return inputError(fmt.Sprintf("text: up to %d characters", maxRuleText))
	case utf8.RuneCountInString(r.Name) > maxRuleName:
		return inputError(fmt.Sprintf("name: up to %d characters", maxRuleName))
	}
	m.rec.queue.Flush()
	id, err := m.serverID(req.Context(), r.Server, "")
	if err != nil {
		return err
	}
	row, err := m.oneServer(req.Context(), id)
	if err != nil {
		return err
	}
	// One that cannot work is no rule; switching it off always works.
	if no := m.cannotSpoil(row); no != nil && (isNew || r.Enabled) {
		return &askError{reason: no.reason, text: ruleRefused(row.Name, no.reason)}
	}
	r.Server, r.Name = id, cmp.Or(r.Name, start(r.Action+" "+cmp.Or(r.Tool, row.Name), maxRuleName))
	return nil
}

// cannotSpoil says why no rule can act on a server. For a program its mcp-tap
// does it: Buggregator need not ask it.
func (m *Module) cannotSpoil(row *serverRow) *askError {
	if row.Transport == "stdio" {
		return nil
	}
	_, no := m.askable(row)
	return no
}

func ruleRefused(server, reason string) string {
	switch reason {
	case whyOldSSE:
		return fmt.Sprintf("«%s» speaks the old HTTP+SSE: rules do not work for such a server", server)
	case whyForwardOff:
		return "passing on to MCP servers is off in Buggregator (mcp_debug.forward), so a rule has nothing to change"
	}
	return fmt.Sprintf("«%s» has no address any more: add it again", server)
}
