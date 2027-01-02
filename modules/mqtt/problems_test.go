package mqtt

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

const theProblems = `SELECT kind, client, topic, count, sure FROM mqtt_problems ORDER BY kind, client, topic, facts`

// missing ends the time after a start in which nobody is missed.
func (s *stand) missing() *stand {
	s.m.rec.settled = time.Time{}
	return s
}

func (s *stand) facts(kind string) any {
	s.t.Helper()
	return at(s.api("GET", "problems?kind="+kind, 200), "data", 0)
}

// Apps that work as they should make no problem.
func TestProblems_NormalWork(t *testing.T) {
	for _, v := range []int{4, 5} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			s := newStand(t).missing()
			worker := s.app(v, "worker", options{willTopic: "gone", will: "x"})
			worker.subscribe("orders/#", "stock/+/low")
			for range loopLinks + 2 { // a script that runs again and again
				shop := s.app(v, "shop", options{willTopic: "gone", will: "x"})
				shop.publish("orders/new", "1", 1)
				shop.publish("stock/a/low", "1", 2)
				shop.publish("orders/new", "0", 0)
				shop.send(publishBytes(v, "state", "kept", 1, 9, 1)) // retained, for who comes later
				shop.want(mqttwire.Puback)
				shop.bye()
			}
			worker.send(wire(0xa2, []byte{0, 3}, none(v), str("orders/#")))
			worker.bye()
			s.until([]string{"0 0"}, `SELECT SUM(online), SUM(broke) FROM mqtt_clients`)
			s.until([]string{}, theProblems)
			is(t, s.api("GET", "problems", 200), `[]`, "data")
			is(t, s.api("GET", "status", 200), `0`, "problems")
		})
	}
}

func TestProblems_Refused(t *testing.T) {
	s := newStand(t).missing()
	shop := s.app(5, "shop", options{})
	shop.publish("admin/prices", "1", 1)
	shop.publish("admin/prices", "2", 1)
	shop.subscribe("admin/log", "fine")
	shop.publish("fine", "1", 1)
	s.broker.mu.Lock()
	s.broker.refuse = 0x87
	s.broker.mu.Unlock()
	s.app(5, "stranger", options{}).c.Close()
	s.until([]string{"refused shop admin/prices 2 1", "refused shop  1 1", "refused stranger  1 1"}, `SELECT kind, client, topic, count, sure FROM mqtt_problems WHERE kind = 'refused' ORDER BY client, topic DESC`)
	list := s.api("GET", "problems?kind=refused", 200)
	for _, p := range at(list, "data").([]any) {
		is(t, p, `"err"`, "level")
		if at(p, "link_id") == nil || at(p, "packet_id") == nil {
			t.Errorf("no proof in %v", p)
		}
		switch at(p, "facts", "type") {
		case "PUBLISH":
			is(t, p, `{"id":`+s.topicID("admin/prices")+`,"name":"admin/prices"}`, "topic")
			is(t, p, `{"id":`+s.id("shop")+`,"name":"shop"}`, "client")
			is(t, p, `{"type":"PUBLISH","code":135,"by":"broker","reason":null,"filter":null,"version":"5.0"}`, "facts")
			is(t, p, s.rows(`SELECT MAX(id) FROM mqtt_messages WHERE topic_id = ` + s.topicID("admin/prices"))[0], "message_id")
		case "SUBSCRIBE":
			is(t, p, `{"type":"SUBSCRIBE","code":128,"by":"broker","reason":null,"filter":"admin/log","version":"5.0"}`, "facts")
			is(t, p, `null`, "topic")
		case "CONNECT":
			is(t, p, `135`, "facts", "code")
		default:
			t.Errorf("unknown: %v", p)
		}
	}
}

func TestProblems_BrokerNotReached(t *testing.T) {
	s := newStand(t)
	s.broker.ln.Close()
	s.app(4, "shop", options{}).c.Close()
	s.until([]string{"refused shop  1 1"}, theProblems)
	is(t, s.facts("refused"), `"buggregator"`, "facts", "by")
}

// Five connections that broke within a minute are a loop.
func TestProblems_Loop(t *testing.T) {
	s := newStand(t)
	for i := range loopLinks {
		s.until([]string{}, theProblems)
		s.app(4, "stock", options{}).c.Close()
		s.until([]string{fmt.Sprint(i + 1)}, `SELECT breaks FROM mqtt_clients WHERE online = 0`)
	}
	s.until([]string{"loop stock  1 1"}, theProblems)
	is(t, s.facts("loop"), `"127.0.0.1"`, "facts", "address")
	is(t, s.facts("loop"), `"network"`, "facts", "by")
}

// The broker of Buggregator lets one client in under a name, as real ones do.
func TestProblems_Twins(t *testing.T) {
	s := ownStand(t)
	for v, want := range map[int]string{4: "0", 5: "1"} {
		name := fmt.Sprint("twin", v)
		first := s.app(v, name, options{})
		second := s.app(v, name, options{})
		_ = first.c.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			if _, err := first.r.Next(); err != nil {
				break
			}
		}
		s.until([]string{"twins 1 " + want}, `SELECT kind, count, sure FROM mqtt_problems WHERE client = ?`, name)
		second.bye()
		s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = ?`, name)
	}
	is(t, s.facts("twins"), `["127.0.0.1","127.0.0.1"]`, "facts", "addresses")
}

// An app whose connection died comes back before the broker has noticed.
func TestProblems_NoTwinsAfterSilence(t *testing.T) {
	r := newRecorder("default", 10)
	l := &link{addr: "1.1.1.1:1", source: sourceApp, at: time.Now().Add(-time.Hour)}
	r.open(l, "phone", &mqttwire.Packet{Type: mqttwire.Connect, Connect: &mqttwire.ConnectInfo{Version: 5, KeepAlive: 60}})
	l.taken, l.said = true, time.Now().Add(-61*time.Second)
	l.rival = &link{addr: "2.2.2.2:1", at: time.Now()}
	l.ended, l.endedBy, l.refusal = time.Now(), "broker", new(uint8(0x8E))
	r.closed(r.packet(l, l.ended, mqttwire.Down, "closed"))
	if len(r.found) != 0 {
		t.Errorf("found %v", r.found)
	}
	l.said = time.Now()
	r.closed(r.packet(l, l.ended, mqttwire.Down, "closed"))
	if len(r.found) != 1 {
		t.Errorf("no twins: %v", r.found)
	}
}

// hello signs in with a keep alive, flags and properties of its own.
func (s *stand) hello(v, keepAlive, flags byte, name string, props []byte) *app {
	s.t.Helper()
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { c.Close() })
	p := none(int(v))
	if props != nil {
		p = append(length(len(props)), props...)
	}
	raw := wire(0x10, str("MQTT"), []byte{v, flags, 0, keepAlive}, p, str(name))
	link := &mqttwire.Link{}
	_, _ = link.Reader(mqttwire.Up, bytes.NewReader(raw)).Next() // tells the link its version
	a := &app{t: s.t, c: c, v: int(v), r: link.Reader(mqttwire.Down, c)}
	a.send(raw)
	a.want(mqttwire.Connack)
	return a
}

// The same on the wire: what the broker sends to the app, its DISCONNECT too,
// does not make it alive.
func TestProblems_NoTwinsAfterSilenceLive(t *testing.T) {
	for _, v := range []byte{4, 5} {
		for _, busy := range []bool{false, true} {
			t.Run(fmt.Sprint(v, " busy ", busy), func(t *testing.T) {
				s := ownStand(t)
				s.hello(v, 2, 2, "phone", nil).subscribe("news")
				shop := s.app(int(v), "shop", options{})
				for range 24 { // the broker ends it after 3 s
					if busy {
						shop.publish("news", "1", 0)
					}
					time.Sleep(100 * time.Millisecond)
				}
				s.hello(v, 2, 2, "phone", nil)
				s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_links WHERE ended_by = 'broker'`)
				s.until([]string{}, `SELECT kind, sure, facts FROM mqtt_problems WHERE kind = 'twins'`)
			})
		}
	}
}

// How long an app was silent before its end is not about the broker.
func TestProblems_WillSilence(t *testing.T) {
	r := newRecorder("default", 10)
	began := time.Now().Add(-time.Minute)
	l := &link{addr: "1.1.1.1:1", source: sourceApp, at: began}
	r.open(l, "door", &mqttwire.Packet{Type: mqttwire.Connect, Connect: &mqttwire.ConnectInfo{Version: 5, KeepAlive: 20, Will: &mqttwire.Will{Topic: "gone", Content: []byte("x")}}})
	l.taken = true
	r.row(l, frame{link: l, at: began.Add(10 * time.Second), packet: &mqttwire.Packet{Dir: mqttwire.Up, Type: mqttwire.Pingreq}})
	r.row(l, frame{link: l, at: began.Add(40 * time.Second), packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Disconnect, Codes: []byte{0x8D}}})
	r.end(l, frame{link: l, at: began.Add(40 * time.Second), end: &ending{side: mqttwire.Down}})
	if p := l.vanished; p == nil || p.facts["silent_ms"] != int64(30_000) {
		t.Errorf("found %+v", p)
	}
}

func TestProblems_Will(t *testing.T) {
	s := newStand(t)
	s.app(4, "door", options{willTopic: "door/state", will: "offline"}).c.Close()
	s.until([]string{"will door door/state 1 1"}, theProblems)
	is(t, s.facts("will"), `false`, "facts", "seen")
	is(t, s.facts("will"), `"offline"`, "facts", "text")
	is(t, s.facts("will"), `"warn"`, "level")
	house := s.app(4, "house", options{})
	house.subscribe("door/state")
	s.app(4, "door", options{willTopic: "door/state", will: "offline"}).c.Close()
	house.want(mqttwire.Publish)
	s.until([]string{"will 2 1"}, `SELECT kind, count, json_extract(facts, '$.seen') FROM mqtt_problems`)
}

func TestProblems_Nobody(t *testing.T) {
	s := newStand(t)
	shop := s.app(4, "shop", options{})
	shop.publish("early", "1", 1) // the others are on their way
	s.rows(`SELECT 1`)
	s.missing()
	worker := s.app(4, "worker", options{})
	worker.subscribe("orders/created")
	shop.publish("orders/Created", "1", 1)
	shop.publish("orders/Created", "2", 0)
	shop.publish("orders/created", "3", 1)
	s.until([]string{"nobody shop orders/Created 2 1"}, theProblems)
	is(t, s.facts("nobody"), `"proxy"`, "facts", "way")
	worker.bye()
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'worker'`)
	shop.publish("orders/created", "4", 1)
	s.until([]string{"nobody shop orders/Created 2 1", "nobody shop orders/created 1 1"}, theProblems)
}

// A client that is away gets the messages later, when the broker keeps its
// session: with QoS 1 they are not lost.
func TestProblems_NobodyWithSessions(t *testing.T) {
	s := newStand(t).missing()
	goesOn := func(v byte) {
		s.broker.mu.Lock()
		defer s.broker.mu.Unlock()
		s.broker.session = v
	}
	goesOn(1)
	worker := s.app(4, "worker", options{session: true})
	worker.send(wire(0xa2, []byte{0, 3}, str("#"))) // of before Buggregator was there
	worker.subscribe("jobs/+")
	worker.bye()
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'worker'`)
	goesOn(0)
	shop := s.app(4, "shop", options{})
	shop.publish("jobs/mail", "1", 1)
	s.until([]string{}, theProblems)
	shop.publish("jobs/mail", "2", 0)
	s.until([]string{"nobody shop jobs/mail 1 1"}, theProblems)
	s.api("DELETE", "messages", 200) // the broker knows nothing of it
	shop.publish("jobs/mail", "3", 1)
	s.until([]string{}, theProblems)

	// The sessions of the broker outlive a start of Buggregator.
	goesOn(1)
	s.app(4, "other", options{session: true}).subscribe("jobs/+")
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_subs JOIN mqtt_links l ON l.id = link_id WHERE granted = 1 AND session = 1 AND client_id = (SELECT id FROM mqtt_clients WHERE name = 'other')`)
	s.stop()
	goesOn(0)
	again := startStand(t, s.db, s.broker, s.broker.ln.Addr().String()).missing()
	again.app(4, "shop", options{}).publish("jobs/mail", "4", 1)
	again.until([]string{"2"}, `SELECT COUNT(*) FROM mqtt_messages`)
	again.until([]string{}, `SELECT kind FROM mqtt_problems WHERE kind = 'nobody'`)
}

// In 5.0 the expiry says whether the broker keeps a session, not the clean
// start: the same before a restart and after it.
func TestProblems_NobodyAfterARestart(t *testing.T) {
	s := newStand(t).missing()
	for name, app := range map[string]*app{
		"kept": s.hello(5, 60, 2, "kept", []byte{0x11, 0, 0, 14, 16}), // clean start, for an hour
		"lost": s.hello(5, 60, 0, "lost", nil),                        // goes on, but ends with the connection
	} {
		app.subscribe(name)
		app.bye()
	}
	s.until([]string{"0"}, `SELECT SUM(online) FROM mqtt_clients`)
	for i := 1; i <= 2; i++ {
		shop := s.app(5, "shop", options{})
		shop.publish("kept", fmt.Sprint(i), 1)
		shop.publish("lost", fmt.Sprint(i), 1)
		s.until([]string{fmt.Sprintf("nobody shop lost %d 1", i)}, theProblems)
		if i == 1 {
			s.stop()
			s = startStand(t, s.db, s.broker, s.broker.ln.Addr().String()).missing()
		}
	}
}

// The broker delivers what was not asked for here: it was heard after all.
func TestProblems_HeardAfterAll(t *testing.T) {
	s := newStand(t).missing()
	worker := s.app(4, "worker", options{})
	worker.subscribe("a")
	s.broker.mu.Lock()
	for _, filters := range s.broker.subs {
		if filters["a"] {
			filters["given"] = true
		}
	}
	s.broker.mu.Unlock()
	shop := s.app(4, "shop", options{})
	for range 2 {
		shop.publish("given", "1", 1)
		worker.want(mqttwire.Publish)
	}
	s.until([]string{"2"}, `SELECT SUM(heard) FROM mqtt_messages`)
	s.until([]string{}, theProblems)
}

// The writer looks by itself: nothing else comes.
func TestProblems_NoAnswer(t *testing.T) {
	s := newStand(t)
	shop := s.app(4, "shop", options{})
	shop.send(publishBytes(4, "silent/x", "1", 1, 7, 0))
	s.until([]string{"no_answer shop silent/x 1 1"}, theProblems)
	is(t, s.facts("no_answer"), `{"by":"broker","qos":1,"answered_ms":null,"version":"3.1.1"}`, "facts")
	is(t, s.facts("no_answer"), `"warn"`, "level")
	// Then the answer comes.
	s.m.record(frame{link: linkOf(s.m), at: time.Now(), packet: &mqttwire.Packet{Dir: mqttwire.Down, Type: mqttwire.Puback, ID: 7, Codes: []byte{0}}})
	s.until([]string{"1"}, `SELECT json_extract(facts, '$.answered_ms') >= 5000 FROM mqtt_problems`)
}

func linkOf(m *Module) *link {
	for l := range m.rec.online {
		return l
	}
	return nil
}

// Hidden is hidden for good: one problem, or a kind with all that come.
func TestProblems_Mute(t *testing.T) {
	s := newStand(t).missing()
	shop := s.app(5, "shop", options{})
	shop.publish("admin/a", "1", 1)
	shop.publish("admin/b", "1", 1)
	s.until([]string{"4"}, `SELECT COUNT(*) FROM mqtt_problems`)
	mute := func(key string, muted bool, code int) {
		t.Helper()
		s.call("POST", "problems/mute", fmt.Sprintf(`{"key":%q,"muted":%v}`, key, muted), code)
	}
	muted := func(want string) {
		t.Helper()
		got := []string{}
		for _, p := range at(s.api("GET", "problems", 200), "data").([]any) {
			if at(p, "muted") == true {
				got = append(got, at(p, "kind").(string)+" "+at(p, "topic", "name").(string))
			}
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("hidden are %q, want %q", got, want)
		}
	}
	key := s.rows(`SELECT key FROM mqtt_problems WHERE kind = 'refused' AND topic = 'admin/a'`)[0]
	mute(key, true, 200)
	mute("nobody", true, 200)
	muted("refused admin/a, nobody admin/b, nobody admin/a")
	is(t, s.api("GET", "problems", 200), `["nobody"]`, "meta", "muted_kinds")
	is(t, s.api("GET", "status", 200), `1`, "problems")

	s.stop()
	s = startStand(t, s.db, s.broker, s.broker.ln.Addr().String()).missing()
	s.app(5, "shop", options{}).publish("admin/a", "2", 1)
	s.until([]string{"nobody shop admin/a 2 1", "refused shop admin/a 2 1"}, `SELECT kind, client, topic, count, sure FROM mqtt_problems WHERE topic = 'admin/a' ORDER BY kind`)
	is(t, s.api("GET", "status", 200), `1`, "problems")
	// A clearing gives all a new id, and the problem comes back hidden.
	s.api("DELETE", "messages", 200)
	s.until([]string{}, theProblems)
	s.app(5, "shop", options{}).publish("admin/a", "3", 1)
	s.until([]string{"2"}, `SELECT COUNT(*) FROM mqtt_problems`)
	is(t, s.api("GET", "status", 200), `0`, "problems")
	mute("nobody", false, 200)
	mute(key, false, 200)
	muted("")
	mute("refused:unknown", true, 404)
	s.call("POST", "problems/mute", `{"key":"nobody"}`, 400)
	s.call("POST", "problems/mute", `{"muted":true}`, 400)
	s.api("GET", "problems?kind=x", 400)
	s.api("GET", "problems?x=1", 400)
}

// The pages hear how many there are, when that changes.
func TestProblems_Notices(t *testing.T) {
	b, n := newBroker(t), &notices{}
	m := New(Config{Addr: "127.0.0.1:0", Upstream: b.ln.Addr().String()})
	m.SetBroadcaster(n)
	s := runStand(t, openDB(t), b, m)
	told := func(want string) {
		t.Helper()
		got := ""
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && got != want; time.Sleep(10 * time.Millisecond) {
			counts := []string{}
			for _, x := range n.of(StatusEvent) {
				if c := fmt.Sprint(at(x.data, "problems")); len(counts) == 0 || counts[len(counts)-1] != c {
					counts = append(counts, c)
				}
			}
			got = strings.Join(counts, " ")
		}
		if got != want {
			t.Fatalf("told %q, want %q", got, want)
		}
	}
	shop := s.app(5, "shop", options{})
	told("0") // the broker is reached
	shop.publish("admin/a", "1", 1)
	told("0 1")
	s.call("POST", "problems/mute", `{"key":"refused","muted":true}`, 200)
	told("0 1 0")
	before := len(n.of(StatusEvent))
	shop.publish("admin/a", "2", 1) // one more of the same
	s.until([]string{"2"}, `SELECT count FROM mqtt_problems`)
	if after := len(n.of(StatusEvent)); after != before {
		t.Errorf("%d notices of nothing new", after-before)
	}
}

// A kind has a limit of its own, and old ones go.
func TestProblems_Limits(t *testing.T) {
	r := newRecorder("default", 10)
	l := &link{source: sourceApp, client: &client{name: "a"}}
	now := time.Now()
	r.spot(kindLoop, &packet{link: l}, now, "", true, map[string]any{})
	for i := range maxProblems + 5 {
		r.spot(kindNobody, &packet{link: l}, now.Add(time.Duration(i)*time.Second), fmt.Sprint(i), true, map[string]any{})
	}
	if len(r.found) != maxProblems+1 || len(r.goneProblems) != 5 || r.found[problemKey(kindNobody, "default", "a", "4")] != nil {
		t.Errorf("%d are kept, %d went", len(r.found), len(r.goneProblems))
	}
	r.dropOldProblems(now.Add(time.Minute))
	if len(r.found) != maxProblems+5-60 {
		t.Errorf("%d are left", len(r.found))
	}
}

func TestListeners_OfATopic(t *testing.T) {
	s := newStand(t)
	s.app(4, "one", options{}).subscribe("shop/+/new", "other")
	s.app(4, "all", options{}).subscribe("#")
	away := s.app(4, "away", options{})
	away.subscribe("shop/orders/new")
	away.bye()
	s.app(4, "no", options{}).subscribe("admin/x")
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'away'`)
	shop := s.app(4, "shop", options{})
	shop.publish("shop/orders/new", "1", 1)
	shop.publish("admin/x", "1", 1)
	s.rows(`SELECT 1`)
	get := func(topic string) string {
		list := []string{}
		for _, l := range at(s.api("GET", "topics/"+s.topicID(topic), 200), "listeners").([]any) {
			list = append(list, fmt.Sprint(at(l, "client"), " ", at(l, "filter"), " ", at(l, "online"), " ", at(l, "code")))
		}
		slices.Sort(list)
		return strings.Join(list, ", ")
	}
	if got := get("shop/orders/new"); got != "all # true <nil>, away shop/orders/new false <nil>, one shop/+/new true <nil>" {
		t.Errorf("listeners: %s", got)
	}
	if got := get("admin/x"); got != "all # true <nil>, no admin/x true 128" {
		t.Errorf("listeners: %s", got)
	}
}

// Who listens now is there, however many connections there were before.
func TestListeners_AfterManyConnections(t *testing.T) {
	s := newStand(t)
	for i := range 180 {
		for n := range 7 {
			worker := s.app(4, fmt.Sprint("worker", n), options{})
			worker.subscribe("orders", "a", "b", "c", "d")
			if i < 179 {
				worker.bye()
			}
		}
	}
	s.app(4, "shop", options{}).publish("orders", "1", 1)
	v := s.api("GET", "topics/"+s.topicID("orders"), 200)
	if list := at(v, "listeners").([]any); len(list) != 7 {
		t.Errorf("%d listeners, want 7", len(list))
	}
	is(t, v, `false`, "listeners_more")
}

// With more than are shown, the connected ones are shown first.
func TestListeners_ConnectedFirst(t *testing.T) {
	s := newStand(t)
	s.app(4, "first", options{}).subscribe("orders")
	s.app(4, "shop", options{}).publish("orders", "1", 1)
	s.rows(`SELECT 1`)
	for _, q := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 1000 UNION ALL SELECT i + 1 FROM n WHERE i < 2100)
			INSERT INTO mqtt_clients (id, project, name, transport, source, since, first_at, last_at) SELECT i, 'default', 'away' || i, 'tcp', 'app', 1, 1, 9e15 FROM n`,
		`INSERT INTO mqtt_links (id, client_id, addr, transport, connected_at, ended_at, last_packet_at, session) SELECT id, id, '', 'tcp', 1, 1, 1, 0 FROM mqtt_clients WHERE id >= 1000`,
		`INSERT INTO mqtt_subs (link_id, filter, qos, at) SELECT id, 'orders', 1, 1 FROM mqtt_clients WHERE id >= 1000`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	v := s.api("GET", "topics/"+s.topicID("orders"), 200)
	is(t, v, `"first"`, "listeners", 0, "client")
	is(t, v, `true`, "listeners_more")
	if n := len(at(v, "listeners").([]any)); n != maxListeners {
		t.Errorf("%d listeners", n)
	}
}

// The broker goes on with a session, and with what was asked for in it, or not.
func TestListeners_OfASession(t *testing.T) {
	s := newStand(t)
	s.app(4, "shop", options{}).publish("jobs", "1", 1)
	worker := s.app(4, "worker", options{session: true})
	worker.subscribe("jobs", "jobs/#")
	for i, goesOn := range []byte{1, 1, 0} {
		worker.bye()
		s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'worker'`)
		s.broker.mu.Lock()
		s.broker.session = goesOn
		s.broker.mu.Unlock()
		worker = s.app(4, "worker", options{session: true})
		if i == 1 {
			worker.subscribe("jobs") // once more: it is there once
		}
		s.until([]string{"1"}, `SELECT online FROM mqtt_clients WHERE name = 'worker'`)
		if got := at(s.api("GET", "topics/"+s.topicID("jobs"), 200), "listeners").([]any); len(got) != 2*int(goesOn) {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func TestLoudest(t *testing.T) {
	s := newStand(t)
	for _, name := range []string{"a", "b", "c"} {
		app := s.app(4, name, options{})
		for range int(name[0]-'a')*2 + 1 {
			app.publish("t/"+name, "1", 1)
		}
	}
	s.until([]string{"9"}, `SELECT COUNT(*) FROM mqtt_messages`)
	if got := names(s.api("GET", "topics?order=loud", 200), "name"); got != "t/c t/b t/a" {
		t.Errorf("topics: %s", got)
	}
	v := s.api("GET", "topics?order=loud&limit=1&under=t", 200)
	is(t, v, `5`, "data", 0, "per_minute")
	is(t, v, `{"total":3,"more":true}`, "meta")
	if got := names(s.api("GET", "clients?order=loud&limit=2", 200), "name"); got != "c b" {
		t.Errorf("clients: %s", got)
	}
	s.api("GET", "clients?order=loud&q=nobody", 200)
	s.api("GET", "topics?order=loud&q=nobody", 200)
}

// wait asks as a test does, at the same time as others.
func (s *stand) wait(query string) (int, string) {
	w := httptest.NewRecorder()
	s.m.waitMessage(w, httptest.NewRequest(http.MethodGet, "/api/mqtt/wait?"+query, nil))
	return w.Code, w.Body.String()
}
