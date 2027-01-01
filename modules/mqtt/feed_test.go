package mqtt

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/module"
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
	return s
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
			t.Errorf("the card of client %d is due in %s", id, time.Until(w.due))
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
	s.stop()
	if _, err := s.db.Exec(`DELETE FROM events WHERE replace_key = ?`, cardKey("b")); err != nil {
		t.Fatal(err)
	}
	m := New(Config{})
	again := withFeed(&stand{t: t, m: m, db: s.db})
	if err := m.OnInit(s.db); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	again.card("a", func(v any) bool { return at(v, "state") == "offline" })
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		m.feed.mu.Lock()
		done := len(m.feed.waiting) == 0 && !m.feed.running
		m.feed.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the cards still wait")
		}
	}
	if got := again.rows(`SELECT COUNT(*) FROM events`); got[0] != "1" {
		t.Errorf("%s cards, want the one that was there", got[0])
	}
}
