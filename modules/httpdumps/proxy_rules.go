package httpdumps

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/proxy"
)

// HTTP proxy rules: a request that goes through the proxy (HTTP_PROXY,
// HTTPS_PROXY) is answered, delayed or broken by rule, so an application can
// be tested against a failing API without changing its URLs. Rules are tried
// in order; the first enabled one that matches (and whose probability hits)
// decides. Config rules come first and are read-only, like the mock rules.

const (
	MaxProxyRules     = 500
	MaxProxyRuleDelay = 60000 // ms, delay and jitter each
)

var proxyActions = map[string]bool{
	proxy.ActionPass: true, proxy.ActionRespond: true, proxy.ActionReset: true, proxy.ActionTimeout: true,
}

// ProxyRule is one rule of the HTTP proxy.
type ProxyRule struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Host is a host name, * stands for any text: api.stripe.com,
	// *.stripe.com, localhost:3000. Empty = every host.
	Host       string          `json:"host"`
	Method     string          `json:"method"` // GET, POST, … or ANY
	Path       string          `json:"path"`   // /v1/charges, /users/{id}, /files/*; default /*
	Conditions []MockCondition `json:"conditions"`
	// Action: respond (answer from the rule), pass (the real API answers),
	// reset (drop the connection) or timeout (never answer).
	Action   string            `json:"action"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`
	Body     string            `json:"body"`
	Template bool              `json:"template"` // Body and header values are Go templates
	Seed     int64             `json:"seed"`
	// The wait before the action: DelayMs plus a random 0..JitterMs.
	DelayMs     int    `json:"delay_ms"`
	JitterMs    int    `json:"jitter_ms"`
	Probability int    `json:"probability"` // % of matching requests, rolled per request
	Enabled     bool   `json:"enabled"`
	Position    int    `json:"position"`
	Source      string `json:"source"` // config, api or mcp
	ReadOnly    bool   `json:"read_only"`
	CreatedAt   string `json:"created_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// ProxyRuleError lists invalid fields of a rule: field → message.
type ProxyRuleError map[string]string

func (v ProxyRuleError) Error() string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + v[k]
	}
	return "invalid proxy rule: " + strings.Join(parts, "; ")
}

var (
	errProxyRuleNotFound = errors.New("proxy rule not found")
	errProxyRuleReadOnly = errors.New("proxy rule comes from the config file and is read-only")
)

// Normalize fills defaults and validates the rule.
func (r *ProxyRule) Normalize() error {
	errs := ValidationError{}
	r.Name = strings.TrimSpace(r.Name)

	r.Host = strings.ToLower(strings.TrimSpace(r.Host))
	if r.Host == "*" {
		r.Host = ""
	}
	if strings.ContainsAny(r.Host, "/ \t\r\n@") {
		errs["host"] = "must be a host name without scheme or path, like api.stripe.com or *.stripe.com"
	}

	r.Method = strings.ToUpper(strings.TrimSpace(r.Method))
	if r.Method == "" {
		r.Method = "ANY"
	}
	if !mockMethods[r.Method] {
		errs["method"] = "must be one of GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS or ANY"
	}

	r.Path = strings.TrimSpace(r.Path)
	if r.Path == "" {
		r.Path = "/*"
	}
	if err := validateMockPath(r.Path); err != nil {
		errs["path"] = err.Error()
	}
	r.Conditions = normalizeConditions(r.Conditions, errs)

	r.Action = strings.ToLower(strings.TrimSpace(r.Action))
	if r.Action == "" {
		r.Action = proxy.ActionRespond
	}
	if !proxyActions[r.Action] {
		errs["action"] = "must be respond, pass, reset or timeout"
	}

	if r.Headers == nil {
		r.Headers = map[string]string{}
	}
	if r.Action == proxy.ActionRespond {
		r.normalizeAnswer(errs)
	} else {
		// The answer fields mean nothing here: a stored rule never carries them.
		r.Status, r.Headers, r.Body, r.Template, r.Seed = 0, map[string]string{}, "", false, 0
	}

	if r.DelayMs < 0 || r.DelayMs > MaxProxyRuleDelay {
		errs["delay_ms"] = fmt.Sprintf("must be between 0 and %d", MaxProxyRuleDelay)
	}
	if r.JitterMs < 0 || r.JitterMs > MaxProxyRuleDelay {
		errs["jitter_ms"] = fmt.Sprintf("must be between 0 and %d", MaxProxyRuleDelay)
	}
	if r.Probability < 1 || r.Probability > 100 {
		errs["probability"] = "must be between 1 and 100"
	}

	if len(errs) > 0 {
		return ProxyRuleError(errs)
	}
	return nil
}

func (r *ProxyRule) normalizeAnswer(errs ValidationError) {
	if r.Status == 0 {
		r.Status = http.StatusOK
	}
	if r.Status < 200 || r.Status > 599 {
		errs["status"] = "must be between 200 and 599"
	}
	if len(r.Body) > MaxMockBody {
		errs["body"] = "must be at most 1 MB"
	}
	for k, v := range r.Headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, " :\r\n") {
			errs["headers"] = fmt.Sprintf("invalid header name %q", k)
		} else if strings.ContainsAny(v, "\r\n") {
			errs["headers"] = fmt.Sprintf("header %s: value has a line break", k)
		}
	}
	if !r.Template {
		return
	}
	if _, err := parseMockTemplate("body", r.Body, nil); err != nil {
		errs["body"] = "template: " + err.Error()
	}
	for k, v := range r.Headers {
		if _, err := parseMockTemplate("header "+k, v, nil); err != nil {
			errs["headers"] = fmt.Sprintf("template of header %s: %v", k, err)
		}
	}
}

// matchHost reports whether the pattern covers the request's host. A pattern
// without a port matches every port.
func matchHost(pattern, hostname, hostport string) bool {
	if pattern == "" {
		return true
	}
	if wildcardMatch(pattern, strings.ToLower(hostname)) {
		return true
	}
	return strings.Contains(pattern, ":") && wildcardMatch(pattern, strings.ToLower(hostport))
}

// wildcardMatch compares s with a pattern where * is any text.
func wildcardMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	first, last := parts[0], parts[len(parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	s = s[len(first) : len(s)-len(last)]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

func (r *ProxyRule) matches(hostname, hostport string, req *mockRequest) bool {
	if !r.Enabled || (r.Method != "ANY" && r.Method != req.Method) {
		return false
	}
	if !matchHost(r.Host, hostname, hostport) || !matchMockPath(r.Path, req.Path) {
		return false
	}
	for _, c := range r.Conditions {
		if !c.holds(req) {
			return false
		}
	}
	return true
}

// decide turns the matched rule into what the proxy does.
func (r *ProxyRule) decide(req *mockRequest, jitter func(int) int) *proxy.Decision {
	delay := r.DelayMs
	if r.JitterMs > 0 {
		delay += jitter(r.JitterMs + 1)
	}
	d := &proxy.Decision{
		Action: r.Action, Delay: time.Duration(delay) * time.Millisecond,
		Status: r.Status, Headers: r.Headers, Body: []byte(r.Body),
	}
	d.Info = map[string]any{"rule_id": r.ID, "rule_name": r.Name, "action": r.Action, "delay_ms": delay}
	if r.Template {
		req.Params = mockPathParams(r.Path, req.Path)
		out, err := renderMockRule(&MockRule{Headers: r.Headers, Body: r.Body, Seed: r.Seed}, req)
		if err != nil {
			body, _ := json.Marshal(map[string]string{"error": "proxy rule template: " + err.Error()})
			d.Status, d.Body = http.StatusInternalServerError, append(body, '\n')
			d.Headers = map[string]string{"Content-Type": "application/json"}
			d.Info["template_error"] = err.Error()
		} else {
			d.Headers, d.Body = out.Headers, out.Body
		}
	}
	return d
}

// proxyRuleStore keeps the rules: config rules first (read-only), then the
// stored ones by position, cached and reloaded after each write, so a request
// does no SQL.
type proxyRuleStore struct {
	db *sql.DB
	// intN is rand.IntN; tests replace it.
	intN func(int) int

	mu     sync.RWMutex
	config []ProxyRule
	stored []ProxyRule
}

var _ proxy.Interceptor = (*proxyRuleStore)(nil)

func newProxyRuleStore(db *sql.DB) *proxyRuleStore {
	return &proxyRuleStore{db: db, intN: rand.IntN}
}

// Intercept finds the rule for a proxied request (proxy.Interceptor).
func (s *proxyRuleStore) Intercept(r *http.Request, body []byte) *proxy.Decision {
	req := &mockRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header, Body: body}
	if req.Path == "" {
		req.Path = "/"
	}
	rule := s.match(r.URL.Hostname(), r.URL.Host, req)
	if rule == nil {
		return nil
	}
	return rule.decide(req, s.intN)
}

func (s *proxyRuleStore) match(hostname, hostport string, req *mockRequest) *ProxyRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, list := range [][]ProxyRule{s.config, s.stored} {
		for i := range list {
			if !list[i].matches(hostname, hostport, req) {
				continue
			}
			if list[i].Probability < 100 && s.intN(100) >= list[i].Probability {
				continue
			}
			r := list[i]
			return &r
		}
	}
	return nil
}

// setConfig sets the read-only rules of buggregator.yaml. Invalid ones are
// logged and skipped.
func (s *proxyRuleStore) setConfig(rules []ProxyRule) {
	valid := make([]ProxyRule, 0, len(rules))
	for i, r := range rules {
		r.Enabled = true
		if err := r.Normalize(); err != nil {
			slog.Warn("proxy_rules: skipping config rule", "index", i, "rule", r.Name, "err", err)
			continue
		}
		r.ID, r.Source, r.ReadOnly, r.Position = fmt.Sprintf("config-%d", i+1), "config", true, len(valid)
		valid = append(valid, r)
	}
	s.mu.Lock()
	s.config = valid
	s.mu.Unlock()
}

func (s *proxyRuleStore) reload() error {
	if s.db == nil {
		return nil
	}
	rows, err := s.db.Query(`SELECT id, rule, position, source, created_at, updated_at FROM proxy_rules ORDER BY position, created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var rules []ProxyRule
	for rows.Next() {
		var r ProxyRule
		var id, raw, source, created, updated string
		var position int
		if err := rows.Scan(&id, &raw, &position, &source, &created, &updated); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			slog.Warn("proxy rules: skipping an unreadable rule", "id", id, "err", err)
			continue
		}
		r.ID, r.Position, r.Source, r.ReadOnly = id, position, source, false
		r.CreatedAt, r.UpdatedAt = created, updated
		rules = append(rules, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.stored = rules
	s.mu.Unlock()
	return nil
}

func (s *proxyRuleStore) refresh() {
	if err := s.reload(); err != nil {
		slog.Warn("proxy rules: failed to reload after a write", "err", err)
	}
}

// list returns every rule in matching order.
func (s *proxyRuleStore) list() []ProxyRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ProxyRule, 0, len(s.config)+len(s.stored))
	return append(append(out, s.config...), s.stored...)
}

func (s *proxyRuleStore) get(id string) (ProxyRule, error) {
	for _, r := range s.list() {
		if r.ID == id {
			return r, nil
		}
	}
	return ProxyRule{}, errProxyRuleNotFound
}

func (s *proxyRuleStore) create(r ProxyRule, source string) (ProxyRule, error) {
	if err := r.Normalize(); err != nil {
		return ProxyRule{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	r.ID, r.Source, r.ReadOnly, r.CreatedAt, r.UpdatedAt = event.GenerateUUID(), source, false, now, now
	raw, err := json.Marshal(r)
	if err != nil {
		return ProxyRule{}, err
	}
	// The position and the cap are checked in the INSERT itself, so creates
	// at once can neither share a position nor pass the cap.
	res, err := s.db.Exec(`INSERT INTO proxy_rules (id, rule, position, source, created_at, updated_at)
		SELECT ?, ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM proxy_rules), ?, ?, ?
		WHERE (SELECT COUNT(*) FROM proxy_rules) < ?`, r.ID, string(raw), source, now, now, MaxProxyRules)
	if err != nil {
		return ProxyRule{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ProxyRule{}, ProxyRuleError{"rules": fmt.Sprintf("at most %d rules; delete unused ones first", MaxProxyRules)}
	}
	if err := s.db.QueryRow(`SELECT position FROM proxy_rules WHERE id = ?`, r.ID).Scan(&r.Position); err != nil {
		return ProxyRule{}, err
	}
	s.refresh()
	return r, nil
}

// writable returns the stored rule id, or why it cannot be changed.
func (s *proxyRuleStore) writable(id string) (ProxyRule, error) {
	old, err := s.get(id)
	if err == nil && old.ReadOnly {
		err = errProxyRuleReadOnly
	}
	return old, err
}

func (s *proxyRuleStore) update(id string, r ProxyRule) (ProxyRule, error) {
	old, err := s.writable(id)
	if err != nil {
		return ProxyRule{}, err
	}
	if err := r.Normalize(); err != nil {
		return ProxyRule{}, err
	}
	r.ID, r.Source, r.Position, r.CreatedAt, r.ReadOnly = id, old.Source, old.Position, old.CreatedAt, false
	r.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	raw, err := json.Marshal(r)
	if err != nil {
		return ProxyRule{}, err
	}
	if _, err := s.db.Exec(`UPDATE proxy_rules SET rule = ?, updated_at = ? WHERE id = ?`, string(raw), r.UpdatedAt, id); err != nil {
		return ProxyRule{}, err
	}
	s.refresh()
	return r, nil
}

func (s *proxyRuleStore) delete(id string) error {
	if _, err := s.writable(id); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM proxy_rules WHERE id = ?`, id); err != nil {
		return err
	}
	s.refresh()
	return nil
}

// reorder puts the listed stored rules first, in that order; the rest keep
// their relative order after them.
func (s *proxyRuleStore) reorder(ids []string) error {
	s.mu.RLock()
	rest := make(map[string]bool, len(s.stored))
	var stored []string
	for _, r := range s.stored {
		rest[r.ID] = true
		stored = append(stored, r.ID)
	}
	s.mu.RUnlock()

	order := make([]string, 0, len(stored))
	take := func(id string) {
		if rest[id] {
			delete(rest, id)
			order = append(order, id)
		}
	}
	known := func(id string) bool {
		for _, s := range stored {
			if s == id {
				return true
			}
		}
		return false
	}
	for _, id := range ids {
		if !known(id) {
			return fmt.Errorf("%w: %s", errProxyRuleNotFound, id)
		}
		take(id)
	}
	for _, id := range stored {
		take(id)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range order {
		if _, err := tx.Exec(`UPDATE proxy_rules SET position = ? WHERE id = ?`, i, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.refresh()
	return nil
}
