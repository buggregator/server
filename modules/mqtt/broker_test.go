package mqtt

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// ownStand is a stand with Buggregator as the broker.
func ownStand(t *testing.T) *stand {
	t.Helper()
	return startStand(t, openDB(t), nil, "")
}

// quiet fails when something comes within a moment.
func (a *app) quiet(why string) {
	a.t.Helper()
	_ = a.c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if p, err := a.r.Next(); err == nil {
		a.t.Errorf("%s: got %s %s %q", why, p.Type, p.Topic, p.Content)
	}
}

// What is recorded is the same as with another broker, see TestTalk.
func TestBroker_Talk(t *testing.T) {
	for _, v := range []int{3, 4, 5} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			s := ownStand(t)
			listener := s.app(v, "pump", options{})
			listener.subscribeAt(2, "shop/#")
			shop := s.app(v, "shop", options{user: "shop", password: "hunter-two"})
			for qos := range byte(3) {
				shop.publish("shop/orders", fmt.Sprintf(`{"id":%d}`, qos), qos)
				p := listener.want(mqttwire.Publish)
				if p.QoS != qos || string(p.Content) != fmt.Sprintf(`{"id":%d}`, qos) || p.Dup || p.Retain || len(p.Props) != 0 {
					t.Errorf("QoS %d came as %+v", qos, p)
				}
				listener.answer(p)
			}
			shop.send([]byte{0xc0, 0})
			shop.want(mqttwire.Pingresp)
			shop.bye()
			bye := "-"
			if v == 5 {
				bye = "0"
			}
			s.until([]string{"shop up CONNECT - - 0 0", "shop down CONNACK - 0 0 0", "shop up PUBLISH shop/orders - 0 0",
				"shop up PUBLISH shop/orders 0 1 0", "shop up PUBLISH shop/orders 0 1 0", "shop up DISCONNECT - " + bye + " 0 0"}, talk, "shop")
			s.until([]string{"shop 0 0 3 0 0 0 1"}, `SELECT name, online, broke, sent, recv, refused, breaks, links FROM mqtt_clients WHERE name = 'shop'`)
			s.until([]string{"pump 1 0 0 3 0 0 1"}, `SELECT name, online, broke, sent, recv, refused, breaks, links FROM mqtt_clients WHERE name = 'pump'`)
			s.until([]string{"shop/# 2 2"}, `SELECT filter, qos, granted FROM mqtt_subs`)
			s.until([]string{"3 3"}, `SELECT COUNT(*), SUM(heard) FROM mqtt_messages WHERE by = 'link'`)
			if strings.Contains(s.everything(), "hunter") {
				t.Error("the password is stored")
			}
		})
	}
}

func (a *app) subscribeAt(qos byte, filters ...string) *mqttwire.Packet {
	a.t.Helper()
	body := append([]byte{0, 9}, none(a.v)...)
	for _, f := range filters {
		body = slices.Concat(body, str(f), []byte{qos})
	}
	a.send(wire(0x82, body))
	return a.want(mqttwire.Suback)
}

// answer acknowledges a message as its QoS asks for.
func (a *app) answer(p *mqttwire.Packet) {
	a.t.Helper()
	id := []byte{byte(p.ID >> 8), byte(p.ID)}
	switch p.QoS {
	case 1:
		a.send(wire(0x40, id))
	case 2:
		a.send(wire(0x50, id))
		a.want(mqttwire.Pubrel)
		a.send(wire(0x70, id))
	}
}

func TestBroker_Retained(t *testing.T) {
	for _, v := range []int{4, 5} {
		s := ownStand(t)
		a := s.app(v, "a", options{})
		for _, content := range []string{"21", "22"} {
			a.send(publishBytes(v, "room/t", content, 1, 7, 1))
			a.want(mqttwire.Puback)
		}
		b := s.app(v, "b", options{})
		b.subscribe("room/+")
		if p := b.want(mqttwire.Publish); string(p.Content) != "22" || !p.Retain || len(p.Props) != 0 {
			t.Errorf("%d: retained is %+v", v, p)
		}
		a.send(publishBytes(v, "room/t", "", 1, 7, 1))
		a.want(mqttwire.Puback)
		c := s.app(v, "c", options{})
		c.subscribe("room/+")
		c.quiet("a cleared message")
	}
}

func TestBroker_Will(t *testing.T) {
	for _, v := range []int{4, 5} {
		s := ownStand(t)
		b := s.app(v, "b", options{})
		b.subscribe("state/#")
		will := func(name string) options { return options{willTopic: "state/" + name, will: "gone"} }
		s.app(v, "polite", will("polite")).bye()
		s.app(v, "lost", will("lost")).c.Close()
		if p := b.want(mqttwire.Publish); p.Topic != "state/lost" || string(p.Content) != "gone" {
			t.Errorf("%d: the will is %s %q", v, p.Topic, p.Content)
		}
		b.quiet("the will of who said goodbye")
	}
}

func TestBroker_Session(t *testing.T) {
	for _, v := range []int{4, 5} {
		s := ownStand(t)
		keep := options{session: true}
		if v == 5 {
			keep.props = []byte{0x11, 0, 0, 0, 60} // for a minute
		}
		a := s.app(v, "worker", keep)
		a.subscribe("jobs")
		a.bye()
		s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'worker'`)
		b := s.app(v, "b", options{})
		for i := range 20 {
			b.publish("jobs", fmt.Sprint(i), 1)
		}
		a = s.app(v, "worker", keep)
		if ack := a.in.Bytes(); ack[2] != 1 {
			t.Errorf("%d: no session in %x", v, ack)
		}
		for i := range 20 {
			p := a.want(mqttwire.Publish)
			if string(p.Content) != fmt.Sprint(i) || p.Dup {
				t.Errorf("%d: message %d is %q, again: %v", v, i, p.Content, p.Dup)
			}
			a.answer(p)
		}
		a.send([]byte{0xc0, 0})
		a.want(mqttwire.Pingresp) // the answers are read
		if kept := s.m.front.own.kept.Load(); kept != 0 {
			t.Errorf("%d: %d bytes are still counted", v, kept)
		}
		// Who begins anew has nothing of before.
		a.c.Close()
		a = s.app(v, "worker", options{})
		b.publish("jobs", "late", 1)
		a.quiet("a session that was given up")
	}
}

// Faults of the library and its kin that apps would feel. A new version of it
// has to pass here.
func TestBroker_KnownFaults(t *testing.T) {
	s := ownStand(t)
	a := s.app(5, "a", options{})
	// mochi 474: the answer had the code 1, which 5.0 does not know for it, and
	// the properties of the message.
	a.send(wire(0x32, str("t"), []byte{0, 1}, []byte{9, 0x26, 0, 1, 'k', 0, 3, 'v', 'a', 'l'}, []byte("x")))
	if p := a.want(mqttwire.Puback); p.Codes[0] != 0 || len(p.Props) != 0 {
		t.Errorf("PUBACK is %+v", p)
	}
	// mochi 555: a SUBSCRIBE without its last byte ended the whole program.
	a.send(wire(0x82, []byte{0, 1, 0}, str("a")))
	_ = a.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadAll(a.c); err != nil {
		t.Errorf("the connection is not ended: %v", err)
	}
	// mochi 575: the longest times overflowed, and the connection ended at once.
	for _, seconds := range []uint16{43690, 43691, 65535} {
		raw := connectBytes(4, "patient", options{})
		raw[10], raw[11] = byte(seconds>>8), byte(seconds)
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(append(raw, 0xc0, 0))
		got := make([]byte, 6)
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, []byte{0x20, 2, 0, 0, 0xd0, 0}) {
			t.Errorf("keep alive %d: %x, %v", seconds, got, err)
		}
		c.Close()
	}
	s.app(4, "empty", options{willTopic: "t"}).bye() // a will without a content
	// mochi 536: who is replaced by another got a packet that 3.1.1 does not have.
	old := s.app(4, "twin", options{})
	s.app(4, "twin", options{})
	_ = old.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	if rest, err := io.ReadAll(old.c); err != nil || len(rest) != 0 {
		t.Errorf("who is replaced gets %x, %v", rest, err)
	}
	// mochi 545: the numbers of the two sides were one set.
	both := s.app(4, "both", options{})
	both.subscribeAt(2, "in")
	s.app(4, "b", options{}).publish("in", "1", 1)
	in := both.want(mqttwire.Publish)
	both.send(publishBytes(4, "out", "2", 2, byte(in.ID), 0))
	both.want(mqttwire.Pubrec)
	both.send(wire(0x62, []byte{0, byte(in.ID)}))
	both.want(mqttwire.Pubcomp)
	both.answer(in)
	if p := both.subscribeAt(1, "more"); p.Codes[0] != 1 {
		t.Errorf("SUBACK is %v", p.Codes)
	}
	if kept := s.m.front.own.kept.Load(); kept != 0 {
		t.Errorf("%d bytes are still counted", kept)
	}
}

// Whatever the library panics over stays on its connection.
func TestBroker_Panic(t *testing.T) {
	s := ownStand(t)
	a, b := s.app(4, "a", options{}), s.app(4, "b", options{})
	s.m.front.own.server.Topics = nil
	a.send(publishBytes(4, "t", "x", 0, 0, 0))
	_ = a.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadAll(a.c); err != nil {
		t.Errorf("the connection is not ended: %v", err)
	}
	b.send([]byte{0xc0, 0})
	b.want(mqttwire.Pingresp)
}

func TestBroker_Password(t *testing.T) {
	for _, c := range []struct {
		username, password string // that are set
		o                  options
		ok                 bool
	}{
		{"", "", options{}, true},
		{"", "", options{user: "any", password: "thing"}, true},
		{"", "", options{user: "any"}, true}, // with an empty password
		{"shop", "pw", options{user: "shop", password: "pw"}, true},
		{"shop", "pw", options{user: "shop", password: "no"}, false},
		{"shop", "pw", options{user: "other", password: "pw"}, false},
		{"shop", "pw", options{}, false},
		{"", "pw", options{user: "any", password: "pw"}, true},
		{"", "pw", options{}, false},
		{"shop", "", options{user: "shop"}, true},
		{"shop", "", options{}, false},
	} {
		for v, refusal := range map[int]byte{4: 5, 5: 0x86} {
			m := New(Config{Addr: "127.0.0.1:0", Username: c.username, Password: c.password})
			s := runStand(t, openDB(t), nil, m)
			a := s.app(v, "a", c.o)
			want := refusal
			if c.ok {
				want = 0
			}
			if got := a.in.Bytes()[3]; got != want {
				t.Errorf("%d, %+v: the answer is %d, want %d", v, c, got, want)
			}
			status, err := m.status((&http.Request{}).WithContext(context.Background()), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := status.(map[string]any); got["way"] != "broker" || got["password"] != (c.username+c.password != "") || got["upstream"] != nil {
				t.Errorf("the status is %v", got)
			}
			s.stop()
		}
	}
}

// Somebody who reads nothing, a crowd that publishes, and messages nobody
// answers: what the broker holds stays under its limits, and the others go on.
func TestBroker_Flood(t *testing.T) {
	s := ownStand(t)
	own := s.m.front.own
	stuck := s.app(4, "stuck", options{})
	stuck.subscribeAt(0, "flood/#")
	deaf := s.app(4, "deaf", options{}) // reads, and answers nothing
	deaf.subscribeAt(1, "flood/#")
	go func() { _, _ = io.Copy(io.Discard, deaf.c) }()
	reader := s.app(4, "reader", options{})
	reader.subscribeAt(0, "flood/#", "after")

	const apps, each, size = 8, 60, 200 << 10 // 94 MB
	var got sync.WaitGroup
	got.Go(func() {
		for reader.want(mqttwire.Publish).Topic != "after" {
		}
	})
	stop, most := make(chan struct{}), make(chan [3]int64)
	go func() {
		var top [3]int64
		for {
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			top = [3]int64{max(top[0], own.unsent.Load()), max(top[1], own.kept.Load()), max(top[2], int64(mem.HeapInuse))}
			select {
			case <-stop:
				most <- top
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	begun := time.Now()
	content := strings.Repeat("x", size)
	var crowd sync.WaitGroup
	for i := range apps {
		crowd.Go(func() {
			a := s.app(4, fmt.Sprintf("app-%d", i), options{})
			for range each {
				a.publish(fmt.Sprintf("flood/%d", i), content, 1)
			}
		})
	}
	crowd.Wait()
	took := time.Since(begun)
	for end := time.Now().Add(20 * time.Second); own.unsent.Load() > maxUnsent*3/2 && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	time.Sleep(100 * time.Millisecond) // the reader has its rest
	s.app(4, "calm", options{}).publish("after", "x", 1)
	got.Wait()
	close(stop)
	top := <-most
	t.Logf("%d MB in %v; most at once: %d MB unsent, %d MB kept, %d MB of heap", apps*each*size>>20, took, top[0]>>20, top[1]>>20, top[2]>>20)
	// One message of each who publishes may come on top, for each of the three.
	if over := int64(3 * (maxWaiting + apps) * (size + 1000)); top[0] > 2*maxUnsent+over || top[1] > maxKept+over {
		t.Errorf("the broker held %d bytes unsent and %d kept", top[0], top[1])
	}
	if top[0] < maxUnsent/2 || top[1] < maxKept/2 {
		t.Errorf("the limits were not reached: %d and %d", top[0], top[1])
	}
	stuck.c.Close()
	deaf.c.Close()
	reader.c.Close()
	for end := time.Now().Add(20 * time.Second); own.unsent.Load() != 0 || own.kept.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d bytes unsent and %d kept are still counted", own.unsent.Load(), own.kept.Load())
		}
	}
}

// What an app sends in one go gets to who reads, all of it and in order.
func TestBroker_Burst(t *testing.T) {
	s := ownStand(t)
	for qos := range byte(2) {
		reader := s.app(4, fmt.Sprintf("reader-%d", qos), options{})
		reader.subscribeAt(qos, "burst")
		const count = 5000
		var raw []byte
		for i := range count {
			raw = append(raw, publishBytes(4, "burst", fmt.Sprint(i), qos, byte(i%255)+1, 0)...)
		}
		a := s.app(4, "a", options{})
		go func() { _, _ = io.Copy(io.Discard, a.c) }()
		a.send(raw)
		for i := range count {
			p := reader.want(mqttwire.Publish)
			if string(p.Content) != fmt.Sprint(i) {
				t.Fatalf("QoS %d: message %d is %q", qos, i, p.Content)
			}
			reader.answer(p)
		}
		reader.c.Close()
	}
}

func TestBroker_Limits(t *testing.T) {
	s := ownStand(t)
	own := s.m.front.own
	a := s.app(5, "a", options{})
	var filters []string
	for i := range maxFilters + 1 {
		filters = append(filters, fmt.Sprintf("f/%d", i))
	}
	a.subscribe(filters[:maxFilters]...)
	if p := a.subscribeAt(0, filters[maxFilters]); p.Codes[0] != 0x97 {
		t.Errorf("one subscription too many: %x", p.Codes)
	}
	// Who has all its subscriptions still gets messages.
	a.publish("f/1", "x", 1)

	if own.setRetained("big", maxRetainedBytes-3*keptCost); own.keeps("t", 3*keptCost) || !own.keeps("t", 10) || !own.keeps("big", 10) {
		t.Error("the bytes of retained messages are not counted right")
	}
	own.setRetained("big", 0)
	for i := range maxRetained {
		own.setRetained(fmt.Sprint(i), 1)
	}
	if own.keeps("new", 1) || !own.keeps("1", 1) || !own.keeps("new", 0) {
		t.Error("the number of retained messages is not limited right")
	}
	a.send(publishBytes(5, "f/2", "only passed on", 1, 7, 1))
	a.want(mqttwire.Puback)
	b := s.app(5, "b", options{})
	b.subscribe("f/2")
	b.quiet("a message there was no room for")

	// Too long a packet ends its connection, and only that.
	_, _ = a.c.Write(publishBytes(5, "t", strings.Repeat("x", maxPacket), 0, 0, 0))
	_ = a.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.Copy(io.Discard, a.c)
	s.app(5, "c", options{}).publish("t", "y", 1)
}

// Of too many sessions the one that is away the longest goes.
func TestBroker_Forget(t *testing.T) {
	s := ownStand(t)
	for _, name := range []string{"first", "second"} {
		a := s.app(4, name, options{session: true})
		a.subscribe("t")
		a.bye()
		s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = ?`, name)
		for s.m.front.own.server.Clients.Len() > 0 {
			cl, _ := s.m.front.own.server.Clients.Get(name)
			s := sessionOf(cl)
			s.mu.Lock()
			left := s.left
			s.mu.Unlock()
			if !left.IsZero() {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	s.app(4, "b", options{}).publish("t", "x", 1)
	s.m.front.own.forget()
	for name, want := range map[string]byte{"first": 0, "second": 1} {
		if got := s.app(4, name, options{session: true}).in.Bytes()[2]; got != want {
			t.Errorf("%s: a session is there: %d, want %d", name, got, want)
		}
	}
}
