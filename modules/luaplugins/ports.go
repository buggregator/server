package luaplugins

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/internal/module"
)

// Caps of what is shown of a message; all of it is in request.bytes.
const (
	maxDump   = 16 << 10
	maxFailed = 4 << 10
)

// ports opens the ports plugins ask for (listen) and serves them. Lua sees
// only messages: the connections stay here.
type ports struct {
	folder *folder
	events module.EventStorer
	host   string         // the interface of the main address
	own    map[string]int // the server's own ports, by name

	idle, middle time.Duration // silence between messages, and inside one
	wait         time.Duration // for a plugin busy with other connections
	write        time.Duration // of a reply
	retry        time.Duration // of a port that could not be opened
	poll         time.Duration // of the folder, for files changed by hand
	maxConns     int

	syncing sync.Mutex // one sync at a time
	mu      sync.Mutex
	started bool
	closed  bool
	stop    chan struct{}
	all     map[string]*port // by plugin
	serving sync.WaitGroup
}

func newPorts(f *folder) *ports {
	return &ports{
		folder: f, idle: 10 * time.Minute, middle: 30 * time.Second, wait: 10 * time.Second,
		write: 10 * time.Second, retry: 5 * time.Second, poll: time.Second, maxConns: 64,
		stop: make(chan struct{}), all: map[string]*port{},
	}
}

// port is the port of one text of one plugin.
type port struct {
	*ports
	e       *entry
	ln      net.Listener // nil: not open, err says why
	err     string
	retryAt time.Time

	mu      sync.Mutex
	closed  bool
	conns   map[net.Conn]bool
	refused int
}

// listenView is what the page of plugins shows of a port.
type listenView struct {
	Port        int  `json:"port"`
	Open        bool `json:"open"`
	Connections int  `json:"connections"`
	Refused     int  `json:"refused"` // over the limit of connections
}

// Start opens the ports and goes on looking after them.
func (p *ports) Start(context.Context) error {
	p.mu.Lock()
	p.started = true
	p.mu.Unlock()
	p.sync()
	go func() {
		tick := time.NewTicker(p.poll)
		defer tick.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-tick.C:
				p.sync()
			}
		}
	}()
	return nil
}

// Stop closes every port and its connections, for good.
func (p *ports) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		close(p.stop)
	}
	for name, one := range p.all {
		one.close()
		delete(p.all, name)
	}
	return nil
}

// sync makes the open ports those of the plugins as the files are now.
func (p *ports) sync() {
	p.syncing.Lock()
	defer p.syncing.Unlock()
	p.mu.Lock()
	ready := p.started && !p.closed
	p.mu.Unlock()
	if !ready {
		return
	}
	entries, _ := p.folder.current()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	wanted := map[string]*entry{}
	byPort := map[int]*entry{} // the first by name has it
	for _, e := range entries {
		if !e.off && e.err == "" && e.Listen != nil {
			wanted[e.name] = e
			if byPort[e.Listen.Port] == nil {
				byPort[e.Listen.Port] = e
			}
		}
	}
	// Close first: a port may go from one plugin to another.
	for name, one := range p.all {
		if e := wanted[name]; e != one.e || one.ln != nil && byPort[e.Listen.Port] != e {
			one.close()
			delete(p.all, name)
		}
	}
	for _, e := range entries {
		if wanted[e.name] != e {
			continue
		}
		one := p.all[e.name]
		if one == nil {
			one = &port{ports: p, e: e, conns: map[net.Conn]bool{}}
			p.all[e.name] = one
		}
		if one.ln == nil {
			one.open(byPort[e.Listen.Port])
		}
	}
}

// open needs the lock of ports.
func (o *port) open(first *entry) {
	n := o.e.Listen.Port
	was := o.err
	defer func() {
		if o.err != "" && o.err != was {
			slog.Warn("plugins: a port is not open", "plugin", o.e.name, "port", n, "err", o.err)
		}
	}()
	if first != o.e {
		o.err, o.retryAt = fmt.Sprintf("port %d is taken by the plugin %s", n, first.name), time.Time{}
		return
	}
	for name, own := range o.own {
		if own == n {
			o.err = fmt.Sprintf("port %d is one of the server's own (%s)", n, name)
			return
		}
	}
	if time.Now().Before(o.retryAt) {
		return
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(o.host, fmt.Sprint(n)))
	if err != nil {
		o.err, o.retryAt = fmt.Sprintf("port %d cannot be opened: %v", n, err), time.Now().Add(o.retry)
		return
	}
	o.ln, o.err = ln, ""
	slog.Info("plugins: a port is open", "plugin", o.e.name, "addr", ln.Addr().String())
	o.serving.Add(1)
	go o.accept()
}

func (o *port) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	if o.ln != nil {
		_ = o.ln.Close()
	}
	for c := range o.conns {
		_ = c.Close()
	}
}

func (o *port) isClosed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closed
}

func (o *port) accept() {
	defer o.serving.Done()
	for {
		conn, err := o.ln.Accept()
		if err != nil {
			if o.isClosed() || errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Error("plugins: accept", "plugin", o.e.name, "err", err)
			time.Sleep(100 * time.Millisecond) // out of file handles: not a busy loop
			continue
		}
		o.mu.Lock()
		full := len(o.conns) >= o.maxConns
		if o.closed || full {
			if full {
				o.refused++
			}
			o.mu.Unlock()
			_ = conn.Close()
			continue
		}
		o.conns[conn] = true
		o.serving.Add(1)
		o.mu.Unlock()
		go func() {
			defer o.serving.Done()
			(&client{port: o, conn: conn, remote: conn.RemoteAddr().String()}).serve()
			_ = conn.Close()
			o.mu.Lock()
			delete(o.conns, conn)
			o.mu.Unlock()
		}()
	}
}

// status is what is known of the port of e, and why it is not open.
func (p *ports) status(e *entry) (*listenView, string) {
	if e.Listen == nil {
		return nil, ""
	}
	v := &listenView{Port: e.Listen.Port}
	p.mu.Lock()
	o := p.all[e.name]
	p.mu.Unlock()
	if o == nil || o.e != e {
		return v, ""
	}
	p.mu.Lock()
	err := o.err
	v.Open = o.ln != nil
	p.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	v.Connections, v.Refused = len(o.conns), o.refused
	return v, err
}

// client is one connection to a plugin's port.
type client struct {
	*port
	conn   net.Conn
	remote string

	buf     []byte // arrived and not yet a message
	scanned int    // of buf, without a line feed
	need    int    // bytes of the first message, when its beginning says so
	eof     bool   // the client closed its sending side
	number  int
	state   []byte
}

// serve takes one message after another; the next is read only when the last
// one is answered.
func (c *client) serve() {
	chunk := make([]byte, 32<<10)
	for !c.isClosed() {
		whole, msg, err := c.next()
		if err != nil {
			c.number++
			c.failed(c.buf, failure(err))
			return
		}
		if whole > 0 {
			c.buf, c.scanned, c.need = c.buf[whole:], 0, 0
			if !c.take(msg) {
				return
			}
			continue
		}
		if c.eof {
			c.unfinished("the client closed the connection in the middle of a message")
			return
		}

		limit := c.idle
		if len(c.buf) > 0 {
			limit = c.middle
		} else {
			c.buf = nil // a long message does not stay in memory
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(limit))
		n, err := c.conn.Read(chunk)
		c.buf = append(c.buf, chunk[:n]...)
		var timeout net.Error
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			c.eof = true
		case errors.As(err, &timeout) && timeout.Timeout():
			c.unfinished(fmt.Sprintf("the client sent nothing for %s in the middle of a message", limit))
			return
		default:
			c.unfinished("the connection broke in the middle of a message")
			return
		}
	}
}

// next finds the first message in buf: whole bytes of it, 0 when it is not
// all there. After an error the place of the next message is not known.
func (c *client) next() (whole int, msg []byte, err error) {
	l := c.e.Listen
	switch l.Message {
	case byLine:
		if i := bytes.IndexByte(c.buf[c.scanned:], '\n'); i >= 0 {
			end := c.scanned + i
			whole, msg = end+1, bytes.TrimSuffix(c.buf[:end], []byte{'\r'})
		} else if c.scanned = len(c.buf); c.eof {
			whole, msg = len(c.buf), c.buf
		}
	case byClose:
		if c.eof {
			whole, msg = len(c.buf), c.buf
		}
	default:
		if c.need == 0 && len(c.buf) > 0 {
			if l.Message == byLength {
				c.need, err = l.size(c.buf)
			} else {
				res := c.e.send(job{Cut: true, Message: &message{Bytes: c.buf}}, c.wait)
				if res.Error != "" {
					return 0, nil, resultError{res}
				}
				c.need = res.Whole
			}
		}
		if c.need > maxMessage {
			err = errTooLong
		}
		if err == nil && c.need > 0 && len(c.buf) >= c.need {
			whole, msg = c.need, c.buf[:c.need]
		}
	}
	if err == nil && (len(msg) > maxMessage || whole == 0 && len(c.buf) > maxMessage) {
		err = errTooLong
	}
	return whole, msg, err
}

// resultError is a failed call as an error.
type resultError struct{ result }

func (e resultError) Error() string { return e.result.Error }

func failure(err error) result {
	var failed resultError
	if errors.As(err, &failed) {
		return failed.result
	}
	return result{frame: frame{Error: err.Error()}}
}

// take gives one message to the plugin and sends its reply; false: the
// connection is over.
func (c *client) take(msg []byte) bool {
	c.number++
	res := c.e.send(job{Message: &message{Bytes: msg, Port: c.e.Listen.Port, Remote: c.remote,
		Project: defaultProject, Number: c.number, State: c.state}}, c.wait)
	if res.Error != "" {
		c.failed(msg, res)
		return true
	}
	c.e.ok(res.Card != nil)
	if res.State != nil {
		c.state = *res.State
	}
	if res.Card != nil {
		c.store(*res.Card, msg)
	}
	if len(res.Reply) > 0 {
		_ = c.conn.SetWriteDeadline(time.Now().Add(c.write))
		if _, err := c.conn.Write(res.Reply); err != nil {
			slog.Warn("plugins: a reply was not sent", "plugin", c.e.name, "remote", c.remote, "err", err)
			return false
		}
	}
	return !res.Close
}

// unfinished notes the bytes left when a connection ends; one that the
// server itself closed is no failure of the client.
func (c *client) unfinished(why string) {
	if len(c.buf) > 0 && !c.isClosed() {
		c.number++
		c.failed(c.buf, failure(errors.New(why)))
	}
}

// failed stores a message without a card of the plugin's, so nothing that
// arrived is lost: there is no HTTP dump behind a port.
func (c *client) failed(msg []byte, res result) {
	slog.Warn("plugins: a plugin could not read a message", "plugin", c.e.name, "remote", c.remote, "err", res.Error)
	if len(msg) > maxMessage || res.Error == errTooLong.Error() {
		msg = msg[:min(len(msg), maxFailed)]
	}
	text, code, language := res.Error, readable(msg, maxFailed), ""
	uuid := c.store(Card{Title: "could not read a message", Labels: []Label{{Text: "failed", Color: "red"}}, Blocks: []Block{
		{Type: "text", Title: "Error", Text: &text},
		{Type: "code", Title: "Bytes", Code: &code, Language: &language},
	}}, msg)
	c.e.fail(res, true, uuid)
}

// store saves a card as an event and gives its uuid, "" when it could not.
func (c *client) store(card Card, msg []byte) string {
	raw, err := json.Marshal(payload{Plugin: c.e.name, Card: card, Request: requestInfo{
		Method: "TCP", URI: fmt.Sprintf(":%d", c.e.Listen.Port), Host: c.remote,
		Query: map[string]string{}, Headers: map[string][]string{}, Body: readable(msg, maxMessage), Bytes: msg}})
	inc := &event.Incoming{UUID: event.GenerateUUID(), Type: Type, Payload: raw, Project: defaultProject}
	if err == nil {
		err = c.events.HandleIncoming(context.Background(), inc)
	}
	if err != nil {
		slog.Error("plugins: an event was not stored", "plugin", c.e.name, "err", err)
		return ""
	}
	return inc.UUID
}

// readable is b as text of at most limit bytes, or as a hex dump when it is
// not text.
func readable(b []byte, limit int) string {
	isText := utf8.Valid(b) && !bytes.ContainsFunc(b, func(r rune) bool {
		return r < ' ' && r != '\t' && r != '\r' && r != '\n' || r == 0x7f
	})
	if isText {
		s, was := mcptool.Cut(string(b), limit)
		if was {
			s += "… (cut)"
		}
		return s
	}
	limit = min(limit, maxDump)
	if len(b) <= limit {
		return hex.Dump(b)
	}
	return hex.Dump(b[:limit]) + fmt.Sprintf("… (cut, %d bytes in all)", len(b))
}
