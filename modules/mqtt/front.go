package mqtt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

const (
	maxLinks    = 1000 // at once; also what ends a loop through another program back to us
	dialTimeout = 10 * time.Second
	// lingerTime is how long the other side may go on after one has ended.
	lingerTime = 5 * time.Second
	// maxStored is how much of a content is kept.
	maxStored = 256 << 10
)

// frame is one thing that happened on a link: a packet, or its end.
type frame struct {
	link   *link
	at     time.Time
	packet *mqttwire.Packet
	end    *ending
	ours   bool // the packet is an answer of Buggregator, not of the broker
	clear  *clearing
	aging  *aging
	board  *boardOp

	sending *sending // the packet is a message of Buggregator itself

	cut bool // the last PUBLISH of dir ended half way
	dir mqttwire.Direction
}

// clearing asks the writer to forget a project, "" for all. err is there when
// the queue is flushed.
type clearing struct {
	project string
	err     error
}

// ending is how a connection ended, as the front sees it.
type ending struct {
	side    mqttwire.Direction // Up: the app ended it, Down: the broker
	stopped bool               // Buggregator did
	reason  string             // why the broker was not reached
}

// front takes the connections of apps and passes them on to the broker.
// It implements tcp.Starter.
type front struct {
	addr     string
	upstream *remote // nil: Buggregator is the broker
	username string  // that it asks for then, and the password
	password string
	record   func(frame) bool // false: dropped
	reached  func(error)      // whether the broker was, nil: yes

	mu     sync.Mutex
	port   int    // that is listened on, 0: none
	whyNot string // for the API, "": it listens, or was not started
	tls    tlsPort

	broken error // why the upstream cannot be reached in the way the person wants

	ln    net.Listener
	own   *ownBroker      // nil with an upstream
	ctx   context.Context // done: stop
	stop  context.CancelFunc
	links sync.WaitGroup
	free  chan struct{} // has a value for each connection of an app
}

func (f *front) Start(ctx context.Context) error {
	if f.broken != nil {
		f.listens(0, "bad_upstream_ca")
		return f.broken
	}
	ln, err := net.Listen("tcp", f.addr)
	if err != nil {
		f.listens(0, "port_taken")
		if errors.Is(err, os.ErrPermission) {
			f.listens(0, "not_allowed")
		}
		// The only line in the log: the port opens by itself, so many meet it unasked.
		return fmt.Errorf("mqtt: %w; this port is new since v2.25.0: set MQTT_ADDR to another one, like :1884, or MQTT_ADDR=off for none", err)
	}
	f.ctx, f.stop = context.WithCancel(ctx)
	f.free = make(chan struct{}, maxLinks)
	if f.upstream == nil {
		if f.own, err = newOwnBroker(f.ctx, f.username, f.password); err != nil {
			f.stop()
			ln.Close()
			return fmt.Errorf("mqtt: %w", err)
		}
	} else if isSelf(ctx, f.upstream.Host, ln.Addr().(*net.TCPAddr)) {
		f.stop()
		ln.Close()
		f.listens(0, "upstream_is_buggregator")
		return errors.New("mqtt: the upstream is Buggregator itself")
	}
	f.ln = ln
	context.AfterFunc(f.ctx, func() { ln.Close() })
	f.listens(ln.Addr().(*net.TCPAddr).Port, "")
	f.links.Go(func() { f.accept(ln, f.serve) })
	return nil
}

func (f *front) listens(port int, whyNot string) {
	f.mu.Lock()
	f.port, f.whyNot = port, whyNot
	f.mu.Unlock()
}

// Stop ends all links and returns when they are recorded.
func (f *front) Stop() error {
	if f.stop != nil {
		f.mu.Lock() // no join is half way
		f.stop()
		f.mu.Unlock()
	}
	f.links.Wait()
	if f.own != nil {
		f.own.close()
		f.own = nil
	}
	return nil
}

// accept has each connection that comes to ln served.
func (f *front) accept(ln net.Listener, serve func(net.Conn, *link)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if f.ctx.Err() != nil {
				return
			}
			slog.Error("mqtt: accept error", "err", err)
			time.Sleep(100 * time.Millisecond) // out of files, most likely
			continue
		}
		done := f.enter()
		if done == nil {
			conn.Close()
			continue
		}
		go func() {
			defer done()
			serve(conn, &link{addr: conn.RemoteAddr().String(), at: time.Now(), source: sourceApp})
		}()
	}
}

// enter takes a place for one more connection of an app, until done is called.
// nil: all are taken, or the front does not run.
func (f *front) enter() (done func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.port == 0 || f.ctx.Err() != nil { // Stop waits for the links there are
		return nil
	}
	select {
	case f.free <- struct{}{}:
		f.links.Add(1)
		return func() { <-f.free; f.links.Done() }
	default:
		slog.Warn("mqtt: too many connections, one is refused", "most", maxLinks)
		return nil
	}
}

// join connects Buggregator itself, past the port but on the same way as any
// app. nil: the front does not run.
func (f *front) join(l *link) net.Conn {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.port == 0 || f.ctx.Err() != nil { // Stop waits for the links there are
		return nil
	}
	ours, theirs := net.Pipe()
	f.links.Go(func() { f.serve(theirs, l) })
	return ours
}

// serve passes on one connection of an app until both sides have ended.
func (f *front) serve(app net.Conn, l *link) {
	defer app.Close()
	stopApp := context.AfterFunc(f.ctx, func() { app.Close() })
	defer stopApp()

	broker, err := f.dial()
	if err != nil {
		f.unreachable(l, app, err)
		return
	}
	defer broker.Close()
	stopBroker := context.AfterFunc(f.ctx, func() { broker.Close() })
	defer stopBroker()

	var (
		wire  mqttwire.Link
		first sync.Once
		sides sync.WaitGroup
	)
	// The record of the end comes before the other side learns of it, so that
	// what follows from it (a will) is recorded later.
	end := func(side mqttwire.Direction) {
		first.Do(func() {
			f.put(frame{link: l, at: time.Now(), end: &ending{side: side, stopped: f.ctx.Err() != nil}})
			linger := time.Now().Add(lingerTime)
			_ = app.SetDeadline(linger)
			_ = broker.SetDeadline(linger)
		})
	}
	pump := func(dir mqttwire.Direction, src, dst net.Conn) {
		defer func() {
			if p := recover(); p != nil { // must not stop the server
				slog.Error("mqtt: a connection is ended", "panic", p)
				end(dir)
				src.Close()
				dst.Close()
			}
		}()
		r := wire.Reader(dir, src)
		for {
			p, err := r.Next()
			if err != nil {
				end(dir)
				if err == io.EOF { // the other side may still have something to say
					closeWrite(dst)
				} else {
					dst.Close()
				}
				return
			}
			// Before Pass: an answer must not be recorded before its question.
			fr := l.frame(p)
			taken := f.put(fr)
			if fr.sending != nil {
				close(fr.sending.put)
			}
			if err := r.Pass(dst); err != nil {
				end(1 - dir) // what dst has still to say goes on
				return
			}
			if taken && p.Type == mqttwire.Publish && p.Partial && p.Err == mqttwire.ErrCut { // known only now
				f.put(frame{link: l, at: time.Now(), cut: true, dir: dir})
			}
		}
	}
	sides.Go(func() { pump(mqttwire.Up, app, broker) })
	sides.Go(func() { pump(mqttwire.Down, broker, app) })
	sides.Wait()
}

// dial opens a connection to the broker.
func (f *front) dial() (net.Conn, error) {
	if f.own != nil {
		return f.own.connect(), nil
	}
	c, err := dial(f.ctx, *f.upstream, dialTimeout)
	if f.ctx.Err() == nil {
		f.reached(err)
	}
	return c, err
}

// put records without ever failing the connection.
func (f *front) put(fr frame) (taken bool) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("mqtt: cannot record a packet", "panic", p)
		}
	}()
	return f.record(fr)
}

// stored is a copy of the packet that stays when its bytes are gone, with the
// beginning of a long content.
func stored(p *mqttwire.Packet) *mqttwire.Packet {
	c := *p
	c.Content = bytes.Clone(p.Content[:min(len(p.Content), maxStored)])
	return &c
}

// unreachable tells the app in its own words that there is no broker.
func (f *front) unreachable(l *link, app net.Conn, cause error) {
	_ = app.SetDeadline(time.Now().Add(dialTimeout))
	p, err := new(mqttwire.Link).Reader(mqttwire.Up, app).Next()
	if err != nil {
		return // it said nothing: a check of the port
	}
	f.put(l.frame(p))
	if p.Type == mqttwire.Connect && p.Connect != nil {
		answer, code := []byte{0x20, 2, 0, 3}, byte(3) // server unavailable
		if p.Connect.Version == 5 {
			answer, code = []byte{0x20, 3, 0, 0x88, 0}, 0x88
		}
		f.put(frame{link: l, at: time.Now(), ours: true,
			packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Connack, Size: int64(len(answer)), Head: answer, Codes: []byte{code}}})
		_, _ = app.Write(answer)
	}
	f.put(frame{link: l, at: time.Now(), end: &ending{side: mqttwire.Down, stopped: f.ctx.Err() != nil, reason: "broker_" + dialState(cause)}})
	// Closed with bytes unread, the connection would lose the answer.
	closeWrite(app)
	_ = app.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.Copy(io.Discard, app)
}

func closeWrite(c net.Conn) {
	if t, ok := c.(interface{ CloseWrite() error }); ok {
		_ = t.CloseWrite()
		return
	}
	c.Close()
}

// isSelf tells whether upstream leads back to the listener at own.
func isSelf(ctx context.Context, upstream string, own *net.TCPAddr) bool {
	host, port, err := net.SplitHostPort(upstream)
	if err != nil || port != fmt.Sprint(own.Port) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return false
	}
	local, _ := net.InterfaceAddrs()
	for _, ip := range ips {
		if ip.IP.Equal(own.IP) {
			return true
		}
		if !own.IP.IsUnspecified() {
			continue
		}
		if ip.IP.IsLoopback() || ip.IP.IsUnspecified() {
			return true
		}
		for _, a := range local {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip.IP) {
				return true
			}
		}
	}
	return false
}
