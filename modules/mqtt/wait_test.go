package mqtt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

type waited struct {
	code int
	body string
}

// asking starts a wait and returns when it is under way.
func (s *stand) asking(query string) <-chan waited {
	s.t.Helper()
	done := make(chan waited, 1)
	go func() {
		code, body := s.wait(query)
		done <- waited{code, body}
	}()
	return done
}

func (w waited) json(t *testing.T) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(w.body), &v); err != nil {
		t.Fatalf("%v in %s", err, w.body)
	}
	return v
}

func TestWait(t *testing.T) {
	s := newStand(t)
	shop := s.app(5, "shop", options{})
	other := s.app(5, "other", options{})
	done := s.asking("topic=shop/%2B/created&client=shop&contains=1042&timeout=20s")
	shop.publish("shop/orders/created", `{"number": 1041}`, 1)
	shop.publish("shop/orders/gone", `{"number": 1042}`, 1)
	other.publish("shop/orders/created", `{"number": 1042}`, 1)
	select {
	case w := <-done:
		t.Fatalf("too early: %+v", w)
	case <-time.After(300 * time.Millisecond):
	}
	shop.publish("shop/orders/created", `{"number": 1042}`, 1)
	w := <-done
	if w.code != 200 {
		t.Fatalf("%+v", w)
	}
	v := w.json(t)
	is(t, v, `{"number":1042}`, "payload")
	is(t, v, `"shop"`, "client")
	is(t, v, `"shop/orders/created"`, "topic")
	is(t, v, `1`, "qos")
	is(t, v, `false`, "retain")

	// It came before the call, and a list has the newest in their order.
	_, body := s.wait("topic=shop/%23&count=2&timeout=5s")
	v = waited{body: body}.json(t)
	is(t, v, `"other"`, "data", 0, "client")
	is(t, v, `"shop"`, "data", 1, "client")
	if n := len(at(v, "data").([]any)); n != 2 {
		t.Errorf("%d messages", n)
	}
}

func TestWait_Payload(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "a", options{})
	for content, want := range map[string]string{"22.5": `22.5`, "on": `"on"`, `"x"`: `"x"`, "": `""`, "\xff\x00": `null`, `{"id":12345678901234567890}`: `{"id":12345678901234567890}`} {
		a.publish("t", content, 1)
		s.m.queue.Flush()
		code, body := s.wait("topic=t&timeout=5s")
		if code != 200 || !strings.Contains(body, `"payload":`+want) {
			t.Errorf("%q: %d %s", content, code, body)
		}
		if strings.Contains(body, `"base64":null`) == (content == "\xff\x00") {
			t.Errorf("%q: %s", content, body)
		}
	}
}

// An old message is not taken for the new one, unless since reaches it.
func TestWait_Since(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "a", options{})
	a.publish("t", "old", 1)
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_messages`)
	before := time.Now()
	if _, err := s.db.Exec(`UPDATE mqtt_messages SET at = at - 6000`); err != nil {
		t.Fatal(err)
	}
	for query, code := range map[string]int{
		"topic=t&timeout=50ms": 408,
		"topic=t&timeout=50ms&since=" + url.QueryEscape(before.Add(-time.Minute).Format(time.RFC3339Nano)): 200,
		"topic=t&timeout=50ms&since=" + url.QueryEscape(before.Format(time.RFC3339Nano)):                   408,
	} {
		if got, body := s.wait(query); got != code {
			t.Errorf("%s: %d %s", query, got, body)
		}
	}
	a.publish("t", "new", 1)
	if code, body := s.wait("topic=t&timeout=10s&since=" + url.QueryEscape(before.Format(time.RFC3339Nano))); code != 200 || !strings.Contains(body, `"new"`) {
		t.Errorf("%d %s", code, body)
	}
}

// Wrong is wrong at once: here any look at the store would be a crash, and the
// time is over before it begins.
func TestWait_BadParams(t *testing.T) {
	m := New(Config{Addr: "127.0.0.1:0"})
	s := &stand{t: t, m: m}
	for _, query := range []string{"x=1", "topic=", "topic=a&topic=b", "topic=a%23", "topic=a/%23/b", "topic=a%2B/b", "topic=$share/g/a", "count=0", "count=101", "count=x",
		"since=x", "timeout=x", "timeout=-1", "contains=" + strings.Repeat("x", maxName+1), "topic=%ff", "topic=%zz"} {
		if code, body := s.wait(query + "&timeout=1ns"); code != 400 {
			t.Errorf("%s: %d %s", query, code, body)
		}
		if code, body := s.wait(query); code != 400 {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
}

func TestWait_EndsWithTheServer(t *testing.T) {
	s := newStand(t)
	ctx, stop := context.WithCancel(context.Background())
	s.m.UntilContext(ctx)
	done := s.asking("topic=never&timeout=60s")
	stop()
	select {
	case w := <-done:
		if w.code != 408 {
			t.Errorf("%+v", w)
		}
	case <-time.After(10 * time.Second):
		t.Error("it waits on")
	}
}

// Slices of rows and of bytes lose nothing and keep the order.
func TestWait_Scan(t *testing.T) {
	s := newStand(t)
	run(t, s.db, `INSERT INTO mqtt_topics (id, project, name, count, first_at, last_at) VALUES (1, 'default', 't/a', 1, 1, 1), (2, 'default', 'u', 1, 1, 1)`)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), maxStored)
	for i := 1; i <= 2*sliceRows+500; i++ {
		body := []byte(fmt.Sprint("n", i, "."))
		if i%100 == 0 {
			body = append(big[:len(big)-len(body):len(big)-len(body)], body...)
		}
		if _, err := tx.Exec(`INSERT INTO mqtt_messages (id, topic_id, n, at, by, qos, retain, kind, size, body) VALUES (?, ?, ?, ?, 'link', 0, 0, 'text', ?, ?)`, i*3, 1+i%2, i, i, len(body), body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f      waitFilter
		newest bool
		count  int
		want   string
	}{
		{waitFilter{topic: "t/+"}, true, 3, "[7500 7494 7488]"},
		{waitFilter{topic: "t/a"}, false, 3, "[6 12 18]"},
		{waitFilter{contains: "n2."}, true, 9, "[6]"},
		{waitFilter{contains: "n2300."}, false, 9, "[6900]"},
		{waitFilter{contains: "00.", from: 2000}, true, 9, "[7500 7200 6900 6600 6300 6000]"},
		{waitFilter{contains: "N2."}, true, 9, "[]"},
		{waitFilter{project: "other"}, true, 9, "[]"},
		{waitFilter{client: "nobody"}, true, 9, "[]"},
	} {
		got, err := s.m.scan(context.Background(), c.f, 0, 1<<40, c.newest, c.count)
		if err != nil || fmt.Sprint(got) != c.want {
			t.Errorf("%+v: %v %v", c, got, err)
		}
	}
}

func TestMCP_Problems(t *testing.T) {
	s := newStand(t).missing()
	shop := s.app(5, "shop", options{})
	shop.publish("admin/password", "hunter2", 1)
	s.app(5, "door", options{willTopic: "door/password", will: "hunter2"}).c.Close()
	s.until([]string{"3"}, `SELECT COUNT(*) FROM mqtt_problems`)
	s.call("POST", "problems/mute", `{"key":"will","muted":true}`, 200)
	v := s.ask("mqtt_problems", nil)
	is(t, v, `"refused"`, "problems", 0, "kind")
	is(t, v, `"not authorized"`, "problems", 0, "code_means")
	is(t, v, `3`, "total")
	is(t, v, `true`, "port", "listening")
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), "hunter2") || !strings.Contains(string(raw), `"muted":true`) {
		t.Errorf("the answer is %s", raw)
	}
	is(t, s.ask("mqtt_problems", map[string]any{"client": "door"}), `1`, "total")
	is(t, s.ask("mqtt_problems", map[string]any{"client": "nobody"}), `[]`, "problems")
	if _, failed := s.tool("mqtt_problems", map[string]any{"kind": "x"}); !strings.Contains(failed, "no_answer") {
		t.Errorf("an unknown kind: %q", failed)
	}
}

// A will is cut when it is recorded: no half of a secret at its end.
func TestMCP_ProblemsCutSecret(t *testing.T) {
	s := newStand(t)
	s.app(5, "gate", options{willTopic: "gate/state", will: strings.Repeat("x", maxStart-20) + " ghp_" + "abcdEFGH1234ijklMNOP5678qrstUVWX9012"}).c.Close()
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_problems`)
	raw, _ := json.Marshal(s.ask("mqtt_problems", nil))
	if strings.Contains(string(raw), "ghp_") || !strings.Contains(string(raw), "xxx") {
		t.Errorf("the answer is %s", raw)
	}
}

func TestMCP_Wait(t *testing.T) {
	s := newStand(t)
	shop := s.app(5, "shop", options{})
	shop.publish("t", "zero", 1)
	cursor := at(s.ask("mqtt_messages", nil), "cursor")
	for _, text := range []string{"one", "two"} {
		shop.publish("t", text, 1)
	}
	for _, text := range []string{"one", "two"} {
		v := s.ask("mqtt_wait", map[string]any{"topic": "#", "since": cursor})
		is(t, v, fmt.Sprintf("%q", text), "messages", 0, "text")
		is(t, v, `"ok"`, "messages", 0, "ack", "state")
		is(t, v, `false`, "timed_out")
		cursor = at(v, "cursor")
	}
	v := s.ask("mqtt_wait", map[string]any{"topic": "t", "since": cursor, "timeout_sec": 1})
	is(t, v, `true`, "timed_out")
	is(t, v, fmt.Sprintf("%q", cursor), "cursor")
	v = s.ask("mqtt_wait", map[string]any{"timeout_sec": 1}) // what is there does not count
	is(t, v, `true`, "timed_out")
	is(t, v, fmt.Sprintf("%q", cursor), "cursor")
	for _, in := range []map[string]any{{"since": "message-x"}, {"since": "yesterday"}, {"topic": "a#"}} {
		if _, failed := s.tool("mqtt_wait", in); failed == "" {
			t.Errorf("%v is taken", in)
		}
	}
}
