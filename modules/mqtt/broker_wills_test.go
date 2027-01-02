package mqtt

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

const aDay = 24 * 60 * 60

func seconds(property byte, n int) []byte {
	return []byte{property, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
}

// delayed is a will that waits, of a session that waits; 0: of none.
func delayed(topic string, delay, session, padding int) options {
	o := options{willTopic: topic, will: "gone", willProps: seconds(0x18, delay)}
	if session > 0 {
		o.session, o.props = true, seconds(0x11, session)
	}
	for ; padding > 0; padding -= 60000 {
		o.willProps = slices.Concat(o.willProps, []byte{0x26}, str("k"), str(strings.Repeat("v", min(padding, 60000))))
	}
	return o
}

func heap() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// settle waits until the broker reads from the app. The library sends no will
// of who is taken over in the very moment between two packets.
func (a *app) settle() {
	a.t.Helper()
	a.send([]byte{0xc0, 0})
	a.want(mqttwire.Pingresp)
	time.Sleep(100 * time.Millisecond)
}

func TestBroker_DelayedWill(t *testing.T) {
	s := ownStand(t)
	b := s.app(5, "b", options{})
	b.subscribe("state/#")

	// The end of a session does not wait, and without one it is there at once.
	begun := time.Now()
	s.app(5, "none", delayed("state/none", aDay, 0, 0)).c.Close()
	if p := b.want(mqttwire.Publish); p.Topic != "state/none" || time.Since(begun) > 2*time.Second {
		t.Errorf("%s came after %v", p.Topic, time.Since(begun))
	}

	// Back before the broker knew that the connection was broken.
	s.app(5, "over", delayed("state/over", 1, aDay, 0)).settle()
	s.app(5, "over", options{session: true, props: seconds(0x11, aDay)})
	// The same without the session: that is its end.
	s.app(5, "anew", delayed("state/anew", aDay, aDay, 0)).settle()
	s.app(5, "anew", options{})
	if p := b.want(mqttwire.Publish); p.Topic != "state/anew" {
		t.Errorf("%s came, not that of the session that ended", p.Topic)
	}

	begun = time.Now()
	s.app(5, "gone", delayed("state/gone", 2, aDay, 0)).c.Close()
	s.app(5, "back", delayed("state/back", 2, aDay, 0)).c.Close()
	s.until([]string{"0", "0"}, `SELECT online FROM mqtt_clients WHERE name IN ('gone', 'back')`)
	s.app(5, "back", options{session: true, props: seconds(0x11, aDay)})
	if p := b.want(mqttwire.Publish); p.Topic != "state/gone" || time.Since(begun) < 2*time.Second {
		t.Errorf("%s came after %v", p.Topic, time.Since(begun))
	}
	_ = b.c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if p, err := b.r.Next(); err == nil {
		t.Errorf("the will of who came back: %s", p.Topic)
	}
}

// Apps that come under new names and leave wills for tomorrow.
func TestBroker_DelayedWillsLimit(t *testing.T) {
	for name, c := range map[string]struct{ apps, session, padding, least, most int }{
		"no session": {100, 0, 900_000, 0, 0},
		"too big":    {100, aDay, 900_000, 0, 0},
		"many":       {150, aDay, 200_000, 60, maxDelayedAll / 200_000},
	} {
		t.Run(name, func(t *testing.T) {
			s := ownStand(t)
			own := s.m.front.own
			// None is lost: who wants them gets those that do not wait.
			b := s.app(5, "b", options{})
			b.subscribe("state/#")
			before, got := heap(), make(chan int)
			go func() {
				n := 0
				for {
					_ = b.c.SetReadDeadline(time.Now().Add(3 * time.Second))
					if p, err := b.r.Next(); err != nil {
						break
					} else if p.Type == mqttwire.Publish {
						n++
					}
					b.in.Reset()
				}
				got <- n
			}()
			for i := range c.apps {
				s.app(5, fmt.Sprint("a", i), delayed(fmt.Sprint("state/", i), aDay, c.session, c.padding)).c.Close()
			}
			now := <-got
			held := c.apps - now
			grown := heap() - before
			t.Logf("%d sent at once, %d wait in %d KB; the heap grew by %d MB", now, held, own.delayed.Load()>>10, grown>>20)
			if held < c.least || held > c.most {
				t.Errorf("%d wills wait, not %d to %d", held, c.least, c.most)
			}
			if grown > 64<<20 {
				t.Errorf("the heap grew by %d MB", grown>>20)
			}
		})
	}
}

// A session of who is away does not hold the packet it signed in with.
func TestBroker_SessionIsSmall(t *testing.T) {
	s := ownStand(t)
	props := seconds(0x11, aDay)
	for range 15 {
		props = slices.Concat(props, []byte{0x26}, str("k"), str(strings.Repeat("v", 60000)))
	}
	before := heap()
	for i := range 200 {
		s.app(5, fmt.Sprint("a", i), options{session: true, props: props}).c.Close()
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		away := 0
		for _, cl := range s.m.front.own.server.Clients.GetAll() {
			if cl.Closed() {
				away++
			}
		}
		if away == 200 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d sessions of who is away", away)
		}
	}
	grown := heap() - before
	t.Logf("%d sessions, the heap grew by %d MB", s.m.front.own.server.Clients.Len(), grown>>20)
	if grown > 64<<20 {
		t.Errorf("the heap grew by %d MB", grown>>20)
	}
}

// Apps that come back while their old connection is still open.
func TestBroker_DelayedWillsTakenOver(t *testing.T) {
	s := ownStand(t)
	b := s.app(5, "b", options{})
	b.subscribe("state/#")
	const apps = 100
	var crowd sync.WaitGroup
	for i := range apps {
		crowd.Go(func() {
			ends, goesOn := fmt.Sprint("ends/", i), fmt.Sprint("goes-on/", i)
			s.app(5, ends, delayed("state/"+ends, aDay, aDay, 0)).settle()
			s.app(5, ends, options{})
			s.app(5, goesOn, delayed("state/"+goesOn, 1, aDay, 0)).settle()
			s.app(5, goesOn, options{session: true, props: seconds(0x11, aDay)})
		})
	}
	crowd.Wait()
	for range apps {
		if p := b.want(mqttwire.Publish); !strings.HasPrefix(p.Topic, "state/ends/") {
			t.Fatalf("the will of %s, whose session goes on", p.Topic)
		}
	}
	_ = b.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if p, err := b.r.Next(); err == nil {
		t.Errorf("one more: %s", p.Topic)
	}
}

// A second CONNECT is a fault: the app is told so, and its will is due.
func TestBroker_DelayedWillSecondConnect(t *testing.T) {
	s := ownStand(t)
	b := s.app(5, "b", options{})
	b.subscribe("state/#")
	o := delayed("state/twice", 1, aDay, 0)
	a := s.app(5, "twice", o)
	a.send(connectBytes(5, "twice", o))
	a.want(mqttwire.Disconnect)
	if p := b.want(mqttwire.Publish); p.Topic != "state/twice" || string(p.Content) != "gone" {
		t.Errorf("%s %q came", p.Topic, p.Content)
	}
}

// A goodbye that asks for the will and ends the session: it does not wait.
func TestBroker_DelayedWillGoodbye(t *testing.T) {
	s := ownStand(t)
	b := s.app(5, "b", options{})
	b.subscribe("state/#")
	s.app(5, "a", delayed("state/a", aDay, aDay, 0)).send(append([]byte{0xe0, 7, 4, 5}, seconds(0x11, 0)...))
	if p := b.want(mqttwire.Publish); p.Topic != "state/a" {
		t.Errorf("%s came", p.Topic)
	}
}

func TestBroker_RepeatsAuthMethod(t *testing.T) {
	a := ownStand(t).app(5, "a", options{props: append([]byte{0x15}, str("SCRAM-SHA-1")...)})
	if !strings.Contains(a.in.String(), "SCRAM-SHA-1") {
		t.Errorf("CONNACK without the method: %q", a.in.String())
	}
}

// A goodbye that asks for the will and a session for ever.
func TestBroker_DelayedWillGoodbyeForever(t *testing.T) {
	s := ownStand(t)
	own := s.m.front.own
	s.app(5, "a", delayed("state/a", 0xffffffff, 0xffffffff, 0)).send(append([]byte{0xe0, 7, 4, 5}, seconds(0x11, 0xffffffff)...))
	for end := time.Now().Add(5 * time.Second); own.wills.Len() == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	for id, p := range own.wills.GetAll() {
		d := time.Duration(p.Expiry-time.Now().Unix()) * time.Second
		t.Logf("%s waits %v", id, d)
		if d > sessionTime+time.Minute {
			t.Errorf("the will waits %v, over the limit of a day", d)
		}
	}
	if own.wills.Len() != 1 {
		t.Errorf("%d wait", own.wills.Len())
	}
}
