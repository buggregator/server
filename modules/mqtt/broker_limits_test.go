package mqtt

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// nothingKept waits until the broker counts no message without an answer.
func nothingKept(t *testing.T, own *ownBroker) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); own.kept.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d bytes are still counted, of %d clients", own.kept.Load(), own.server.Clients.Len())
		}
	}
}

// Apps that leave in the middle of a stream of QoS 1 leave nothing counted:
// too high a count would take messages from all others until a restart.
func TestBroker_KeptAfterLeaving(t *testing.T) {
	s := ownStand(t)
	own := s.m.front.own
	// The library counts a message for a client that it has dropped already.
	own.keep(&session{kept: map[uint16]int{}}, 1, maxKeptAll)
	nothingKept(t, own)

	connect := func(name string, o options, more ...[]byte) net.Conn {
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Error(err)
			return nil
		}
		_, _ = c.Write(slices.Concat(connectBytes(4, name, o), slices.Concat(more...)))
		return c
	}
	subscribe := wire(0x82, slices.Concat([]byte{0, 9}, str("jobs"), []byte{1}))
	var stop atomic.Bool
	var crowd sync.WaitGroup
	for i := range 4 {
		crowd.Go(func() {
			c := connect(fmt.Sprint("pub", i), options{})
			if c == nil {
				return
			}
			defer c.Close()
			go func() { _, _ = io.Copy(io.Discard, c) }()
			for m := publishBytes(4, "jobs", strings.Repeat("x", 20000), 1, 7, 0); !stop.Load(); {
				if _, err := c.Write(m); err != nil {
					return
				}
			}
		})
	}
	for i := range 6 {
		crowd.Go(func() {
			for !stop.Load() {
				c := connect(fmt.Sprint("sub", i), options{session: i%2 == 0}, subscribe)
				if c == nil {
					return
				}
				_ = c.SetReadDeadline(time.Now().Add(15 * time.Millisecond))
				_, _ = io.Copy(io.Discard, c)
				c.Close()
			}
		})
	}
	time.Sleep(2 * time.Second)
	stop.Store(true)
	crowd.Wait()
	for i := range 6 { // without its session
		s.app(4, fmt.Sprint("sub", i), options{}).bye()
	}
	nothingKept(t, own)
}

// What is in the properties of 5.0 takes memory like the content.
func TestBroker_PropertiesCount(t *testing.T) {
	s := ownStand(t)
	own := s.m.front.own
	a := s.app(5, "worker", options{session: true, props: []byte{0x11, 0, 0, 1, 0}})
	a.subscribeAt(1, "jobs")
	a.bye()
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'worker'`)

	const size = 15 * 60000
	var props []byte
	for range 15 {
		props = slices.Concat(props, []byte{0x26}, str("k"), str(strings.Repeat("v", 60000)))
	}
	n := len(props)
	props = append([]byte{byte(n&127) | 128, byte(n>>7&127) | 128, byte(n >> 14)}, props...)
	p := s.app(5, "pub", options{})
	for range 12 {
		p.send(wire(0x32, str("jobs"), []byte{0, 7}, props, []byte("x")))
		p.want(mqttwire.Puback)
	}
	if kept := own.kept.Load(); kept < maxKept || kept > maxKept+2*size {
		t.Errorf("%d bytes are kept for who is away", kept)
	}
	for i := range 80 { // 72 MB
		p.send(wire(0x33, str(fmt.Sprint("r/", i)), []byte{0, 7}, props, []byte("x")))
		p.want(mqttwire.Puback)
	}
	own.mu.Lock()
	defer own.mu.Unlock()
	if own.retainedBytes < maxRetainedBytes-2*size || own.retainedBytes > maxRetainedBytes || len(own.retained) >= 80 {
		t.Errorf("%d messages of %d bytes are retained", len(own.retained), own.retainedBytes)
	}
}

// The server ends its context first and calls Stop later.
func TestBroker_NoWillsAtTheEnd(t *testing.T) {
	for range 10 {
		db := openDB(t)
		m := New(Config{Addr: "127.0.0.1:0"})
		if err := m.OnInit(db); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := m.front.Start(ctx); err != nil {
			t.Fatal(err)
		}
		s := &stand{t: t, m: m, db: db, addr: m.front.ln.Addr().String()}
		for i := range 20 {
			s.app(4, fmt.Sprint("a", i), options{willTopic: fmt.Sprint("state/", i), will: "gone"}).subscribe("state/#")
		}
		cancel()
		time.Sleep(2 * time.Millisecond)
		s.stop()
		var messages, wills int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM mqtt_messages), (SELECT COUNT(*) FROM mqtt_links WHERE will_sent_at IS NOT NULL)`).Scan(&messages, &wills); err != nil {
			t.Fatal(err)
		}
		if messages != 0 || wills != 0 {
			t.Fatalf("%d messages and %d wills are recorded", messages, wills)
		}
	}
}
