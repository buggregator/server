package mqtt

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// sendingStand can send, through the broker of the test or as one itself.
func sendingStand(t *testing.T, b *broker, cfg Config) *stand {
	t.Helper()
	cfg.Addr, cfg.Publish = "127.0.0.1:0", true
	if b != nil {
		cfg.Upstream = b.ln.Addr().String()
	}
	return runStand(t, openDB(t), b, New(cfg))
}

func (s *stand) publish(body string, code int) any {
	s.t.Helper()
	return s.call("POST", "publish", body, code)
}

func bothWays(t *testing.T, f func(t *testing.T, s *stand)) {
	t.Run("own broker", func(t *testing.T) { f(t, sendingStand(t, nil, Config{})) })
	t.Run("another broker", func(t *testing.T) { f(t, sendingStand(t, newBroker(t), Config{})) })
}

func TestPublish(t *testing.T) {
	bothWays(t, func(t *testing.T, s *stand) {
		shop := s.app(5, "shop", options{})
		shop.subscribe("orders")
		for qos := range 3 {
			v := s.publish(fmt.Sprintf(`{"topic":"orders","text":"{\"n\":%d}","qos":%[1]d,"content_type":"application/json"}`, qos), 200)
			if p := shop.want(mqttwire.Publish); string(p.Content) != fmt.Sprintf(`{"n":%d}`, qos) || p.Topic != "orders" {
				t.Errorf("the app got %s %q", p.Topic, p.Content)
			}
			is(t, v, `["shop"]`, "listeners")
			is(t, v, fmt.Sprintf(`"{\"n\":%d}"`, qos), "message", "text")
			is(t, v, fmt.Sprint(qos), "message", "qos")
			is(t, v, `"page"`, "message", "from", "source")
			is(t, v, `"`+s.m.sender.name+`"`, "message", "from", "client")
			state := `"ok"`
			if qos == 0 {
				state = `"none"`
			}
			is(t, v, state, "ack", "state")
			if took := at(v, "ack", "ms"); (took != nil) != (qos > 0) {
				t.Errorf("qos %d was answered after %v ms", qos, took)
			}
			// The talk says the same.
			is(t, s.api("GET", "clients/"+s.id(s.m.sender.name)+"/packets?show=messages&limit=1", 200), state, "data", 0, "ack", "state")
			is(t, s.api("GET", "packets/"+s.rows(`SELECT id FROM mqtt_packets WHERE type = 'PUBLISH' AND dir = 'up' ORDER BY id DESC LIMIT 1`)[0], 200),
				`"application/json"`, "properties", "content_type")
		}
		shop.publish("orders", "mine", 1)
		is(t, s.api("GET", "topics/"+s.topicID("orders")+"/messages", 200), `"app"`, "data", 0, "from", "source")
		// The clients of the list, and one link for all three messages.
		s.until([]string{s.m.sender.name + " page 1", "shop app 1"}, `SELECT name, source, links FROM mqtt_clients ORDER BY name`)

		raw := "\x00\xff\x01"
		v := s.publish(`{"topic":"bytes","base64":"`+base64.StdEncoding.EncodeToString([]byte(raw))+`"}`, 200)
		is(t, v, `"AP8B"`, "message", "base64")
		is(t, v, `1`, "message", "qos")
		is(t, v, `[]`, "listeners")
	})
}

func TestPublish_ClearRetained(t *testing.T) {
	bothWays(t, func(t *testing.T, s *stand) {
		is(t, s.publish(`{"topic":"lamp","text":"on","retain":true}`, 200), `true`, "message", "retain")
		first := s.app(4, "first", options{})
		first.subscribe("lamp")
		if p := first.want(mqttwire.Publish); string(p.Content) != "on" || !p.Retain {
			t.Errorf("a new listener got %q", p.Content)
		}
		is(t, s.api("GET", "topics", 200), `true`, "data", 0, "retained")

		v := s.call("POST", "publish/clear", `{"topic":"lamp"}`, 200)
		is(t, v, `"ok"`, "ack", "state")
		is(t, v, `"empty"`, "message", "kind")
		is(t, s.api("GET", "topics", 200), `false`, "data", 0, "retained")
		if s.broker != nil {
			s.broker.mu.Lock()
			defer s.broker.mu.Unlock()
			if got, ok := s.broker.retained["lamp"]; !ok || len(got) != 0 {
				t.Errorf("the broker still has %q", got)
			}
			return
		}
		second := s.app(4, "second", options{})
		second.subscribe("lamp")
		second.quiet("the message was cleared")
	})
}

// Nobody sees the login: not in the record, the answers, or an error.
func TestPublish_Login(t *testing.T) {
	const name, password = "geheim-name", "geheim-wort"
	check := func(s *stand, v any) {
		t.Helper()
		id := s.id(s.m.sender.name)
		all := s.everything() + fmt.Sprint(v, s.api("GET", "clients/"+id, 200), s.api("GET", "status", 200))
		for _, row := range s.rows(`SELECT id FROM mqtt_packets`) {
			all += fmt.Sprint(s.api("GET", "packets/"+row, 200))
		}
		for _, secret := range []string{"geheim", fmt.Sprintf("% x", "geheim")} {
			if strings.Contains(all, secret) {
				t.Errorf("%q is in %s", secret, all)
			}
		}
	}
	own := sendingStand(t, nil, Config{Username: name, Password: password})
	v := own.publish(`{"topic":"a","text":"b"}`, 200)
	is(t, v, `"ok"`, "ack", "state")
	check(own, v)
	// The name of the client stays, and what was hidden is told.
	hello := own.api("GET", "packets/"+own.rows(`SELECT id FROM mqtt_packets WHERE type = 'CONNECT'`)[0], 200)
	is(t, hello, `["username","password"]`, "bytes", "hidden")
	if text := fmt.Sprintf("% x", own.m.sender.name); !strings.Contains(at(hello, "bytes", "hex").(string), text+" 2a 2a") {
		t.Errorf("the bytes are %v", at(hello, "bytes", "hex"))
	}
	// An app that signs in through us is shown with its login, as before.
	own.app(5, "shop", options{user: name, password: password})
	own.until([]string{name}, `SELECT login FROM mqtt_clients WHERE name = 'shop'`)

	b := newBroker(t)
	other := sendingStand(t, b, Config{Username: name, Password: password})
	v = other.publish(`{"topic":"a","text":"b"}`, 200)
	check(other, v)
	b.mu.Lock()
	if got := b.got[other.m.sender.name].String(); !strings.Contains(got, name) || !strings.Contains(got, password) {
		t.Errorf("the broker got %q", got)
	}
	b.mu.Unlock()

	for _, c := range []struct {
		code byte
		cfg  Config
		says string
	}{
		{0x87, Config{Username: name, Password: password}, "does not take the login"},
		{0x86, Config{}, "set MQTT_USERNAME"},
	} {
		b := newBroker(t)
		b.refuse = c.code
		s := sendingStand(t, b, c.cfg)
		v := s.publish(`{"topic":"a","text":"b"}`, 409)
		is(t, v, `"login_needed"`, "kind")
		if text := at(v, "message").(string); !strings.Contains(text, c.says) {
			t.Errorf("code %d: %s", c.code, text)
		}
		check(s, v)
	}
}

func TestPublish_Errors(t *testing.T) {
	b := newBroker(t)
	s, own := sendingStand(t, b, Config{}), sendingStand(t, nil, Config{})
	big := strings.Repeat("x", mqttwire.MaxHeld)
	for body, code := range map[string]int{
		`{"topic":"a/+","text":""}`: 400, `{"topic":"a/#","text":""}`: 400, `{"topic":"","text":""}`: 400, `{"text":"a"}`: 400,
		`{"topic":"a"}`: 400, `{"topic":"a","text":"b","base64":"Yg=="}`: 400, `{"topic":"a","base64":"?"}`: 400,
		`{"topic":"a","text":"b","qos":3}`: 400, `{"topic":"a","text":"b","retained":true}`: 400, `{"topic":"a\u0000","text":"b"}`: 400,
		`{"topic":"a","text":"b"} {}`: 400, `topic=a`: 400, ``: 400,
		`{"topic":"a","text":"` + big + `"}`:                      413,
		`{"topic":"a","text":"` + strings.Repeat(big, 6) + `xx"}`: 413,
	} {
		is(t, s.publish(body, code), `"invalid_argument"`, "kind")
	}
	s.call("POST", "publish?qos=1", `{"topic":"a","text":"b"}`, 400)
	s.call("POST", "publish/clear", `{"topic":"#"}`, 400)
	s.call("POST", "publish/clear", `{}`, 400)
	own.publish(`{"topic":"$SYS/x","text":"b"}`, 400)
	s.until([]string{}, `SELECT name FROM mqtt_clients`) // nobody was asked
	// The largest one that fits.
	most := mqttwire.MaxHeld - len(publishPacket(5, 1, outgoing{topic: "a", qos: 1, content: []byte(big[:1<<19])})) + 1<<19
	is(t, own.publish(`{"topic":"a","text":"`+big[:most-1]+`"}`, 200), `"ok"`, "ack", "state")

	s.m.cfg.Publish = false
	is(t, s.publish(`{"topic":"a","text":"b"}`, 403), `"publish_off"`, "kind")
	is(t, s.call("POST", "publish/clear", `{"topic":"a"}`, 403), `"publish_off"`, "kind")
	is(t, s.api("GET", "status", 200), `false`, "publish")
	is(t, own.api("GET", "status", 200), `true`, "publish")

	closed := New(Config{Publish: true})
	if err := closed.OnInit(openDB(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closed.Close)
	is(t, (&stand{t: t, m: closed}).publish(`{"topic":"a","text":"b"}`, 409), `"no_broker"`, "kind")
	b.ln.Close()
	s.m.cfg.Publish = true
	v := s.publish(`{"topic":"a","text":"b"}`, 409)
	is(t, v, `"no_broker"`, "kind")
	if text := at(v, "message").(string); !strings.Contains(text, b.ln.Addr().String()) || !strings.Contains(text, "refused") {
		t.Error(text)
	}
}

// What the broker does not say with a yes.
func TestPublish_Refused(t *testing.T) {
	b := newBroker(t)
	s := sendingStand(t, b, Config{})
	v := s.publish(`{"topic":"admin/x","text":"b"}`, 200)
	is(t, v, `"refused"`, "ack", "state")
	is(t, v, `135`, "ack", "code")
	is(t, v, `"b"`, "message", "text")

	b.hello = []byte{0} // no packet of MQTT
	is(t, sendingStand(t, b, Config{}).publish(`{"topic":"a","text":"b"}`, 409), `"no_broker"`, "kind")
	b.hello = []byte{0, 0, 9, 0x24, 1, 0x25, 0, 0x27, 0, 0, 0, 40}
	limited := sendingStand(t, b, Config{})
	for body, code := range map[string]string{
		`{"topic":"a","text":"b","qos":2}`:                       "155",
		`{"topic":"a","text":"b","retain":true}`:                 "154",
		`{"topic":"a","text":"` + strings.Repeat("b", 60) + `"}`: "149",
	} {
		v := limited.publish(body, 200)
		is(t, v, `"refused"`, "ack", "state")
		is(t, v, code, "ack", "code")
		is(t, v, `null`, "message")
	}
	is(t, limited.publish(`{"topic":"a","text":"b"}`, 200), `"ok"`, "ack", "state")
}

func TestPublish_OldBroker(t *testing.T) {
	for _, closes := range []bool{false, true} {
		b := newBroker(t)
		b.old, b.closes = true, closes
		s := sendingStand(t, b, Config{})
		for range 2 {
			is(t, s.publish(`{"topic":"a","text":"b"}`, 200), `"ok"`, "ack", "state")
		}
		is(t, s.publish(`{"topic":"a","text":"b","content_type":"text/plain"}`, 409), `"needs_mqtt5"`, "kind")
		s.until([]string{"3.1.1 2"}, `SELECT version, links FROM mqtt_clients`)
	}
}

// The link ends by itself, or the broker ends it: the next message opens one.
func TestPublish_Link(t *testing.T) {
	b := newBroker(t)
	s := withFeed(sendingStand(t, b, Config{}))
	s.m.sender.idle = 100 * time.Millisecond
	s.publish(`{"topic":"a","text":"1"}`, 200)
	s.until([]string{"app"}, `SELECT ended_by FROM mqtt_links WHERE ended_at IS NOT NULL`)
	s.m.sender.idle = time.Hour
	s.publish(`{"topic":"a","text":"2"}`, 200)
	b.mu.Lock()
	for c := range b.subs {
		c.Close()
	}
	b.mu.Unlock()
	s.until([]string{"app", "broker"}, `SELECT ended_by FROM mqtt_links WHERE ended_at IS NOT NULL ORDER BY id`)
	is(t, s.publish(`{"topic":"a","text":"3"}`, 200), `"ok"`, "ack", "state")
	s.until([]string{"1 page 3"}, `SELECT COUNT(*), MAX(source), MAX(links) FROM mqtt_clients`)

	// No card in the feed, unlike an app, and the same name in the next run.
	s.app(4, "shop", options{})
	s.card("shop", func(any) bool { return true })
	s.settle()
	s.until([]string{"1"}, `SELECT COUNT(*) FROM events`)
	s.stop()
	if next := runStand(t, s.db, b, New(Config{Addr: "127.0.0.1:0", Publish: true})); next.m.sender.name != s.m.sender.name {
		t.Errorf("the name is %s, and was %s", next.m.sender.name, s.m.sender.name)
	}
}

func TestPublish_NoAnswer(t *testing.T) {
	t.Parallel()
	s := sendingStand(t, newBroker(t), Config{})
	began := time.Now()
	v := s.publish(`{"topic":"silent/a","text":"b"}`, 200)
	if took := time.Since(began); took < sendTime || took > sendTime+5*time.Second {
		t.Errorf("it took %s", took)
	}
	is(t, v, `{"state":"waiting","by":null,"ms":null,"code":null}`, "ack")
	is(t, v, `"b"`, "message", "text")
	is(t, s.publish(`{"topic":"a","text":"b"}`, 200), `"ok"`, "ack", "state")
}

func TestPublish_ManyAtOnce(t *testing.T) {
	bothWays(t, func(t *testing.T, s *stand) {
		var all sync.WaitGroup
		for n := range 30 {
			all.Go(func() {
				v, err := s.m.sendOut(t.Context(), outgoing{topic: fmt.Sprint("t/", n), content: fmt.Append(nil, n), qos: byte(n % 3)})
				if err != nil {
					t.Error(err)
					return
				}
				// Each answer is about its own message.
				is(t, v, fmt.Sprintf(`"%d"`, n), "message", "text")
				is(t, v, fmt.Sprintf(`"t/%d"`, n), "message", "topic")
			})
		}
		all.Wait()
	})
}
