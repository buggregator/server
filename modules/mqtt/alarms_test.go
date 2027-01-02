package mqtt

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/storage"
)

// While nothing can be stored the recorder still learns what is said: an answer
// and a subscription it has not seen would be missed later.
func TestProblems_BatchThatCannotBegin(t *testing.T) {
	s := newStand(t).missing()
	shop, worker := s.app(4, "shop", options{}), s.app(4, "worker", options{})
	s.rows(`SELECT 1`)
	links := map[string]*link{}
	for l := range s.m.rec.online {
		links[l.client.name] = l
	}
	began := time.Now()
	packet := func(name string, at time.Time, p mqttwire.Packet) frame {
		if p.Type == mqttwire.Publish {
			p.Content, p.ContentSize = []byte("1"), 1
		}
		return frame{link: links[name], at: at, packet: &p}
	}
	// The queue has nothing: here the test is the one writer.
	s.m.write([]frame{packet("shop", began, mqttwire.Packet{Type: mqttwire.Publish, Topic: "$x", QoS: 1, ID: 7})})
	good := s.m.db
	s.m.db = closedDB(t)
	s.m.write([]frame{
		packet("shop", began, mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Puback, ID: 7, Codes: []byte{0}}),
		packet("worker", began, mqttwire.Packet{Type: mqttwire.Subscribe, ID: 1, Filters: []mqttwire.Filter{{Name: "jobs", QoS: 1}}}),
		packet("shop", began, mqttwire.Packet{Type: mqttwire.Publish, Topic: "r", Retain: true}),
	})
	s.m.db = good
	later := began.Add(2 * lateAfter)
	s.m.write([]frame{packet("shop", later, mqttwire.Packet{Type: mqttwire.Publish, Topic: "jobs"}), {at: later}})
	if got := s.rows(theProblems); len(got) != 0 {
		t.Errorf("found %q", got)
	}
	if got := s.rows(`SELECT filter FROM mqtt_subs`); !slices.Equal(got, []string{"jobs"}) {
		t.Errorf("subscriptions: %q", got)
	}
	if got := s.rows(`SELECT ack_us IS NULL FROM mqtt_packets WHERE type = 'PUBLISH' AND qos = 1`); !slices.Equal(got, []string{"0"}) {
		t.Errorf("no answer: %q", got)
	}
	shop.bye()
	worker.bye()
}

func closedDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	return db
}

// With more topics than there is room for, those that are there stay and count.
func TestProblems_MoreThanRoom(t *testing.T) {
	r := newRecorder("default", 10)
	now := time.Now()
	spot := func(name string, topic int, at time.Time) {
		r.spot(kindNobody, &packet{link: &link{source: sourceApp, client: &client{name: name}}}, at, fmt.Sprint(topic), true, map[string]any{})
	}
	for round := range 3 {
		for i := range 150 {
			spot("sensors", i, now.Add(time.Duration(round*10)*time.Second))
		}
	}
	if len(r.found) != maxProblems || len(r.goneProblems) != 0 {
		t.Errorf("%d are kept, %d went", len(r.found), len(r.goneProblems))
	}
	for _, p := range r.found {
		if p.count != 3 {
			t.Fatalf("%s: %d times", p.topic, p.count)
		}
	}
	// The loud one gives way to others, and not back.
	for i := range 2 {
		spot("shop", i, now.Add(20*time.Second))
		spot("sensors", 149, now.Add(20*time.Second))
	}
	if n := len(r.goneProblems); n != 2 || r.found[problemKey(kindNobody, "default", "shop", "1")] == nil {
		t.Errorf("%d went", n)
	}
	spot("sensors", 149, now.Add(3*time.Minute)) // the others are old
	if r.found[problemKey(kindNobody, "default", "sensors", "149")] == nil || len(r.found) != maxProblems {
		t.Error("no room among old ones")
	}
}

// The pages hear of a number once, and of the broker also while it is unknown.
func TestProblems_StatusOnce(t *testing.T) {
	b, n := newBroker(t), &notices{}
	m := New(Config{Addr: "127.0.0.1:0", Upstream: b.ln.Addr().String()})
	m.SetBroadcaster(n)
	s := runStand(t, openDB(t), b, m)
	run(t, s.db, `INSERT INTO mqtt_problems (key, project, kind, client, topic, sure, count, first_at, last_at, link_id, facts) VALUES ('a', 'default', 'nobody', 'a', 'a', 1, 1, 1, 1, 1, '{}')`)
	told := func() (all []string) {
		for _, x := range n.of(StatusEvent) {
			all = append(all, fmt.Sprint(at(x.data, "problems")))
		}
		return all
	}
	wait := func(want ...string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !slices.Equal(told(), want); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("told %q, want %q", told(), want)
			}
		}
	}
	m.live.recount()
	wait("1")
	m.live.recount()
	time.Sleep(2 * tickEvery)
	wait("1")
	run(t, s.db, `ALTER TABLE mqtt_muted RENAME TO away`)
	m.live.status()
	wait("1", "<nil>")
	run(t, s.db, `DELETE FROM mqtt_problems`, `ALTER TABLE away RENAME TO mqtt_muted`)
	wait("1", "<nil>", "0") // it asks again by itself
}

// Apps that give no name share one here, and are clients of their own.
func TestListeners_WithoutAName(t *testing.T) {
	s := newStand(t).missing()
	one := s.app(4, "", options{})
	one.subscribe("one", "both")
	two := s.app(4, "", options{})
	two.subscribe("two", "both")
	shop := s.app(4, "shop", options{})
	say := func() {
		t.Helper()
		for _, topic := range []string{"one", "two", "both"} {
			shop.publish(topic, "1", 1)
		}
	}
	listening := func(want string) {
		t.Helper()
		s.rows(`SELECT 1`)
		got := []string{}
		for _, topic := range []string{"one", "two", "both"} {
			for _, l := range at(s.api("GET", "topics/"+s.topicID(topic), 200), "listeners").([]any) {
				got = append(got, fmt.Sprint(at(l, "filter"), " ", at(l, "online")))
			}
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("listeners %q, want %q", got, want)
		}
	}
	say()
	s.until([]string{}, theProblems)
	listening("one true, two true, both true")
	two.send(wire(0xa2, []byte{0, 3}, str("both"))) // one still has it
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_packets WHERE type = 'UNSUBSCRIBE'`)
	say()
	s.until([]string{}, theProblems)
	listening("one true, two true, both true")
	two.bye()
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_links WHERE ended_at IS NOT NULL`)
	listening("one true, both true")
	say()
	s.until([]string{"nobody shop two 1 1"}, theProblems)
}

// Two apps without a name do not throw each other out.
func TestProblems_NoTwinsWithoutAName(t *testing.T) {
	r := newRecorder("default", 10)
	open := func(port string) *link {
		l := &link{addr: "1.1.1.1:" + port, source: sourceApp, at: time.Now()}
		r.take(frame{link: l, at: l.at, packet: &mqttwire.Packet{Type: mqttwire.Connect, Connect: &mqttwire.ConnectInfo{Version: 4, Clean: true}}})
		l.taken = true
		return l
	}
	first := open("1")
	open("2")
	r.end(first, frame{link: first, at: time.Now(), end: &ending{side: mqttwire.Down}})
	if len(r.found) != 0 {
		t.Errorf("found %v", r.found)
	}
}

// Scripts without a name that leave without a goodbye are no loop: each may be
// another one.
func TestProblems_NoLoopWithoutAName(t *testing.T) {
	s := newStand(t)
	for range loopLinks + 1 {
		s.app(4, "", options{}).c.Close()
	}
	s.until([]string{fmt.Sprint(loopLinks + 1)}, `SELECT breaks FROM mqtt_clients`)
	s.until([]string{}, theProblems)
}

// In 5.0 the broker and the goodbye may say anew how long a session lasts.
func TestProblems_SessionExpiryChanged(t *testing.T) {
	hour, none := []byte{0x11, 0, 0, 14, 16}, []byte{0x11, 0, 0, 0, 0}
	for name, c := range map[string]struct {
		hello, connack, bye []byte
		kept                bool
	}{
		"as asked":              {hour, nil, nil, true},
		"broker refuses":        {hour, none, nil, false},
		"broker gives":          {nil, hour, nil, true},
		"goodbye ends it":       {hour, nil, none, false},
		"goodbye leaves it":     {hour, nil, hour, true},
		"goodbye cannot ask it": {nil, nil, hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t).missing()
			if c.connack != nil {
				s.broker.mu.Lock()
				s.broker.hello = append([]byte{0, 0, byte(len(c.connack))}, c.connack...)
				s.broker.mu.Unlock()
			}
			worker := s.hello(5, 60, 2, "worker", c.hello)
			worker.subscribe("jobs")
			if c.bye != nil {
				worker.send(wire(0xe0, []byte{0, byte(len(c.bye))}, c.bye))
				worker.c.Close()
			} else {
				worker.bye()
			}
			s.until([]string{fmt.Sprint("0 ", map[bool]int{true: 1}[c.kept])}, `SELECT c.online, l.kept FROM mqtt_clients c JOIN mqtt_links l ON l.client_id = c.id`)
			s.app(5, "shop", options{}).publish("jobs", "1", 1)
			want := []string{"nobody shop jobs 1 1"}
			if c.kept {
				want = []string{}
			}
			s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_messages`)
			s.until(want, theProblems)
		})
	}
}

// A cursor of a database in memory that is gone is refused, also when there are
// as many messages again.
func TestMCP_WaitAfterARestart(t *testing.T) {
	s := newStand(t)
	s.app(4, "shop", options{}).publish("t", "1", 1)
	cursor := at(s.ask("mqtt_messages", nil), "cursor")
	s.stop()
	same := startStand(t, s.db, s.broker, s.broker.ln.Addr().String())
	is(t, same.ask("mqtt_wait", map[string]any{"since": cursor, "timeout_sec": 1}), `true`, "timed_out")
	anew := newStand(t)
	shop := anew.app(4, "shop", options{})
	for range 3 {
		if _, failed := anew.tool("mqtt_wait", map[string]any{"since": cursor, "timeout_sec": 1}); !strings.Contains(failed, "restart") {
			t.Errorf("it says %q", failed)
		}
		shop.publish("t", "1", 1)
		anew.rows(`SELECT 1`)
	}
}

// Pages of subscriptions lose nothing, and come from the index: a sorter would
// read the whole slice first, while who writes waits.
func TestSubscriptions_Pages(t *testing.T) {
	s := newStand(t)
	run(t, s.db,
		`INSERT INTO mqtt_clients (id, project, name, transport, source, online, since, first_at, last_at) VALUES (1, 'default', 'a', 'tcp', 'app', 1, 1, 1, 1)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 9)
			INSERT INTO mqtt_links (id, client_id, addr, transport, connected_at, last_packet_at, session) SELECT i, 1, '', 'tcp', 1, 1, 1 FROM n`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000)
			INSERT INTO mqtt_subs (link_id, filter, qos, at) SELECT l.id, l.id || '/' || n.i, 1, 1 FROM mqtt_links l, n WHERE l.id != 5`)
	list, all, err := s.m.subscribers(t.Context(), 1)
	if err != nil || !all || len(list) != 8000 {
		t.Fatalf("%d, all %v, %v", len(list), all, err)
	}
	if first, last := list[0].filter, list[len(list)-1].filter; !strings.HasPrefix(first, "9/") || !strings.HasPrefix(last, "1/") {
		t.Errorf("from %s to %s, want the newest link first", first, last)
	}
	plan := s.rows(`EXPLAIN QUERY PLAN SELECT link_id, filter, qos, granted, at FROM mqtt_subs WHERE link_id IN (1, 2, 3) AND (link_id > 0 OR filter > '') ORDER BY link_id, filter LIMIT 2000`)
	if raw, _ := json.Marshal(plan); strings.Contains(string(raw), "TEMP B-TREE") || !strings.Contains(string(raw), "SEARCH") {
		t.Errorf("the plan is %s", raw)
	}
}

// An event without the number is followed by one with it, also when the number
// is still the same: the pages do not know it any more.
func TestProblems_NumberFollows(t *testing.T) {
	b, n := newBroker(t), &notices{}
	m := New(Config{Addr: "127.0.0.1:0", Upstream: b.ln.Addr().String()})
	m.SetBroadcaster(n)
	s := runStand(t, openDB(t), b, m)
	last := func() string {
		all := n.of(StatusEvent)
		if len(all) == 0 {
			return "nothing"
		}
		return fmt.Sprint(at(all[len(all)-1].data, "problems"))
	}
	wait := func(want string) {
		t.Helper()
		for end := time.Now().Add(6 * tickEvery); last() != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("the last event says %q, want %q", last(), want)
			}
		}
	}
	m.live.recount()
	wait("0")
	run(t, s.db, `ALTER TABLE mqtt_muted RENAME TO away`)
	m.live.status()
	wait("<nil>")
	run(t, s.db, `ALTER TABLE away RENAME TO mqtt_muted`)
	wait("0")
}

// Of two apps without a name one was refused (the broker goes by their logins)
// and one listens: the refusal does not hide the one that listens.
func TestListeners_WithoutANameRefused(t *testing.T) {
	for _, refused := range []string{"MIN", "MAX"} {
		t.Run(refused, func(t *testing.T) {
			s := newStand(t).missing()
			s.app(4, "", options{}).subscribe("both")
			s.app(4, "", options{}).subscribe("both")
			s.app(4, "shop", options{}).publish("both", "1", 1)
			s.until([]string{"2"}, `SELECT COUNT(*) FROM mqtt_subs WHERE granted = 1`)
			s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_messages`)
			run(t, s.db, `UPDATE mqtt_subs SET granted = 128 WHERE link_id = (SELECT `+refused+`(link_id) FROM mqtt_subs)`)
			listens := false
			for _, l := range at(s.api("GET", "topics/"+s.topicID("both"), 200), "listeners").([]any) {
				listens = listens || at(l, "code") == nil
			}
			if !listens {
				t.Error("listeners: nobody listens")
			}
			if got := fmt.Sprint(at(s.ask("mqtt_topics", map[string]any{"topic": "both"}), "topics", 0, "subscribers")); got == "0" {
				t.Error("mqtt_topics: no subscribers")
			}
		})
	}
}
