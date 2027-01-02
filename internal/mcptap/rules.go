package mcptap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

const maxRules = 16 << 20 // bytes of an answer with rules

// outlet is the writing end of one direction. Lines of our own go between those
// that pass.
type outlet struct {
	w    io.Writer
	shut atomic.Bool

	mu    sync.Mutex
	mid   bool // what passed last was no whole line
	later [][]byte
}

// Write passes b on as it is, in one piece when nothing of ours waits.
func (o *outlet) Write(b []byte) (n int, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if end := bytes.IndexByte(b, '\n') + 1; end > 0 && len(o.later) > 0 {
		if n, err = o.write(b[:end]); err != nil {
			return n, err
		}
		for _, line := range o.later {
			if _, err = o.write(line); err != nil {
				return n, err
			}
		}
		if o.later, b = nil, b[end:]; len(b) == 0 {
			return n, nil
		}
	}
	rest, err := o.write(b)
	return n + rest, err
}

func (o *outlet) write(b []byte) (int, error) {
	if o.shut.Load() {
		return 0, io.ErrClosedPipe
	}
	n, err := o.w.Write(b)
	if n > 0 {
		o.mid = b[n-1] != '\n'
	}
	return n, err
}

// add writes a line of ours. Who it is for may be gone: then it is lost, as all
// else is.
func (o *outlet) add(line []byte) { o.addIf(line, func() bool { return true }) }

func (o *outlet) addIf(line []byte, due func() bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !due() {
		return
	}
	if o.mid {
		o.later = append(o.later, line)
		return
	}
	_, _ = o.write(line)
}

// close does not wait for a write that hangs.
func (o *outlet) close() {
	o.shut.Store(true)
	if c, ok := o.w.(io.Closer); ok {
		_ = c.Close()
	}
}

// talk is what the two directions know of each other when a rule spoils it.
// Without a rule for a message all of it passes as it came.
type talk struct {
	rec                *recorder
	trace              bool
	toProgram, toAgent *outlet
	seen               *lines // of the agent
	cut                func() // the connection, as if the program fell over

	mu      sync.Mutex
	waiting map[string]*mcpwire.Spoil // by id: the answers that will be changed
	held    map[string]*time.Timer    // by id: the calls held back
}

// agentLines: whether the next line of the agent is to be read before it passes.
func (t *talk) agentLines() bool {
	if t.trace || len(t.rec.rules()) > 0 {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.held) > 0 // one may be taken back
}

func (t *talk) programLines() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.waiting) > 0
}

// fromAgent is what goes to the program for a line, nil for nothing.
func (t *talk) fromAgent(line []byte) (out []byte, how passed) {
	out = line
	defer func() { _ = recover() }() // the talk goes on
	if t.trace {
		out, how.traced = addTrace(line)
	}
	s := mcpwire.SpoilOf(t.rec.rules(), out, "")
	if s == nil {
		t.takeBack(out)
		return out, how
	}
	how.did = s.Asked()
	answer := s.Answer()
	if how.did == nil { // its answer is what changes
		t.mu.Lock()
		t.waiting[s.ID] = s
		t.mu.Unlock()
		return out, how
	}
	line, out = out, nil
	if line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	t.seen.write(line, how)
	switch {
	case answer != nil:
		t.toAgent.add(append(answer, '\n'))
		t.rec.add(item{kind: mcpwire.Out, at: time.Now(), line: answer, size: len(answer), passed: passed{own: true}})
	case s.Action() == mcpwire.DoDelay:
		t.hold(s, line)
	case s.Action() == mcpwire.DoDrop:
		t.cut()
	}
	return nil, how
}

// hold passes a call on later. Others go by meanwhile.
func (t *talk) hold(s *mcpwire.Spoil, line []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var timer *time.Timer
	timer = time.AfterFunc(s.Delay(), func() {
		t.toProgram.addIf(line, func() bool { // asked when it is its turn: a cancel may have gone by
			t.mu.Lock()
			defer t.mu.Unlock()
			due := t.held[s.ID] == timer
			if due {
				delete(t.held, s.ID)
			}
			return due
		})
	})
	t.held[s.ID] = timer
}

// takeBack drops a call held back when this line cancels it: the program never
// hears of it, but of the cancel, as a server over HTTP does.
func (t *talk) takeBack(line []byte) {
	if !bytes.Contains(line, []byte("cancelled")) {
		return
	}
	var m struct {
		Method string `json:"method"`
		Params struct {
			ID json.RawMessage `json:"requestId"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "notifications/cancelled" {
		return
	}
	id := mcpwire.IDKey(m.Params.ID)
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.waiting, id)
	if timer := t.held[id]; timer != nil {
		timer.Stop()
		delete(t.held, id)
	}
}

// agentLeft: nobody waits for the calls held back.
func (t *talk) agentLeft() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, timer := range t.held {
		timer.Stop()
	}
	clear(t.held)
}

// fromProgram is what the agent gets for a line.
func (t *talk) fromProgram(line []byte) (out []byte, how passed) {
	out = line
	defer func() { _ = recover() }()
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "" || m.ID == nil {
		return line, how
	}
	id := mcpwire.IDKey(m.ID)
	t.mu.Lock()
	s := t.waiting[id]
	delete(t.waiting, id)
	t.mu.Unlock()
	if s == nil {
		return line, how
	}
	text := bytes.TrimRight(line, "\r\n")
	c := s.Change(text)
	if c == nil {
		return line, how
	}
	how.did, how.hidden = c.Did, c.Hidden
	if c.Hidden != nil { // the record wants the whole list, too
		how.line, how.size = line, len(c.Message)+len(line)-len(text)-1
	}
	return append(c.Message, line[len(text):]...), how
}

// rules are those that are on, as far as Buggregator is there and takes the
// record: what is spoiled must be marked.
func (r *recorder) rules() []*mcpwire.Rule {
	if rules := r.ruled.Load(); rules != nil {
		return rules.Rules
	}
	return nil
}

// watchRules keeps the rules as they are in Buggregator. It asks for the first
// time, and again after a failure, when a batch was taken: nobody is asked who
// does not know of rules. Not reached is no rules.
func (r *recorder) watchRules() {
	for {
		select {
		case <-r.there:
		case <-r.ctx.Done():
			return
		}
		for rev := ""; ; {
			rules, err := r.askRules(rev)
			if err != nil {
				break
			}
			rev = rules.Rev
			r.setRules(rules)
		}
		r.setRules(nil)
		select {
		case <-time.After(r.first):
			r.signal() // a batch shows when it is back
		case <-r.ctx.Done():
			return
		}
	}
}

func (r *recorder) setRules(rules *mcpwire.Rules) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.off {
		rules = nil
	}
	r.ruled.Store(rules)
}

func (r *recorder) askRules(rev string) (*mcpwire.Rules, error) {
	ctx, cancel := context.WithTimeout(r.ctx, mcpwire.RulesHold+sendLimit)
	defer cancel()
	q := url.Values{"start": {r.head.Start}, "rev": {rev}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.o.to+mcpwire.RulesPath+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "buggregator-mcp-tap/"+r.o.version)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("it answered %s", resp.Status)
	}
	rules := &mcpwire.Rules{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRules)).Decode(rules); err != nil {
		return nil, err
	}
	if rules.Rev == "" { // or this would ask without a pause
		return nil, fmt.Errorf("an answer without rules")
	}
	return rules, nil
}
