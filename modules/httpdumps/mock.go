package httpdumps

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// Mock rules: "method + path → status, headers, body, delay" (#332).
// Requests under MockPrefix are answered by the first enabled matching rule and
// are always captured as HTTP dumps.

const (
	MockPrefix   = "/mock"
	MaxMockBody  = 1 << 20 // 1 MB
	MaxMockDelay = 30000   // ms
	// MaxMockRulesPerProject caps the stored rules of one project (rules for
	// every project count as one more project), so a client in a loop cannot
	// fill the database.
	MaxMockRulesPerProject = 500
)

var mockMethods = map[string]bool{
	"ANY": true, http.MethodGet: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodHead: true, http.MethodOptions: true,
}

// MockRule is one mock response. Rules from buggregator.yaml have Source
// "config" and are read-only; stored rules have Source "api" (UI, REST) or
// "mcp" (made by an agent through MCP).
type MockRule struct {
	ID      string            `json:"id"`
	Project string            `json:"project"` // empty = every project
	Name    string            `json:"name"`
	Method  string            `json:"method"` // GET, POST, … or ANY
	Path    string            `json:"path"`   // /users/me, /users/{id}, /files/*
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	DelayMs int               `json:"delay_ms"`
	// Template makes Body and header values Go templates (mock_template.go).
	Template bool `json:"template"`
	// Seed, when not 0, makes a template's fake data the same on every request.
	Seed int64 `json:"seed"`
	// Conditions on request headers, JSON body fields and form fields (#512,
	// #556); all must hold. Empty: method, path and project alone decide.
	Conditions []MockCondition `json:"conditions"`
	// ProxyTo, when set, forwards the request to that API instead of
	// answering (#530): status, headers and body are not used. Only rules of
	// buggregator.yaml may have it (mock_proxy.go).
	ProxyTo string `json:"proxy_to,omitempty"`
	// Group names the OpenAPI import that made the rule ("" = none).
	Group     string `json:"group"`
	Enabled   bool   `json:"enabled"`
	Position  int    `json:"position"`
	Source    string `json:"source"`
	ReadOnly  bool   `json:"read_only"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// ValidationError lists invalid fields of a rule: field → message.
type ValidationError map[string]string

func (v ValidationError) Error() string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + v[k]
	}
	return "invalid mock rule: " + strings.Join(parts, "; ")
}

// Normalize fills defaults and validates the rule.
func (r *MockRule) Normalize() error {
	errs := ValidationError{}

	r.Method = strings.ToUpper(strings.TrimSpace(r.Method))
	if r.Method == "" {
		r.Method = "ANY"
	}
	if !mockMethods[r.Method] {
		errs["method"] = "must be one of GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS or ANY"
	}

	r.Path = strings.TrimSpace(r.Path)
	if err := validateMockPath(r.Path); err != nil {
		errs["path"] = err.Error()
	}

	if r.Status == 0 {
		r.Status = http.StatusOK
	}
	if r.Status < 100 || r.Status > 599 {
		errs["status"] = "must be between 100 and 599"
	}
	if r.DelayMs < 0 || r.DelayMs > MaxMockDelay {
		errs["delay_ms"] = fmt.Sprintf("must be between 0 and %d", MaxMockDelay)
	}
	if len(r.Body) > MaxMockBody {
		errs["body"] = "must be at most 1 MB"
	}
	if r.Headers == nil {
		r.Headers = map[string]string{}
	}
	for k := range r.Headers {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, " :\r\n") {
			errs["headers"] = fmt.Sprintf("invalid header name %q", k)
		}
	}
	r.Project = strings.TrimSpace(r.Project)
	r.Name = strings.TrimSpace(r.Name)
	r.Conditions = normalizeConditions(r.Conditions, errs)

	r.ProxyTo = strings.TrimSpace(r.ProxyTo)
	if r.ProxyTo != "" {
		if err := validateProxyTo(r.ProxyTo); err != nil {
			errs["proxy_to"] = err.Error()
		} else if r.Template {
			errs["proxy_to"] = "a forwarding rule has no template"
		}
	}

	if r.Template {
		if _, err := parseMockTemplate("body", r.Body, nil); err != nil {
			errs["body"] = "template: " + err.Error()
		}
		for k, v := range r.Headers {
			if _, err := parseMockTemplate("header "+k, v, nil); err != nil {
				errs["headers"] = fmt.Sprintf("template of header %s: %v", k, err)
			}
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

func validateMockPath(p string) error {
	if !strings.HasPrefix(p, "/") {
		return errors.New("must start with /")
	}
	segs := splitPath(p)
	for i, s := range segs {
		switch {
		case s == "*":
			if i != len(segs)-1 {
				return errors.New("* is allowed only as the last segment")
			}
		case strings.Contains(s, "*"):
			return errors.New("* must be a whole segment")
		case strings.HasPrefix(s, "{") || strings.HasSuffix(s, "}"):
			if _, _, _, ok := paramSegment(s); !ok {
				return fmt.Errorf("bad parameter segment %q, use {name} or {name}.json", s)
			}
		}
	}
	return nil
}

// paramSegment splits a pattern segment with a parameter into the text before
// it, its name and the text after it: {id}, or {Sid}.json as in Twilio's API.
func paramSegment(s string) (prefix, name, suffix string, ok bool) {
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		return "", s[1:max(len(s)-1, 1)], "", len(s) > 2
	}
	i, j := strings.IndexByte(s, '{'), strings.IndexByte(s, '}')
	if i < 0 || j <= i+1 || strings.Count(s, "{") != 1 || strings.Count(s, "}") != 1 {
		return "", "", "", false
	}
	return s[:i], s[i+1 : j], s[j+1:], true
}

// matchSegment reports whether the path segment x fits the pattern segment p
// and returns the parameter's name ("" for an exact segment) and value.
func matchSegment(p, x string) (name, value string, ok bool) {
	prefix, name, suffix, isParam := paramSegment(p)
	if !isParam {
		return "", "", p == x
	}
	if prefix == "" && suffix == "" {
		return name, x, true
	}
	if len(x) <= len(prefix)+len(suffix) || !strings.HasPrefix(x, prefix) || !strings.HasSuffix(x, suffix) {
		return "", "", false
	}
	return name, x[len(prefix) : len(x)-len(suffix)], true
}

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// matchMockPath reports whether path matches pattern: exact segments,
// {param} for one segment (or a part of it: {id}.json), and a trailing * for
// the rest (zero or more segments).
// A trailing slash is ignored on both sides.
func matchMockPath(pattern, path string) bool {
	ps, xs := splitPath(pattern), splitPath(path)
	for i, p := range ps {
		if p == "*" {
			return true
		}
		if i >= len(xs) {
			return false
		}
		if _, _, ok := matchSegment(p, xs[i]); !ok {
			return false
		}
	}
	return len(ps) == len(xs)
}

func (r *MockRule) matches(method, path, project string, req *mockRequest) bool {
	if !r.Enabled {
		return false
	}
	if r.Project != "" && r.Project != project {
		return false
	}
	if r.Method != "ANY" && r.Method != method {
		return false
	}
	if !matchMockPath(r.Path, path) {
		return false
	}
	ok, _ := r.conditionsHold(req)
	return ok
}

// mockStore keeps the rules: config rules first (read-only), then the stored
// ones by position. The stored rules are cached and reloaded after each write,
// so matching a request does no SQL.
type mockStore struct {
	db *sql.DB
	// fetch downloads OpenAPI specs by URL; nil is defaultOpenAPIFetcher.
	fetch openAPIFetcher
	// proxy forwards proxy_to rules (mocks_proxy_to); nil when off.
	proxy *http.Client

	// groupMu runs one group import at a time: adding to a group first looks
	// at what it has, so two at once would store an operation twice.
	groupMu sync.Mutex

	mu     sync.RWMutex
	config []MockRule
	stored []MockRule
}

var errMockNotFound = errors.New("mock rule not found")
var errMockReadOnly = errors.New("mock rule comes from the config file and is read-only")

func newMockStore(db *sql.DB) *mockStore {
	return &mockStore{db: db, proxy: newMockProxyClient(MockProxyAny)}
}

// proxyClient is the client of proxy_to rules; nil when forwarding is off.
func (s *mockStore) proxyClient() *http.Client { return s.proxy }

// fetchOpenAPI downloads a spec with the module's fetch mode.
func (s *mockStore) fetchOpenAPI(ctx context.Context, rawURL string) ([]byte, error) {
	if s.fetch == nil {
		return defaultOpenAPIFetcher(ctx, rawURL)
	}
	return s.fetch(ctx, rawURL)
}

func (s *mockStore) setConfig(rules []MockRule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config = make([]MockRule, len(rules))
	for i, r := range rules {
		r.ID = fmt.Sprintf("config-%d", i+1)
		r.Source = "config"
		r.ReadOnly = true
		r.Position = i
		s.config[i] = r
	}
}

func (s *mockStore) reload() error {
	if s.db == nil {
		return nil
	}
	rows, err := s.db.Query(`SELECT id, COALESCE(project, ''), name, method, path, status, headers, body,
		delay_ms, template, seed, enabled, position, source, group_name, conditions, created_at, updated_at FROM mock_rules ORDER BY position, created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()

	var rules []MockRule
	for rows.Next() {
		var r MockRule
		var headers, conditions string
		var enabled, tmpl int
		if err := rows.Scan(&r.ID, &r.Project, &r.Name, &r.Method, &r.Path, &r.Status, &headers, &r.Body,
			&r.DelayMs, &tmpl, &r.Seed, &enabled, &r.Position, &r.Source, &r.Group, &conditions, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		r.Enabled = enabled == 1
		r.Template = tmpl == 1
		_ = json.Unmarshal([]byte(headers), &r.Headers)
		if r.Headers == nil {
			r.Headers = map[string]string{}
		}
		_ = json.Unmarshal([]byte(conditions), &r.Conditions)
		if r.Conditions == nil {
			r.Conditions = []MockCondition{}
		}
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

// refresh reloads the cache after a successful write. The write stands even
// if the reload fails: the error is logged and the next write retries.
func (s *mockStore) refresh() {
	if err := s.reload(); err != nil {
		slog.Warn("mock: failed to reload rules after a write", "err", err)
	}
}

// list returns every rule in matching order.
func (s *mockStore) list() []MockRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]MockRule, 0, len(s.config)+len(s.stored))
	out = append(out, s.config...)
	return append(out, s.stored...)
}

func (s *mockStore) get(id string) (MockRule, error) {
	for _, r := range s.list() {
		if r.ID == id {
			return r, nil
		}
	}
	return MockRule{}, errMockNotFound
}

// match returns the first enabled rule for the request, or nil.
func (s *mockStore) match(method, path, project string, req *mockRequest) *MockRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, list := range [][]MockRule{s.config, s.stored} {
		for i := range list {
			if list[i].matches(method, path, project, req) {
				r := list[i]
				return &r
			}
		}
	}
	return nil
}

// MockNear is a rule that missed a request by one condition. Reason is
// "disabled", "method", "project" or "conditions"; for "conditions", Detail
// names the first condition that failed ("header Authorization equals").
type MockNear struct {
	RuleID   string `json:"rule_id"`
	RuleName string `json:"rule_name"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

const maxMockNear = 5

// near lists, in matching order, the rules whose path matches the request but
// that missed it by exactly one other condition: why no rule matched.
func (s *mockStore) near(method, path, project string, req *mockRequest) []MockNear {
	var out []MockNear
	for _, r := range s.list() {
		if !matchMockPath(r.Path, path) {
			continue
		}
		var misses []string
		if !r.Enabled {
			misses = append(misses, "disabled")
		}
		if r.Method != "ANY" && r.Method != method {
			misses = append(misses, "method")
		}
		if r.Project != "" && r.Project != project {
			misses = append(misses, "project")
		}
		detail := ""
		if ok, failed := r.conditionsHold(req); !ok {
			misses = append(misses, "conditions")
			detail = failed.String()
		}
		if len(misses) == 1 {
			near := MockNear{RuleID: r.ID, RuleName: r.Name, Reason: misses[0]}
			if misses[0] == "conditions" {
				near.Detail = detail
			}
			out = append(out, near)
			if len(out) == maxMockNear {
				break
			}
		}
	}
	return out
}

// create stores a new rule; source is "api" or "mcp".
func (s *mockStore) create(r MockRule, source string) (MockRule, error) {
	if r.ProxyTo != "" {
		return MockRule{}, errProxyToConfigOnly
	}
	if err := r.Normalize(); err != nil {
		return MockRule{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	r.ID = event.GenerateUUID()
	r.Source = source
	r.ReadOnly = false
	r.CreatedAt, r.UpdatedAt = now, now

	// The position and the per-project cap are checked in the INSERT itself,
	// so creates at once can neither share a position nor pass the cap.
	headers, _ := json.Marshal(r.Headers)
	conditions, _ := json.Marshal(r.Conditions)
	res, err := s.db.Exec(`INSERT INTO mock_rules
		(id, project, name, method, path, status, headers, body, delay_ms, template, seed, enabled, position, source, group_name, conditions, created_at, updated_at)
		SELECT ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
			(SELECT COALESCE(MAX(position), -1) + 1 FROM mock_rules), ?, ?, ?, ?, ?
		WHERE (SELECT COUNT(*) FROM mock_rules WHERE COALESCE(project, '') = ?) < ?`,
		r.ID, r.Project, r.Name, r.Method, r.Path, r.Status, string(headers), r.Body, r.DelayMs,
		boolInt(r.Template), r.Seed, boolInt(r.Enabled), r.Source, r.Group, string(conditions), r.CreatedAt, r.UpdatedAt,
		r.Project, MaxMockRulesPerProject)
	if err != nil {
		return MockRule{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return MockRule{}, ValidationError{"project": fmt.Sprintf("at most %d rules per project; delete unused ones first", MaxMockRulesPerProject)}
	}
	if err := s.db.QueryRow(`SELECT position FROM mock_rules WHERE id = ?`, r.ID).Scan(&r.Position); err != nil {
		return MockRule{}, err
	}
	s.refresh()
	return r, nil
}

func (s *mockStore) update(id string, r MockRule) (MockRule, error) {
	if r.ProxyTo != "" {
		return MockRule{}, errProxyToConfigOnly
	}
	old, err := s.get(id)
	if err != nil {
		return MockRule{}, err
	}
	if old.ReadOnly {
		return MockRule{}, errMockReadOnly
	}
	if err := r.Normalize(); err != nil {
		return MockRule{}, err
	}
	r.ID, r.Source, r.Position, r.CreatedAt, r.Group = id, old.Source, old.Position, old.CreatedAt, old.Group
	r.ReadOnly = false
	r.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	headers, _ := json.Marshal(r.Headers)
	conditions, _ := json.Marshal(r.Conditions)
	if _, err := s.db.Exec(`UPDATE mock_rules SET project = NULLIF(?, ''), name = ?, method = ?, path = ?, status = ?,
		headers = ?, body = ?, delay_ms = ?, template = ?, seed = ?, enabled = ?, conditions = ?, updated_at = ? WHERE id = ?`,
		r.Project, r.Name, r.Method, r.Path, r.Status, string(headers), r.Body, r.DelayMs,
		boolInt(r.Template), r.Seed, boolInt(r.Enabled), string(conditions), r.UpdatedAt, id); err != nil {
		return MockRule{}, err
	}
	s.refresh()
	return r, nil
}

func (s *mockStore) delete(id string) error {
	old, err := s.get(id)
	if err != nil {
		return err
	}
	if old.ReadOnly {
		return errMockReadOnly
	}
	if _, err := s.db.Exec(`DELETE FROM mock_rules WHERE id = ?`, id); err != nil {
		return err
	}
	s.refresh()
	return nil
}

// reorder puts the listed stored rules first, in that order; the rest keep
// their relative order after them. Config rules cannot be moved.
func (s *mockStore) reorder(ids []string) error {
	s.mu.RLock()
	stored := append([]MockRule(nil), s.stored...)
	s.mu.RUnlock()

	byID := make(map[string]bool, len(stored))
	for _, r := range stored {
		byID[r.ID] = true
	}
	seen := map[string]bool{}
	order := make([]string, 0, len(stored))
	for _, id := range ids {
		if !byID[id] {
			return fmt.Errorf("%w: %s", errMockNotFound, id)
		}
		if !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
	}
	for _, r := range stored {
		if !seen[r.ID] {
			order = append(order, r.ID)
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, id := range order {
		if _, err := tx.Exec(`UPDATE mock_rules SET position = ? WHERE id = ?`, i, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.refresh()
	return nil
}

// replaceGroup deletes the stored rules of group and stores rules in its
// place, in one transaction: a re-import never leaves half a group. The rules
// must be normalized; they go after the other stored rules.
func (s *mockStore) replaceGroup(group, source string, rules []MockRule) ([]MockRule, error) {
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	return s.storeGroup(group, source, rules, true)
}

// addToGroup stores the rules whose method, path and project the group does
// not have yet and returns them; the group's own rules stay as they are.
func (s *mockStore) addToGroup(group, source string, rules []MockRule) ([]MockRule, error) {
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	key := func(r MockRule) string { return r.Project + "\x00" + operationKey(r.Method, r.Path) }
	has := map[string]bool{}
	for _, r := range s.list() {
		if r.Group == group && !r.ReadOnly {
			has[key(r)] = true
		}
	}
	missing := make([]MockRule, 0, len(rules))
	for _, r := range rules {
		if !has[key(r)] {
			missing = append(missing, r)
		}
	}
	added, err := s.storeGroup(group, source, missing, false)
	if err != nil {
		return nil, err
	}
	// The new rules are last: one that a rule of the group would answer for
	// (/emails/receiving after /emails/{id}) goes before that rule.
	for i, r := range added {
		if pos := s.shadowedAt(r); pos >= 0 {
			if err := s.move(r.ID, pos); err != nil {
				return nil, err
			}
		}
		if added[i], err = s.get(r.ID); err != nil {
			return nil, err
		}
	}
	return added, nil
}

// shadowedAt is the index, among the stored rules, of the first rule of r's
// group that stands before r and answers all its requests; -1 = none.
func (s *mockStore) shadowedAt(r MockRule) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i, o := range s.stored {
		if o.ID == r.ID {
			break
		}
		if o.Group == r.Group && o.Project == r.Project && shadows(o, r) {
			return i
		}
	}
	return -1
}

func (s *mockStore) storeGroup(group, source string, rules []MockRule, replace bool) ([]MockRule, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if replace {
		if _, err := tx.Exec(`DELETE FROM mock_rules WHERE group_name = ?`, group); err != nil {
			return nil, err
		}
	}
	perProject := map[string]int{}
	for _, r := range rules {
		perProject[r.Project]++
	}
	for project, add := range perProject {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mock_rules WHERE COALESCE(project, '') = ?`, project).Scan(&n); err != nil {
			return nil, err
		}
		if n+add > MaxMockRulesPerProject {
			return nil, ValidationError{"project": fmt.Sprintf("the import adds %d rules, the project has %d; at most %d rules per project", add, n, MaxMockRulesPerProject)}
		}
	}
	var pos int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(position), -1) + 1 FROM mock_rules`).Scan(&pos); err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	out := make([]MockRule, len(rules))
	for i, r := range rules {
		r.ID, r.Source, r.Group, r.Position, r.ReadOnly = event.GenerateUUID(), source, group, pos+i, false
		r.CreatedAt, r.UpdatedAt = now, now
		headers, _ := json.Marshal(r.Headers)
		if r.Conditions == nil {
			r.Conditions = []MockCondition{}
		}
		conditions, _ := json.Marshal(r.Conditions)
		if _, err := tx.Exec(`INSERT INTO mock_rules
			(id, project, name, method, path, status, headers, body, delay_ms, template, seed, enabled, position, source, group_name, conditions, created_at, updated_at)
			VALUES (?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Project, r.Name, r.Method, r.Path, r.Status, string(headers), r.Body, r.DelayMs,
			boolInt(r.Template), r.Seed, boolInt(r.Enabled), r.Position, r.Source, r.Group, string(conditions), r.CreatedAt, r.UpdatedAt); err != nil {
			return nil, err
		}
		out[i] = r
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.refresh()
	return out, nil
}

// deleteGroup deletes the stored rules of group and returns how many.
func (s *mockStore) deleteGroup(group string) (int, error) {
	// Rules made by hand have group "": an empty name must never match them.
	if strings.TrimSpace(group) == "" {
		return 0, ValidationError{"group": "must not be empty"}
	}
	res, err := s.db.Exec(`DELETE FROM mock_rules WHERE group_name = ?`, group)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	s.refresh()
	return int(n), nil
}

// move puts a stored rule at index pos among the stored rules (clamped).
func (s *mockStore) move(id string, pos int) error {
	s.mu.RLock()
	ids := make([]string, 0, len(s.stored))
	found := false
	for _, r := range s.stored {
		if r.ID == id {
			found = true
			continue
		}
		ids = append(ids, r.ID)
	}
	s.mu.RUnlock()
	if !found {
		return fmt.Errorf("%w: %s", errMockNotFound, id)
	}
	pos = min(max(pos, 0), len(ids))
	ids = append(ids[:pos], append([]string{id}, ids[pos:]...)...)
	return s.reorder(ids)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MatchPath is the path rule of the mock server for other modules.
func MatchPath(pattern, path string) bool { return matchMockPath(pattern, path) }

// ValidatePath says what is wrong with a pattern for MatchPath.
func ValidatePath(pattern string) error { return validateMockPath(pattern) }
