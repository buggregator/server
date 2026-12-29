package smtp

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/textproto"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// SMTP mock rules (#531): the SMTP server answers a step of a session (AUTH,
// MAIL FROM, RCPT TO, DATA) with an error, a pause or a dropped connection,
// by rule. Rules are tried in order; the first enabled rule whose stage,
// project and conditions match decides. Config rules come first and are
// read-only, like the HTTP mock rules.

// Stages of an SMTP session a rule answers.
const (
	StageAuth = "auth"
	StageMail = "mail"
	StageRcpt = "rcpt"
	StageData = "data"
)

// What a rule does.
const (
	ActionReply      = "reply"      // answer with the rule's code (default)
	ActionDisconnect = "disconnect" // close the connection
	ActionAccept     = "accept"     // answer as usual, after the delay
)

// Condition fields.
const (
	FieldFrom    = "from"    // MAIL FROM address
	FieldTo      = "to"      // RCPT TO address; at data, any accepted one
	FieldSubject = "subject" // decoded Subject (data only)
	FieldHeader  = "header"  // a header by Name (data only)
)

// Comparisons. equals and not_equals take * as "any text" ("*@example.com").
// All are case-insensitive. A missing value never equals or contains.
const (
	OpEquals    = "equals"
	OpNotEquals = "not_equals"
	OpContains  = "contains"
	OpExists    = "exists"
	OpNotExists = "not_exists"
)

const (
	MaxRuleDelay      = 60000 // ms; the server's read timeout is 60 s
	MaxRuleConditions = 20
	MaxRulesPerProj   = 500
	maxRuleText       = 4096
	defaultMessage    = "Rejected by a Buggregator SMTP rule"
)

var stageOrder = map[string]int{StageAuth: 0, StageMail: 1, StageRcpt: 2, StageData: 3}

var enhancedRe = regexp.MustCompile(`^[245]\.\d{1,3}\.\d{1,3}$`)

// RuleCondition is one requirement on the session.
type RuleCondition struct {
	Field string `json:"field" yaml:"field"`
	Name  string `json:"name,omitempty" yaml:"name"` // header name, for field header
	Op    string `json:"op,omitempty" yaml:"op"`     // empty = equals; omitempty keeps it optional in the MCP schema
	Value string `json:"value,omitempty" yaml:"value"`
}

func (c RuleCondition) String() string {
	if c.Field == FieldHeader {
		return c.Field + " " + c.Name + " " + c.Op
	}
	return c.Field + " " + c.Op
}

// RuleReply is the SMTP answer of a reply rule.
type RuleReply struct {
	Code     int    `json:"code"`
	Enhanced string `json:"enhanced"` // "5.1.1"; "" = none
	Message  string `json:"message"`
}

// Rule is one SMTP mock rule. Config rules have Source "config" and are
// read-only; stored ones have Source "api" (UI, REST) or "mcp".
type Rule struct {
	ID          string          `json:"id"`
	Project     string          `json:"project"` // empty = every project
	Name        string          `json:"name"`
	Stage       string          `json:"stage"`
	Conditions  []RuleCondition `json:"conditions"`
	Action      string          `json:"action"`
	Reply       RuleReply       `json:"reply"`
	DelayMs     int             `json:"delay_ms"`
	Probability int             `json:"probability"` // % of matching steps the rule fires for, rolled per step
	Enabled     bool            `json:"enabled"`
	Position    int             `json:"position"`
	Source      string          `json:"source"`
	ReadOnly    bool            `json:"read_only"`
	CreatedAt   string          `json:"created_at,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
}

// RuleError lists invalid fields of a rule: field → message.
type RuleError map[string]string

func (v RuleError) Error() string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + v[k]
	}
	return "invalid smtp rule: " + strings.Join(parts, "; ")
}

var (
	errRuleNotFound = errors.New("smtp rule not found")
	errRuleReadOnly = errors.New("smtp rule comes from the config file and is read-only")
)

// Normalize fills defaults and validates the rule.
func (r *Rule) Normalize() error {
	errs := RuleError{}
	r.Project = strings.TrimSpace(r.Project)
	r.Name = strings.TrimSpace(r.Name)

	r.Stage = strings.ToLower(strings.TrimSpace(r.Stage))
	if r.Stage == "" {
		r.Stage = StageData
	}
	if _, ok := stageOrder[r.Stage]; !ok {
		errs["stage"] = "must be auth, mail, rcpt or data"
	}

	r.Action = strings.ToLower(strings.TrimSpace(r.Action))
	if r.Action == "" {
		r.Action = ActionReply
	}
	switch r.Action {
	case ActionReply:
		if r.Reply.Code < 400 || r.Reply.Code > 599 {
			errs["reply.code"] = "must be a 4xx or 5xx SMTP code"
		}
		r.Reply.Enhanced = strings.TrimSpace(r.Reply.Enhanced)
		if r.Reply.Enhanced != "" && (!enhancedRe.MatchString(r.Reply.Enhanced) || r.Reply.Enhanced[0] != fmt.Sprint(r.Reply.Code)[0]) {
			errs["reply.enhanced"] = "must look like 5.1.1 and start with the code's first digit"
		}
		r.Reply.Message = strings.TrimSpace(r.Reply.Message)
		if r.Reply.Message == "" {
			r.Reply.Message = defaultMessage
		}
		if len(r.Reply.Message) > 512 || strings.ContainsAny(r.Reply.Message, "\r\n") {
			errs["reply.message"] = "must be one line of at most 512 bytes"
		}
	case ActionDisconnect, ActionAccept:
		r.Reply = RuleReply{}
	default:
		errs["action"] = "must be reply, disconnect or accept"
	}

	if r.DelayMs < 0 || r.DelayMs > MaxRuleDelay {
		errs["delay_ms"] = fmt.Sprintf("must be between 0 and %d", MaxRuleDelay)
	}
	if r.Action == ActionAccept && r.DelayMs == 0 {
		errs["delay_ms"] = "an accept rule only pauses: set a delay"
	}
	if r.Probability == 0 {
		r.Probability = 100
	}
	if r.Probability < 1 || r.Probability > 100 {
		errs["probability"] = "must be between 1 and 100"
	}

	if r.Conditions == nil {
		r.Conditions = []RuleCondition{}
	}
	if len(r.Conditions) > MaxRuleConditions {
		errs["conditions"] = fmt.Sprintf("at most %d conditions", MaxRuleConditions)
	} else {
		for i := range r.Conditions {
			if msg := r.Conditions[i].normalize(r.Stage); msg != "" {
				errs[fmt.Sprintf("conditions.%d", i)] = msg
			}
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

func (c *RuleCondition) normalize(stage string) string {
	c.Field = strings.ToLower(strings.TrimSpace(c.Field))
	c.Op = strings.ToLower(strings.TrimSpace(c.Op))
	c.Name = strings.TrimSpace(c.Name)
	if c.Op == "" {
		c.Op = OpEquals
	}
	if c.Op == OpExists || c.Op == OpNotExists {
		c.Value = ""
	}
	if c.Field != FieldHeader {
		c.Name = ""
	}
	switch c.Op {
	case OpEquals, OpNotEquals, OpContains, OpExists, OpNotExists:
	default:
		return "op must be equals, not_equals, contains, exists or not_exists"
	}
	if len(c.Value) > maxRuleText {
		return fmt.Sprintf("value must be at most %d bytes", maxRuleText)
	}
	// What a stage can see: the envelope grows step by step, the headers
	// come only with DATA.
	at := stageOrder[stage]
	switch c.Field {
	case FieldFrom:
		if at < stageOrder[StageMail] {
			return "from is known from stage mail on"
		}
	case FieldTo:
		if at < stageOrder[StageRcpt] {
			return "to is known from stage rcpt on"
		}
	case FieldSubject:
		if stage != StageData {
			return "subject is known only at stage data"
		}
	case FieldHeader:
		if stage != StageData {
			return "headers are known only at stage data"
		}
		if c.Name == "" || len(c.Name) > 256 || strings.ContainsAny(c.Name, " :\r\n") {
			return "header conditions need a header name"
		}
		c.Name = textproto.CanonicalMIMEHeaderKey(c.Name)
	default:
		return "field must be from, to, subject or header"
	}
	return ""
}

// sessionView is what a rule can see at a stage.
type sessionView struct {
	Stage   string
	Project string
	From    string
	To      []string // the recipient being checked (rcpt) or the accepted ones (data)
	Subject *string  // nil before data
	Header  map[string][]string
}

func (c RuleCondition) values(v *sessionView) []string {
	switch c.Field {
	case FieldFrom:
		if v.From == "" {
			return nil
		}
		return []string{v.From}
	case FieldTo:
		return v.To
	case FieldSubject:
		if v.Subject == nil || *v.Subject == "" {
			return nil
		}
		return []string{*v.Subject}
	case FieldHeader:
		return v.Header[c.Name]
	}
	return nil
}

func (c RuleCondition) holds(v *sessionView) bool {
	found := c.values(v)
	switch c.Op {
	case OpExists:
		return len(found) > 0
	case OpNotExists:
		return len(found) == 0
	}
	hit := false
	for _, x := range found {
		if c.Op == OpContains {
			hit = strings.Contains(strings.ToLower(x), strings.ToLower(c.Value))
		} else {
			hit = globMatch(c.Value, x)
		}
		if hit {
			break
		}
	}
	if c.Op == OpNotEquals {
		return !hit
	}
	return hit
}

// globMatch compares case-insensitively; * in pattern is any text.
func globMatch(pattern, s string) bool {
	pattern, s = strings.ToLower(pattern), strings.ToLower(s)
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, last)
}

func (r *Rule) matches(v *sessionView) bool {
	if !r.Enabled || r.Stage != v.Stage {
		return false
	}
	if r.Project != "" && r.Project != v.Project {
		return false
	}
	for _, c := range r.Conditions {
		if !c.holds(v) {
			return false
		}
	}
	return true
}

// ruleStore keeps the rules: config rules first (read-only), then the stored
// ones by position, cached and reloaded after each write.
type ruleStore struct {
	db *sql.DB
	// roll returns 0..99; tests replace it.
	roll func() int

	mu     sync.RWMutex
	config []Rule
	stored []Rule
}

func newRuleStore(db *sql.DB) *ruleStore {
	return &ruleStore{db: db, roll: func() int { return rand.IntN(100) }}
}

func (s *ruleStore) setConfig(rules []Rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config = make([]Rule, len(rules))
	for i, r := range rules {
		r.ID = fmt.Sprintf("config-%d", i+1)
		r.Source, r.ReadOnly, r.Position = "config", true, i
		s.config[i] = r
	}
}

func (s *ruleStore) reload() error {
	if s.db == nil {
		return nil
	}
	rows, err := s.db.Query(`SELECT id, COALESCE(project, ''), name, stage, conditions, action, reply_code, reply_enhanced,
		reply_message, delay_ms, probability, enabled, position, source, created_at, updated_at FROM smtp_rules ORDER BY position, created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var rules []Rule
	for rows.Next() {
		var r Rule
		var conditions string
		var enabled int
		if err := rows.Scan(&r.ID, &r.Project, &r.Name, &r.Stage, &conditions, &r.Action, &r.Reply.Code, &r.Reply.Enhanced,
			&r.Reply.Message, &r.DelayMs, &r.Probability, &enabled, &r.Position, &r.Source, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		r.Enabled = enabled == 1
		_ = json.Unmarshal([]byte(conditions), &r.Conditions)
		if r.Conditions == nil {
			r.Conditions = []RuleCondition{}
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

func (s *ruleStore) refresh() {
	if err := s.reload(); err != nil {
		slog.Warn("smtp rules: failed to reload after a write", "err", err)
	}
}

func (s *ruleStore) list() []Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Rule, 0, len(s.config)+len(s.stored))
	out = append(out, s.config...)
	return append(out, s.stored...)
}

func (s *ruleStore) get(id string) (Rule, error) {
	for _, r := range s.list() {
		if r.ID == id {
			return r, nil
		}
	}
	return Rule{}, errRuleNotFound
}

// match returns the first rule that matches v and fires, or nil. A matching
// rule that loses its probability roll is skipped as if it did not match, so
// the rules after it still get their turn (#9100): "fires 30 % of the time"
// never hides the rest of the list the other 70 %.
func (s *ruleStore) match(v *sessionView) *Rule {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, list := range [][]Rule{s.config, s.stored} {
		for i := range list {
			if !list[i].matches(v) {
				continue
			}
			if list[i].Probability < 100 && s.roll() >= list[i].Probability {
				continue
			}
			r := list[i]
			return &r
		}
	}
	return nil
}

func (s *ruleStore) create(r Rule, source string) (Rule, error) {
	if err := r.Normalize(); err != nil {
		return Rule{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	r.ID, r.Source, r.ReadOnly = event.GenerateUUID(), source, false
	r.CreatedAt, r.UpdatedAt = now, now
	conditions, _ := json.Marshal(r.Conditions)
	res, err := s.db.Exec(`INSERT INTO smtp_rules
		(id, project, name, stage, conditions, action, reply_code, reply_enhanced, reply_message, delay_ms, probability, enabled, position, source, created_at, updated_at)
		SELECT ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
			(SELECT COALESCE(MAX(position), -1) + 1 FROM smtp_rules), ?, ?, ?
		WHERE (SELECT COUNT(*) FROM smtp_rules WHERE COALESCE(project, '') = ?) < ?`,
		r.ID, r.Project, r.Name, r.Stage, string(conditions), r.Action, r.Reply.Code, r.Reply.Enhanced, r.Reply.Message,
		r.DelayMs, r.Probability, boolInt(r.Enabled), r.Source, r.CreatedAt, r.UpdatedAt, r.Project, MaxRulesPerProj)
	if err != nil {
		return Rule{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Rule{}, RuleError{"project": fmt.Sprintf("at most %d rules per project; delete unused ones first", MaxRulesPerProj)}
	}
	if err := s.db.QueryRow(`SELECT position FROM smtp_rules WHERE id = ?`, r.ID).Scan(&r.Position); err != nil {
		return Rule{}, err
	}
	s.refresh()
	return r, nil
}

func (s *ruleStore) update(id string, r Rule) (Rule, error) {
	old, err := s.get(id)
	if err != nil {
		return Rule{}, err
	}
	if old.ReadOnly {
		return Rule{}, errRuleReadOnly
	}
	if err := r.Normalize(); err != nil {
		return Rule{}, err
	}
	r.ID, r.Source, r.Position, r.CreatedAt, r.ReadOnly = id, old.Source, old.Position, old.CreatedAt, false
	r.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	conditions, _ := json.Marshal(r.Conditions)
	if _, err := s.db.Exec(`UPDATE smtp_rules SET project = NULLIF(?, ''), name = ?, stage = ?, conditions = ?, action = ?,
		reply_code = ?, reply_enhanced = ?, reply_message = ?, delay_ms = ?, probability = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		r.Project, r.Name, r.Stage, string(conditions), r.Action, r.Reply.Code, r.Reply.Enhanced, r.Reply.Message,
		r.DelayMs, r.Probability, boolInt(r.Enabled), r.UpdatedAt, id); err != nil {
		return Rule{}, err
	}
	s.refresh()
	return r, nil
}

func (s *ruleStore) delete(id string) error {
	old, err := s.get(id)
	if err != nil {
		return err
	}
	if old.ReadOnly {
		return errRuleReadOnly
	}
	if _, err := s.db.Exec(`DELETE FROM smtp_rules WHERE id = ?`, id); err != nil {
		return err
	}
	s.refresh()
	return nil
}

// reorder puts the listed stored rules first, in that order; the rest keep
// their order after them. Config rules cannot be moved.
func (s *ruleStore) reorder(ids []string) error {
	s.mu.RLock()
	stored := append([]Rule(nil), s.stored...)
	s.mu.RUnlock()
	byID := make(map[string]bool, len(stored))
	for _, r := range stored {
		byID[r.ID] = true
	}
	seen := map[string]bool{}
	order := make([]string, 0, len(stored))
	for _, id := range ids {
		if !byID[id] {
			return fmt.Errorf("%w: %s", errRuleNotFound, id)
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
		if _, err := tx.Exec(`UPDATE smtp_rules SET position = ? WHERE id = ?`, i, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.refresh()
	return nil
}

// move puts a stored rule at index pos among the stored rules (clamped).
func (s *ruleStore) move(id string, pos int) error {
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
		return fmt.Errorf("%w: %s", errRuleNotFound, id)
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
