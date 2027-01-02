package mcpdebug

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// change says what a rule did to a call. It is stored with the call and
// outlives the rule.
type change struct {
	RuleID string `json:"rule_id"`
	Name   string `json:"name"`
	What   string `json:"what"` // the action of the rule
	Text   string `json:"text"`
}

// spoil is what the rules do to one exchange with a server. nil: nothing, and
// then every byte goes on as it came.
type spoil struct {
	l      *link
	rule   *rule            // for a call
	hidden map[string]*rule // for a list of tools, by name
	ask    *message
	modern bool
}

// spoilOf finds the rules for a request. Call it before the request is
// recorded: a call that is spoiled from its start is marked from its start.
// What Buggregator asks for itself is left alone, and so is a batch.
func (m *Module) spoilOf(l *link, body []byte) *spoil {
	rules := m.rules.of(l.srv)
	if len(rules) == 0 || l.source == byUs || !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		return nil
	}
	list := readMessages(body)
	if len(list) != 1 || !list[0].isRequest() {
		return nil
	}
	s := &spoil{l: l, ask: list[0]}
	if s.ask.Method == tools.method {
		s.hidden = map[string]*rule{}
		for _, r := range rules {
			if r.Action == doHide && s.hidden[r.Tool] == nil {
				s.hidden[r.Tool] = r
			}
		}
		if len(s.hidden) == 0 {
			return nil
		}
		return s
	}
	if !isCall(s.ask.Method) {
		return nil
	}
	var p params
	_ = json.Unmarshal(s.ask.Params, &p)
	s.modern = max(p.Meta.Version, l.version) >= modern
	for _, r := range rules {
		if r.Tool == "" || s.ask.Method == tools.use && r.Tool == p.Name {
			s.rule = r
			break
		}
	}
	if s.rule == nil {
		return nil
	}
	switch s.rule.Action {
	case doDelay:
		l.changed = s.rule.did(fmt.Sprintf("held back for %d ms", s.rule.DelayMs))
	case doError:
		l.changed = s.rule.did("answer replaced by an error")
	case doDrop:
		l.changed = s.rule.did("connection cut")
	case doHide:
		l.changed = s.rule.did("tool hidden")
	}
	return s
}

func (r *rule) did(text string) *change { return &change{r.ID, r.Name, r.Action, text} }

var (
	errDropped   = errors.New("a rule in Buggregator cut the connection")
	errTakenBack = errors.New("the call was taken back before a rule in Buggregator let it go")
)

// send asks the server with ask, as the rules want it. An error, a cut and a
// hidden tool do not reach the server: what it does could not be undone.
func (s *spoil) send(ctx context.Context, ask func() (*http.Response, error)) (*http.Response, error) {
	if s == nil {
		return ask()
	}
	if s.rule != nil {
		switch s.rule.Action {
		case doDelay:
			select {
			case <-time.After(time.Duration(s.rule.DelayMs) * time.Millisecond):
			case <-ctx.Done():
				s.l.unasked = true
				return nil, ctx.Err()
			}
			if s.l.allOver() { // an older agent cancels with a message
				s.l.unasked = true
				return nil, errTakenBack
			}
			return ask()
		case doDrop:
			s.l.unasked = true
			return nil, errDropped
		case doError:
			s.l.unasked = true
			if s.ask.Method == tools.use {
				return s.toolError(), nil
			}
			return s.answer("error", map[string]any{"code": serverError, "message": s.rule.Text}), nil
		case doHide:
			s.l.unasked = true
			var p params
			_ = json.Unmarshal(s.ask.Params, &p)
			return s.answer("error", map[string]any{"code": -32602, "message": fmt.Sprintf("Tool %s not found", p.Name)}), nil
		}
	}
	resp, err := ask()
	if err != nil {
		return nil, err
	}
	resp.Header.Del("Content-Length")
	isStream := strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	resp.Body = &spoiledBody{ReadCloser: resp.Body, stream: isStream, change: s.change}
	return resp, nil
}

// toolError is an error as a tool gives it: the model reads the text.
func (s *spoil) toolError() *http.Response {
	result := map[string]any{"content": []any{map[string]string{"type": "text", "text": s.rule.Text}}, "isError": true}
	if s.modern {
		result["resultType"] = "complete"
	}
	return s.answer("result", result)
}

// answer is one in the server's place.
func (s *spoil) answer(kind string, v any) *http.Response {
	body := marshal(map[string]any{"jsonrpc": "2.0", "id": s.ask.ID, kind: v})
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(body))}
}

// change spoils the message if it is the answer.
func (s *spoil) change(raw []byte) ([]byte, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m["result"] == nil || m["method"] != nil || idKey(m["id"]) != idKey(s.ask.ID) {
		return nil, false
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(m["result"], &result) != nil {
		return nil, false
	}
	var did *change
	if s.hidden != nil {
		did = s.hide(result)
	} else if cutInHalf(result) {
		did = s.rule.did("text cut in half")
	}
	if did == nil {
		return nil, false
	}
	s.l.mark(idKey(s.ask.ID), did)
	m["result"] = marshal(result)
	return marshal(m), true
}

// hide takes the hidden tools off a list. The record keeps the whole list as
// what the server has.
func (s *spoil) hide(result map[string]json.RawMessage) *change {
	var all []json.RawMessage
	if json.Unmarshal(result["tools"], &all) != nil {
		return nil
	}
	left, names := []json.RawMessage{}, []string{}
	var first *rule
	for _, one := range all {
		var tool struct{ Name string }
		_ = json.Unmarshal(one, &tool)
		r := s.hidden[tool.Name]
		if r == nil {
			left = append(left, one)
			continue
		}
		if first == nil {
			first = r
		}
		names = append(names, tool.Name)
	}
	if first == nil {
		return nil
	}
	s.l.whole = all
	result["tools"] = marshal(left)
	return first.did(start("hidden: "+strings.Join(names, ", "), errorLen))
}

// cutInHalf leaves the first half of each text of an answer. The structure
// goes: an agent that gets both takes it, and would not see the cut.
func cutInHalf(result map[string]json.RawMessage) (cut bool) {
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
			result[field], cut = marshal(list), true
		}
	}
	if v := result["structuredContent"]; v != nil {
		delete(result, "structuredContent")
		cut = cut || string(v) != "null"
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
		b["text"], cut = marshal(start(text, utf8.RuneCountInString(text)/2)), true
	}
	for _, field := range []string{"resource", "content"} {
		if inner, ok := halfBlock(b[field]); ok {
			b[field], cut = inner, true
		}
	}
	return marshal(b), cut
}

// spoiledBody is the body of an answer with one message in it changed. All
// else goes through as it is: a stream event by event, JSON when it is whole.
// An answer that came packed though nobody asked for it is not changed.
type spoiledBody struct {
	io.ReadCloser
	stream  bool
	change  func(message []byte) ([]byte, bool)
	held    []byte
	read    int // of held: whole lines of a block that has not ended
	out     []byte
	err     error
	through bool // too long to be held
}

func (b *spoiledBody) Read(p []byte) (int, error) {
	for len(b.out) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		n, err := b.ReadCloser.Read(p)
		b.take(p[:n])
		if b.err = err; err == nil {
			continue
		}
		if !b.stream && err == io.EOF {
			if changed, ok := b.change(b.held); ok {
				b.held = changed
			}
		}
		b.out, b.held = append(b.out, b.held...), nil
	}
	n := copy(p, b.out)
	b.out = b.out[n:]
	return n, nil
}

func (b *spoiledBody) take(chunk []byte) {
	if b.held = append(b.held, chunk...); b.through || len(b.held) > maxKept {
		b.out, b.held, b.through = append(b.out, b.held...), nil, true
		return
	}
	if !b.stream || !bytes.ContainsAny(chunk, "\r\n") {
		return
	}
	for {
		line, _, rest, whole := cutLine(b.held[b.read:])
		if !whole || len(line) > 0 && len(rest) == 0 && b.held[len(b.held)-1] == '\r' {
			return // the \n of this \r may come yet, and is no empty line
		}
		if b.read = len(b.held) - len(rest); len(line) > 0 {
			continue
		}
		// The \n of an empty line may come later too. Then it goes through as a
		// block of its own, the bytes are the same.
		block := b.held[:b.read]
		if data, isEvent, _ := readBlock(block); isEvent {
			if changed, ok := b.change([]byte(data)); ok {
				block = withData(block, string(changed))
			}
		}
		b.out, b.held, b.read = append(b.out, block...), rest, 0
	}
}

// marked puts the mark of a rule on a call. r.mu is held.
func (l *link) marked(c *call, did *change) {
	if did == nil {
		return
	}
	c.Changed = string(marshal(did))
	l.rec.queue.Put(write{hit: did.RuleID}, 0, true)
}

// mark is marked for the open call with this id, whose answer is being changed.
func (l *link) mark(id string, did *change) {
	l.rec.mu.Lock()
	defer l.rec.mu.Unlock()
	for _, c := range l.calls {
		if c.id == id && !c.done() {
			l.marked(c, did)
			return
		}
	}
}

// allOver: nobody waits for an answer on the link any more.
func (l *link) allOver() bool {
	l.rec.mu.Lock()
	defer l.rec.mu.Unlock()
	for _, c := range l.calls {
		if !c.done() {
			return false
		}
	}
	return len(l.calls) > 0
}
