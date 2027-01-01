package mqtt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/mqttwire"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

// withFeed is a module with the event service of the app.
func withFeed(s *stand) *stand {
	events := storage.NewSQLiteStore(s.db)
	if err := module.NewRegistry().Init(s.db, http.NewServeMux(), events); err != nil {
		s.t.Fatal(err)
	}
	reg := module.NewRegistry()
	reg.Register(s.m)
	s.m.SetEventService(serverhttp.NewEventService(events, ws.NewHub(), reg, nil, nil))
	s.m.RegisterRoutes(nil, events)
	s.m.feed.begin(s.t.Context())
	return s
}

// late is a module that the app initializes after mqtt.
type late struct {
	module.BaseModule
	n int
}

func (l late) Name() string                       { return fmt.Sprint("late", l.n) }
func (l late) Type() string                       { return l.Name() }
func (l late) PreviewMapper() event.PreviewMapper { return previewMapper{} }

// again is the next run on the same database, started in the order of the app.
func (s *stand) again() *stand {
	s.t.Helper()
	s.stop()
	m, reg, events := New(Config{}), module.NewRegistry(), storage.NewSQLiteStore(s.db)
	m.SetEventService(serverhttp.NewEventService(events, ws.NewHub(), reg, nil, nil))
	reg.Register(m)
	for n := range 20 {
		reg.Register(late{n: n})
	}
	mux := http.NewServeMux()
	if err := reg.Init(s.db, mux, events); err != nil {
		s.t.Fatal(err)
	}
	reg.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })
	s.t.Cleanup(m.Close)
	return &stand{t: s.t, m: m, db: s.db}
}

// settle waits until no card waits.
func (s *stand) settle() {
	s.t.Helper()
	s.m.queue.Flush()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s.m.feed.mu.Lock()
		done := len(s.m.feed.waiting) == 0 && !s.m.feed.running
		s.m.feed.mu.Unlock()
		if done {
			return
		}
	}
	s.t.Fatal("the cards still wait")
}

// card waits until the card of a client is as wanted.
func (s *stand) card(name string, ok func(card any) bool) any {
	s.t.Helper()
	var v any
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		v = nil
		if rows := s.rows(`SELECT payload FROM events WHERE type = 'mqtt' AND replace_key = ?`, cardKey(name)); len(rows) == 1 {
			if err := json.Unmarshal([]byte(rows[0]), &v); err != nil {
				s.t.Fatal(err)
			}
			if ok(v) {
				return v
			}
		}
	}
	s.t.Fatalf("the card of %s is %v", name, v)
	return nil
}

func TestFeed(t *testing.T) {
	s := withFeed(newStand(t))
	s.m.feed.quiet = 0
	shop := s.app(5, "shop", options{user: "login-1", password: "geheim"})
	shop.publish("orders", "content-1", 1)
	v := s.card("shop", func(v any) bool { return at(v, "sent") == 1.0 })
	is(t, v, `"online"`, "state")
	is(t, v, `false`, "bad")
	is(t, v, `null`, "problem")
	is(t, v, s.id("shop"), "client_id")

	shop.publish("admin/prices", "content-2", 1)
	v = s.card("shop", func(v any) bool { return at(v, "bad") == true })
	is(t, v, `"refused"`, "problem", "kind")
	is(t, v, `"admin/prices"`, "problem", "topic")
	is(t, v, `135`, "problem", "code")
	if raw, _ := json.Marshal(v); strings.Contains(string(raw), "content-") || strings.Contains(string(raw), "geheim") || strings.Contains(string(raw), "login-1") {
		t.Errorf("the card has a content or a login: %s", raw)
	}
	raw, _ := json.Marshal(v)
	if got := (previewMapper{}).ToSearchableText(raw); got != "shop: online, PUBLISH refused admin/prices (code 135)" {
		t.Errorf("the summary is %q", got)
	}

	// It gives up at once: the refusal is the reason. Later it is not.
	shop.publish("admin/prices", "content-3", 1)
	shop.c.Close()
	v = s.card("shop", func(v any) bool { return at(v, "state") == "offline" })
	is(t, v, `"refused"`, "problem", "kind")
	if _, err := s.db.Exec(`UPDATE mqtt_packets SET at = at - 5000 WHERE type = 'PUBLISH'`); err != nil {
		t.Fatal(err)
	}
	p, err := s.m.problem(t.Context(), int64(at(v, "client_id").(float64)))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(p)
	_ = json.Unmarshal(raw, &v)
	is(t, v, `"broke"`, "kind")
	is(t, v, `"network"`, "by")
	// Again connected: the same card.
	s.app(5, "shop", options{})
	s.card("shop", func(v any) bool { return at(v, "links") == 2.0 && at(v, "state") == "online" })
	// And after a clearing, which gives it a new id.
	s.api("DELETE", "messages", 200)
	v = s.card("shop", func(v any) bool { return at(v, "links") == 1.0 })
	is(t, v, s.id("shop"), "client_id")
	if got := s.rows(`SELECT COUNT(*) FROM events`); got[0] != "1" {
		t.Errorf("%s events, want one card", got[0])
	}
}

func TestFeed_RefusedSignIn(t *testing.T) {
	s := withFeed(newStand(t))
	s.broker.refuse = 5
	const key = "sk-proj-ABCDEFGHIJKLMNOPQRST"
	s.app(4, key, options{})
	v := s.card(key, func(v any) bool { return at(v, "breaks") == 1.0 })
	is(t, v, `"CONNACK"`, "problem", "type")
	is(t, v, `5`, "problem", "code")
	if raw, _ := json.Marshal(s.rows(`SELECT * FROM events`)); strings.Contains(string(raw), key) {
		t.Errorf("the name is a key, and is shown: %s", raw)
	}
}

// Counters alone do not write a card each second, news do.
func TestFeed_Quiet(t *testing.T) {
	s := withFeed(newStand(t))
	s.m.feed.quiet = time.Hour
	a := s.app(5, "a", options{})
	s.card("a", func(v any) bool { return at(v, "state") == "online" })
	a.publish("t", "1", 1)
	s.m.queue.Flush()
	s.m.feed.mu.Lock()
	for id, w := range s.m.feed.waiting {
		if time.Until(w.due) < time.Minute {
			t.Errorf("the card of client %s is due in %s", id, time.Until(w.due))
		}
	}
	s.m.feed.mu.Unlock()
	a.publish("admin/x", "1", 1)
	s.card("a", func(v any) bool { return at(v, "bad") == true && at(v, "sent") == 2.0 })
}

// Who was connected when Buggregator stopped is not shown as connected after a
// start. A card that was deleted does not come back by that.
func TestFeed_Restart(t *testing.T) {
	s := withFeed(newStand(t))
	s.app(4, "a", options{})
	s.app(4, "b", options{})
	s.card("a", func(v any) bool { return at(v, "state") == "online" })
	s.card("b", func(v any) bool { return at(v, "state") == "online" })
	s.settle()
	if _, err := s.db.Exec(`DELETE FROM events WHERE replace_key = ?`, cardKey("b")); err != nil {
		t.Fatal(err)
	}
	again := s.again()
	again.card("a", func(v any) bool { return at(v, "state") == "offline" })
	again.settle()
	if got := again.rows(`SELECT COUNT(*) FROM events`); got[0] != "1" {
		t.Errorf("%s cards, want the one that was there", got[0])
	}
}

// Apps and Buggregator stop together: the last card was not written any more.
func TestFeed_EndRightBeforeStop(t *testing.T) {
	s := withFeed(newStand(t))
	a, b := s.app(4, "a", options{}), s.app(4, "b", options{})
	s.card("a", func(v any) bool { return at(v, "state") == "online" })
	s.card("b", func(v any) bool { return at(v, "state") == "online" })
	s.settle()
	s.m.feed.close()
	a.bye()
	b.c.Close()
	s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_clients WHERE online = 1`)
	again := s.again()
	again.card("a", func(v any) bool { return at(v, "state") == "offline" && at(v, "bad") == false })
	is(t, again.card("b", func(v any) bool { return at(v, "state") == "offline" }), `"broke"`, "problem", "kind")
}

// Who is deleted before its last card is written is not shown as connected.
func TestFeed_ClearedAfterEnd(t *testing.T) {
	s := withFeed(newStand(t))
	a := s.app(4, "a", options{})
	b := s.app(4, "b", options{})
	s.card("a", func(v any) bool { return at(v, "state") == "online" })
	s.card("b", func(v any) bool { return at(v, "state") == "online" })
	s.settle()
	a.bye()
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'a'`)
	for range 5 {
		s.api("DELETE", "messages", 200)
	}
	s.card("a", func(v any) bool { return at(v, "state") == "offline" })
	s.settle()
	is(t, s.card("b", func(any) bool { return true }), `"online"`, "state")
	if n := len(s.m.feed.told); n != 1 {
		t.Errorf("%d clients are remembered, there is one", n)
	}
	// Gone over the cap.
	s.m.feed.mu.Lock()
	s.m.feed.waiting[cardKey("b")] = waitingCard{project: "default", client: 999}
	s.m.feed.plan()
	s.m.feed.mu.Unlock()
	s.card("b", func(v any) bool { return at(v, "state") == "offline" })
	b.bye()
}

// News goes before counters that have waited longer, and no card goes twice a second.
func TestFeed_Order(t *testing.T) {
	now := time.Now()
	f := &feed{told: map[string]toldCard{"news": {at: now.Add(-time.Minute)}}, waiting: map[string]waitingCard{
		"counters": {due: now.Add(-9 * time.Second)}, "longer": {due: now.Add(-10 * time.Second)},
		"news": {due: now.Add(-time.Second), news: true}, "later": {due: now.Add(time.Hour), news: true}}}
	got := []string{}
	for key, _, ok := f.next(); ok; key, _, ok = f.next() {
		got = append(got, key)
	}
	if fmt.Sprint(got) != "[news longer counters]" || len(f.waiting) != 1 || f.told["news"].at.Before(now) {
		t.Errorf("the order is %v, %d wait, told %v", got, len(f.waiting), f.told)
	}
}

// failing does not store the first event.
type failing struct {
	module.EventStorer
	n atomic.Int32
}

func (f *failing) HandleIncoming(ctx context.Context, inc *event.Incoming) error {
	if f.n.Add(1) == 1 {
		return errors.New("disk full")
	}
	return f.EventStorer.HandleIncoming(ctx, inc)
}

func TestFeed_FailedWrite(t *testing.T) {
	s := withFeed(newStand(t))
	s.m.feed.quiet = 10 * time.Millisecond
	f := &failing{EventStorer: s.m.feed.events}
	s.m.feed.events = f
	s.app(4, "a", options{}).bye()
	s.card("a", func(v any) bool { return at(v, "state") == "offline" })
	if f.n.Load() < 2 {
		t.Error("no write failed")
	}
}

// The card has the words of the broker, and the filter it refused.
func TestFeed_Reasons(t *testing.T) {
	s := withFeed(newStand(t))
	s.app(5, "sub", options{}).subscribe("t", "admin/x")
	v := s.card("sub", func(v any) bool { return at(v, "bad") == true })
	is(t, v, `"SUBACK"`, "problem", "type")
	is(t, v, `"admin/x"`, "problem", "topic")
	is(t, v, `"broker"`, "problem", "by")

	why := str("not on the list")
	s.broker.mu.Lock()
	s.broker.hello = append([]byte{0, 0x87, byte(1 + len(why)), 0x1f}, why...)
	s.broker.mu.Unlock()
	s.app(5, "stranger", options{}).c.Close()
	v = s.card("stranger", func(v any) bool { return at(v, "breaks") == 1.0 })
	is(t, v, `"CONNACK"`, "problem", "type")
	is(t, v, `"broker"`, "problem", "by")
	is(t, v, `"not on the list"`, "problem", "reason")
}

// An app leaves, and in the same batch it is deleted: by a clearing, or as one
// over the cap.
func TestFeed_GoneWithItsEnd(t *testing.T) {
	online := func(v any) bool { return at(v, "state") == "online" }
	offline := func(v any) bool { return at(v, "state") == "offline" }
	for _, how := range []string{"clearing", "cap"} {
		t.Run(how, func(t *testing.T) {
			s := withFeed(newStand(t))
			s.app(4, "old", options{})
			s.app(4, "stays", options{})
			s.card("old", online)
			s.card("stays", online)
			s.settle()
			// What the queue would give in one batch.
			s.m.queue.Flush()
			var l *link
			for open := range s.m.rec.online {
				if open.client.name == "old" {
					l = open
				}
			}
			end := frame{link: l, at: time.Now(), end: &ending{side: mqttwire.Up}}
			if how == "clearing" {
				s.m.store([]frame{end, {clear: &clearing{}, at: time.Now()}})
			} else {
				s.m.rec.caps.clients = 1
				s.m.store([]frame{end})
			}
			s.card("old", offline)
			s.settle()
			s.card("stays", online)
		})
	}
}

// What the app itself refuses or ends is not the broker's doing.
func TestFeed_ByTheApp(t *testing.T) {
	s := withFeed(newStand(t))
	s.m.feed.quiet = 0
	a := s.app(5, "a", options{})
	a.publish("admin/x", "1", 1)
	is(t, s.card("a", func(v any) bool { return at(v, "bad") == true }), `"broker"`, "problem", "by")
	a.subscribe("t")
	s.broker.mu.Lock()
	for c := range s.broker.subs {
		_, _ = c.Write(publishBytes(5, "t", "1", 1, 9, 0))
	}
	s.broker.mu.Unlock()
	a.want(mqttwire.Publish)
	a.send(wire(0x40, []byte{0, 9, 0x87}))
	v := s.card("a", func(v any) bool { return at(v, "problem", "by") == "app" })
	is(t, v, `"refused"`, "problem", "kind")
	is(t, v, `"t"`, "problem", "topic")
	a.send(wire(0xe0, []byte{0x82, 0}))
	a.c.Close()
	v = s.card("a", func(v any) bool { return at(v, "state") == "offline" })
	is(t, v, `"PUBLISH"`, "problem", "type")
}
