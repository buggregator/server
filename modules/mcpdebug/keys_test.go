package mcpdebug

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// nowhere checks that no table has the key.
func (s *stand) nowhere(key string) {
	s.t.Helper()
	s.m.rec.queue.Flush()
	for _, where := range []string{"mcp_parts|body", "mcp_calls|name || args_start || answer_start || error || progress_text || protocol", "mcp_lists|items",
		"mcp_servers|target || title || version || protocol || instructions || capabilities"} {
		table, columns, _ := strings.Cut(where, "|")
		rows, err := s.m.texts(s.t.Context(), `SELECT `+columns+` FROM `+table+` WHERE instr(`+columns+`, ?) > 0`, key)
		if err != nil {
			s.t.Fatal(err)
		}
		for _, row := range rows {
			s.t.Errorf("%s has the key: %.300s", table, row)
		}
	}
}

// What an agent's server repeats of the agent's key is not stored, whatever the
// key looks like, and the agent gets the answer as it was.
func TestForward_KeyRepeated(t *testing.T) {
	basic := func(pair string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(pair)) }
	for _, tt := range []struct{ header, value, key string }{
		{"Authorization", "Bearer zebra-4417/quartz", "zebra-4417/quartz"},
		{"Authorization", "Bearer zq7", "zq7"},
		{"Authorization", "zebraquartz", "zebraquartz"},
		{"Authorization", `Token token="zq7", nonce="abc"`, "zq7"},
		{"Authorization", basic("me:zq"), "zq"},
		{"X-Api-Key", "90417", "90417"},
		{"Cookie", "lang=en; session_token=zq7", "zq7"},
		{"X-Shop", "zebra quartz 9", "zebra quartz 9"},
	} {
		answers := map[string]string{
			"text":     `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"you are KEY, hi"}]}}`,
			"tool":     `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"no: KEY"}],"structuredContent":{"a":"KEY"}}}`,
			"error":    `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"bad KEY","data":["KEY"]}}`,
			"question": `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":{"message":"is it KEY?"}}}}}`,
			"page":     `<p>KEY is not allowed</p>`,
			"long":     `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"KEY ` + strings.Repeat("x ", maxKept/2) + `"}]}}`,
			"stream": "data: " + `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":7,"progress":1,"message":"with KEY"}}` + "\n\n" +
				"data: " + `{"jsonrpc":"2.0","method":"notifications/message","params":{"logger":"KEY","data":{"k":"KEY"}}}` + "\n\n" + "data: " + okAnswer + "\n\n",
		}
		for name, answer := range answers {
			answer = strings.ReplaceAll(answer, "KEY", tt.key)
			s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
				if name == "stream" {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				if name == "page" {
					w.WriteHeader(403)
				}
				_, _ = io.WriteString(w, answer)
			})
			if _, got := s.post(callOrders, tt.header, tt.value); got != answer {
				t.Errorf("%s: the agent got another answer", name)
			}
			s.nowhere(tt.key)
			if t.Failed() {
				t.Fatalf("%s: %s, answer %q", tt.header, tt.value, name)
			}
		}
		s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
			answerJSONBody(w, 200, strings.ReplaceAll(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"one","description":"for KEY","inputSchema":{"properties":{"password":{"type":"string"}}}}],
				"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"n","title":"of KEY"}}}}`, "KEY", tt.key))
		})
		s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, tt.header, tt.value)
		s.nowhere(tt.key)
		tool := s.list("servers/" + s.id() + "/tools")[0]
		check(t, tool, "for ***", "description")
		check(t, tool, "string", "input_schema", "properties", "password", "type")
	}
}

// The key in the address of the server, and one that came with a message of the
// old transport while the answer is on the stream.
func TestForward_KeyRepeatedElsewhere(t *testing.T) {
	up := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
		answerJSONBody(w, 200, strings.ReplaceAll(okAnswer, "two", "zq7 pw9"))
	})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: strings.Replace(up, "://", "://me:pw9@", 1) + "/?api_key=zq7"}}})
	s.post(callOrders)
	check(t, s.call(), "*** *** orders", "answer", "text")

	u := oldServer(t, func(*http.Request) string { return "/messages/?session_id=s%201" }, func(_ string, say func(string)) { say(strings.ReplaceAll(okAnswer, "two", "zq7")) })
	s = newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}}})
	a := s.connect()
	a.key = "Bearer zq7"
	a.post(callOrders, 202)
	a.event()
	s.until(stateOK)
	check(t, s.call(), "*** orders", "answer", "text")
}

// An agent still holds a stream of the old transport while the person gives
// the server another address: what comes on it is not about the new one.
func TestOldSSE_AddressChanged(t *testing.T) {
	u := oldServer(t, func(*http.Request) string { return "/messages/?session_id=s%201" }, func(body string, say func(string)) {
		if strings.Contains(body, "tools/list") {
			say(`{"jsonrpc":"2.0","id":1,"result":{"tools":[` + findOrders + `]}}`)
		} else {
			say(okAnswer)
		}
	})
	s := newStand(t, Config{})
	s.put("shop", fmt.Sprintf(`{"url":%q}`, u), 200)
	a := s.connect()
	a.post(callOrders, 202)
	a.event()
	s.until(stateOK)
	check(t, s.api("GET", "servers/"+s.id(), 200), "sse", "transport")

	s.put("shop", fmt.Sprintf(`{"url":%q}`, upstream(t, newFake().ServeHTTP)), 200)
	a.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 202)
	a.event()
	for end := time.Now().Add(5 * time.Second); s.count(`SELECT COUNT(*) FROM mcp_lists`) == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s.m.rec.queue.Flush()
	}
	card := s.api("GET", "servers/"+s.id(), 200)
	check(t, card, "http", "transport")
	check(t, card, nil, "tools")
	check(t, s.refresh(`{}`, 200), 2, "lists", "tools", "count")
}
