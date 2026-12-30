package http_test

import (
	"net/http"
	"strings"
	"testing"
)

// messages of the events of an answer, in its order.
func messages(body map[string]any) string {
	rows, ok := body["data"].([]any)
	if !ok {
		rows = []any{body}
	}
	var out []string
	for _, r := range rows {
		p, _ := r.(map[string]any)["payload"].(map[string]any)
		m, _ := p["message"].(string)
		out = append(out, m)
	}
	return strings.Join(out, " ")
}

func TestEvents_Conditions(t *testing.T) {
	a := newFullTestingAPI(t)
	cursor := a.cursor()
	for _, m := range []string{"a", "b", "c", "d"} {
		a.send("monolog", "shop", `{"message":"`+m+`","level_name":"ERROR","channel":"pay","context":{"order":"no-`+m+`"}}`)
		a.send("monolog", "blog", `{"message":"x`+m+`","level_name":"INFO","channel":"app"}`)
	}
	a.send("sms", "crm", `{"message":"s","to":"+100"}`)

	list := func(want string, more bool, query ...string) map[string]any {
		t.Helper()
		code, body := a.get("/api/events", query...)
		meta, _ := body["meta"].(map[string]any)
		if code != 200 || messages(body) != want || meta["has_more"] != more || meta["incomplete"] != nil {
			t.Errorf("%v: %d %q %v, want %q", query, code, messages(body), meta, want)
		}
		return body
	}
	list("d c b a", false, "where[level]", "error")
	list("d c", true, "where[level]", "error", "limit", "2")
	list("b a", false, "where[level]", "error", "limit", "2", "offset", "2")
	list("d b", false, "where[level]", "error", "match", "no-[bd]")
	list("c", false, "search", "ORDER no-c")
	list("a b", true, "where[channel]", "p*", "order", "oldest", "since", cursor, "limit", "2")
	list("", false, "where[level]", "error", "type", "sms")
	list("", false, "where[level]", "error", "where[to]", "x")
	list("s d c b a", false, "project", "shop", "project", "crm")
	list("s", false, "type", "sms", "type", "sentry")

	// The page of the oldest goes on past the events that do not match.
	body := list("a", true, "where[level]", "error", "order", "oldest", "since", cursor, "limit", "1")
	list("b", true, "where[level]", "error", "order", "oldest", "limit", "1", "since", body["meta"].(map[string]any)["cursor"].(string))

	first := body["data"].([]any)[0].(map[string]any)
	if first["summary"] != "ERROR pay: a" || first["fields"].(map[string]any)["channel"] != "pay" {
		t.Errorf("summary and fields of a list: %v", first)
	}
	if _, one := a.get("/api/event/" + first["uuid"].(string)); one["summary"] != "ERROR pay: a" || one["fields"] == nil {
		t.Errorf("of one event: %v", one)
	}

	wait := func(want string, query ...string) {
		t.Helper()
		if code, body := a.get("/api/events/wait", append(query, "type", "*", "timeout", "50ms")...); code != 200 || messages(body) != want {
			t.Errorf("wait %v: %d %v, want %q", query, code, body, want)
		}
	}
	wait("d", "where[level]", "error")
	wait("c d", "where[level]", "error", "count", "2")
	wait("a b", "where[level]", "error", "count", "2", "order", "oldest", "since", cursor)
	wait("b", "match", "(?<=no-)b", "q", "order")
	wait("s", "project", "crm", "project", "nope")
	if code, body := a.get("/api/events/wait", "type", "sms", "where[to]", "+200", "timeout", "50ms"); code != http.StatusRequestTimeout || body["kind"] != "timeout" {
		t.Errorf("no match: %d %v", code, body)
	}

	// Nested quantifiers: a bad request, in a list and in a wait.
	a.send("sms", "crm", `{"message":"`+strings.Repeat("a", 60)+`!"}`)
	for path, order := range map[string]string{"/api/events": "newest", "/api/events/wait": "oldest"} {
		code, body := a.get(path, "type", "sms", "match", `(?=a)(a+)+$`, "order", order)
		if m, _ := body["message"].(string); code != 400 || !strings.Contains(m, "takes too long") || body["kind"] != "limit_exceeded" {
			t.Errorf("%s %s, a slow pattern: %d %v", path, order, code, body)
		}
		for _, bad := range [][]string{{"where", "x"}, {"where[nope]", "x"}, {"where[level]", ""}, {"search", `""`}, {"match", "("}, {"search", "a", "match", "b"}} {
			if code, body := a.get(path, append(bad, "type", "sms")...); code != 400 || body["kind"] != "invalid_argument" {
				t.Errorf("%s %v: %d %v, want 400", path, bad, code, body)
			}
		}
	}
}
