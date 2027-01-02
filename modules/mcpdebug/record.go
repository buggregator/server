package mcpdebug

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
	"github.com/google/uuid"
)

// States of a call.
const (
	stateRunning   = "running"
	stateWaiting   = "waiting"   // for a person's answer
	stateListening = "listening" // an open subscription
	stateOK        = "ok"
	stateTool      = "tool_error"
	stateProtocol  = "protocol_error"
	stateCancelled = "cancelled"
	stateLost      = "lost" // no answer came
)

// failedStates are the ends that went wrong, as SQL and as the filter
// state=failed takes them.
const failedStates = `('tool_error', 'protocol_error', 'lost')`

func isFailed(state string) bool {
	return state == stateTool || state == stateProtocol || state == stateLost
}

const (
	maxBody       = 1 << 20 // stored of one request or answer
	startLen      = 500     // characters of arguments and answer for lists
	errorLen      = 300
	runGap        = 60 * time.Second // a longer silence starts another run
	askedFor      = 10 * time.Minute // a question to a person keeps its run open so long
	resumeFor     = 5 * time.Minute  // an answer may come on another stream so long
	progressEvery = 250 * time.Millisecond
	maxRemembered = 1000 // sessions, waiting calls, runs
	keptEnds      = 100  // progress and log parts: the first and the last of them
)

// Places of the parts of a call. Progress and log have a ring each: a part
// over the cap takes the place of the oldest after the first keptEnds.
const (
	seqHeaders  = 1
	seqRounds   = 10
	seqProgress = 1000
	seqLog      = 2000
)

type part struct {
	call string
	seq  int
	at   time.Time
	kind string
	size int
	cut  bool
	body string
}

type serverRow struct {
	ID, Project, Name, Transport, Source, Target string
	URL                                          string // as given over the API, keys included
	Instructions, Capabilities                   string
	Seen                                         time.Time
	StateCall                                    string // the call that showed State, "": none did
	face
}

// face is what the list of servers shows of what a server said and did: a
// change of it is told to the pages.
type face struct {
	State, Title, Version, Protocol string
	Tools, Resources, Prompts       sql.NullInt64 // how many
	Lists                           [3]string     // hashes of those lists, once one was seen
}

// States of a server: what was last seen of it, nobody asks it. Programs have
// others.
const (
	serverNeverCalled = "never_called"
	serverAnswers     = "answers"
	serverUnreachable = "unreachable" // the last request got no answer
	serverNeedsKey    = "needs_key"   // it answered 401
)

// unlearn forgets what was seen of the server at another address.
func (s *serverRow) unlearn() {
	s.face, s.Instructions, s.Capabilities, s.Seen, s.StateCall = face{State: serverNeverCalled}, "", "", time.Time{}, ""
	if s.Transport == "sse" {
		s.Transport = "http"
	}
}

type runRow struct {
	ID, Project, By, Title             string
	Client, ClientTitle, ClientVersion string
	TraceID, ChatID                    string
	Turn                               string // see migration 075
	Servers                            []string
	Started, Last                      time.Time
	Calls, Failed                      int
}

type callRow struct {
	ID, Project, RunID                 string
	ServerID, ServerName, Transport    string
	Service                            bool
	Source, Method, Name, State        string // Source: byAgents, byForm, byRepeat or byUs
	ErrorCode                          *int
	Error                              string
	HTTPStatus                         *int
	Started, Ended                     time.Time // Ended is zero while it goes on
	EndSeq                             int64     // of a stored call that is over: see ends
	DurationMs                         *int64
	BytesIn, BytesOut, Rounds          int
	Progress, ProgressTotal            *float64
	ProgressText                       string
	Client, ClientTitle, ClientVersion string
	Protocol                           string
	TraceID, SpanID, TraceBy           string
	ToolUseID, ArgsHash                string
	Content                            bool
	ArgsStart, AnswerStart             string
	AnswerChars                        *int   // what a model reads of it, nil: not known
	AnswerTwice                        *bool  // see twice
	Changed                            string // what a rule did to it, a change as JSON
}

// write is one step for the writer: rows as they are now, and new parts.
type write struct {
	server    *serverRow
	run       *runRow
	call      *callRow
	start     *startRow
	list      *listRow
	parts     []part
	trace     *roundTrace
	notify    bool // tell the pages about the call
	news      bool // and about the server
	clear     *string
	drop      *serverRow // delete it with its calls
	moved     *moved
	card      *card      // of the feed
	hit       string     // a rule that did something
	signIn    *signInRow // as it is when it is written, see storeSignIns
	refreshed *signInRefresh
}

// roundTrace is the trace context a later round of a call came with.
type roundTrace struct{ call, id, span, by string }

// recorder turns the messages seen on the way into calls. What it stores has
// its secrets hidden before. Both ways in, HTTP and the tap, use it.
type recorder struct {
	queue     *batch.Queue[write]
	now       func() time.Time
	cardDelay time.Duration

	mu       sync.Mutex
	sessions map[string]session
	open     map[*call]bool
	waiting  []*call           // for a person's answer, oldest first
	early    []earlyReply      // see replied
	broken   []*call           // legacy: the stream ended, the answer may come on another
	runs     []*run            // oldest first
	pages    map[string]*pages // lists that are being read, see listed
	models   bool              // see WatchModels
	asked    toolUses
	loose    []*call // whose answer of a model may still come, oldest first
}

// session is what initialize said, for the calls after it.
type session struct {
	client   clientInfo
	protocol string
	at       time.Time
}

type server struct {
	row         serverRow
	keep        bool // the contents, not only the names
	url         *url.URL
	told        face  // to the pages
	mock        *mock // what answers in its place, nil for a real server
	gone        bool  // deleted: nothing is recorded any more
	last        *tap  // of a program: the start whose state it has, and when that began
	lastStarted time.Time
	key         *credentials // see remember
	spoke       spoken       // to us
}

type run struct {
	runRow
	names     []string // of its calls, for the title
	members   []member
	question  string            // of the person, "" when not known
	namesOnly bool              // it has a call without contents
	of        map[string]*share // by server id
	parent    string            // see link
	open      int
	lastEnd   time.Time
	askedTill time.Time
}

// member is a call of a run, for when one leaves it.
type member struct {
	id, name string
	started  time.Time
}

// share are the calls of one server in a run.
type share struct{ calls, failed int }

type call struct {
	callRow
	rec        *recorder
	now        func() time.Time // of its link
	parent     string
	srv        *server
	run        *run
	id         string // of the request, on this exchange
	session    string // sessionKey
	token      string // of its progress
	stateHash  string // of the server's requestState
	runTrace   string // the trace id that groups calls into a run
	roundStart time.Time
	workedMs   int64
	rounds     int // parts of rounds stored so far
	progresses int
	logs       int
	shown      time.Time // progress was
	ended      time.Time
	left       bool   // the agent closed the exchange
	on         *link  // its last round came on
	cursor     string // of the page of a list it asks for
	// asked are the open questions of a legacy server, by the id of its request.
	asked map[string]bool
	card  *card // to ask for with the next save
}

func (c *call) done() bool { return !c.ended.IsZero() }

// parked: the call waits for another request, with the answer of a person. A
// legacy server asks in a request of its own and still owes this one its answer.
func (c *call) parked() bool { return c.State == stateWaiting && len(c.asked) == 0 }

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// Who made a call.
const (
	byAgents = "agent"
	byForm   = "form"        // a person, by the name of the tool
	byRepeat = "repeat"      // a person, a call that is kept
	byUs     = "buggregator" // the talk around a call of a person, and a refresh
)

func isCall(method string) bool { return mcpwire.IsCall(method) }

// link is one connection between an agent and a server: an HTTP exchange, or
// the life of a program. The ids of JSON-RPC are unique on it only, every
// client counts from 0.
type link struct {
	rec     *recorder
	srv     *server
	keep    bool   // the contents, not only the names
	session string // Mcp-Session-Id, "" in the modern protocol
	agent   string // stands for the session where there is none
	version string
	headers http.Header
	status  int
	calls   []*call
	trace   traceContext // of the exchange, set before the record begins
	now     func() time.Time
	shared  bool // one connection for all calls: a program, or a stream of old SSE
	sse     bool // old SSE
	over    bool // it ended
	replies bool // the agent answers a question of the server, set before the record begins
	// stream is the link the answers come on, when that is another one.
	stream *link
	parent string // the process that started the program, "" when not known
	traced bool   // the trace id is of the tap
	source string // who asks: see callRow.Source
	// resumes is the call a person's answer goes on with, when that is known.
	resumes *call
	target  string // the address of the server, secrets hidden; "" for a program
	// stripped: the tap left the contents out, their size is not known.
	stripped bool
	changed  *mcpwire.Change              // what a rule does to its call from the start, set before the record begins
	unasked  bool                         // a rule answered: this says nothing about the server
	whole    []json.RawMessage            // the list of tools before a rule hid some
	keys     atomic.Pointer[secrets.Keys] // the person's for the server, which may repeat them
}

// text is a text as it may be stored or shown.
func (l *link) text(s string) string { return secrets.Text(l.keys.Load().Text(s)) }

// json is a JSON document as it may be stored, see secrets.JSON.
func (l *link) json(raw []byte) (out []byte, hidden []string) {
	return secrets.JSON(l.keys.Load().JSON(raw))
}

// byKey are questions as they may be stored. Each is hidden on its
// own: a question with the key «password» is no password.
func (l *link) byKey(raw []byte) []byte {
	var all map[string]json.RawMessage
	if json.Unmarshal(raw, &all) != nil {
		clean, _ := l.json(raw)
		return clean
	}
	for key, one := range all {
		all[key], _ = l.json(one)
	}
	return l.keys.Load().JSON(marshal(all))
}

// repliesOf are the answers to questions as they may be stored. The name of the
// question may be all that says «secret»: only what the person did is kept then.
func (l *link) repliesOf(raw []byte) []byte {
	clean, _ := l.json(raw)
	var was, all map[string]json.RawMessage
	if json.Unmarshal(raw, &was) != nil || json.Unmarshal(clean, &all) != nil {
		return clean
	}
	for key, one := range was {
		var reply, hid map[string]json.RawMessage
		if !secrets.Field(key) || json.Unmarshal(one, &reply) != nil || json.Unmarshal(all[key], &hid) != nil {
			continue
		}
		switch a := string(reply["action"]); a {
		case `"accept"`, `"decline"`, `"cancel"`:
			hid["action"] = reply["action"]
			all[key] = marshal(hid)
		}
	}
	return marshal(all)
}

// know adds keys to those the link hides.
func (l *link) know(more *secrets.Keys) { l.keys.Store(l.keys.Load().With(more)) }

// longText is the beginning of a long text. Hidden first, then cut: half a key
// is not known for one.
func (l *link) longText(s string) string {
	return cutBytes(l.text(cutBytes(strings.ToValidUTF8(s, "\uFFFD"), 2*maxBody)), maxBody)
}

func (r *recorder) link(srv *server, h http.Header) *link {
	l := &link{rec: r, srv: srv, keep: srv.keep, session: h.Get("Mcp-Session-Id"), agent: h.Get("User-Agent"), version: h.Get("Mcp-Protocol-Version"), headers: h, now: r.now, source: byAgents}
	r.mu.Lock()
	defer r.mu.Unlock()
	if srv.mock != nil {
		l.changed = srv.mock.mark()
	}
	return l
}

// by is who sends a message: the talk around a call of a person is ours.
func (l *link) by(service bool) string {
	if service && l.source != byAgents {
		return byUs
	}
	return l.source
}

func (l *link) sessionKey() string {
	if l.session == "" {
		return l.srv.row.ID + "\nagent\n" + l.agent
	}
	return l.srv.row.ID + "\nsession\n" + l.session
}

// fromAgent records what the agent sent. size is that of the body.
func (l *link) fromAgent(raw []byte, size int) {
	messages := readMessages(raw)
	for _, m := range messages {
		if len(messages) == 1 {
			m.size = size
		}
		var p params
		if m.isRequest() || m.Method == "notifications/cancelled" {
			_ = json.Unmarshal(m.Params, &p)
		}
		switch {
		case m.isRequest():
			l.request(m, &p)
		case m.Method == "notifications/cancelled":
			l.cancelled(&p)
		case m.isAnswer():
			l.replied(idKey(m.ID), m)
		}
	}
}

// add takes a call in. r.mu is held.
func (l *link) add(c *call) {
	c.on = l
	l.calls = append(l.calls, c)
	if l.stream != nil {
		l.stream.calls = append(l.stream.calls, c)
	}
	l.rec.open[c] = true
}

// drop lets go of a call that goes on elsewhere. r.mu is held.
func (l *link) drop(c *call) {
	l.calls = slices.DeleteFunc(l.calls, func(one *call) bool { return one == c })
	if l.stream != nil {
		l.stream.drop(c)
	}
}

// request begins a call, or goes on with one that waited for a person.
func (l *link) request(m *message, p *params) {
	srv, now := l.srv, l.now()
	c := &call{rec: l.rec, now: l.now, parent: l.parent, srv: srv, id: idKey(m.ID), session: l.sessionKey(), token: idKey(p.Meta.ProgressToken), roundStart: now, cursor: idKey(p.Cursor)}
	c.callRow = callRow{ID: newID(), ServerID: srv.row.ID, ServerName: srv.row.Name,
		Service: !isCall(m.Method), Source: l.by(!isCall(m.Method)), Method: m.Method, State: stateRunning, Started: now, BytesIn: m.size, Rounds: 1,
		Protocol: l.version, ToolUseID: start(p.Meta.ToolUseID, 200), Content: l.keep}
	if m.Method == "subscriptions/listen" {
		c.State = stateListening
	}
	if p.Meta.Version != "" {
		c.Protocol = p.Meta.Version
	}
	if c.TraceID, c.SpanID = readTraceparent(p.Meta.TraceParent); c.TraceID != "" {
		c.TraceBy, c.runTrace = "agent", c.TraceID
		if l.traced { // the tap gives each call one of its own
			c.TraceBy, c.runTrace = "buggregator", ""
		}
	} else if l.trace.by == "agent" || !c.Service {
		c.TraceID, c.SpanID, c.TraceBy = l.trace.id, l.trace.span, l.trace.by
	}

	args := p.Arguments
	switch {
	case m.Method == "resources/read":
		c.Name = l.keys.Load().Text(secrets.URL(p.URI))
		args = marshal(map[string]string{"uri": p.URI})
	case !c.Service:
		c.Name = l.keys.Load().Text(p.Name)
	default:
		args = serviceArguments(m.Params)
	}
	c.Name = start(c.Name, startLen)
	if len(args) == 0 {
		args = json.RawMessage("null")
	}
	clean, hidden := l.json(args)
	hash := sha256.Sum256(clean)
	argsHash := hex.EncodeToString(hash[:16])

	var parts []part
	if l.keep {
		if len(hidden) == 0 { // else other arguments may look the same
			c.ArgsHash = argsHash
		}
		if string(clean) != "null" {
			c.ArgsStart = start(string(clean), startLen)
		}
		body, cut := fit(clean, maxBody)
		parts = append(parts, part{at: now, kind: "request", size: m.size, cut: cut, body: string(body)})
		headers, hiddenHeaders := l.keptHeaders()
		for i, name := range hidden {
			hidden[i] = "arguments." + name
		}
		parts = append(parts, part{seq: seqHeaders, at: now, kind: "headers",
			body: string(marshal(headerPart{Headers: headers, Hidden: append(hiddenHeaders, hidden...)}))})
	}

	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	if srv.gone {
		return
	}
	c.Project, c.Transport, srv.row.Seen = srv.row.Project, srv.row.Transport, now
	if l.sse {
		c.Transport = "sse" // also before the first answer
	}
	client := p.Meta.Client
	if m.Method == "initialize" {
		client, c.Protocol = p.ClientInfo, p.ProtocolVer
	} else if client == nil {
		if s, ok := r.sessions[l.sessionKey()]; ok {
			client = &s.client
			if c.Protocol == "" {
				c.Protocol = s.protocol
			}
		}
	}
	if client != nil && l.source == byAgents {
		c.Client, c.ClientTitle, c.ClientVersion = start(client.Name, 100), start(client.Title, 100), start(client.Version, 100)
	}

	if len(p.InputResponses) > 0 {
		old := l.resumes
		if old == nil {
			old = r.takeWaiting(c, argsHash, stateHash(p.RequestState))
		} else if !r.stopWaiting(old) {
			return // deleted meanwhile
		}
		if old != nil {
			old.on.drop(old) // that exchange may not be over yet
			old.goOn(c)
			l.marked(old, l.changed)
			if l.keep && old.Content {
				body := l.repliesOf(p.InputResponses)
				old.save([]part{old.round("reply", len(p.InputResponses), body)}, true)
			} else { // when it was, for what happened inside
				old.save([]part{old.round("reply", 0, nil)}, true)
			}
			// Over HTTP a trace of ours is that of the first round: see resumedTrace.
			if c.TraceID != "" && (c.TraceBy == "agent" || l.traced) && (c.TraceID != old.TraceID || c.SpanID != old.SpanID) {
				r.queue.Put(write{trace: &roundTrace{old.ID, c.TraceID, c.SpanID, c.TraceBy}}, 0, true)
			}
			l.add(old)
			return
		}
	}
	c.stateHash = argsHash // of the request, until the server asks
	if !c.Service {
		r.assignRun(c)
	}
	l.add(c)
	l.marked(c, l.changed)
	c.save(parts, true)
}

// headerPart is the body of the part «headers».
type headerPart struct {
	Headers map[string]string `json:"headers"`
	Hidden  []string          `json:"hidden"`
}

// serviceArguments are the params of a service message without _meta: that is
// about the agent and the same in every message.
func serviceArguments(raw json.RawMessage) json.RawMessage {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	delete(p, "_meta")
	delete(p, "requestState")
	if len(p) == 0 {
		return nil
	}
	return marshal(p)
}

// plainHeaders are the headers kept as they are. Any other is named without
// its value: it may be a key nobody could tell by its name.
var plainHeaders = map[string]bool{
	"Accept": true, "Accept-Encoding": true, "Accept-Language": true, "Cache-Control": true, "Connection": true, "Content-Length": true, "Content-Type": true,
	"Last-Event-Id": true, "Mcp-Method": true, "Mcp-Name": true, "Mcp-Protocol-Version": true, "Origin": true, "Traceparent": true,
	"Tracestate": true, "User-Agent": true,
}

func (l *link) keptHeaders() (kept map[string]string, hidden []string) {
	h := l.headers
	kept = make(map[string]string, len(h))
	for _, name := range slices.Sorted(maps.Keys(h)) {
		value, readable := decodedHeader(strings.Join(h[name], ", "))
		if readable && !secrets.Header(name) && (plainHeaders[name] || strings.HasPrefix(name, "Mcp-Param-")) {
			kept[name] = start(l.text(value), startLen)
			continue
		}
		kept[name] = secrets.Mark
		hidden = append(hidden, "headers."+name)
	}
	return kept, hidden
}

// decodedHeader is the text of a value sent as =?base64?…?=: a secret in it
// must be seen to be hidden. It reports false for one that cannot be read.
func decodedHeader(v string) (string, bool) {
	const prefix, suffix = "=?base64?", "?="
	if !strings.Contains(strings.ToLower(v), prefix) {
		return v, true
	}
	if len(v) < len(prefix)+len(suffix) || !strings.EqualFold(v[:len(prefix)], prefix) || !strings.HasSuffix(v, suffix) {
		return "", false
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(v[len(prefix):len(v)-len(suffix)], "="))
	if err != nil || !utf8.Valid(raw) {
		return "", false
	}
	return string(raw), true
}

func stateHash(state json.RawMessage) string {
	key := idKey(state)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// takeWaiting finds the call that c answers the question of: the newest with
// the same server, name and arguments, and the same state of the server.
func (r *recorder) takeWaiting(c *call, argsHash, state string) *call {
	for i, old := range slices.Backward(r.waiting) {
		if old.Source == c.Source && old.srv == c.srv && old.Method == c.Method && old.Name == c.Name && old.stateHash == argsHash+state {
			r.waiting = slices.Delete(r.waiting, i, i+1)
			return old
		}
	}
	return nil
}

// stopWaiting takes a call off those that wait, if it is there.
func (r *recorder) stopWaiting(c *call) bool {
	n := len(r.waiting)
	r.waiting = slices.DeleteFunc(r.waiting, func(one *call) bool { return one == c })
	return len(r.waiting) < n
}

// giveUp ends a call from our side, also one that waits for a person.
func (r *recorder) giveUp(c *call, state, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.done() {
		return
	}
	if c.parked() {
		if !r.stopWaiting(c) { // deleted
			c.ended = c.now()
			return
		}
		c.roundStart = c.now()
		if c.run != nil {
			c.run.open++
		}
	}
	c.end(state)
	if c.Content {
		c.Error = start(why, errorLen)
	}
	c.save(nil, true)
}

func (r *recorder) isOver(c *call) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return c.done()
}

// shown is the call as it is now, for the API.
func (r *recorder) shown(c *call) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	row := c.callRow
	return callJSON(&row)
}

// goOn is the next round of a call: c is the retry with the person's answer.
func (c *call) goOn(next *call) {
	c.id, c.token, c.roundStart = next.id, next.token, next.roundStart
	c.State, c.BytesIn, c.Rounds = stateRunning, c.BytesIn+next.BytesIn, c.Rounds+1
	c.stateHash = c.stateHash[:32] // the arguments' part
	if c.run != nil {
		c.run.askedTill = time.Time{}
		c.run.open++
	}
}

// round is the next part of a question, a reply or an answer.
func (c *call) round(kind string, size int, body []byte) part {
	fitted, cut := fit(body, maxBody)
	c.rounds++
	return part{seq: seqRounds + min(c.rounds, seqProgress-seqRounds-1), at: c.now(), kind: kind, size: size, cut: cut, body: string(fitted)}
}

// assignRun puts a call into a run: that of the question its model was asked
// when that is known by now, that of the agent's trace, else the last one of the
// same agent with no long silence since. Two agents of one name are told apart
// by the process, as far as it is known: programs only. What persons call is
// never in the run of an agent.
func (r *recorder) assignRun(c *call) {
	if c.ToolUseID != "" && c.Source == byAgents && r.models {
		if a := r.asked.of(c); a != nil {
			r.modelRun(c, a).add(c)
			return
		}
		r.loose = append(r.loose, c)
		if len(r.loose) > maxRemembered {
			r.loose = slices.Delete(r.loose, 0, 1)
		}
	}
	now, by := c.Started, "time"
	if c.Source != byAgents {
		by = "person"
	}
	var found *run
	for _, old := range slices.Backward(r.runs) {
		if old.Project != c.Project {
			continue
		}
		if c.runTrace != "" {
			if old.TraceID == c.runTrace {
				found = old
				break
			}
			continue
		}
		if old.By == by && old.Client == c.Client && old.ClientVersion == c.ClientVersion &&
			(old.parent == "" || c.parent == "" || old.parent == c.parent) &&
			(old.open > 0 || now.Sub(old.lastEnd) < runGap || now.Before(old.askedTill)) {
			found = old
			break
		}
	}
	if found == nil {
		if c.runTrace != "" {
			by = "trace"
		}
		found = r.begin(&run{runRow: runRow{ID: newID(), Project: c.Project, By: by, TraceID: c.runTrace, Started: now,
			Client: c.Client, ClientTitle: c.ClientTitle, ClientVersion: c.ClientVersion}})
	}
	found.add(c)
}

func (r *run) add(c *call) {
	c.run, c.RunID = r, r.ID
	if r.parent == "" {
		r.parent = c.parent
	}
	r.Calls++
	if r.of == nil {
		r.of = map[string]*share{}
	}
	if r.of[c.ServerID] == nil {
		r.of[c.ServerID] = &share{}
	}
	r.of[c.ServerID].calls++
	r.open++
	r.Last = c.Started
	if !slices.Contains(r.Servers, c.ServerName) {
		r.Servers = append(slices.Clone(r.Servers), c.ServerName) // stored rows share the old one
	}
	if !slices.Contains(r.names, c.Name) {
		r.names = append(r.names, c.Name)
	}
	r.members = append(r.members, member{c.ID, c.Name, c.Started})
	r.namesOnly = r.namesOnly || !c.Content
	r.retitle()
}

// runTitle names a run nobody told the question of.
func runTitle(names []string) string {
	const most = 4
	if len(names) <= most {
		return start(strings.Join(names, ", "), errorLen)
	}
	return start(strings.Join(names[:most], ", "), errorLen) + ", …"
}

// save hands the call as it is now to the writer. r.mu is held: the order of
// the writes is that of the changes.
func (c *call) save(parts []part, notify bool) {
	if c.srv.gone {
		return
	}
	row, w := c.callRow, c.srv.written()
	w.call, w.notify = &row, notify
	if c.run != nil {
		run := c.run.runRow
		w.run, w.card = &run, c.card
	}
	c.card = nil
	// The rows must arrive. The contents are dropped when the writer cannot
	// keep up.
	c.rec.queue.Put(w, 0, true)
	size := 0
	for i := range parts {
		parts[i].call = c.ID
		size += len(parts[i].body)
	}
	if len(parts) > 0 {
		c.rec.queue.Put(write{parts: parts}, size, false)
	}
}

// written is the row of the server for the writer. r.mu is held.
func (s *server) written() write {
	row, news := s.row, s.row.face != s.told
	s.told = row.face
	return write{server: &row, news: news}
}

// seen keeps how the server took the last request, and the call that shows it, ""
// when none does. r.mu is held.
func (r *recorder) seen(s *server, state, call string) {
	if s.gone || s.row.State == state && (call == "" || call == s.row.StateCall) {
		return
	}
	s.row.State, s.row.StateCall = state, call
	r.queue.Put(s.written(), 0, true)
}

// refused: the stream of a server cannot be passed on.
func (r *recorder) refused(s *server) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen(s, serverUnreachable, "")
}

// cancelled: the agent does not want the answer any more.
func (l *link) cancelled(p *params) {
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	key, id := l.sessionKey(), idKey(p.RequestID)
	for c := range r.open {
		if c.session == key && c.id == id {
			c.end(stateCancelled)
			c.save(nil, true)
			return
		}
	}
	// The agent closed the stream first: the call is «lost» already. One that
	// the server broke stays so: the agent only ran out of patience.
	if c := r.takeBroken(key, id, true); c != nil {
		c.roundStart, c.Error = c.now(), ""
		c.end(stateCancelled)
		c.save(nil, true)
	}
}

// asked is the last call of the exchange that has no answer yet, "" when it
// carries none. r.mu is held.
func (l *link) asked() string {
	for _, c := range slices.Backward(l.calls) {
		if !c.done() && !c.parked() && c.State != stateListening {
			return c.ID
		}
	}
	return ""
}

// head takes the head of the server's answer.
func (l *link) head(status int, h http.Header) {
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	l.status = status
	switch {
	case l.unasked:
	case status == http.StatusUnauthorized:
		r.seen(l.srv, serverNeedsKey, l.asked())
	default:
		r.seen(l.srv, serverAnswers, "")
	}
	if s := h.Get("Mcp-Session-Id"); s != "" {
		l.session = s
	}
	for _, c := range l.calls {
		c.HTTPStatus = &status
	}
}

// fromServer records what the server sent: the answer, progress, a log line.
func (l *link) fromServer(k kept) {
	if k.cut() {
		l.unreadable(k)
		return
	}
	messages := readMessages(k.body)
	for _, m := range messages {
		if len(messages) == 1 {
			m.size = k.size
		}
		switch {
		case m.isAnswer():
			if c := l.callOf(idKey(m.ID)); c != nil {
				l.answer(c, m)
			}
		case m.Method == "notifications/progress":
			l.progress(m)
		case m.Method == "notifications/message":
			l.log(m)
		case m.isRequest() && (m.Method == "elicitation/create" || m.Method == "sampling/createMessage"):
			l.asks(m)
		case m.Method == "notifications/cancelled":
			var p params
			_ = json.Unmarshal(m.Params, &p)
			l.replied(idKey(p.RequestID), nil)
		}
	}
	if l.sse {
		l.settle() // a stream lives long
	}
}

// asks records a question of a legacy server to a person, or to their model: a
// request of its own while it works on a call. It does not say on which one:
// with several open on the connection, the newest is taken.
func (l *link) asks(m *message) {
	id, key := idKey(m.ID), l.sessionKey()
	body := l.byKey(marshal(map[string]any{id: map[string]any{"method": m.Method, "params": m.Params}}))
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	var c *call
	for _, one := range l.calls {
		if !one.Service && !one.done() && !one.parked() {
			c = one
		}
	}
	if c == nil { // it came on a stream beside the calls
		for one := range r.open {
			if one.session == key && !one.Service && (c == nil || one.ID > c.ID) {
				c = one
			}
		}
	}
	if c == nil {
		return
	}
	if len(c.asked) == 0 {
		c.pause()
		c.asked = map[string]bool{}
	}
	c.asked[id] = true
	size := m.size
	if !c.Content {
		size, body = 0, nil
	}
	c.save([]part{c.round("question", size, body)}, true)
	for i, e := range r.early {
		if e.session == key && e.id == id {
			r.early = slices.Delete(r.early, i, i+1)
			if r.now().Sub(e.at) < earlyFor {
				c.reply(id, e.size, e.body)
			}
			return
		}
	}
}

// earlyReply is an answer of the agent to a question that is not recorded yet:
// over HTTP a question passes first, and the answer comes in another request.
type earlyReply struct {
	session, id string
	at          time.Time
	size        int
	body        []byte
}

const (
	earlyFor = 10 * time.Second
	maxEarly = 20
)

// replied goes on with the call whose question id the agent answered. Without an
// answer, m is nil, the server does not want one any more.
func (l *link) replied(id string, m *message) {
	size, body := 0, []byte(nil)
	if m != nil {
		size = m.size
		reply := m.Result
		if reply == nil { // the agent cannot ask
			reply = json.RawMessage("{}")
		}
		body = l.repliesOf(marshal(map[string]any{id: reply}))
	}
	key := l.sessionKey()
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	due := false
	for c := range r.open {
		if c.session != key {
			continue
		}
		if c.asked[id] {
			c.reply(id, size, body)
			return
		}
		due = due || !c.Service
	}
	if m == nil || !due {
		return
	}
	// Answers to pings and the like end here, too, and are soon forgotten.
	body, _ = fit(body, maxBody)
	r.early = append(r.early, earlyReply{key, id, r.now(), size, body})
	if len(r.early) > maxEarly {
		r.early = slices.Delete(r.early, 0, 1)
	}
}

// reply goes on with the call after its question id. r.mu is held.
func (c *call) reply(id string, size int, body []byte) {
	delete(c.asked, id)
	if len(c.asked) == 0 {
		c.State, c.roundStart = stateRunning, c.now()
	}
	c.Rounds++
	if !c.Content {
		size, body = 0, nil
	}
	c.save([]part{c.round("reply", size, body)}, true)
}

// callOf finds the open call an answer belongs to. In the legacy protocol it
// may come on another stream of the session than the one it was asked on.
func (l *link) callOf(id string) *call {
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range l.calls {
		if c.id == id && !c.done() && !c.parked() {
			return c
		}
	}
	// An error about a request the server could not read has no id.
	if id == "" && len(l.calls) == 1 && !l.calls[0].done() && !l.calls[0].parked() {
		return l.calls[0]
	}
	return r.takeBroken(l.sessionKey(), id, false)
}

// takeBroken finds the call whose stream ended without an answer, with left
// only if the agent closed it.
func (r *recorder) takeBroken(session, id string, left bool) *call {
	r.dropBroken()
	for i, c := range slices.Backward(r.broken) {
		if c.session == session && c.id == id && (c.left || !left) {
			r.broken = slices.Delete(r.broken, i, i+1)
			return c
		}
	}
	return nil
}

// dropBroken lets go of the calls no answer will come for any more.
func (r *recorder) dropBroken() {
	now := r.now()
	r.broken = slices.DeleteFunc(r.broken, func(c *call) bool { return now.Sub(c.ended) >= resumeFor })
}

// unreadable is an answer too long to be read: it is kept by its beginning. On
// a shared link with several calls open there is no telling whose it is.
func (l *link) unreadable(k kept) {
	text := l.longText(string(k.body[:min(len(k.body), 2*maxBody)]))
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	var c *call
	for _, one := range l.calls {
		if one.done() || one.parked() {
			continue
		}
		if c != nil && l.shared {
			return
		}
		if c == nil {
			c = one
		}
	}
	if c == nil {
		return
	}
	c.BytesOut += k.size
	c.end(stateOK)
	var parts []part
	if c.Content {
		c.AnswerStart = start(text, startLen)
		p := c.round("answer", k.size, nil)
		p.body, p.cut = text, true
		parts = append(parts, p)
	}
	c.save(parts, true)
}

// answer ends a call, or makes it wait when the server asks a person first.
func (l *link) answer(c *call, m *message) {
	var res result
	state, body := stateOK, m.Result
	if m.Error != nil {
		state = stateProtocol
		body = marshal(m.Error)
	} else {
		_ = json.Unmarshal(m.Result, &res)
		switch {
		case res.Type == "input_required":
			state, body = stateWaiting, marshal(res.InputRequests)
		case res.IsError:
			state = stateTool
		}
	}
	var text string
	var parts []part
	list := listKindOf(c.Method)
	var items []listItem
	if list != nil && state == stateOK && list.in(&res) != nil {
		page := list.in(&res)
		if l.whole != nil {
			page = l.whole
		}
		items = list.readItems(page, c.Content, !l.stripped, l.keys.Load())
	}
	kind := "answer"
	if c.Content {
		// In a list of tools «password» is the name of a field.
		switch {
		case state == stateWaiting:
			body = l.byKey(body)
		case c.Method != "tools/list" || state != stateOK:
			body, _ = l.json(body)
		default:
			body = l.keys.Load().JSON(body)
		}
		switch state {
		case stateProtocol:
			text = l.text(m.Error.Message)
		case stateWaiting:
			kind = "question"
		default:
			if len(res.RequestState) > 0 {
				body = without(body, "requestState")
			}
			var clean result
			_ = json.Unmarshal(body, &clean)
			text = clean.text()
			if text == "" {
				text = string(clean.Structured)
			}
			if text == "" && c.Service {
				text = string(body)
			}
			if len(body) > maxBody {
				sizes, _ := json.Marshal(sizesOf(&clean))
				parts = append(parts, part{kind: "sizes", body: string(sizes)})
			}
		}
	}

	var chars *int
	var doubled *bool
	if c.Method == "tools/call" && !l.stripped && (state == stateOK || state == stateTool) {
		n, both := res.chars(), twice(&res)
		chars, doubled = &n, &both
	}

	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.done() && c.State != stateLost || c.srv.gone {
		return // cancelled or deleted meanwhile
	}
	c.AnswerChars, c.AnswerTwice = chars, doubled
	c.BytesOut += m.size
	if m.Error != nil {
		code := int(m.Error.Code)
		c.ErrorCode = &code
	}
	if c.Content {
		p := c.round(kind, m.size, body)
		for i := range parts {
			parts[i].seq, parts[i].at = p.seq, p.at
			p.seq++
			c.rounds++
		}
		parts = append(parts, p)
		c.AnswerStart = start(text, startLen)
		c.Error = ""
		if state == stateTool || state == stateProtocol {
			c.Error = start(text, errorLen)
		}
	}
	if state == stateWaiting && !c.Content {
		parts = append(parts, c.round("question", 0, nil))
	}
	if state == stateWaiting {
		c.ask(stateHash(res.RequestState))
	} else {
		c.end(state)
		l.learn(c, &res)
		if items != nil {
			l.listed(c, list, items, nextCursor(res.NextCursor, c.Protocol))
		}
	}
	c.save(parts, true)
}

func without(raw []byte, field string) []byte {
	var v map[string]json.RawMessage
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	delete(v, field)
	return marshal(v)
}

// sizes are those of an answer that is stored cut.
type sizes struct {
	Chars  int         `json:"chars"`
	Blocks []blockSize `json:"blocks"`
}

type blockSize struct {
	Type string `json:"type"`
	Size int    `json:"size"`
}

func sizesOf(r *result) sizes {
	s := sizes{Chars: utf8.RuneCountInString(r.text()), Blocks: []blockSize{}}
	for _, b := range r.blocks() {
		s.Blocks = append(s.Blocks, blockSize{b.kind(), b.size()})
	}
	return s
}

// pause stops the clock of the call while a person is asked.
func (c *call) pause() {
	c.workedMs += c.now().Sub(c.roundStart).Milliseconds()
	worked := c.workedMs
	c.State, c.DurationMs = stateWaiting, &worked
}

// ask makes the call wait for a person, and for the request with their answer.
func (c *call) ask(state string) {
	r := c.rec
	delete(r.open, c)
	now := c.now()
	c.asked = nil
	c.pause()
	c.stateHash += state
	if c.run != nil {
		c.run.open--
		c.run.lastEnd, c.run.Last, c.run.askedTill = now, now, now.Add(askedFor)
	}
	r.waiting = append(r.waiting, c)
	if len(r.waiting) > maxRemembered {
		r.waiting = slices.Delete(r.waiting, 0, 1)
	}
}

// end gives the call its last state. An answer may still replace «lost».
func (c *call) end(state string) {
	r, now := c.rec, c.now()
	delete(r.open, c)
	was := c.State
	first := c.ended.IsZero()
	c.State, c.ended, c.Ended = state, now, now
	if len(c.asked) > 0 { // the clock stood still
		c.roundStart, c.asked = now, nil
	}
	c.workedMs += now.Sub(c.roundStart).Milliseconds()
	c.roundStart = now
	worked := c.workedMs
	c.DurationMs = &worked
	if c.run == nil {
		return
	}
	if first {
		c.run.open--
	}
	of := c.run.of[c.ServerID]
	if of == nil {
		of = &share{} // the server is deleted
	}
	if isFailed(was) {
		c.run.Failed--
		of.failed--
		c.card = &card{run: c.RunID, back: true}
	}
	if isFailed(state) {
		c.run.Failed++
		of.failed++
		c.card = &card{run: c.RunID}
	}
	c.run.lastEnd, c.run.Last = now, now
}

// learn keeps what an answer says about the server and the session.
func (l *link) learn(c *call, res *result) {
	if l.unasked {
		return
	}
	row, known := &c.srv.row, l.keys.Load()
	info := res.ServerInfo
	if info == nil {
		info = res.Meta.ServerInfo
	}
	if info != nil {
		row.Title, row.Version = start(known.Text(info.Title), 200), start(known.Text(info.Version), 100)
		if row.Title == "" {
			row.Title = start(known.Text(info.Name), 200)
		}
	}
	if c.Protocol != "" {
		row.Protocol = c.Protocol
	}
	if row.Transport != "stdio" && row.Transport != mockTransport && l.target == row.Target { // the address may be another by now
		row.Transport = "http"
		if l.sse {
			row.Transport = "sse"
		}
	}
	if c.Method != "initialize" && c.Method != "server/discover" || c.State != stateOK {
		return
	}
	if res.Protocol != "" {
		c.Protocol = known.Text(res.Protocol)
		row.Protocol = c.Protocol
	}
	row.Capabilities = cutBytes(string(known.JSON(res.Capabilities)), 64<<10)
	row.Instructions = ""
	if c.Content {
		row.Instructions = cutBytes(l.text(res.Instructions), 64<<10)
	}
	if c.Method == "initialize" {
		r := l.rec
		s := session{client: clientInfo{c.Client, c.ClientTitle, c.ClientVersion}, protocol: c.Protocol, at: r.now()}
		key := l.sessionKey()
		c.session = key
		r.sessions[key] = s
		if len(r.sessions) > maxRemembered {
			oldest := key
			for k, old := range r.sessions {
				if old.at.Before(r.sessions[oldest].at) {
					oldest = k
				}
			}
			delete(r.sessions, oldest)
		}
	}
}

func (l *link) progress(m *message) {
	var p struct {
		Token    json.RawMessage `json:"progressToken"`
		Progress *float64        `json:"progress"`
		Total    *float64        `json:"total"`
		Message  string          `json:"message"`
	}
	if json.Unmarshal(m.Params, &p) != nil || p.Progress == nil {
		return
	}
	token := idKey(p.Token)
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range l.calls {
		if c.done() || c.token == "" || c.token != token {
			continue
		}
		now := c.now()
		c.Progress, c.ProgressTotal, c.ProgressText = p.Progress, p.Total, ""
		if c.Content {
			c.ProgressText = start(l.text(p.Message), errorLen)
		}
		body := marshal(map[string]any{"done": p.Progress, "total": p.Total, "message": c.ProgressText})
		parts := []part{{call: c.ID, seq: seqProgress + ring(c.progresses), at: now, kind: "progress", size: m.size, body: string(body)}}
		c.progresses++
		if now.Sub(c.shown) >= progressEvery {
			c.shown = now
			c.save(parts, true)
		} else {
			r.queue.Put(write{parts: parts}, len(body), false)
		}
		return
	}
}

// ring is the place of the n-th progress or log part.
func ring(n int) int {
	if n < keptEnds {
		return n
	}
	return keptEnds + (n-keptEnds)%keptEnds
}

// log records a line the server logged during a call.
func (l *link) log(m *message) {
	var p struct {
		Level  string          `json:"level"`
		Logger string          `json:"logger"`
		Data   json.RawMessage `json:"data"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return
	}
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range l.calls {
		if c.done() || !c.Content || l.shared && c.Service {
			continue
		}
		data, _ := l.json(p.Data)
		var text string
		if json.Unmarshal(data, &text) != nil {
			text = string(data)
		}
		body := marshal(map[string]string{"level": start(p.Level, 20), "logger": start(l.text(p.Logger), 100), "text": cutBytes(text, 8<<10)})
		r.queue.Put(write{parts: []part{{call: c.ID, seq: seqLog + ring(c.logs), at: c.now(), kind: "log", size: m.size, body: string(body)}}}, len(body), false)
		c.logs++
		return
	}
}

// ending says who ended an exchange.
type ending int

const (
	byServer ending = iota // it closed, or could not be reached
	byAgent
	byStop // Buggregator stops
)

// end ends the calls an exchange leaves without an answer. why is the reason or
// what the server said instead.
func (l *link) end(by ending, why string) {
	why = l.longText(why)
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	l.over = true
	if l.stream != nil && !l.stream.over && l.status >= 200 && l.status < 300 {
		return // the answers come on the stream
	}
	if by == byServer && l.status == 0 && !l.shared && !l.unasked {
		r.seen(l.srv, serverUnreachable, l.asked())
	}
	for _, c := range l.calls {
		if c.done() || c.parked() {
			continue
		}
		state := stateLost
		var parts []part
		switch {
		case c.State == stateListening && l.status < 400 && by != byStop:
			state = stateOK
		case l.status >= 400: // refused, also when the agent did not read why
			state = stateProtocol
			if c.Content && why != "" {
				parts = []part{c.round("answer", len(why), nil)}
				parts[0].body = why
			}
		case by == byAgent && c.Protocol >= modern:
			state = stateCancelled
		}
		c.end(state)
		if c.Content && isFailed(state) {
			c.Error = start(why, errorLen)
			if state == stateProtocol {
				c.AnswerStart = start(why, startLen)
			}
		}
		if state == stateLost && by != byStop && c.Protocol < modern {
			c.left = by == byAgent
			r.dropBroken()
			r.broken = append(r.broken, c)
			if len(r.broken) > maxRemembered {
				r.broken = slices.Delete(r.broken, 0, 1)
			}
			if !l.shared && c.card != nil {
				c.card = nil
				time.AfterFunc(r.cardDelay, c.cardIfLost)
			}
		}
		if by == byStop {
			c.card = nil
		}
		c.save(parts, true)
	}
}

// cardIfLost asks for the card of a call that got no answer meanwhile.
func (c *call) cardIfLost() {
	r := c.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.State == stateLost && !c.srv.gone {
		r.queue.Put(write{card: &card{run: c.RunID}}, 0, true)
	}
}

// tooLong ends the open call with an answer nobody kept: only its size is
// known. With several open there is no telling whose it is.
func (l *link) tooLong(size int) {
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(l.calls) != 1 || l.calls[0].done() || l.calls[0].parked() {
		return
	}
	c := l.calls[0]
	c.BytesOut += size
	var parts []part
	if c.Content {
		p := c.round("answer", size, nil)
		p.cut = true
		parts = append(parts, p)
	}
	c.end(stateOK)
	c.save(parts, true)
}

// settle lets go of the calls that are over: a link of a program lives long. It
// returns the name of the agent when a call told it.
func (l *link) settle() (client string) {
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range l.calls {
		if c.Client != "" {
			client = c.Client
		}
	}
	l.calls = slices.DeleteFunc(l.calls, func(c *call) bool { return c.done() || c.parked() })
	return client
}

// shift moves the open calls by d: the clock of the tap is known better now.
func (l *link) shift(d time.Duration) {
	r := l.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range l.calls {
		if c.done() || c.parked() {
			continue
		}
		if c.run != nil && c.run.Started.Equal(c.Started) {
			c.run.Started = c.run.Started.Add(d)
		}
		c.Started, c.roundStart = c.Started.Add(d), c.roundStart.Add(d)
		if c.run != nil {
			for i := range c.run.members {
				if one := &c.run.members[i]; one.id == c.ID {
					one.started = c.Started
				}
			}
		}
	}
}

// forget drops the runs of a project, "" for all, that are being deleted. A
// call still open begins its run anew.
func (r *recorder) forget(project string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gone := func(p string) bool { return project == "" || p == project }
	r.runs = slices.DeleteFunc(r.runs, func(run *run) bool { return gone(run.Project) })
	r.waiting = slices.DeleteFunc(r.waiting, func(c *call) bool { return gone(c.Project) })
	r.broken = slices.DeleteFunc(r.broken, func(c *call) bool { return gone(c.Project) })
	r.loose = slices.DeleteFunc(r.loose, func(c *call) bool { return gone(c.Project) })
	r.queue.Put(write{clear: &project}, 0, true)
	for c := range r.open {
		if gone(c.Project) && c.run != nil {
			r.assignRun(c)
			c.save(nil, false)
		}
	}
}

// dropServer ends what goes on with a server and has it deleted with its calls.
func (r *recorder) dropServer(row serverRow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := row.ID
	for c := range r.open {
		if c.ServerID == id {
			delete(r.open, c)
			c.ended = r.now() // what still comes is for nobody
			if c.run != nil {
				c.run.open--
			}
		}
	}
	r.waiting = slices.DeleteFunc(r.waiting, func(c *call) bool { return c.ServerID == id })
	r.broken = slices.DeleteFunc(r.broken, func(c *call) bool { return c.ServerID == id })
	r.loose = slices.DeleteFunc(r.loose, func(c *call) bool { return c.ServerID == id })
	r.queue.Put(write{drop: &row}, 0, true)
	// The writer does the same to the stored runs. They are not written here: one
	// may be deleted with its calls by now.
	r.runs = slices.DeleteFunc(r.runs, func(run *run) bool {
		of := run.of[id]
		if of == nil {
			if run.Project != row.Project {
				return false
			}
			of = &share{} // its calls went before, its name may be left
		}
		delete(run.of, id)
		run.Calls, run.Failed = run.Calls-of.calls, run.Failed-of.failed
		run.Servers = slices.DeleteFunc(slices.Clone(run.Servers), func(name string) bool { return name == row.Name })
		return of.calls > 0 && run.Calls <= 0
	})
}
