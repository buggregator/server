package mqtt

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// api asks the module's API and returns the answer.
func (s *stand) api(method, path string, code int) any {
	s.t.Helper()
	return s.call(method, path, "", code)
}

func (s *stand) call(method, path, body string, code int) any {
	s.t.Helper()
	s.m.queue.Flush()
	mux := http.NewServeMux()
	guarded := 0
	s.m.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { guarded++; return h })
	if guarded != 18 {
		s.t.Fatalf("%d routes are behind the sign-in", guarded)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, "/api/mqtt/"+path, strings.NewReader(body)))
	if w.Code != code {
		s.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	var v any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		s.t.Fatalf("%s: %v in %s", path, err, w.Body)
	}
	return v
}

// at walks into an answer: names and places.
func at(v any, path ...any) any {
	for _, p := range path {
		switch p := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[p]
		case int:
			l, _ := v.([]any)
			if p >= len(l) {
				return nil
			}
			v = l[p]
		}
	}
	return v
}

// is compares a part of an answer with JSON.
func is(t *testing.T, v any, want string, path ...any) {
	t.Helper()
	raw, _ := json.Marshal(at(v, path...))
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if again, _ := json.Marshal(w); string(raw) != string(again) {
		t.Errorf("%v is %s, want %s", path, raw, again)
	}
}

func names(v any, path ...any) string {
	list := []string{}
	for _, item := range at(v, "data").([]any) {
		list = append(list, fmt.Sprint(at(item, path...)))
	}
	return strings.Join(list, " ")
}

func (s *stand) id(name string) string {
	s.t.Helper()
	return s.rows(`SELECT id FROM mqtt_clients WHERE name = ?`, name)[0]
}

func TestAPI_ClientAndItsTalk(t *testing.T) {
	s := newStand(t)
	worker := s.app(5, "worker", options{})
	worker.subscribe("shop/orders", "admin/x")
	shop := s.app(5, "shop", options{user: "shop", password: "geheim", willTopic: "shop/status", will: "offline"})
	user := slices.Concat([]byte{0x03}, str("application/json"), []byte{0x26}, str("trace"), str("ab12"))
	shop.send(wire(0x32, str("shop/orders"), []byte{0, 1}, []byte{byte(len(user))}, user, []byte(`{"number":1}`)))
	shop.want(mqttwire.Puback)
	worker.want(mqttwire.Publish)
	shop.publish("admin/prices", "3.5", 1)
	shop.publish("admin/prices", "3.6", 1)
	shop.publish("bytes", "\x00\x01", 0)
	shop.send([]byte{0xc0, 0})
	shop.want(mqttwire.Pingresp)

	id := s.id("shop")
	list := s.api("GET", "clients", 200)
	if got := names(list, "name"); got != "worker shop" && got != "shop worker" { // both were refused something
		t.Errorf("clients: %s", got)
	}
	one := s.api("GET", "clients/"+id, 200)
	c := at(one, "client")
	for name, want := range map[string]string{"name": `"shop"`, "project": `"default"`, "source": `"app"`, "version": `"5.0"`, "transport": `"tcp"`, "tls": "false",
		"login": `"shop"`, "addresses": `["127.0.0.1"]`, "state": `"online"`, "sent": "4", "recv": "0", "refused": "2", "breaks": "0", "links": "1", "subs": "0"} {
		is(t, c, want, name)
	}
	is(t, one, `{"topic":"shop/status","text":"offline","qos":0,"retain":false}`, "link", "will")
	is(t, one, `60`, "link", "keep_alive_s")
	if at(one, "link", "ack_avg_ms") == nil || at(one, "link", "last_ping_at") == nil {
		t.Errorf("link: %v", at(one, "link"))
	}
	is(t, one, `"admin/prices"`, "refusals", 0, "topic")
	is(t, one, `135`, "refusals", 0, "code")
	is(t, one, `2`, "refusals", 0, "count")
	is(t, s.api("GET", "clients/"+s.id("worker"), 200),
		`[{"filter":"admin/x","qos":1,"granted":null,"code":128},{"filter":"shop/orders","qos":1,"granted":1,"code":null}]`, "subs")

	talk := "clients/" + id + "/packets"
	for query, want := range map[string]string{
		"":                       "bytes admin/prices admin/prices shop/orders <nil> <nil>",
		"show=messages":          "bytes admin/prices admin/prices shop/orders",
		"show=bad":               "admin/prices admin/prices",
		"q=orders":               "shop/orders",
		"q=NUMBER":               "shop/orders",
		"show=messages&q=100%25": "",
	} {
		if got := names(s.api("GET", talk+"?"+query, 200), "topic"); got != want {
			t.Errorf("?%s: %q, want %q", query, got, want)
		}
	}
	all := s.api("GET", talk, 200)
	is(t, all, `{"state":"none","by":null,"ms":null,"code":null}`, "data", 0, "ack")
	is(t, all, `"refused"`, "data", 1, "ack", "state")
	is(t, all, `"broker"`, "data", 1, "ack", "by")
	is(t, all, `"ok"`, "data", 3, "ack", "state")
	is(t, all, `"{\"number\":1}"`, "data", 3, "start")
	is(t, all, `{"code":0}`, "data", 4, "note")
	is(t, all, `null`, "data", 4, "qos")

	order := s.api("GET", fmt.Sprintf("packets/%.0f", at(all, "data", 3, "id")), 200)
	is(t, order, `{"content_type":"application/json","response_topic":null,"expiry_s":null,"user":[["trace","ab12"]]}`, "properties")
	is(t, order, `{"text":"{\"number\":1}","base64":null,"size":12,"truncated":false}`, "payload")
	is(t, order, `[{"client":"worker","qos":0}]`, "listeners")
	is(t, order, `1`, "listeners_online")
	if at(order, "bytes", "size") != at(order, "bytes", "shown") || !strings.HasPrefix(at(order, "bytes", "hex").(string), "32 ") {
		t.Errorf("bytes: %v", at(order, "bytes"))
	}
	is(t, s.api("GET", fmt.Sprintf("packets/%.0f", at(all, "data", 0, "id")), 200), `{"text":null,"base64":"AAE=","size":2,"truncated":false}`, "payload")
	hello := s.api("GET", fmt.Sprintf("packets/%.0f", at(all, "data", 5, "id")), 200)
	is(t, hello, `["password"]`, "bytes", "hidden")
	is(t, hello, `null`, "payload")
	// The other side of the same message.
	got := s.api("GET", "clients/"+s.id("worker")+"/packets?show=messages", 200)
	is(t, got, fmt.Sprintf(`{"client":"shop","client_id":%s,"source":"app","by":"link","sure":true}`, id), "data", 0, "from")
}

func TestAPI_Breaks(t *testing.T) {
	s := newStand(t)
	listener := s.app(4, "listener", options{})
	listener.subscribe("lamp/state")
	lamp := s.app(4, "lamp", options{willTopic: "lamp/state", will: "gone"})
	lamp.publish("lamp/on", "1", 1)
	lamp.send(publishBytes(4, "lamp/on", "2", 0, 0, 0))
	lamp.c.Close()
	listener.want(mqttwire.Publish)
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_links WHERE will_sent_at IS NOT NULL`)
	one := s.api("GET", "clients/"+s.id("lamp"), 200)
	is(t, one, `"offline"`, "client", "state")
	b := at(one, "breaks", 0)
	is(t, b, `"network"`, "by")
	is(t, b, `true`, "will_sent")
	is(t, b, `null`, "reason")
	if n := len(at(b, "before").([]any)); n != 4 || at(b, "before", 3, "start") != "2" {
		t.Errorf("%d packets before: %v", n, at(b, "before"))
	}
	is(t, s.api("GET", "clients?state=bad", 200), `"lamp"`, "data", 0, "name")
	is(t, s.api("GET", "clients", 200), `"lamp"`, "data", 0, "name")

	for range 3 {
		s.app(4, "again", options{}).bye()
	}
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'again'`)
	is(t, s.api("GET", "clients?q=AGAI", 200), `"loop"`, "data", 0, "state")
}

// No page loses a row or has one twice.
func TestAPI_Pages(t *testing.T) {
	s := newStand(t)
	for i := range 5 {
		a := s.app(5, fmt.Sprintf("c%d", i), options{})
		if i == 2 {
			a.publish("admin/x", "1", 1)
		}
	}
	all := names(s.api("GET", "clients", 200), "name")
	if !strings.HasPrefix(all, "c2 ") {
		t.Errorf("the refused one is not the first: %s", all)
	}
	got, next := []string{}, ""
	for range 3 {
		page := s.api("GET", "clients?limit=2"+next, 200)
		got = append(got, names(page, "name"))
		is(t, page, fmt.Sprint(len(got) < 3), "meta", "has_more")
		next = fmt.Sprint("&before=", at(page, "meta", "next"))
	}
	if strings.Join(got, " ") != all {
		t.Errorf("%q, want %s", got, all)
	}

	a := s.app(4, "talk", options{})
	for i := range 5 {
		a.publish("n", fmt.Sprint(i), 1)
	}
	talk := "clients/" + s.id("talk") + "/packets?limit=2"
	first := s.api("GET", talk, 200)
	if n := names(first, "start"); n != "4 3" {
		t.Errorf("newest: %s", n)
	}
	second := s.api("GET", fmt.Sprintf("%s&before=%.0f", talk, at(first, "meta", "next")), 200)
	if n := names(second, "start"); n != "2 1" {
		t.Errorf("before: %s", n)
	}
	newer := s.api("GET", fmt.Sprintf("%s&after=%.0f", talk, at(second, "data", 1, "id")), 200)
	if n := names(newer, "start"); n != "3 2" || at(newer, "meta", "has_more") != true || at(newer, "meta", "next") != at(newer, "data", 0, "id") {
		t.Errorf("after: %s, %v", n, at(newer, "meta"))
	}
}

func TestAPI_Errors(t *testing.T) {
	s := newStand(t)
	s.app(4, "a", options{})
	for path, code := range map[string]int{
		"clients?state=odd": 400, "clients?limit=0": 400, "clients?limit=x": 400, "clients?before=x": 400, "clients?nmae=a": 400, "clients?q=%zz": 400,
		"clients/x": 400, "clients/99": 404, "clients/99/packets": 404, "clients/1/packets?show=odd": 400, "clients/1/packets?before=x": 400,
		"clients/1/packets?after=-1": 400, "clients/1/packets?after=1&before=3": 400, "packets/99": 404, "status?x=1": 400,
	} {
		if v := s.api("GET", path, code); at(v, "message") == nil || at(v, "kind") == nil {
			t.Errorf("%s: %v", path, v)
		}
	}
	s.api("DELETE", "messages?projekt=a", 400)
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_clients`)
}

func TestAPI_Status(t *testing.T) {
	s := newStand(t)
	s.app(4, "a", options{}).publish("t", "1", 1)
	_, port, _ := net.SplitHostPort(s.addr)
	v := s.api("GET", "status", 200)
	for name, want := range map[string]string{"enabled": "true", "way": `"proxy"`, "listening": "true", "why_not": "null", "open_to_network": "false",
		"address": `{"port":` + port + `,"tls_port":null,"tls_why_not":"off","ws_path":"/mqtt"}`, "clients": "1", "online": "1", "topics": "1", "messages": "1", "max_messages": "1000", "max_size_mb": "0"} {
		is(t, v, want, name)
	}
	if n, _ := v.(map[string]any)["stored_bytes"].(float64); int64(n) != total(t, s.db) {
		t.Errorf("stored_bytes = %v", n)
	}
	is(t, v, `"answers"`, "upstream", "state")
	is(t, v, `"`+s.broker.ln.Addr().String()+`"`, "upstream", "address")

	for name, c := range map[string]struct {
		cfg      Config
		way, why string
	}{
		"own, taken": {Config{Addr: s.addr}, `"broker"`, `"port_taken"`},
		"own, off":   {Config{}, `"none"`, `"off"`},
		"off":        {Config{Upstream: "127.0.0.1:1"}, `"proxy"`, `"off"`},
		"bad broker": {Config{Addr: "127.0.0.1:0", Upstream: "http://user:geheim@b"}, `"none"`, `"bad_upstream"`},
		"port taken": {Config{Addr: s.addr, Upstream: "127.0.0.1:1"}, `"proxy"`, `"port_taken"`},
	} {
		m := New(c.cfg)
		if err := m.OnInit(openDB(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		if m.front != nil && m.front.Start(t.Context()) == nil {
			t.Errorf("%s: it started", name)
		}
		v := (&stand{t: t, m: m}).api("GET", "status", 200)
		is(t, v, "false", "listening")
		is(t, v, c.way, "way")
		is(t, v, c.why, "why_not")
		if c.way == `"proxy"` {
			is(t, v, `"refused"`, "upstream", "state")
		}
		if strings.Contains(fmt.Sprint(v), "geheim") {
			t.Errorf("%s: a login is shown", name)
		}
	}
}

// Who is connected stays, and goes on being recorded.
func TestAPI_Clear(t *testing.T) {
	s := newStand(t)
	s.app(4, "gone", options{}).bye()
	a := s.app(5, "a", options{})
	a.subscribe("t", "u")
	a.publish("t", "old", 1)
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'gone'`)

	s.api("DELETE", "messages?project=other", 200)
	s.until([]string{"2 1"}, `SELECT (SELECT COUNT(*) FROM mqtt_clients), (SELECT COUNT(*) FROM mqtt_messages)`)

	// A batch that fails must not leave memory and tables apart.
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER broken BEFORE DELETE ON mqtt_topics BEGIN SELECT RAISE(ABORT, 'no'); END`)
	s.api("DELETE", "messages", 500)
	exec(`DROP TRIGGER broken`)
	a.publish("t", "new", 1)
	want := []string{"1 1 1 2 new"}
	const left = `SELECT (SELECT COUNT(*) FROM mqtt_clients), (SELECT COUNT(*) FROM mqtt_links), (SELECT COUNT(*) FROM mqtt_topics), (SELECT COUNT(*) FROM mqtt_subs),
		(SELECT GROUP_CONCAT(CAST(body AS TEXT)) FROM mqtt_messages)`
	s.until(want, left)

	s.api("DELETE", "messages?project=default", 200)
	s.until([]string{"1 1 0 2 -"}, left)
	is(t, s.api("GET", "clients", 200), `0`, "data", 0, "sent")
	a.publish("t", "newer", 1)
	s.until([]string{"1 1 1 2 newer"}, left)
	s.until([]string{"a 1 1 1"}, `SELECT name, online, sent, links FROM mqtt_clients`)
	a.bye()
	s.until([]string{"0 app"}, `SELECT c.online, l.ended_by FROM mqtt_clients c JOIN mqtt_links l ON l.client_id = c.id`)
}

type notices struct {
	mu   sync.Mutex
	list []notice
}

type notice struct {
	channel, event string
	data           any
	at             time.Time
}

func (n *notices) Broadcast(channel, event string, payload any) {
	raw, _ := json.Marshal(payload)
	var v any
	_ = json.Unmarshal(raw, &v)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.list = append(n.list, notice{channel, event, v, time.Now()})
}

func (n *notices) of(event string) (list []notice) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, x := range n.list {
		if x.event == event {
			list = append(list, x)
		}
	}
	return list
}

// tickNotices also keeps when each tick began. The first is late, as when the
// database is slow to read.
type tickNotices struct {
	notices
	live   *live
	began  []time.Time
	lateBy time.Duration
}

func (n *tickNotices) Broadcast(channel, event string, payload any) {
	if event == TickEvent {
		n.live.mu.Lock()
		n.began = append(n.began, n.live.last)
		late := len(n.began) == 1
		n.live.mu.Unlock()
		if late {
			time.Sleep(n.lateBy)
		}
	}
	n.notices.Broadcast(channel, event, payload)
}

func TestTicks(t *testing.T) {
	b := newBroker(t)
	s := &stand{t: t, db: openDB(t), broker: b}
	n := &tickNotices{lateBy: 300 * time.Millisecond}
	s.m = New(Config{Addr: "127.0.0.1:0", Upstream: b.ln.Addr().String()})
	s.m.SetBroadcaster(n)
	if err := s.m.OnInit(s.db); err != nil {
		t.Fatal(err)
	}
	n.live = s.m.live
	if err := s.m.front.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.addr = s.m.front.ln.Addr().String()
	t.Cleanup(s.stop)
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("no %s", what)
			}
		}
	}

	a := s.app(4, "a", options{})
	long := strings.Repeat("ж", 200)
	for i := range 60 {
		a.publish(fmt.Sprintf("many/%d", i), long, 1)
	}
	// A tick has 50 topics at most, and leaves out any: the last one gets its own.
	s.m.queue.Flush()
	wait("end of the ticks", func() bool {
		l := s.m.live
		l.mu.Lock()
		defer l.mu.Unlock()
		return !l.running && len(l.topics) == 0
	})
	a.publish("last", "1", 1)
	wait("tick with the last topic", func() bool {
		for _, x := range n.of(TickEvent) {
			if strings.Contains(fmt.Sprint(x.data), "name:last ") {
				return true
			}
		}
		return false
	})
	ticks := n.of(TickEvent)
	n.live.mu.Lock()
	began := slices.Clone(n.began)
	n.live.mu.Unlock()
	for i, x := range ticks {
		topics := at(x.data, "topics").([]any)
		if x.channel != "events.project.default" || len(topics) > tickTopics || at(x.data, "clients", 0, "name") != "a" {
			t.Errorf("tick %d: %s, %d topics, %v", i, x.channel, len(topics), at(x.data, "clients"))
		}
		for _, topic := range topics {
			if len([]rune(at(topic, "last", "start").(string))) > tickStart || at(topic, "per_minute") != 1.0 {
				t.Errorf("%v", topic)
			}
		}
		// What is held is the time from begin to begin, on a slow machine too: how
		// late a tick is sent depends on the database.
		if i > 0 && began[i].Sub(began[i-1]) < tickEvery {
			t.Errorf("two ticks within %s", began[i].Sub(began[i-1]))
		}
		if i > 0 && began[i].Before(ticks[i-1].at) {
			t.Errorf("tick %d began before the one before it was sent", i)
		}
	}
	if x := n.of(StatusEvent); len(x) != 1 || at(x[0].data, "upstream", "state") != "answers" {
		t.Errorf("status: %v", x)
	}

	s.api("DELETE", "messages", 200)
	wait("notice of the clearing", func() bool { return len(n.of(ChangedEvent)) == 1 })
	is(t, n.of(ChangedEvent)[0].data, `{"project":"default"}`)

	b.ln.Close()
	if c, err := net.Dial("tcp", s.addr); err == nil {
		_, _ = c.Write(connectBytes(4, "late", options{}))
		_, _ = io.ReadAll(c)
		c.Close()
	}
	wait("notice of the broker", func() bool { return len(n.of(StatusEvent)) == 2 })
	is(t, n.of(StatusEvent)[1].data, `"refused"`, "upstream", "state")
}

func TestRate(t *testing.T) {
	r := &rate{}
	for _, step := range []int64{100, 100, 105, 111, 90} { // the last one comes too late
		r.add(step)
	}
	for now, want := range map[int64]int{111: 4, 112: 2, 116: 2, 117: 1, 122: 1, 123: 0, 500: 0} {
		if got := r.perMinute(now); got != want {
			t.Errorf("at %d: %d, want %d", now, got, want)
		}
	}
}

func TestSizeOf(t *testing.T) {
	for want, head := range map[any][]byte{4: {0x40, 2, 0, 1}, 203: {0x30, 0xc8, 1, 0}, nil: {'G', 0xff, 0xff, 0xff, 0xff, 1}} {
		if got := sizeOf(head); got != want {
			t.Errorf("% x: %v, want %v", head, got, want)
		}
	}
	if got := sizeOf([]byte{0x40, 2, 0, 1, 5}); got != nil {
		t.Errorf("more bytes than the size: %v", got)
	}
}
