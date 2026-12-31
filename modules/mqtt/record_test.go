package mqtt

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// Who said what: by the sender's link, its will, or somebody we do not see.
func TestSenders(t *testing.T) {
	const messages = `SELECT t.name, m.body, m.by, COALESCE(c.name, '-'), m.heard FROM mqtt_messages m
		JOIN mqtt_topics t ON t.id = m.topic_id LEFT JOIN mqtt_clients c ON c.id = m.client_id ORDER BY m.id`
	s := newStand(t)
	a, b := s.app(5, "a", options{}), s.app(4, "b", options{})
	a.subscribe("#")
	b.subscribe("#")
	both := func() {
		t.Helper()
		a.want(mqttwire.Publish)
		b.want(mqttwire.Publish)
	}
	lamp := s.app(4, "lamp", options{willTopic: "lamp/state", will: "gone"})
	lamp.c.Close() // no goodbye
	both()
	s.until([]string{"lamp/state gone will lamp 2"}, messages)
	s.until([]string{"network 1"}, `SELECT ended_by, will_sent_at IS NOT NULL FROM mqtt_links WHERE will_topic IS NOT NULL`)

	polite := s.app(4, "polite", options{willTopic: "polite/state", will: "gone"})
	polite.bye()
	// Until its goodbye is recorded, its will could still be the one that is sent.
	s.until([]string{"app"}, `SELECT l.ended_by FROM mqtt_links l JOIN mqtt_clients c ON c.id = l.client_id WHERE c.name = 'polite'`)
	// Published past us, the same twice: two messages, each heard by both.
	for range 2 {
		s.broker.mu.Lock()
		for c, filters := range s.broker.subs {
			if !filters["#"] { // the polite one may still be there
				continue
			}
			_, _ = c.Write(publishBytes(int(s.broker.version[c]), "polite/state", "gone", 0, 0, 0))
		}
		s.broker.mu.Unlock()
		both()
	}
	s.until([]string{"lamp/state gone will lamp 2", "polite/state gone unknown - 2", "polite/state gone unknown - 2"}, messages)
}

func TestSameContentOfTwo(t *testing.T) {
	s := newStand(t)
	all := s.app(5, "all", options{})
	all.subscribe("t")
	for _, name := range []string{"one", "two"} {
		s.app(5, name, options{}).publish("t", "21", 1)
		all.want(mqttwire.Publish)
	}
	s.until([]string{"one 1", "two 0"}, `SELECT c.name, p.sure FROM mqtt_packets p JOIN mqtt_messages m ON m.id = p.message_id
		JOIN mqtt_clients c ON c.id = m.client_id WHERE p.dir = 'down' ORDER BY p.id`)
}

// A retained message is the same one for everybody who comes later, also after
// a restart of Buggregator.
func TestRetained(t *testing.T) {
	db, b := openDB(t), newBroker(t)
	s := startStand(t, db, b, b.ln.Addr().String())
	a := s.app(5, "a", options{})
	a.send(publishBytes(5, "conf", "v1", 1, 7, 1))
	a.want(mqttwire.Puback)
	listen := func(name string) {
		t.Helper()
		l := s.app(5, name, options{})
		l.subscribe("conf")
		l.want(mqttwire.Publish)
		l.bye()
	}
	listen("b")
	s.until([]string{"1 1 1"}, `SELECT m.id, m.heard, t.retained FROM mqtt_messages m JOIN mqtt_topics t ON t.id = m.topic_id`)
	s.stop()
	s = startStand(t, db, b, b.ln.Addr().String())
	listen("c")
	s.until([]string{"1 2 1"}, `SELECT m.id, m.heard, t.retained FROM mqtt_messages m JOIN mqtt_topics t ON t.id = m.topic_id`)
	s.until([]string{"a 1", "b 1", "c 1"}, `SELECT name, links FROM mqtt_clients ORDER BY name`)
	// Numbers go on, nothing is written over.
	listen("b")
	s.until([]string{"b 2 1"}, `SELECT c.name, c.links, c.packets = (SELECT COUNT(*) FROM mqtt_packets WHERE client_id = c.id) FROM mqtt_clients c WHERE name = 'b'`)
	s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_links WHERE ended_at IS NULL AND id < 4`)
}

func TestNames(t *testing.T) {
	s := newStand(t)
	s.app(5, "", options{}).publish("x", "1", 1)
	s.app(4, "", options{}).publish("x", "2", 1)
	s.until([]string{"given-7 4", "(no name) 127.0.0.1 3"}, `SELECT name, packets + (version = '5.0') FROM mqtt_clients ORDER BY id`)
}

func TestRefusedSignIn(t *testing.T) {
	s := newStand(t)
	s.broker.refuse = 0x87
	s.app(5, "shop", options{user: "shop", password: "wrong-one"})
	s.until([]string{"broker 135 shop"}, `SELECT ended_by, end_code, login FROM mqtt_links`)
	s.until([]string{"0 1 1 1"}, `SELECT online, broke, refused, breaks FROM mqtt_clients`)
	info := s.rows(`SELECT info FROM mqtt_packets WHERE type = 'closed'`)
	if n := note(t, info[0]); n["by"] != "broker" || n["silent_ms"] == nil {
		t.Errorf("%v", n)
	}
}

// Passwords and secrets of any kind stand in no column.
func TestNothingSecretIsStored(t *testing.T) {
	s := newStand(t)
	secret := "correct-horse"
	pair := slices.Concat([]byte{0x26}, str("api_key"), str(secret))
	auth := slices.Concat([]byte{0x15}, str("SCRAM"), []byte{0x16}, str(secret))
	a := s.app(5, "shop", options{user: "shop", password: secret, props: slices.Concat(pair, auth)})
	a.send(wire(0x32, str("t"), []byte{0, 1}, []byte{byte(len(pair))}, pair, []byte("content")))
	a.want(mqttwire.Puback)
	// Counted in characters: the end of the password comes as the next packet.
	russian := "пароль-магазина"
	body := slices.Concat(str("MQTT"), []byte{4, 0xc2, 0, 60}, str("c"), str("shop"), []byte{0, 15}, []byte(russian))
	b := s.app(4, "other", options{})
	b.c.Close()
	c := s.app(4, "x", options{})
	c.send(append([]byte{0x10, byte(len(body) - (len(russian) - 15))}, body...))
	c.c.Close()
	s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_links WHERE ended_at IS NULL AND id > 1`)

	all := s.everything()
	for _, word := range []string{secret, "horse", "магаз", "азина", "ина"} {
		if strings.Contains(all, word) {
			t.Errorf("%q is stored", word)
		}
	}
	for _, word := range []string{"SCRAM", "api_key", "***", "user property", "authentication data", "password"} {
		if !strings.Contains(all, word) {
			t.Errorf("%q is not there", word)
		}
	}
}

func TestCaps(t *testing.T) {
	s := newStand(t)
	s.m.rec.caps = caps{messages: 5, packets: 7, links: 3, clients: 4, topics: 3}
	quiet := s.app(4, "quiet", options{})
	quiet.publish("first", "1", 1)
	loud := s.app(4, "loud", options{})
	for i := range 20 {
		loud.publish("t", fmt.Sprint(i), 1)
	}
	s.until([]string{"first 1 1", "t 5 20"}, `SELECT t.name, COUNT(*), MAX(m.n) FROM mqtt_messages m JOIN mqtt_topics t ON t.id = m.topic_id GROUP BY t.id`)
	s.until([]string{"quiet 3", "loud 7"}, `SELECT c.name, COUNT(*) FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id GROUP BY c.id`)

	for range 6 {
		a := s.app(4, "again", options{})
		a.subscribe("x")
		a.bye()
	}
	s.until([]string{"3 6 3"}, `SELECT COUNT(*), MAX(c.links), (SELECT COUNT(*) FROM mqtt_subs) FROM mqtt_links l JOIN mqtt_clients c ON c.id = l.client_id WHERE c.name = 'again'`)

	for i := range 6 {
		loud.publish(fmt.Sprintf("many/%d", i), "1", 1)
		s.m.queue.Flush()
	}
	s.until([]string{"many/3", "many/4", "many/5"}, `SELECT name FROM mqtt_topics ORDER BY name`)
	s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_messages WHERE topic_id NOT IN (SELECT id FROM mqtt_topics)`)

	for i := range 5 {
		s.app(4, fmt.Sprintf("short-%d", i), options{}).bye()
		s.until([]string{"0"}, `SELECT COUNT(*) FROM mqtt_links WHERE ended_at IS NULL AND id > 2`)
	}
	// Those that are connected stay, however long they are silent.
	s.until([]string{"loud", "quiet", "short-3", "short-4"}, `SELECT name FROM mqtt_clients ORDER BY name`)
	s.until([]string{"0 0"}, `SELECT (SELECT COUNT(*) FROM mqtt_packets WHERE client_id NOT IN (SELECT id FROM mqtt_clients)),
		(SELECT COUNT(*) FROM mqtt_links WHERE client_id NOT IN (SELECT id FROM mqtt_clients))`)
}

// A topic that is dropped in a batch that fails, and comes back under its name:
// the record goes on.
func TestDroppedTopicComesBack(t *testing.T) {
	s := newStand(t)
	s.m.rec.caps.topics = 1
	a := s.app(4, "a", options{})
	a.publish("one", "1", 1)
	s.until([]string{"one"}, `SELECT name FROM mqtt_topics`)
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER broken BEFORE DELETE ON mqtt_topics BEGIN SELECT RAISE(ABORT, 'no'); END`)
	a.publish("two", "1", 1)
	s.until([]string{"one"}, `SELECT name FROM mqtt_topics`)
	if s.m.queue.Dropped() == 0 {
		t.Fatal("the batch did not fail")
	}
	exec(`DROP TRIGGER broken`)
	a.publish("one", "2", 1)
	if got := s.rows(`SELECT t.name, m.body FROM mqtt_topics t JOIN mqtt_messages m ON m.topic_id = t.id`); !slices.Equal(got, []string{"one 2"}) {
		t.Errorf("%q", got)
	}
}

func TestLongContentIsCut(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "a", options{})
	a.subscribe("big")
	a.publish("big", strings.Repeat("ж", 400<<10), 1)
	s.until([]string{fmt.Sprint("text ", 800<<10, " ", maxStored, " 500 1")}, `SELECT kind, size, LENGTH(body), LENGTH(start), heard FROM mqtt_messages`)
}

// Old ties, wills and the like must not pile up.
func TestForget(t *testing.T) {
	r := newRecorder("default", 10)
	at := time.Now()
	up := &link{addr: "10.0.0.1:5", at: at}
	r.take(frame{link: up, at: at, packet: &mqttwire.Packet{Type: mqttwire.Connect, Connect: &mqttwire.ConnectInfo{Version: 4, ClientID: "a",
		Will: &mqttwire.Will{Topic: "w", Content: []byte("x")}}}})
	r.take(frame{link: up, at: at, packet: &mqttwire.Packet{Type: mqttwire.Publish, Topic: "t", Content: []byte("1"), ContentSize: 1}})
	r.take(frame{link: up, at: at, end: &ending{}})
	r.forget(at.Add(tieTime))
	if len(r.ties) != 1 || len(r.wills) != 1 {
		t.Errorf("too early: %d ties, %d wills", len(r.ties), len(r.wills))
	}
	r.forget(at.Add(tieTime + time.Second))
	if len(r.ties) != 0 || len(r.tieLine) != 0 || len(r.wills) != 0 || len(r.broken) != 0 {
		t.Errorf("%d %d ties, %d %d wills are left", len(r.ties), len(r.tieLine), len(r.wills), len(r.broken))
	}
}

func TestDescribe(t *testing.T) {
	for in, want := range map[string]string{
		"": "empty", `{"a":1}`: "json", ` [1] `: "json", `"on"`: "json", `{"a":`: "text", "21.5": "number", "-3e2": "number", "0x10": "text",
		"on": "word", "offline": "word", "не-в-сети": "word", "two words": "text", "1_000": "text", "NaN": "word",
		"\x00\x01": "bytes", "\xff\xfe": "bytes", " ": "text",
	} {
		if kind, _ := describe([]byte(in), int64(len(in))); kind != want {
			t.Errorf("%q is %s, want %s", in, kind, want)
		}
	}
	// Cut in the middle of a character, a text is still one.
	if kind, start := describe([]byte("при")[:5], 100); kind != "text" && kind != "word" || start != "пр" {
		t.Errorf("%s %q", kind, start)
	}
}
