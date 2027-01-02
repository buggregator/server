package mcpwire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// A rule spoils the answers of a server on purpose, to see what the agent does
// then. What it does to a message is here, for both ways in: a server over HTTP
// is spoiled by Buggregator, a program by its mcp-tap.

// RulesPath gives a tap the rules for its program: start is the id of the start,
// rev what the tap has. The answer waits until the rules are others, up to
// RulesHold.
const RulesPath = Path + "/rules"

// RulesHold is how long a question for the rules waits.
const RulesHold = 25 * time.Second

// Actions of a rule.
const (
	DoDelay = "delay" // hold the call back, then pass it on
	DoError = "error" // answer with an error, the server is not asked
	DoCut   = "cut"   // leave the first half of the answer: of its texts and its structure
	DoDrop  = "drop"  // cut the connection, the server is not asked
	DoHide  = "hide"  // the agent does not see the tool
)

// Dropped is why a call has no answer then.
const Dropped = "a rule in Buggregator cut the connection"

// Rule is one that is on.
type Rule struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Tool    string `json:"tool"` // "": every call to the server
	Action  string `json:"action"`
	DelayMs int    `json:"delay_ms"`
	Text    string `json:"text"`
}

// Rules are those for one server, the one that wins first.
type Rules struct {
	Rev   string  `json:"rev"`
	Rules []*Rule `json:"rules"`
}

// Change says what a rule did to a call. It is stored with the call and
// outlives the rule.
type Change struct {
	RuleID string `json:"rule_id"`
	Name   string `json:"name"`
	What   string `json:"what"` // the action of the rule
	Text   string `json:"text"`
}

func (r *Rule) did(text string) *Change { return &Change{r.ID, r.Name, r.Action, text} }

// serverError is the JSON-RPC code of our own answers.
const serverError = -32000

// Spoil is what the rules do to one request and its answer.
type Spoil struct {
	ID     string // of the request, see IDKey
	id     json.RawMessage
	method string
	tool   string
	rule   *Rule            // for a call
	hidden map[string]*Rule // for a list of tools, by name
	modern bool
}

// SpoilOf finds the rules for a message of an agent, nil when there is none for
// it. A batch is left alone. version is that of the connection, when known.
func SpoilOf(rules []*Rule, message []byte, version string) *Spoil {
	message = bytes.TrimSpace(message)
	if len(rules) == 0 || !bytes.HasPrefix(message, []byte("{")) {
		return nil
	}
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(message, &m) != nil || m.Method == "" || len(m.ID) == 0 || string(m.ID) == "null" {
		return nil
	}
	s := &Spoil{ID: IDKey(m.ID), id: m.ID, method: m.Method}
	if m.Method == "tools/list" {
		s.hidden = map[string]*Rule{}
		for _, r := range rules {
			if r.Action == DoHide && s.hidden[r.Tool] == nil {
				s.hidden[r.Tool] = r
			}
		}
		if len(s.hidden) == 0 {
			return nil
		}
		return s
	}
	if !IsCall(m.Method) {
		return nil
	}
	var p struct {
		Name string `json:"name"`
		Meta struct {
			Version string `json:"io.modelcontextprotocol/protocolVersion"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(m.Params, &p)
	s.tool, s.modern = p.Name, max(p.Meta.Version, version) >= Modern
	for _, r := range rules {
		if r.Tool == "" || m.Method == "tools/call" && r.Tool == p.Name {
			s.rule = r
			return s
		}
	}
	return nil
}

// Action is that of the rule for a call, "" for a list of tools.
func (s *Spoil) Action() string {
	if s.rule == nil {
		return ""
	}
	return s.rule.Action
}

// Delay is how long DoDelay holds the call back.
func (s *Spoil) Delay() time.Duration { return time.Duration(s.rule.DelayMs) * time.Millisecond }

// Asked is the mark of a call that is spoiled from its start, nil when only its
// answer will be.
func (s *Spoil) Asked() *Change {
	switch s.Action() {
	case DoDelay:
		return s.rule.did(fmt.Sprintf("held back for %d ms", s.rule.DelayMs))
	case DoError:
		return s.rule.did("answer replaced by an error")
	case DoDrop:
		return s.rule.did("connection cut")
	case DoHide:
		return s.rule.did("tool hidden")
	}
	return nil
}

// Answer is the one in the server's place, nil when the server is asked, or
// nobody answers. An error as a tool gives it: the model reads the text.
func (s *Spoil) Answer() []byte {
	answer := func(kind string, v any) []byte {
		return Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, kind: v})
	}
	switch s.Action() {
	case DoHide:
		return answer("error", map[string]any{"code": -32602, "message": fmt.Sprintf("Tool %s not found", s.tool)})
	case DoError:
		if s.method != "tools/call" {
			return answer("error", map[string]any{"code": serverError, "message": s.rule.Text})
		}
		result := map[string]any{"content": []any{map[string]string{"type": "text", "text": s.rule.Text}}, "isError": true}
		if s.modern {
			result["resultType"] = "complete"
		}
		return answer("result", result)
	}
	return nil
}

// Changed is an answer that a rule changed.
type Changed struct {
	Message []byte
	Did     *Change
	Hidden  []string // tools taken off the list
}

// Change spoils a message of the server if it is the answer, nil when nothing
// is to be changed in it.
func (s *Spoil) Change(raw []byte) *Changed {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m["result"] == nil || m["method"] != nil || IDKey(m["id"]) != s.ID {
		return nil
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(m["result"], &result) != nil {
		return nil
	}
	c := &Changed{}
	switch {
	case s.hidden != nil:
		var first *Rule
		_, c.Hidden = takeOff(result, func(name string) bool {
			r := s.hidden[name]
			if first == nil {
				first = r
			}
			return r != nil
		})
		if first == nil {
			return nil
		}
		c.Did = first.did(Begin("hidden: "+strings.Join(c.Hidden, ", "), 300))
	case s.Action() == DoCut:
		did := cutInHalf(result)
		if did == "" {
			return nil
		}
		c.Did = s.rule.did(did)
	default:
		return nil
	}
	m["result"] = Marshal(result)
	c.Message = Marshal(m)
	return c
}

// WithoutTools is an answer with a list of tools as the agent got it, and all
// that the server sent.
func WithoutTools(raw []byte, hidden []string) (shown []byte, all []json.RawMessage) {
	var m, result map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || json.Unmarshal(m["result"], &result) != nil {
		return raw, nil
	}
	names := map[string]bool{}
	for _, name := range hidden {
		names[name] = true
	}
	if all, _ = takeOff(result, func(name string) bool { return names[name] }); all == nil {
		return raw, nil
	}
	m["result"] = Marshal(result)
	return Marshal(m), all
}

func takeOff(result map[string]json.RawMessage, hidden func(name string) bool) (all []json.RawMessage, names []string) {
	if json.Unmarshal(result["tools"], &all) != nil {
		return nil, nil
	}
	left := []json.RawMessage{}
	for _, one := range all {
		var tool struct{ Name string }
		_ = json.Unmarshal(one, &tool)
		if hidden(tool.Name) {
			names = append(names, tool.Name)
		} else {
			left = append(left, one)
		}
	}
	if len(names) > 0 {
		result["tools"] = Marshal(left)
	}
	return all, names
}

// cutInHalf leaves the first half of an answer and says so, "" when there is
// nothing to cut. An agent that gets a structure beside the text takes that, so it
// is cut too. It does not go: without it an agent refuses the whole answer of a
// tool with an output schema, and its model sees nothing of it.
func cutInHalf(result map[string]json.RawMessage) string {
	text := cutTexts(result)
	of := result["structuredContent"]
	half, structure := halfValue(of, 0)
	if structure {
		result["structuredContent"] = half
	}
	switch {
	case text && structure:
		return "text and structure cut in half"
	case structure:
		return "structure cut in half"
	case text && len(of) > 0 && string(of) != "null":
		return "text cut in half, its structure has nothing to cut"
	case text:
		return "text cut in half"
	}
	return ""
}

// minSentence is the length of a text with spaces in a structure that is taken
// for a sentence, and minWord that of one without. A shorter one may be a code, a
// date or an id: half of it would break the output schema.
const (
	minSentence = 21
	minWord     = 101
	maxDepth    = 32 // what is deeper stays: each level is decoded again
)

// halfValue leaves the first half of each list in a structure, and of each
// sentence outside of them. Its form stays, so most output schemas still fit.
func halfValue(raw json.RawMessage, depth int) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	var list []json.RawMessage
	var text string
	switch raw = bytes.TrimSpace(raw); {
	case depth == maxDepth:
	case bytes.HasPrefix(raw, []byte("{")) && json.Unmarshal(raw, &fields) == nil:
		cut := false
		for name, one := range fields {
			if half, ok := halfValue(one, depth+1); ok {
				fields[name], cut = half, true
			}
		}
		return Marshal(fields), cut
	case bytes.HasPrefix(raw, []byte("[")) && json.Unmarshal(raw, &list) == nil && len(list) > 0:
		if len(list) > 1 {
			return Marshal(list[:len(list)/2]), true
		}
		half, cut := halfValue(list[0], depth+1)
		return Marshal([]json.RawMessage{half}), cut
	case bytes.HasPrefix(raw, []byte(`"`)) && json.Unmarshal(raw, &text) == nil:
		if n := utf8.RuneCountInString(text); n >= minWord || n >= minSentence && strings.ContainsAny(text, " \n\t") {
			return Marshal(Begin(text, n/2)), true
		}
	}
	return raw, false
}

// cutTexts leaves the first half of each text of an answer.
func cutTexts(result map[string]json.RawMessage) (cut bool) {
	for _, field := range []string{"content", "contents", "messages"} {
		var list []json.RawMessage
		if json.Unmarshal(result[field], &list) != nil || list == nil {
			continue
		}
		some := false
		for i, one := range list {
			if half, ok := halfBlock(one); ok {
				list[i], some = half, true
			}
		}
		if some {
			result[field], cut = Marshal(list), true
		}
	}
	return cut
}

// halfBlock cuts the text of a block, of the resource in it, or of the message
// around it.
func halfBlock(raw json.RawMessage) (json.RawMessage, bool) {
	var b map[string]json.RawMessage
	if json.Unmarshal(raw, &b) != nil {
		return nil, false
	}
	cut := false
	var text string
	if json.Unmarshal(b["text"], &text) == nil && text != "" {
		b["text"], cut = Marshal(Begin(text, utf8.RuneCountInString(text)/2)), true
	}
	for _, field := range []string{"resource", "content"} {
		if inner, ok := halfBlock(b[field]); ok {
			b[field], cut = inner, true
		}
	}
	return Marshal(b), cut
}
