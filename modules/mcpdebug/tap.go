package mcpdebug

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
	"github.com/google/uuid"
)

const (
	// silentFor: a tap that says nothing so long is gone, killed with its last
	// words unsent.
	silentFor = 3 * mcpwire.Beat
	// clockSkew: a difference of the clocks up to that is the way of the batch.
	clockSkew = time.Second
	maxTaps   = 1000
)

// taps are the programs heard of lately, by the id of their start.
type taps struct {
	mu      sync.Mutex
	starts  map[string]*tap
	servers map[string]*server // by project and name: two agents may run one
}

// tap is one run of a program behind buggregator mcp-tap: a connection that
// lives as long as it does. Its frames carry their own time.
type tap struct {
	m *Module

	mu     sync.Mutex
	row    startRow
	link   *link
	seq    int          // the last one seen
	failed bool         // it ended just now without an answer: a card is due
	cut    bool         // a rule ended it
	knows  atomic.Value // the rev of the rules the tap has, a string
	at     time.Time
	silent *time.Timer

	heard  bool          // offset is known
	offset time.Duration // of our clock from that of the tap: the smallest seen, the rest was the way
	add    time.Duration // to the times of the tap
}

// takeFrames answers POST /mcp/_tap: a line per frame, the first is the start.
func (m *Module) takeFrames(w http.ResponseWriter, r *http.Request) {
	arrived := time.Now() // before the body: a long one is on its way for a while
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpwire.MaxBatch))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			apierror.Write(w, "the batch is too large", http.StatusRequestEntityTooLarge)
		} else {
			apierror.Write(w, "the batch cannot be read", http.StatusBadRequest)
		}
		return
	}
	first, rest, _ := bytes.Cut(body, []byte("\n"))
	var head mcpwire.Frame
	if err := json.Unmarshal(first, &head); err != nil || head.Kind != mcpwire.Start || uuid.Validate(head.Start) != nil {
		apierror.Write(w, "a batch begins with the frame «start»", http.StatusBadRequest)
		return
	}
	if head.V != mcpwire.Version {
		apierror.Write(w, "this mcp-tap is of another version than Buggregator", http.StatusBadRequest)
		return
	}
	t, err := m.tapOf(r.Context(), &head)
	if err != nil {
		writeError(w, err)
		return
	}
	safely(func() { t.take(&head, rest, arrived) })
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"rules":true}` + "\n")) // rules: the tap may ask for them
}

// tapRules answers GET /mcp/_tap/rules, see mcpwire.RulesPath. Only who knows
// the id of a start gets them.
func (m *Module) tapRules(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	m.taps.mu.Lock()
	t := m.taps.starts[q.Get("start")]
	m.taps.mu.Unlock()
	if t == nil { // it says so with its next batch
		apierror.Write(w, "no such start", http.StatusNotFound)
		return
	}
	t.knows.Store(q.Get("rev"))
	enough := time.After(mcpwire.RulesHold)
	for waits := true; ; {
		rules, others := m.rules.watch(t.link.srv)
		answer := mcpwire.Rules{Rev: rulesRev(rules), Rules: rules}
		if !waits || answer.Rev != q.Get("rev") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(append(marshal(answer), '\n'))
			return
		}
		select {
		case <-others:
		case <-enough:
			waits = false
		case <-r.Context().Done():
			return
		case <-m.stopped.Done():
			apierror.Write(w, "Buggregator stops", http.StatusServiceUnavailable)
			return
		}
	}
}

func rulesRev(rules []*mcpwire.Rule) string {
	sum := sha256.Sum256(marshal(rules))
	return hex.EncodeToString(sum[:8])
}

// tapOf finds the start a batch belongs to, in memory or in the database, or
// begins it.
func (m *Module) tapOf(ctx context.Context, head *mcpwire.Frame) (*tap, error) {
	m.taps.mu.Lock()
	defer m.taps.mu.Unlock()
	if t := m.taps.starts[head.Start]; t != nil {
		return t, nil
	}
	if len(m.taps.starts) >= maxTaps {
		return nil, errors.New("too many MCP servers at once")
	}
	project := start(strings.TrimSpace(head.Project), 100)
	if project == "" {
		project = "default"
	}
	name := mcpwire.Name(head.Server)
	if name == "" {
		name = "server"
	}
	command := make([]string, len(head.Command))
	for i, a := range head.Command {
		command[i] = secrets.Text(a)
	}
	if head.Content == "names" && len(command) > 1 {
		command = command[:1]
	}
	srv, err := m.tapServer(ctx, project, name, start(strings.Join(command, " "), 2000))
	if err != nil {
		return nil, err
	}

	t := &tap{m: m}
	old, err := scanStart(m.db.QueryRowContext(ctx, `SELECT `+startColumns+` FROM mcp_starts WHERE id = ?`, head.Start))
	switch {
	case err == nil: // Buggregator was restarted meanwhile
		t.row = *old
		t.row.Ended, t.row.ExitCode, t.row.Signal = time.Time{}, nil, ""
	case errors.Is(err, sql.ErrNoRows):
		t.row = startRow{ID: head.Start, Started: head.At, Stray: []string{}}
	default:
		return nil, err
	}
	t.row.ServerID, t.row.Project, t.row.Command, t.row.Content = srv.row.ID, project, start(strings.Join(command, " "), 2000), !m.cfg.Names && head.Content != "names"
	t.link = m.rec.link(srv, http.Header{})
	t.link.keep = t.row.Content // of this start: two agents may differ in it
	t.link.session, t.link.shared, t.link.stripped = head.Start, true, head.Content == "names"
	t.link.now = func() time.Time { return t.at }
	if head.Source == mcpwire.ByRepeat {
		t.link.source = byRepeat // its runs are the person's, whatever terminal it was
	} else if head.PPID > 0 {
		t.link.parent = strconv.Itoa(head.PPID)
	}
	t.silent = time.AfterFunc(silentFor, t.gone)
	m.taps.starts[head.Start] = t
	return t, nil
}

// tapServer is the server of a program. An HTTP server of the same name is
// another one: this gets a name beside it. taps.mu is held.
func (m *Module) tapServer(ctx context.Context, project, name, command string) (*server, error) {
	for {
		key := project + "\n" + name
		s := &server{row: serverRow{Project: project, Name: name, Transport: "stdio", Source: "tap", Target: command, face: face{State: serverNeverCalled}}}
		transport, err := m.loadServer(ctx, &s.row)
		if err != nil {
			return nil, err
		}
		if transport != "" && transport != "stdio" {
			name += "-stdio"
			continue
		}
		s.told = s.row.face
		if old := m.taps.servers[key]; old != nil && (transport == "" || old.row.ID == s.row.ID) {
			m.rec.mu.Lock()
			old.row.Target = command
			m.rec.mu.Unlock()
			return old, nil
		}
		if s.row.ID == "" {
			s.row.ID = newID()
		}
		if len(m.taps.servers) >= maxTaps {
			clear(m.taps.servers)
		}
		m.taps.servers[key] = s
		return s, nil
	}
}

// forget lets go of a server that is being deleted. What still runs of it is
// not recorded any more, its next start is.
func (t *taps) forget(r *recorder, id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, s := range t.servers {
		if s.row.ID == id {
			s.gone = true
			delete(t.servers, key)
		}
	}
	for _, one := range t.starts {
		if one.link.srv.row.ID == id {
			one.link.srv.gone = true
		}
	}
}

// setClock learns from a batch how the clock of the tap differs from ours. What
// is open moves along, so that a call keeps its length.
func (t *tap) setClock(head *mcpwire.Frame, arrived time.Time) {
	if head.Now != nil {
		if d := arrived.Sub(*head.Now); !t.heard || d < t.offset {
			t.heard, t.offset = true, d
		}
	}
	add := t.offset
	if add.Abs() <= clockSkew {
		add = 0
	}
	if add != t.add {
		t.link.shift(add - t.add)
		t.add = add
	}
	t.row.Started = head.At.Add(add)
}

// take records the frames of a batch. One sent again is ignored.
func (t *tap) take(head *mcpwire.Frame, rest []byte, arrived time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setClock(head, arrived)
	t.silent.Reset(silentFor)
	t.row.Last = time.Now()
	t.row.Dropped = head.Dropped
	if !t.row.Ended.IsZero() && t.row.ExitCode == nil && t.row.Signal == "" { // it was only silent
		t.row.Ended = time.Time{}
	}
	for len(rest) > 0 {
		var raw []byte
		raw, rest, _ = bytes.Cut(rest, []byte("\n"))
		var f mcpwire.Frame
		if json.Unmarshal(raw, &f) != nil || f.Start != t.row.ID || f.Seq <= t.seq {
			continue
		}
		t.seq = f.Seq
		t.at = f.At.Add(t.add)
		t.frame(&f)
	}
	t.save()
}

func (t *tap) frame(f *mcpwire.Frame) {
	switch f.Kind {
	case mcpwire.Message:
		t.message(f)
	case mcpwire.Stray:
		text := ""
		if t.row.Content {
			text = secrets.Text(f.Text)
		}
		t.row.addStray(text, f.Count)
	case mcpwire.Stderr:
		text := ""
		if t.row.Content {
			text = secrets.Text(f.Text)
		}
		t.row.addStderr(text, f.Size)
	case mcpwire.End:
		t.row.Ended, t.row.ExitCode, t.row.Signal = t.at, f.ExitCode, start(f.Signal, 20)
		t.row.Error = start(secrets.Text(f.Error), startLen)
		if t.cut { // the tap stopped it: whatever code it ended with is no fault of its own
			t.row.ExitCode, t.row.Signal = nil, "SIGTERM"
		}
		t.failed = t.row.state() == startDidNotStart && !t.cut && t.link.source == byAgents // a person sees it where they called
		why := "the program ended"
		switch {
		case f.Signal != "":
			why += ": " + t.row.Signal
		case f.ExitCode != nil:
			why += " with code " + strconv.Itoa(*f.ExitCode)
		}
		t.link.end(byServer, why)
	}
}

func (t *tap) message(f *mcpwire.Frame) {
	l := t.link
	if f.Dir == mcpwire.In {
		for _, m := range readMessages(f.Msg) {
			if m.Method != "" {
				t.row.LastMethod = start(m.Method, 100)
			}
		}
		l.traced, l.changed = f.Traced, did(f)
		l.fromAgent(f.Msg, f.Size)
		if l.changed != nil && l.changed.What == mcpwire.DoDrop { // all that is open goes with it
			t.cut = true
			l.markOpen(l.changed)
			l.end(byServer, mcpwire.Dropped)
		}
		l.changed = nil
	} else {
		if t.row.FirstAnswerMs == nil && !f.Own && (f.Msg == nil || hasAnswer(f.Msg)) {
			ms := max(t.at.Sub(t.row.Started).Milliseconds(), 0)
			t.row.FirstAnswerMs = &ms
		}
		if mark := did(f); mark != nil {
			for _, m := range readMessages(f.Msg) {
				l.mark(idKey(m.ID), mark)
			}
		}
		if len(f.Hidden) > 0 {
			f.Msg, l.whole = mcpwire.WithoutTools(f.Msg, f.Hidden)
		}
		l.unasked = f.Own
		defer func() { l.unasked, l.whole = false, nil }()
		if f.Msg != nil {
			l.fromServer(kept{body: f.Msg, size: f.Size, whole: true})
		} else {
			l.tooLong(f.Size)
		}
	}
	if name := l.settle(); name != "" {
		t.row.Client = name
	}
}

// did is the mark in a frame, no longer than one of ours.
func did(f *mcpwire.Frame) *mcpwire.Change {
	if f.Did == nil {
		return nil
	}
	return &mcpwire.Change{RuleID: start(f.Did.RuleID, 100), Name: start(f.Did.Name, maxRuleName), What: start(f.Did.What, 20), Text: start(f.Did.Text, errorLen)}
}

func hasAnswer(raw []byte) bool {
	for _, m := range readMessages(raw) {
		if m.isAnswer() {
			return true
		}
	}
	return false
}

// save hands the start to the writer. Its server has the state of its newest
// start.
func (t *tap) save() {
	row, r := t.row, t.m.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	s := t.link.srv
	if s.gone {
		return
	}
	if s.last == nil || s.last == t || !row.Started.Before(s.lastStarted) {
		s.last, s.lastStarted, s.row.State = t, row.Started, row.state()
	}
	if row.Last.After(s.row.Seen) {
		s.row.Seen = row.Last
	}
	w := s.written()
	w.start = &row
	if t.failed {
		t.failed, w.card = false, &card{start: &row}
	}
	r.queue.Put(w, len(row.Stderr), true)
}

// gone: the tap was not heard for long. Its end was not seen, so how the
// program ended is not known.
func (t *tap) gone() {
	t.m.taps.mu.Lock()
	defer t.m.taps.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if time.Since(t.row.Last) < silentFor && !t.row.Last.IsZero() {
		return // it was heard just now
	}
	delete(t.m.taps.starts, t.row.ID)
	if t.row.Ended.IsZero() && !t.row.Last.IsZero() {
		t.at = t.row.Last
		t.row.Ended = t.row.Last
		safely(func() { t.link.end(byServer, "the program was not heard of any more") })
		t.save()
	}
}

// close stops the clocks. Starts still open are closed by the next restore.
func (t *taps) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, one := range t.starts {
		one.silent.Stop()
	}
}
