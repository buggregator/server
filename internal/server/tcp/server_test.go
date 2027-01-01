package tcp

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// echoHandler answers with what it got until the client closes.
type echoHandler struct{}

func (echoHandler) HandleConnection(conn net.Conn) {
	defer conn.Close()
	_, _ = io.Copy(conn, conn)
}

type fakeStarter struct {
	err              error
	started, stopped bool
}

func (s *fakeStarter) Start(context.Context) error { s.started = true; return s.err }
func (s *fakeStarter) Stop() error                 { s.stopped = true; return nil }

// freeAddr returns a local address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// waitStopped fails when Wait does not return in time.
func waitStopped(t *testing.T, m *Manager) {
	t.Helper()
	done := make(chan struct{})
	go func() { m.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the context was cancelled")
	}
}

func TestManager_ServesCountsAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Not NewCollector: it registers globally, so only once per process.
	c := &metrics.Collector{TCPConnectionsActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "active"}, []string{"module"})}
	addr := freeAddr(t)
	m := NewManager([]ServerConfig{{Name: "echo", Address: addr, Handler: echoHandler{}}}, c)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	active := func() float64 { return testutil.ToFloat64(c.TCPConnectionsActive.WithLabelValues("echo")) }

	// Two clients at once: one must not hold back the other.
	var conns []net.Conn
	for range 2 {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		buf := make([]byte, 4)
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("echo = %q, %v", buf, err)
		}
	}
	if n := active(); n != 2 {
		t.Errorf("active connections = %v, want 2", n)
	}
	for _, conn := range conns {
		conn.Close()
	}
	waitFor(t, "the active gauge to drop to 0", func() bool { return active() == 0 })

	cancel()
	waitStopped(t, m)
	if conn, err := net.Dial("tcp", addr); err == nil {
		conn.Close()
		t.Error("the port still accepts connections after shutdown")
	}
}

// slowListener is closed as a real one may be: Accept fails at once, the port
// is free a moment later, and a second Close does not wait for it.
type slowListener struct {
	net.Listener
	closing      chan struct{}
	closed, free atomic.Bool
}

func (l *slowListener) Accept() (net.Conn, error) { <-l.closing; return nil, net.ErrClosed }

func (l *slowListener) Close() error {
	if l.closed.Swap(true) {
		return net.ErrClosed
	}
	close(l.closing)
	time.Sleep(50 * time.Millisecond)
	l.free.Store(true)
	return nil
}

func TestManager_WaitsForThePortToBeFree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	m, ln := NewManager(nil, nil), &slowListener{closing: make(chan struct{})}
	m.wg.Add(1)
	go m.acceptLoop(ctx, ln, ServerConfig{Name: "echo"})
	cancel()
	waitStopped(t, m)
	if !ln.free.Load() {
		t.Error("Wait returned before the port was free")
	}
}

func TestManager_StartsAndStopsStarters(t *testing.T) {
	s := &fakeStarter{}
	m := NewManager([]ServerConfig{{Name: "smtp", Starter: s}}, nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.started || s.stopped {
		t.Fatalf("after Start: %+v", s)
	}
	waitStopped(t, m)
	if !s.stopped {
		t.Error("Wait did not stop the starter")
	}
}

func TestManager_StartErrors(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	boom := errors.New("boom")

	if err := NewManager([]ServerConfig{{Name: "s", Starter: &fakeStarter{err: boom}}}, nil).Start(context.Background()); !errors.Is(err, boom) {
		t.Errorf("starter error = %v, want %v", err, boom)
	}
	if err := NewManager([]ServerConfig{{Name: "t", Address: busy.Addr().String(), Handler: echoHandler{}}}, nil).Start(context.Background()); err == nil {
		t.Error("no error for a port already in use")
	}
}

// A busy port of an optional server leaves it off and starts the rest.
func TestManager_OptionalStarter(t *testing.T) {
	failed, next := &fakeStarter{err: errors.New("address already in use")}, &fakeStarter{}
	m := NewManager([]ServerConfig{{Name: "a", Starter: failed, Optional: true}, {Name: "b", Starter: next}}, nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("optional server stopped the start: %v", err)
	}
	if !m.Off("a") || m.Off("b") {
		t.Errorf("Off: a=%v b=%v, want only a", m.Off("a"), m.Off("b"))
	}
	waitStopped(t, m)
	if failed.stopped || !next.started || !next.stopped {
		t.Errorf("failed %+v, next %+v: want only next started and stopped", failed, next)
	}
}
