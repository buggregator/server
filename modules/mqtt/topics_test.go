package mqtt

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

func (s *stand) topicID(name string) string {
	s.t.Helper()
	return s.rows(`SELECT id FROM mqtt_topics WHERE name = ?`, name)[0]
}

func TestAPI_Topics(t *testing.T) {
	s := newStand(t)
	a := s.app(5, "greenhouse-1", options{user: "shop", password: "geheim"})
	a.publish("home/1", "1", 1)
	a.publish("home/1/climate", `{"temperature":21}`, 1)
	a.publish("home/1/climate", `{"temperature":22.4}`, 1)
	a.publish("home/1/lamp", "on "+strings.Repeat("x", 300), 0)
	a.send(publishBytes(5, "home/10/lamp", "50%", 1, 7, 1))
	a.want(mqttwire.Puback)
	a.publish("home/1_lamp", "off", 1)
	a.publish("home/1/", "2", 1)

	all := s.api("GET", "topics", 200)
	is(t, all, `{"total":6,"more":false}`, "meta")
	for query, want := range map[string]string{
		"":                         "home/1 home/1/ home/1/climate home/1/lamp home/10/lamp home/1_lamp",
		"order=name&project=other": "",
		"project=default&limit=2":  "home/1 home/1/",
		"under=home/1":             "home/1 home/1/ home/1/climate home/1/lamp",
		"under=home/1&q=LAMP":      "home/1/lamp",
		"q=22.4":                   "home/1/climate",
		"q=21":                     "", // not the last value
		"q=50%25":                  "home/10/lamp",
		"q=1_":                     "home/1_lamp",
	} {
		if got := names(s.api("GET", "topics?"+query, 200), "name"); got != want {
			t.Errorf("?%s: %q, want %q", query, got, want)
		}
	}
	is(t, s.api("GET", "topics?limit=2", 200), `{"total":6,"more":true}`, "meta")
	climate := at(all, "data", 2)
	for name, want := range map[string]string{"count": "2", "per_minute": "2", "retained": "false", "qos": "1"} {
		is(t, climate, want, name)
	}
	is(t, climate, `"{\"temperature\":22.4}"`, "last", "start")
	is(t, climate, `"json"`, "last", "kind")
	is(t, climate, `"greenhouse-1"`, "last", "client")
	is(t, all, `true`, "data", 4, "retained")
	if n := len(at(all, "data", 3, "last", "start").(string)); n != tickStart {
		t.Errorf("the list has %d characters of a content", n)
	}
	if n := len(at(s.api("GET", "topics/"+s.topicID("home/1/lamp"), 200), "topic", "last", "start").(string)); n != 303 {
		t.Errorf("a topic has %d characters of its last content", n)
	}
	if strings.Contains(fmt.Sprint(all), "geheim") {
		t.Error("the password is shown")
	}
}

// The list is read in slices, and none is lost between two.
func TestAPI_ManyTopics(t *testing.T) {
	s := newStand(t)
	if _, err := s.db.Exec(`WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < ?)
		INSERT INTO mqtt_topics (project, name, first_at, last_at) SELECT CASE n % 2 WHEN 0 THEN 'default' ELSE 'other' END, printf('t/%05d', n / 2), 1, 1 FROM k`, 2*sliceRows+100); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{"limit=10000": 2*sliceRows + 100, "": usualTopics, "limit=1000": sliceRows, "limit=999": sliceRows - 1, "project=other": sliceRows + 50} {
		v := s.api("GET", "topics?"+query, 200)
		got, last := map[any]bool{}, ""
		for _, topic := range at(v, "data").([]any) {
			got[at(topic, "id")] = true
			if name := at(topic, "name").(string); name < last {
				t.Fatalf("?%s: %s after %s", query, name, last)
			} else {
				last = name
			}
		}
		total := 2*sliceRows + 100
		if query == "project=other" {
			total = want
		}
		if len(got) != want || at(v, "meta", "total") != float64(total) || at(v, "meta", "more") != (want < total) {
			t.Errorf("?%s: %d topics, %v", query, len(got), at(v, "meta"))
		}
	}
}

func TestAPI_Topic(t *testing.T) {
	s := newStand(t)
	listener := s.app(4, "listener", options{})
	listener.subscribe("t")
	a, b := s.app(4, "a", options{}), s.app(4, "b", options{willTopic: "t", will: "offline"})
	a.publish("t", `{"old":1}`, 1)
	a.publish("t", `{"note":"text","list":[1],"on":true,"deep":{"t":1.5,"deeper":{"x":"7"}},"none":null}`, 1)
	b.publish("t", `{"on":false}`, 1)
	b.c.Close()
	for range 4 {
		listener.want(mqttwire.Publish)
	}
	s.until([]string{"4"}, `SELECT COUNT(*) FROM mqtt_messages`)
	one := s.api("GET", "topics/"+s.topicID("t"), 200)
	is(t, one, `"t"`, "topic", "name")
	is(t, one, `["","on","deep.t","deep.deeper.x","old"]`, "numbers")
	is(t, one, `"listener"`, "listeners", 0, "client")
	is(t, one, `false`, "listeners_more")
	is(t, one, fmt.Sprintf(`[{"client":"a","client_id":%s,"source":"app","by":"link","count":2},{"client":"b","client_id":%[2]s,"source":"app","by":"link","count":1},{"client":"b","client_id":%[2]s,"source":"app","by":"will","count":1}]`,
		s.id("a"), s.id("b")), "senders")

	list := s.api("GET", "topics/"+s.topicID("t")+"/messages", 200)
	is(t, list, fmt.Sprintf(`{"client":"b","client_id":%s,"source":"app","by":"will","sure":true}`, s.id("b")), "data", 0, "from")
	is(t, list, `"offline"`, "data", 0, "text")
	if _, err := s.db.Exec(`UPDATE mqtt_packets SET sure = 0 WHERE dir = 'down'`); err != nil {
		t.Fatal(err)
	}
	list = s.api("GET", "topics/"+s.topicID("t")+"/messages", 200)
	is(t, list, `false`, "data", 0, "from", "sure")
	is(t, list, `true`, "data", 1, "from", "sure")
}

func TestAPI_Messages(t *testing.T) {
	s := newStand(t)
	listener := s.app(4, "listener", options{})
	listener.subscribe("t")
	a := s.app(4, "a", options{})
	for i := range 5 {
		a.publish("t", fmt.Sprintf("Value %d", i), 1)
		listener.want(mqttwire.Publish)
	}
	a.publish("other", "Value 9", 1)
	a.publish("bytes", "\x00\x01a", 1)
	path := "topics/" + s.topicID("t") + "/messages"
	s.until([]string{"5"}, `SELECT COUNT(*) FROM mqtt_messages WHERE heard = 1`)

	first := s.api("GET", path+"?limit=2", 200)
	if got := names(first, "text"); got != "Value 4 Value 3" {
		t.Errorf("newest: %s", got)
	}
	is(t, first, `true`, "meta", "has_more")
	for name, want := range map[string]string{"topic": `"t"`, "topic_id": s.topicID("t"), "qos": "1", "retain": "false", "kind": `"text"`, "size": "7",
		"truncated": "false", "base64": "null", "heard": "1"} {
		is(t, first, want, "data", 0, name)
	}
	second := s.api("GET", fmt.Sprintf("%s?limit=3&before=%.0f", path, at(first, "meta", "next")), 200)
	if got := names(second, "text"); got != "Value 2 Value 1 Value 0" {
		t.Errorf("before: %s", got)
	}
	is(t, second, `{"next":null,"has_more":false}`, "meta")
	oldest := at(second, "data", 2, "id")
	newer := s.api("GET", fmt.Sprintf("%s?limit=2&after=%.0f", path, oldest), 200)
	if got := names(newer, "text"); got != "Value 2 Value 1" || at(newer, "meta", "next") != at(newer, "data", 0, "id") {
		t.Errorf("after: %s, %v", got, at(newer, "meta"))
	}
	for query, want := range map[string]string{"q=value+3": "Value 3", "q=Value&limit=2": "Value 4 Value 3", "q=9": "", "q=%25": "", "after=0&q=e+1": "Value 1"} {
		if got := names(s.api("GET", path+"?"+query, 200), "text"); got != want {
			t.Errorf("?%s: %q, want %q", query, got, want)
		}
	}
	one := s.api("GET", fmt.Sprintf("messages/%.0f", oldest), 200)
	is(t, one, `"Value 0"`, "text")
	raw := s.api("GET", "topics/"+s.topicID("bytes")+"/messages", 200)
	is(t, raw, `"AAFh"`, "data", 0, "base64")
	is(t, raw, `null`, "data", 0, "text")
	is(t, s.api("GET", "topics/"+s.topicID("bytes")+"/messages?q=a", 200), `[]`, "data")
}

// Long contents: a page ends early and says so, no message is left out.
func TestAPI_MessagesAreLong(t *testing.T) {
	s := newStand(t)
	s.app(4, "a", options{}).publish("t", "x", 1)
	topic := s.topicID("t")
	if _, err := s.db.Exec(`WITH RECURSIVE k(n) AS (SELECT 2 UNION ALL SELECT n + 1 FROM k WHERE n < 34)
		INSERT INTO mqtt_messages (topic_id, n, at, by, qos, retain, kind, size, body)
		SELECT ?, n, 1, 'unknown', 0, 0, 'text', ?, CAST(printf('%06d', n) || replace(hex(zeroblob(?)), '0', 'x') AS BLOB) FROM k`, topic, maxStored, maxStored/2-3); err != nil {
		t.Fatal(err)
	}
	for _, order := range []string{"before", "after"} {
		got, pages, next := map[any]bool{}, 0, ""
		for more := true; more; pages++ {
			page := s.api("GET", "topics/"+topic+"/messages?limit=500"+next, 200)
			for _, m := range at(page, "data").([]any) {
				got[at(m, "id")] = true
			}
			if more = at(page, "meta", "has_more") == true; more {
				next = fmt.Sprintf("&%s=%.0f", order, at(page, "meta", "next"))
				if order == "after" && pages == 0 {
					next = "&after=0"
				}
			}
		}
		if len(got) != 34 || pages < 3 {
			t.Errorf("%s: %d messages on %d pages", order, len(got), pages)
		}
	}
	is(t, s.api("GET", "topics/"+topic+"/messages?q=000002", 200), `"unknown"`, "data", 0, "from", "by")
}

func TestAPI_Numbers(t *testing.T) {
	s := newStand(t)
	s.app(4, "a", options{}).publish("t", "x", 1)
	topic := s.topicID("t")
	now := time.Now().UnixMilli() / 6000 * 6000 // the start of a step of the hour
	fill := func(list ...any) {
		t.Helper()
		if _, err := s.db.Exec(`DELETE FROM mqtt_messages`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(list); i += 2 {
			body := list[i+1].(string)
			kind, _ := describe([]byte(body), int64(len(body)))
			if _, err := s.db.Exec(`INSERT INTO mqtt_messages (topic_id, n, at, by, qos, retain, kind, size, body) VALUES (?, ?, ?, 'link', 0, 0, ?, ?, ?)`,
				topic, i+1, now+int64(list[i].(int)), kind, len(body), []byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// check wants the points with their seconds from now on.
	check := func(query, from, mode, points string) {
		t.Helper()
		v := s.api("GET", "topics/"+topic+"/numbers?"+query, 200)
		start, _ := time.Parse(time.RFC3339, at(v, "from").(string))
		until, _ := time.Parse(time.RFC3339, at(v, "until").(string))
		got := fmt.Sprint(start.UnixMilli() - now)
		if until.Sub(start) == time.Minute {
			got = "1m"
		}
		if got != from {
			t.Errorf("?%s: from %s, want %s", query, got, from)
		}
		is(t, v, mode, "data", 0, "mode")
		is(t, v, `"t"`, "data", 0, "lines", 0, "topic")
		for _, p := range at(v, "data", 0, "lines", 0, "points").([]any) {
			p.([]any)[0] = p.([]any)[0].(float64) - float64(now/1000)
		}
		is(t, v, points, "data", 0, "lines", 0, "points")
	}

	fill(-90_000, `{"t":1}`, -80_000, `{"t":2}`, -70_000, `{"u":9}`, -20_000, `{"t":5}`, -19_900, `{"t":9}`, -19_500, `{"t":"7"}`, -10_000, `{"t":[3]}`, -5000, `{"t":4,"d":{"x":1}}`)
	check("field=t&range=1m", "1m", `"line"`, `[[-80,2,2,2,null],[-20,7,5,9,null],[-5,4,4,4,null]]`)
	check("field=d.x&range=1m", "1m", `"line"`, `[[-5,1,1,1,null]]`)
	check("field=no&range=1m", "1m", `"line"`, `[]`)
	check("field=t&range=1h", "-90000", `"line"`, `[[-90,1,1,1,null],[-84,2,2,2,null],[-24,7,5,9,null],[-6,4,4,4,null]]`)
	is(t, s.api("GET", "topics/"+topic+"/numbers?range=1h", 200), `6`, "step_s")
	is(t, s.api("GET", "topics/"+topic+"/numbers?range=15m", 200), `2`, "step_s")
	is(t, s.api("GET", "topics/"+topic+"/numbers", 200), `1`, "step_s")

	fill(-9000, "ON", -8000, "off", -7000, "other", -6000, "3.5")
	check("range=1m", "-9000", `"step"`, `[[-9,1,1,1,"ON"],[-8,0,0,0,"off"],[-6,3.5,3.5,3.5,null]]`)
	fill()
	check("range=1m", "1m", `"line"`, `[]`)
}

func TestValues(t *testing.T) {
	for body, want := range map[string]string{
		"22.4": "=22.4", " -1e3 ": "=-1000", "Open": "=1(Open)", "hello": "", "1e999": "", "Infinity": "", "0x10": "", `"on"`: "=1(on)",
		`{"a.b":1,"a":{"b":2,"c":[{"d":3}]},"e":1e999,"f":4}`: "a.b=1 a.b=2 f=4",
		"[1,2]": "", `{"a":1`: "", "": "",
	} {
		kind, _ := describe([]byte(body), int64(len(body)))
		got := []string{}
		kept{kind: kind, body: []byte(body)}.values(func(field string, v reading) bool {
			text := fmt.Sprintf("%s=%v", field, v.v)
			if v.word != "" {
				text += "(" + v.word + ")"
			}
			got = append(got, text)
			return true
		})
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
	// What is very deep is skipped, and what comes after it is not.
	for depth, want := range map[int]string{400: "1 2", 9998: "2"} {
		deep := `{"a":` + strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth) + `,"b":2}`
		if !json.Valid([]byte(deep)) {
			t.Fatal("not valid")
		}
		got := []string{}
		kept{kind: "json", body: []byte(deep)}.values(func(_ string, v reading) bool {
			got = append(got, fmt.Sprint(v.v))
			return true
		})
		if strings.Join(got, " ") != want {
			t.Errorf("%d deep: %q, want %q", depth, got, want)
		}
	}
}

func TestAPI_TopicErrors(t *testing.T) {
	s := newStand(t)
	s.app(4, "a", options{}).publish("t", "1", 1)
	long := url.QueryEscape(strings.Repeat("x", maxFind+1))
	for path, code := range map[string]int{
		"topics?limit=0": 400, "topics?order=size": 400, "clients?order=name": 400, "clients?order=loud&before=x": 400, "topics?x=1": 400, "topics?q=" + long: 400, "topics/x": 400, "topics/99": 404, "topics/1?x=1": 400,
		"topics/99/messages": 404, "topics/1/messages?limit=x": 400, "topics/1/messages?before=1&after=1": 400, "topics/1/messages?after=-1": 400,
		"topics/1/messages?q=" + long: 400, "topics/99/numbers": 404, "topics/1/numbers?range=2m": 400, "messages/99": 404, "messages/x": 400,
	} {
		if v := s.api("GET", path, code); at(v, "message") == nil || at(v, "kind") == nil {
			t.Errorf("%s: %v", path, v)
		}
	}
	s.api("DELETE", "messages", 200)
	s.api("GET", "messages/1", 404)
}
