package mcpdebug

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// spoil is what the rules do to one exchange with a server. nil: nothing, and
// then every byte goes on as it came.
type spoil struct {
	*mcpwire.Spoil
	l *link
}

// spoilOf finds the rules for a request. Call it before the request is
// recorded: a call that is spoiled from its start is marked from its start.
// What Buggregator asks for itself is left alone.
func (m *Module) spoilOf(l *link, body []byte) *spoil {
	if l.source == byUs {
		return nil
	}
	of := mcpwire.SpoilOf(m.rules.of(l.srv), body, l.version)
	if of == nil {
		return nil
	}
	if did := of.Asked(); did != nil { // else the mark of a mock stays
		l.changed = did
	}
	return &spoil{of, l}
}

var (
	errDropped   = errors.New(mcpwire.Dropped)
	errTakenBack = errors.New("the call was taken back before a rule in Buggregator let it go")
)

// send asks the server with ask, as the rules want it. An error, a cut and a
// hidden tool do not reach the server: what it does could not be undone.
func (s *spoil) send(ctx context.Context, ask func() (*http.Response, error)) (*http.Response, error) {
	if s == nil {
		return ask()
	}
	switch s.Action() {
	case mcpwire.DoDelay:
		select {
		case <-time.After(s.Delay()):
		case <-ctx.Done():
			s.l.unasked = true
			return nil, ctx.Err()
		}
		if s.l.allOver() { // an older agent cancels with a message
			s.l.unasked = true
			return nil, errTakenBack
		}
		return ask()
	case mcpwire.DoDrop:
		s.l.unasked = true
		return nil, errDropped
	}
	if body := s.Answer(); body != nil {
		s.l.unasked = true
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewReader(body))}, nil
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

// change spoils the message if it is the answer. The record keeps a whole list
// of tools as what the server has.
func (s *spoil) change(raw []byte) ([]byte, bool) {
	c := s.Change(raw)
	if c == nil {
		return nil, false
	}
	if c.Hidden != nil {
		_, s.l.whole = mcpwire.WithoutTools(raw, c.Hidden)
	}
	s.l.mark(s.ID, c.Did)
	return c.Message, true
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
func (l *link) marked(c *call, did *mcpwire.Change) {
	if did == nil {
		return
	}
	c.Changed = string(marshal(did))
	l.rec.queue.Put(write{hit: did.RuleID}, 0, true)
}

// mark is marked for the open call with this id, whose answer is being changed.
func (l *link) mark(id string, did *mcpwire.Change) {
	l.rec.mu.Lock()
	defer l.rec.mu.Unlock()
	for _, c := range l.calls {
		if c.id == id && !c.done() {
			l.marked(c, did)
			return
		}
	}
}

// markOpen marks the calls that end with the one a rule cut the connection for:
// their fault is made, too. The rule acted once.
func (l *link) markOpen(did *mcpwire.Change) {
	l.rec.mu.Lock()
	defer l.rec.mu.Unlock()
	for _, c := range l.calls {
		if c.Changed == "" && !c.done() && !c.parked() {
			c.Changed = string(marshal(did))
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
