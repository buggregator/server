package mcpdebug

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

const (
	maxOwnCalls = 20 // open at once
	// sayTime is how long a server may take for a message it does not answer.
	sayTime = 10 * time.Second
	// listenTime is how long a call waits for the stream beside it to open.
	listenTime = 2 * time.Second
)

// callTime is how long a call of a person may take, their own answers included.
var callTime = 30 * time.Minute

// ownCalls are the open calls of persons, by the id of the call.
type ownCalls struct {
	mu     sync.Mutex
	open   map[string]*ownCall
	places int // taken, also by those that do not run yet
	closed bool
	wg     sync.WaitGroup // what they do in the background
}

// ownCall is one call a person makes. It is sent once: nothing here repeats it.
type ownCall struct {
	m      *Module
	a      *asker
	method string
	params map[string]any
	more   http.Header // for the headers, from the arguments
	source string
	ctx    context.Context // over at the end of the call
	cancel context.CancelFunc

	mu sync.Mutex // before rec.mu
	c  *call
	id int // of the last request
	// asked are the open questions, by the key a person answers with. A legacy
	// server has asked in requests of its own: those are their ids.
	asked   map[string]asked
	waiting bool // the server wants the call again, with the answers
	state   json.RawMessage
	over    bool
}

// asked is an open question.
type asked struct {
	id   json.RawMessage // of the request of a legacy server
	what json.RawMessage
}

// take reserves a place for a call.
func (o *ownCalls) take() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.places >= maxOwnCalls {
		return &askError{reason: whyBusy, text: fmt.Sprintf("%d calls are open already: stop one, or wait for its end", o.places)}
	}
	o.places++
	return nil
}

func (o *ownCalls) giveBack() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.places--
}

// background runs f, which Close waits for. It reports false after Close.
func (o *ownCalls) background(f func()) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false
	}
	o.wg.Go(f)
	return true
}

func (o *ownCalls) find(id string) *ownCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.open[id]
}

// leave lets go of the calls that are deleted.
func (o *ownCalls) leave(which func(*ownCall) bool) {
	o.mu.Lock()
	all := slices.Collect(maps.Values(o.open))
	o.mu.Unlock()
	for _, one := range all {
		one.mu.Lock()
		if which(one) {
			one.close(true)
		}
		one.mu.Unlock()
	}
}

func (o *ownCalls) close() {
	o.mu.Lock()
	o.closed = true
	for _, one := range o.open {
		one.cancel()
	}
	o.mu.Unlock()
	o.wg.Wait()
}

// start shakes hands with the server and calls. An error means that it was not
// called.
func (o *ownCall) start(r *http.Request) (map[string]any, error) {
	m := o.m
	if err := m.own.take(); err != nil {
		return nil, err
	}
	o.a.can = map[string]any{"elicitation": struct{}{}}
	ctx, cancel := context.WithTimeout(r.Context(), askTime)
	defer cancel()
	defer context.AfterFunc(m.stopped, cancel)()
	_, err := o.a.connect(ctx)
	if err == nil && ctx.Err() != nil { // nobody would see the call
		err = &askError{reason: whyNotReached, text: "the request was over before the call was made"}
	}
	if err != nil {
		m.own.giveBack()
		o.a.forgetKey(err)
		m.own.background(o.a.close)
		return nil, err
	}

	o.ctx, o.cancel = context.WithTimeout(m.stopped, callTime)
	o.a.hear = o.hear
	o.mu.Lock()
	defer o.mu.Unlock()
	beside := o.listen()
	x := o.begin(nil)
	if o.c == nil {
		o.over = true
		o.cancel()
		m.own.giveBack()
		m.own.background(o.a.close)
		return nil, &askError{reason: whyNotConnected, text: "the server was deleted meanwhile"}
	}
	m.own.mu.Lock()
	if m.own.open == nil {
		m.own.open = map[string]*ownCall{}
	}
	m.own.open[o.c.ID] = o
	m.own.mu.Unlock()
	m.rec.mu.Lock()
	beside.calls = []*call{o.c}
	m.rec.mu.Unlock()
	context.AfterFunc(o.ctx, o.expire)
	shown := m.rec.shown(o.c)
	if !m.own.background(func() { o.run(x) }) {
		m.rec.giveUp(o.c, stateLost, "Buggregator stops")
		o.close(false)
	}
	return shown, nil
}

// listen opens the stream of a legacy session beside the calls: many a server
// asks its questions there, and drops them when nobody listens. What comes is
// read once the call is made. o.mu is held.
func (o *ownCall) listen() *link {
	h := o.a.headers("")
	h.Del("Content-Type")
	h.Set("Accept", "text/event-stream")
	l := o.a.link(h, o.source)
	if o.a.session == "" {
		return l
	}
	there := make(chan struct{})
	o.m.own.background(func() {
		resp, err := o.a.send(o.ctx, http.MethodGet, h, nil, traceContext{})
		close(there)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			return // most have none
		}
		over := false
		events := &sseReader{event: func(k kept) {
			if !over && !k.cut() {
				over = o.hear(readMessages(k.body), nil, func() { safely(func() { l.fromServer(k) }) })
			}
		}}
		buf := make([]byte, 32<<10)
		for !over {
			n, err := resp.Body.Read(buf)
			events.write(buf[:n])
			if err != nil {
				return
			}
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		o.close(false) // the answer came here
	})
	select {
	case <-there:
	case <-time.After(listenTime):
	case <-o.ctx.Done():
	}
	return l
}

// begin makes the request of the next round. o.mu is held.
func (o *ownCall) begin(answers map[string]any) *exchange {
	params, more := maps.Clone(o.params), http.Header{}
	if o.c != nil {
		params["inputResponses"] = answers
		if idKey(o.state) != "" {
			params["requestState"] = o.state
		}
	}
	if o.a.isModern() {
		name, _ := params["name"].(string)
		if o.method == "resources/read" {
			name, _ = params["uri"].(string)
		}
		more.Set("Mcp-Name", headerText(name))
		maps.Copy(more, o.more)
	}
	x := o.a.begin(o.method, params, more, o.source, o.c)
	o.id, o.waiting, o.asked, o.state = o.a.lastID, false, nil, nil
	o.m.rec.mu.Lock()
	defer o.m.rec.mu.Unlock()
	if len(x.link.calls) == 0 {
		o.c = nil // deleted
	} else {
		o.c = x.link.calls[0]
	}
	return x
}

func (o *ownCall) run(x *exchange) {
	res, _, err := o.a.exchange(o.ctx, x)
	if err == nil && res.Type == "input_required" {
		return // another round follows, or the end: see hear
	}
	o.a.forgetKey(err)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.close(false)
}

// hear reads what the server says before the pages are told: a person may
// answer at once.
func (o *ownCall) hear(said []*message, answer *message, record func()) (over bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.over {
		return true
	}
	cannot := "" // what it wants that nobody here can give
	type refusal struct{ key, method string }
	var refused []refusal
	for _, m := range said {
		switch {
		case m == answer && m.Error == nil:
			var res result
			if json.Unmarshal(m.Result, &res) != nil || res.Type != "input_required" {
				continue
			}
			o.waiting, o.state, o.asked = true, res.RequestState, map[string]asked{}
			for key, raw := range res.InputRequests {
				var q message
				_ = json.Unmarshal(raw, &q)
				if !hasForm(&q) {
					cannot = cmp.Or(q.Method, "something unknown")
				}
				o.asked[key] = asked{what: raw}
			}
		case m.isRequest() && hasForm(m):
			if o.asked == nil {
				o.asked = map[string]asked{}
			}
			o.asked[idKey(m.ID)] = asked{m.ID, marshal(map[string]any{"params": m.Params})}
		case m.isRequest():
			refused = append(refused, refusal{string(m.ID), m.Method})
		case m.Method == "notifications/cancelled":
			var p params
			_ = json.Unmarshal(m.Params, &p)
			delete(o.asked, idKey(p.RequestID))
		}
	}
	record()
	for _, q := range refused {
		answer := map[string]any{"error": map[string]any{"code": -32601, "message": "Buggregator cannot answer " + q.method}}
		if q.method == "ping" {
			answer = map[string]any{"result": struct{}{}}
		}
		body := o.answer(json.RawMessage(q.key), answer)
		o.m.own.background(func() { _ = o.say(o.ctx, body) })
	}
	if cannot != "" {
		o.m.rec.giveUp(o.c, stateLost, fmt.Sprintf("the server asks for %s, which Buggregator cannot answer", start(secrets.Text(o.a.secrets.Text(cannot)), 100)))
		o.close(false)
	}
	return o.over || o.m.rec.isOver(o.c) // also by an answer too long to be read
}

// questions are those of a call that wait for an answer, from memory: where
// contents are not stored, a person still has to see what they answer.
func (o *ownCalls) questions(c *callRow) []*question {
	one := o.find(c.ID)
	if one == nil {
		return []*question{}
	}
	one.mu.Lock()
	defer one.mu.Unlock()
	all := map[string]json.RawMessage{}
	for key, q := range one.asked {
		all[key] = q.what
	}
	l := one.a.link(http.Header{}, one.source)
	return append([]*question{}, readQuestions(string(l.byKey(marshal(all))), 0)...)
}

// hasForm reports whether a person can answer a question here.
func hasForm(m *message) bool {
	var p struct{ Mode string }
	_ = json.Unmarshal(m.Params, &p)
	return m.Method == "elicitation/create" && (p.Mode == "" || p.Mode == "form")
}

// answer records the answer to a request of the server, before it is sent.
func (o *ownCall) answer(id json.RawMessage, with map[string]any) []byte {
	with["jsonrpc"], with["id"] = "2.0", id
	body := marshal(with)
	safely(func() { o.a.link(o.a.headers(""), o.source).fromAgent(body, len(body)) })
	return body
}

// say sends the server a message it does not answer.
func (o *ownCall) say(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, sayTime)
	defer cancel()
	resp, err := o.a.send(ctx, http.MethodPost, o.a.headers(""), body, traceContext{})
	if err != nil {
		return &askError{reason: whyNotReached, text: "the server did not take it: " + secrets.Text(o.a.secrets.Text(reason(err)))}
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return &askError{reason: whyBadAnswer, text: "the server did not take it: " + o.a.secrets.Text(resp.Status)}
	}
	return nil
}

// close is the end of the call; its last state is recorded. The server is told
// when it still works on it. o.mu is held.
func (o *ownCall) close(tell bool) {
	if o.over {
		return
	}
	o.over = true
	o.m.own.mu.Lock()
	delete(o.m.own.open, o.c.ID)
	o.m.own.places--
	o.m.own.mu.Unlock()
	body := marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": o.id, "reason": "stopped by the person"}})
	tell = tell && !o.a.isModern() // a modern one sees the connection close
	if !o.m.own.background(func() {
		if tell {
			ctx, cancel := context.WithTimeout(o.ctx, endTime)
			_ = o.say(ctx, body)
			cancel()
		}
		o.cancel()
		o.a.close()
	}) {
		o.cancel()
	}
}

// expire ends a call nobody answered the question of in time. One the server
// works on ends by itself: its exchange is over.
func (o *ownCall) expire() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.over || !o.waiting {
		return
	}
	if o.m.stopped.Err() == nil && errors.Is(o.ctx.Err(), context.DeadlineExceeded) {
		o.m.rec.giveUp(o.c, stateLost, fmt.Sprintf("nobody answered the server within %s", callTime))
	}
	o.close(false)
}

var errNotRunning = &askError{reason: whyNotRunning, text: "this call is over, or it is not one of yours"}

// running finds the call a request is about and locks it.
func (m *Module) running(r *http.Request, in any, id *string) (*ownCall, error) {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxRequest)).Decode(in); err != nil || *id == "" {
		return nil, inputError(`the body must be JSON: {"call_id": "<id>"}, for a reply with "replies": {"<key>": {"action": "accept", "content": {…}}}`)
	}
	o := m.own.find(*id)
	if o == nil {
		return nil, errNotRunning
	}
	o.mu.Lock()
	if o.over {
		o.mu.Unlock()
		return nil, errNotRunning
	}
	return o, nil
}

func (m *Module) stopCall(r *http.Request) (any, error) {
	var in struct {
		CallID string `json:"call_id"`
	}
	o, err := m.running(r, &in, &in.CallID)
	if err != nil {
		return nil, err
	}
	defer o.mu.Unlock()
	m.rec.giveUp(o.c, stateCancelled, "")
	o.close(true)
	return accepted{"call": m.rec.shown(o.c)}, nil
}

// reply is what a person says to a question.
type reply struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content"`
}

func (m *Module) replyTo(r *http.Request) (any, error) {
	var in struct {
		CallID  string           `json:"call_id"`
		Replies map[string]reply `json:"replies"`
	}
	o, err := m.running(r, &in, &in.CallID)
	if err != nil {
		return nil, err
	}
	shown, late, err := o.reply(in.Replies)
	o.mu.Unlock()
	if err != nil {
		return nil, err
	}
	for _, body := range late {
		// The call may end before the server has said it took the reply.
		err := o.say(m.stopped, body)
		o.mu.Lock()
		over := o.over
		o.mu.Unlock()
		if err != nil && !over {
			return nil, err
		}
	}
	return accepted{"call": shown}, nil
}

// reply goes on with the call. late are messages still to be sent. o.mu is held.
func (o *ownCall) reply(replies map[string]reply) (shown map[string]any, late [][]byte, err error) {
	if !o.waiting && len(o.asked) == 0 {
		return nil, nil, &askError{reason: whyNotRunning, text: "the server asks nothing now"}
	}
	answers := map[string]any{}
	for key, one := range replies {
		if _, ok := o.asked[key]; !ok {
			return nil, nil, inputError(fmt.Sprintf("replies: there is no open question %q", start(key, 100)))
		}
		answer := map[string]any{"action": one.Action}
		switch one.Action {
		case "accept":
			content, ok := object(one.Content)
			if !ok {
				return nil, nil, inputError(fmt.Sprintf("replies: the content for %q must be a JSON object", start(key, 100)))
			}
			answer["content"] = content
		case "decline", "cancel":
		default:
			return nil, nil, inputError(fmt.Sprintf("replies: the action for %q must be accept, decline or cancel", start(key, 100)))
		}
		answers[key] = answer
	}
	if len(answers) < len(o.asked) {
		return nil, nil, inputError("replies: all open questions are answered at once: " + strings.Join(sortedKeys(o.asked), ", "))
	}
	c := o.c
	if !o.waiting {
		for _, key := range sortedKeys(o.asked) {
			late = append(late, o.answer(o.asked[key].id, map[string]any{"result": answers[key]}))
		}
		o.asked = nil
		return o.m.rec.shown(c), late, nil
	}
	x := o.begin(answers)
	if o.c == nil {
		o.c = c
		o.close(false)
		return nil, nil, errNotRunning
	}
	shown = o.m.rec.shown(c)
	if !o.m.own.background(func() { o.run(x) }) {
		o.close(false)
	}
	return shown, nil, nil
}

// object reads a JSON object, {} for none.
func object(raw json.RawMessage) (json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage("{}"), true
	}
	return raw, raw[0] == '{' && json.Valid(raw)
}

// callInput is the body of a call from the form, or of a repeat.
type callInput struct {
	Server    string            `json:"server"`
	Tool      string            `json:"tool"`
	CallID    string            `json:"call_id"`
	Arguments json.RawMessage   `json:"arguments"`
	Confirm   bool              `json:"confirm"`
	Headers   map[string]string `json:"headers"`
}

func (in *callInput) read(r *http.Request) (given bool, key http.Header, err error) {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxRequest)).Decode(in); err != nil {
		return false, nil, inputError("the body must be JSON of up to 32 MB")
	}
	given = len(in.Arguments) > 0 && string(in.Arguments) != "null"
	args, ok := object(in.Arguments)
	if !ok {
		return false, nil, inputError("arguments must be a JSON object")
	}
	in.Arguments = args
	key, err = givenKey(in.Headers)
	return given, key, err
}

// mayCall says why persons cannot call on a server, nil when they can.
func (m *Module) mayCall(row *serverRow) (*server, *askError) {
	if m.cfg.NoRepeat {
		return nil, &askError{reason: whyRepeatOff, text: "calling a tool from here is off in Buggregator (mcp_debug.repeat)"}
	}
	return m.askable(row)
}

// callable tells a page whether it may offer a call.
func (m *Module) callable(row *serverRow) map[string]any {
	out := m.refreshJSON(row)
	if _, no := m.mayCall(row); no != nil {
		out["can"], out["why_not"], out["key"] = false, no.reason, "none"
	}
	return out
}

func (m *Module) callTool(r *http.Request) (any, error) {
	var in callInput
	_, key, err := in.read(r)
	if err != nil {
		return nil, err
	}
	if in.Server == "" || in.Tool == "" {
		return nil, inputError(`the body needs the id of a server and the name of a tool: {"server": "<id>", "tool": "find_orders", "arguments": {…}}`)
	}
	m.rec.queue.Flush()
	row, err := m.oneServer(r.Context(), in.Server)
	if err != nil {
		return nil, err
	}
	o := &ownCall{m: m, method: "tools/call", source: byForm, params: map[string]any{"name": in.Tool, "arguments": in.Arguments}}
	return m.startCall(r, row, o, key, in.Confirm)
}

func (m *Module) repeat(r *http.Request) (any, error) {
	var in callInput
	given, key, err := in.read(r)
	if err != nil {
		return nil, err
	}
	if in.CallID == "" {
		return nil, inputError(`the body needs the id of a call: {"call_id": "<id>"}, with "arguments" to change them`)
	}
	m.rec.queue.Flush()
	c, parts, err := m.oneCall(r.Context(), in.CallID)
	if err != nil {
		return nil, err
	}
	if c.Service {
		return nil, &askError{reason: whyService, text: "this is a message of the protocol, not a call"}
	}
	row, err := m.oneServer(r.Context(), c.ServerID)
	if err != nil {
		return nil, err
	}
	if _, no := m.mayCall(row); no != nil {
		return nil, no
	}
	args, kept := keptArguments(parts)
	switch {
	case given && !strings.Contains(string(in.Arguments), secrets.Mark):
		args = in.Arguments
	case given || kept != argsWhole:
		return nil, &askError{reason: whyArguments, text: "the arguments of this call are not kept whole, or " + secrets.Mark + " stands for a hidden value: give all of them"}
	}
	o := &ownCall{m: m, method: c.Method, source: byRepeat}
	if c.Method == "resources/read" {
		var of struct{ URI string }
		if _ = json.Unmarshal(args, &of); of.URI == "" {
			return nil, inputError(`arguments: a resource needs its address, {"uri": "…"}`)
		}
		o.params = map[string]any{"uri": of.URI}
	} else {
		o.params = map[string]any{"name": c.Name, "arguments": args}
	}
	return m.startCall(r, row, o, key, in.Confirm)
}

// startCall checks what both ways have in common, and calls.
func (m *Module) startCall(r *http.Request, row *serverRow, o *ownCall, key http.Header, confirmed bool) (any, error) {
	srv, no := m.mayCall(row)
	if no != nil {
		return nil, no
	}
	if o.method == "tools/call" {
		name, args := o.params["name"].(string), o.params["arguments"].(json.RawMessage)
		tool, err := m.tool(r.Context(), row, name)
		if err != nil {
			return nil, err
		}
		if risk := destructive(tool); risk != false && !confirmed {
			text := fmt.Sprintf("the server does not say whether «%s» changes something: confirm the call", start(name, 100))
			if risk == true {
				text = fmt.Sprintf("the server says «%s» may destroy something: confirm the call", start(name, 100))
			}
			return nil, &askError{reason: whyConfirm, text: text}
		}
		o.more = paramHeaders(tool, args)
	}
	o.a = m.newAsker(srv, key)
	shown, err := o.start(r)
	if err != nil {
		return nil, err
	}
	return accepted{"call": shown}, nil
}

// What is left of the arguments of a call.
const (
	argsWhole  = "whole"
	argsHidden = "hidden" // some values
	argsCut    = "cut"
	argsNone   = "none"
)

func keptArguments(parts []part) (args json.RawMessage, kept string) {
	i := slices.IndexFunc(parts, func(p part) bool { return p.kind == "request" })
	if i < 0 {
		return nil, argsNone
	}
	args, ok := object(json.RawMessage(parts[i].body))
	switch {
	case parts[i].cut || !ok:
		return nil, argsCut
	case strings.Contains(string(args), secrets.Mark):
		return nil, argsHidden
	}
	return args, argsWhole
}

// repeatJSON tells a page whether it may offer a repeat of a call.
func (m *Module) repeatJSON(ctx context.Context, c *callRow, parts []part) (any, error) {
	_, kept := keptArguments(parts)
	out := map[string]any{"can": false, "why_not": whyService, "key": "none", "destructive": nil, "arguments": kept}
	if c.Service {
		return out, nil
	}
	row, err := m.oneServer(ctx, c.ServerID)
	var gone notFoundError
	if errors.As(err, &gone) {
		out["why_not"] = whyNotConnected
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	maps.Copy(out, m.callable(row))
	out["destructive"] = false
	if c.Method == "tools/call" {
		tool, err := m.tool(ctx, row, c.Name)
		if err != nil {
			return nil, err
		}
		out["destructive"] = destructive(tool)
	}
	return out, nil
}

// tool is a tool as the newest list has it, nil when it does not.
func (m *Module) tool(ctx context.Context, row *serverRow, name string) (json.RawMessage, error) {
	var stored string
	err := m.db.QueryRowContext(ctx, `SELECT items FROM mcp_lists WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC LIMIT 1`,
		row.ID, tools.name, row.listTarget()).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []listItem
	if err := json.Unmarshal([]byte(stored), &items); err != nil {
		return nil, err
	}
	for _, it := range items {
		var of struct{ Name string }
		if json.Unmarshal(it.Item, &of) == nil && of.Name == name {
			return it.Item, nil
		}
	}
	return nil, nil
}

// destructive is what a server says of a tool: true, false, or nil when it says
// nothing, or nothing readable. Nothing is not «safe»: by the protocol such a tool may destroy.
func destructive(tool json.RawMessage) any {
	var of struct {
		Annotations struct {
			ReadOnly    json.RawMessage `json:"readOnlyHint"`
			Destructive json.RawMessage `json:"destructiveHint"`
		}
	}
	_ = json.Unmarshal(tool, &of)
	switch {
	case string(of.Annotations.ReadOnly) == "true", string(of.Annotations.Destructive) == "false":
		return false
	case string(of.Annotations.Destructive) == "true":
		return true
	}
	return nil
}

// paramHeaders are the arguments a tool wants as headers, too: those its schema
// marks with x-mcp-header.
func paramHeaders(tool, args json.RawMessage) http.Header {
	var of struct{ InputSchema json.RawMessage }
	_ = json.Unmarshal(tool, &of)
	h := http.Header{}
	var walk func(schema, value json.RawMessage)
	walk = func(schema, value json.RawMessage) {
		var s struct {
			Header     string                     `json:"x-mcp-header"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(schema, &s) != nil || value == nil {
			return
		}
		if s.Header != "" && headerName.MatchString(s.Header) {
			if text, ok := plainText(value); ok {
				h.Set("Mcp-Param-"+s.Header, headerText(text))
			}
		}
		var fields map[string]json.RawMessage
		if len(s.Properties) > 0 && json.Unmarshal(value, &fields) == nil {
			for name, property := range s.Properties {
				walk(property, fields[name])
			}
		}
	}
	walk(of.InputSchema, args)
	return h
}

// plainText is a string, a whole number or a boolean as a text.
func plainText(raw json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	_ = dec.Decode(&v)
	switch v := v.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case json.Number:
		if f, err := v.Float64(); err == nil && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
			return strconv.FormatInt(int64(f), 10), true
		}
	}
	return "", false
}

// headerText is a text as the value of a header: in base64 when it could not
// stand there as it is. decodedHeader reads it back.
func headerText(s string) string {
	const prefix, suffix = "=?base64?", "?="
	odd := strings.ContainsFunc(s, func(r rune) bool { return (r < ' ' || r > '~') && r != '\t' })
	if !odd && strings.TrimSpace(s) == s && !(strings.HasPrefix(s, prefix) && strings.HasSuffix(s, suffix)) {
		return s
	}
	return prefix + base64.StdEncoding.EncodeToString([]byte(s)) + suffix
}
