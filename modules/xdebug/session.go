package xdebug

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	errNotPaused      = errors.New("session is not paused (the script is running or has not stopped at a breakpoint yet)")
	errSessionClosed  = errors.New("session closed")
	errCommandTimeout = errors.New("timed out waiting for Xdebug")
	errNoSession      = errors.New("no such xdebug session")
	errSessionLive    = errors.New("session is live: only a closed session can be dismissed")
	errIDEAttached    = errors.New("an IDE drives this session: step and continue in the IDE")
)

// continuations resume the script: after one is sent the engine is running.
var continuations = map[string]bool{
	"run": true, "step_into": true, "step_over": true, "step_out": true, "stop": true, "detach": true,
}

// agentCommands is the read-only allow-list for the agent. eval is gated separately.
var agentCommands = map[string]bool{
	"status": true, "stack_depth": true, "stack_get": true, "context_names": true, "context_get": true,
	"property_get": true, "property_value": true, "source": true, "breakpoint_list": true, "typemap_get": true,
	"eval": true,
}

type pending struct {
	ideTID string      // origin IDE: the IDE's own transaction id
	reply  chan []byte // origin agent
	cont   bool        // a continuation: its reply carries the engine's new status
	own    bool        // sent by Buggregator itself (standalone driver): the reply goes nowhere
}

// Who drives a session: the IDE (relay) or Buggregator (standalone).
const (
	DriverIDE  = "ide"
	DriverHere = "here"
)

// Session is one Xdebug connection, relayed to the IDE or driven here.
type Session struct {
	ID        string
	IDEKey    string
	FileURI   string
	Language  string
	Engine    string
	StartedAt time.Time

	engine net.Conn
	ide    net.Conn

	writeMu sync.Mutex // serialises writes to the engine; taken before mu

	mu       sync.Mutex
	nextTID  int
	pending  map[int]pending
	status   string
	conts    int // continuations sent and not answered yet
	file     string
	line     int
	closed   bool
	agentSem chan struct{} // one agent command at a time; others wait their turn
	timeout  time.Duration

	pauseSeq     int // bumped on every transition into break; keys the read cache
	pausedAt     time.Time
	cache        map[string][]byte // UI reads of the current pause
	cacheSeq     int
	ideConnected bool
	closeReason  string
	closedAt     time.Time
	kind         string // http or cli, read once at the first break
	target       string // "GET /checkout?…" or the CLI command line
	targetDone   bool
	agentCalls   int
	agentLog     []AgentCall // ring, newest last
	notify       func(event string, payload any)

	driver       string // DriverIDE or DriverHere, fixed before the session is registered
	lastContBy   string // "ui" or "agent": who sent the last continuation here
	lastContName string // the agent's name when lastContBy is "agent"
	detaching    bool   // Buggregator sent detach: the script runs on without a debugger
	idleReason   bool   // the detach came from the idle guard
	reachedEnd   bool   // the engine reported "stopping": the script is at its end
	stopAsked    bool   // stop sent before the end (UI, agent or IDE): the script did not finish

	idleTimeout  time.Duration // standalone: release a paused session after this long without a command; 0 = never
	idleDeadline time.Time     // zero unless paused here
	idleSent     time.Time     // deadline last announced in session.idle
	idleTimer    *time.Timer

	bpSyncMu sync.Mutex           // one breakpoint sync at a time
	bps      map[int64]*sessionBP // saved breakpoint id → as sent here
	bpDirty  bool                 // breakpoints changed while running: sync at the next pause
	bpEarly  map[string]int       // engine id → line of a breakpoint_resolved that beat its set reply
	// bpSource gives the saved breakpoints and allow_eval (set by the proxy).
	bpSource func() ([]SavedBreakpoint, bool)
	seen     func(uri string) // remembers files for GET /api/xdebug/files
}

// Close reasons of a session (tombstone).
const (
	ReasonIDEUnreachable = "ide_unreachable"
	ReasonIDEClosed      = "ide_closed"
	ReasonEngineClosed   = "engine_closed"
	ReasonStopped        = "stopped"       // stopped before the end (Stop from the UI, an agent or the IDE)
	ReasonFinished       = "finished"      // the script ran to its end
	ReasonDetached       = "detached"      // released from the UI or by an agent: the script ran on
	ReasonIdleDetached   = "idle_detached" // paused with no command for idle_timeout: released
)

const agentLogSize = 200

// Info is a snapshot of a session for listing.
type Info struct {
	ID           string     `json:"id"`
	IDEKey       string     `json:"idekey"`
	State        string     `json:"state"` // starting, break, running, stopping, stopped, detached
	Kind         string     `json:"kind,omitempty"`
	Target       string     `json:"target,omitempty"`
	EntryFile    string     `json:"entry_file"`
	Language     string     `json:"language,omitempty"`
	Engine       string     `json:"engine,omitempty"`
	IDEConnected bool       `json:"ide_connected"`
	LastFile     string     `json:"last_file,omitempty"`
	LastLine     int        `json:"last_line,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
	PausedAt     *time.Time `json:"paused_at,omitempty"`
	AgentCalls   int        `json:"agent_calls"`
	ClosedReason string     `json:"closed_reason,omitempty"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`

	Driver             string     `json:"driver"`                            // ide or here
	LastContinuationBy *string    `json:"last_continuation_by"`              // ui, agent or null
	LastContinuationAg string     `json:"last_continuation_agent,omitempty"` // the agent's name
	IdleDeadline       *time.Time `json:"idle_deadline"`                     // when a paused session here is released; null otherwise
}

func (s *Session) Info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() Info {
	in := Info{
		ID: s.ID, IDEKey: s.IDEKey, State: s.stateLocked(), Kind: s.kind, Target: s.target,
		EntryFile: s.FileURI, Language: s.Language, Engine: s.Engine, IDEConnected: s.ideConnected,
		LastFile: s.file, LastLine: s.line, StartedAt: s.StartedAt, AgentCalls: s.agentCalls,
		ClosedReason: s.closeReason, Driver: s.driver, LastContinuationBy: s.lastContByLocked(),
		LastContinuationAg: s.lastContName, IdleDeadline: s.idleDeadlineLocked(),
	}
	if !s.pausedAt.IsZero() {
		t := s.pausedAt
		in.PausedAt = &t
	}
	if s.closed {
		t := s.closedAt
		in.ClosedAt = &t
	}
	return in
}

// stateLocked is the state shown to clients. Caller holds mu.
func (s *Session) stateLocked() string {
	if s.closed {
		switch s.closeReason {
		case ReasonIDEUnreachable, ReasonIDEClosed, ReasonDetached, ReasonIdleDetached:
			return "detached"
		}
		return "stopped"
	}
	return s.status
}

// statusEvent is the payload of session.status. Caller holds mu.
func (s *Session) statusEventLocked() map[string]any {
	return map[string]any{
		"id": s.ID, "state": s.stateLocked(), "file": s.file, "line": s.line, "kind": s.kind, "target": s.target, "pause_seq": s.pauseSeq,
		"driver": s.driver, "last_continuation_by": s.lastContByLocked(), "last_continuation_agent": s.lastContName,
		"idle_deadline": s.idleDeadlineLocked(),
	}
}

func (s *Session) emit(event string, payload any) {
	if s.notify != nil {
		s.notify(event, payload)
	}
}

// Closed reports whether the session is a tombstone.
func (s *Session) Closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Paused reports whether the engine is stopped at a breakpoint.
func (s *Session) Paused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status == "break" && !s.closed
}

type initPacket struct {
	IDEKey   string `xml:"idekey,attr"`
	FileURI  string `xml:"fileuri,attr"`
	Language string `xml:"language,attr"`
	Engine   struct {
		Version string `xml:"version,attr"`
		Name    string `xml:",chardata"`
	} `xml:"engine"`
}

func newSession(id string, engine net.Conn, initBody []byte, timeout time.Duration) *Session {
	s := &Session{
		ID: id, StartedAt: time.Now(), engine: engine,
		pending: map[int]pending{}, status: "starting", timeout: timeout, cache: map[string][]byte{},
		agentSem: make(chan struct{}, 1),
	}
	var ip initPacket
	if err := unmarshalXML(initBody, &ip); err == nil {
		s.IDEKey, s.FileURI, s.Language = ip.IDEKey, ip.FileURI, ip.Language
		if ip.Engine.Name != "" {
			s.Engine = ip.Engine.Name + " " + ip.Engine.Version
		}
	}
	return s
}

// forwardIDE runs the IDE → engine direction until the IDE closes.
func (s *Session) forwardIDE(r *bufio.Reader) error {
	for {
		line, err := readCommand(r)
		if err != nil {
			return err
		}
		name, start, end, ok := commandTID(line)
		if !ok {
			// No transaction id: forward as is; the engine answers with an error the IDE can match.
			if err := s.writeEngine(line); err != nil {
				return err
			}
			continue
		}
		s.writeMu.Lock()
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			s.writeMu.Unlock()
			return errSessionClosed
		}
		tid := s.allocTID()
		cont := continuations[name]
		if name == "stop" && s.status != "stopping" {
			s.stopAsked = true
		}
		s.pending[tid] = pending{ideTID: line[start:end], cont: cont}
		var ev map[string]any
		if cont {
			s.conts++
			if s.status != "running" {
				s.status = "running"
				ev = s.statusEventLocked()
			}
		}
		s.mu.Unlock()
		if ev != nil {
			s.emit("session.status", ev)
		}
		err = s.writeEngineLocked(line[:start] + strconv.Itoa(tid) + line[end:])
		s.writeMu.Unlock()
		if err != nil {
			return err
		}
	}
}

// forwardEngine runs the engine → IDE direction until the engine closes.
func (s *Session) forwardEngine(r *bufio.Reader) error {
	for {
		body, err := readPacket(r)
		if err != nil {
			return err
		}
		rt, err := parseRoot(body)
		if err != nil {
			slog.Warn("xdebug: unparsable packet from engine, forwarding", "session", s.ID, "err", err)
			if err := s.writeIDE(body); err != nil {
				return err
			}
			continue
		}
		if rt.Name == "notify" {
			s.onNotify(body)
		}
		if rt.Name != "response" || rt.TransactionID == "" {
			// init, stream, notify: the IDE's.
			if err := s.writeIDE(body); err != nil {
				return err
			}
			continue
		}
		tid, _ := strconv.Atoi(rt.TransactionID)
		s.mu.Lock()
		p, found := s.pending[tid]
		delete(s.pending, tid)
		if found && p.cont {
			s.conts--
		}
		prevStatus := s.status
		// While a continuation is in flight the engine is running: a late reply
		// to an earlier command (e.g. status) or to an earlier continuation must
		// not report it paused again. conts is already decremented for this
		// reply, so the last continuation's reply sets the status.
		var ev map[string]any
		resolve, sync := false, false
		if rt.Status != "" && s.conts == 0 {
			prev, prevFile, prevLine := s.status, s.file, s.line
			s.status = rt.Status
			if rt.Status == "stopping" {
				s.reachedEnd = true
			}
			if rt.Status == "break" {
				// Xdebug also puts status="break" on plain replies (even errors);
				// only a reply that names a location moves the current line.
				if f, l := breakLocation(body); f != "" {
					s.file, s.line = f, l
				}
				if prev != "break" {
					s.pauseSeq++
					s.pausedAt = time.Now()
					resolve = !s.targetDone
					sync = s.bpDirty && s.driver == DriverHere
					s.armIdleLocked()
				}
			}
			// A read or eval reply during a pause repeats status="break": no
			// event for it, or a client that re-reads on break loops.
			if prev != s.status || s.file != prevFile || s.line != prevLine {
				ev = s.statusEventLocked()
			}
		}
		s.mu.Unlock()
		if ev != nil {
			s.emit("session.status", ev)
		}
		if resolve {
			go s.resolveTarget()
		}
		if ev != nil && s.seen != nil {
			s.seen(s.Info().LastFile)
		}
		if sync {
			go s.syncBreakpoints()
		}
		s.afterReply(prevStatus)

		switch {
		case !found:
			slog.Debug("xdebug: response for unknown transaction dropped", "session", s.ID, "tid", rt.TransactionID)
		case p.own:
		case p.reply != nil:
			p.reply <- body // buffered; never reaches the IDE
		default:
			if err := s.writeIDE(rt.withTID(body, p.ideTID)); err != nil {
				return err
			}
		}
	}
}

// Command sends one read-only command for the agent and waits for its reply.
// args is the part after "-i <tid>"; data is sent base64-encoded after "--".
func (s *Session) Command(name, args string, data []byte) ([]byte, error) {
	if !agentCommands[name] {
		return nil, fmt.Errorf("command %q is not allowed", name)
	}
	// NUL ends a DBGp command: inside args it would smuggle a second command
	// (e.g. "run") past the allow-list. data is base64 and cannot carry one.
	if strings.ContainsRune(args, 0) {
		return nil, errors.New("arguments must not contain NUL")
	}
	t := time.NewTimer(s.timeout)
	defer t.Stop()
	s.touch()
	select {
	case s.agentSem <- struct{}{}:
		defer func() { <-s.agentSem }()
	case <-t.C:
		return nil, errCommandTimeout
	}

	reply := make(chan []byte, 1)
	s.writeMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.writeMu.Unlock()
		return nil, errSessionClosed
	}
	if s.status != "break" {
		s.mu.Unlock()
		s.writeMu.Unlock()
		return nil, errNotPaused
	}
	tid := s.allocTID()
	s.pending[tid] = pending{reply: reply}
	s.mu.Unlock()

	line := name + " -i " + strconv.Itoa(tid)
	if args != "" {
		line += " " + args
	}
	if data != nil {
		line += " -- " + base64.StdEncoding.EncodeToString(data)
	}
	err := s.writeEngineLocked(line)
	s.writeMu.Unlock()
	if err != nil {
		s.forget(tid)
		return nil, err
	}

	t.Reset(s.timeout)
	select {
	case body, ok := <-reply:
		if !ok {
			return nil, errSessionClosed
		}
		return body, nil
	case <-t.C:
		s.forget(tid)
		return nil, errCommandTimeout
	}
}

func (s *Session) forget(tid int) {
	s.mu.Lock()
	delete(s.pending, tid)
	s.mu.Unlock()
}

// allocTID returns the next proxy transaction id. Caller holds mu.
func (s *Session) allocTID() int {
	s.nextTID++
	return s.nextTID
}

func (s *Session) writeEngine(line string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeEngineLocked(line)
}

func (s *Session) writeEngineLocked(line string) error {
	_, err := s.engine.Write(append([]byte(line), 0))
	return err
}

// writeIDE is called only from forwardEngine, the IDE connection's single
// writer. A session driven here has no IDE: the packet is dropped.
func (s *Session) writeIDE(body []byte) error {
	if s.ide == nil {
		return nil
	}
	_, err := s.ide.Write(encodePacket(body))
	return err
}

// detach lets the script run on without a debugger.
func (s *Session) detach() {
	s.writeMu.Lock()
	s.mu.Lock()
	tid := s.allocTID()
	s.status = "running"
	s.mu.Unlock()
	_ = s.engine.SetWriteDeadline(time.Now().Add(time.Second))
	_ = s.writeEngineLocked("detach -i " + strconv.Itoa(tid))
	s.writeMu.Unlock()
}

// close fails pending agent calls and turns the session into a tombstone
// with a reason; it does not close the connections.
func (s *Session) close(reason string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	switch {
	case reason == ReasonEngineClosed && s.idleReason:
		reason = ReasonIdleDetached
	case reason == ReasonEngineClosed && s.detaching:
		reason = ReasonDetached
	case reason == ReasonEngineClosed && s.reachedEnd && !s.stopAsked:
		reason = ReasonFinished
	case reason == ReasonEngineClosed && (s.status == "stopping" || s.status == "stopped"):
		reason = ReasonStopped
	}
	s.stopIdleLocked()
	s.closed = true
	s.closeReason = reason
	s.closedAt = time.Now()
	s.ideConnected = false
	s.cache = map[string][]byte{}
	for tid, p := range s.pending {
		if p.reply != nil {
			close(p.reply)
		}
		delete(s.pending, tid)
	}
	ev := map[string]any{"id": s.ID, "reason": reason, "state": s.stateLocked()}
	s.mu.Unlock()
	s.emit("session.closed", ev)
}

// breakLocation reads <xdebug:message filename lineno> from a break response.
func breakLocation(body []byte) (string, int) {
	var r struct {
		Message struct {
			Filename string `xml:"filename,attr"`
			Lineno   int    `xml:"lineno,attr"`
		} `xml:"https://xdebug.org/dbgp/xdebug message"` // not <error><message>
	}
	if err := unmarshalXML(body, &r); err != nil {
		return "", 0
	}
	return r.Message.Filename, r.Message.Lineno
}

func unmarshalXML(body []byte, v any) error {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.CharsetReader = passthroughCharset
	return dec.Decode(v)
}
