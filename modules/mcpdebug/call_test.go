package mcpdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// heard is a message that reached the server.
type heard struct {
	ID     json.RawMessage
	Method string
	Params map[string]any
	Result map[string]any
	Error  map[string]any
	header http.Header
}

// toolServer is a fakeMCP whose calls on answers.
type toolServer struct {
	*fakeMCP
	on func(w http.ResponseWriter, r *http.Request, h heard)

	mu  sync.Mutex
	got []heard // but what fakeMCP answers
}

func newToolServer(legacy bool, on func(w http.ResponseWriter, r *http.Request, h heard)) *toolServer {
	f := newFake()
	f.legacy = legacy
	return &toolServer{fakeMCP: f, on: on}
}

func (f *toolServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	var h heard
	_ = json.Unmarshal(body, &h)
	if r.Method != http.MethodPost || !isCall(h.Method) && h.Method != "" && h.Method != "notifications/cancelled" {
		f.fakeMCP.ServeHTTP(w, r)
		return
	}
	h.header = r.Header.Clone()
	f.mu.Lock()
	f.got = append(f.got, h)
	f.mu.Unlock()
	if !isCall(h.Method) {
		w.WriteHeader(202)
		return
	}
	f.on(w, r, h)
}

// calls are the messages of a method the server got, "" for answers.
func (f *toolServer) calls(method string) []heard {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(f.got), func(h heard) bool { return h.Method != method })
}

func (h heard) answer(w http.ResponseWriter, result string) {
	answerJSONBody(w, 200, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, h.ID, result))
}

// say sends a message on a stream.
func say(w http.ResponseWriter, format string, args ...any) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: "+format+"\n\n", args...)
	w.(http.Flusher).Flush()
}

const fine = `{"content":[{"type":"text","text":"fine"}]}`

func fineAnswer(w http.ResponseWriter, _ *http.Request, h heard) { h.answer(w, fine) }

// send posts to the API.
func (s *stand) send(path, body string, want int) map[string]any {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", "/api/mcp/"+path, body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		s.t.Fatal(err)
	}
	if resp.StatusCode != want {
		s.t.Fatalf("%s %s: %d %v, want %d", path, body, resp.StatusCode, v, want)
	}
	return v
}

// pay calls pay_order from the form.
func (s *stand) pay(want int) map[string]any {
	s.t.Helper()
	return s.send("call", fmt.Sprintf(`{"server":%q,"tool":"pay_order","arguments":{"id":7},"confirm":true}`, s.id()), want)
}

// added is a stand with a server the person added, and may delete.
func added(t *testing.T, h http.HandlerFunc) *stand {
	t.Helper()
	s := newStand(t, Config{})
	s.put("shop", fmt.Sprintf(`{"url":"%s/mcp"}`, upstream(t, h)), 200)
	return s
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// noneOpen checks that an ended call gives its place back.
func (s *stand) noneOpen() {
	s.t.Helper()
	eventually(s.t, "no call is open", func() bool {
		s.m.own.mu.Lock()
		defer s.m.own.mu.Unlock()
		return len(s.m.own.open) == 0 && s.m.own.places == 0
	})
}

func bothVersions(t *testing.T, test func(t *testing.T, legacy bool)) {
	t.Run("modern", func(t *testing.T) { test(t, false) })
	t.Run("legacy", func(t *testing.T) { test(t, true) })
}

func TestCall_AndRepeat(t *testing.T) {
	bothVersions(t, func(t *testing.T, legacy bool) {
		goOn := make(chan struct{}, 4)
		f := newToolServer(legacy, func(w http.ResponseWriter, _ *http.Request, h heard) {
			say(w, `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%v,"progress":1,"total":2,"message":"half"}}`, at(h.Params, "_meta", "progressToken"))
			<-goOn
			say(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, h.ID, fine)
		})
		s := shop(t, f.ServeHTTP)
		s.refresh(`{}`, 200)
		list := s.api("GET", "servers/"+s.id()+"/tools", 200)
		check(t, list, map[string]any{"can": true, "why_not": nil, "key": "none"}, "call")
		check(t, list, true, "data", 0, "confirm")

		got := s.pay(202)
		id := at(got, "call", "id").(string)
		check(t, got, "running", "call", "state")
		check(t, got, "form", "call", "source")
		check(t, got, "pay_order", "call", "name")
		eventually(t, "progress", func() bool { return at(s.call(), "call", "progress", "message") == "half" })
		goOn <- struct{}{}
		s.until("ok")
		call := s.call()
		check(t, call, map[string]any{"id": 7}, "request", "arguments")
		check(t, call, "fine", "answer", "text")
		check(t, call, nil, "client")
		check(t, call, map[string]any{"can": true, "why_not": nil, "key": "none", "destructive": true, "arguments": "whole"}, "repeat")

		// As it was, and with other arguments.
		check(t, s.send("repeat", fmt.Sprintf(`{"call_id":%q}`, id), 409), "confirm_required", "reason")
		goOn <- struct{}{}
		check(t, s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true}`, id), 202), "repeat", "call", "source")
		s.until("ok")
		goOn <- struct{}{}
		s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true,"arguments":{"id":8}}`, id), 202)
		s.until("ok")
		s.noneOpen()

		sent := f.calls("tools/call")
		if len(sent) != 3 {
			t.Fatalf("the server got %d calls", len(sent))
		}
		for i, want := range []int{7, 7, 8} {
			check(t, sent[i].Params, map[string]any{"id": want}, "arguments")
			check(t, sent[i].Params, "pay_order", "name")
			name, version := "pay_order", modern
			if legacy {
				name, version = "", "2025-06-18"
			}
			if h := sent[i].header; h.Get("Mcp-Name") != name || h.Get("Mcp-Protocol-Version") != version {
				t.Errorf("headers: %v", h)
			}
			if !legacy {
				check(t, sent[i].Params, map[string]any{"elicitation": map[string]any{}}, "_meta", "io.modelcontextprotocol/clientCapabilities")
			}
		}
		if f.fakeMCP.mu.Lock(); legacy && f.heard[len(f.heard)-1] != "DELETE s1" {
			t.Errorf("the session is left: %v", f.heard)
		}
		f.fakeMCP.mu.Unlock()
	})
}

// A server speaks both protocols, its last agent only the older one: a person
// calls in the newer.
func TestCall_OlderAgent(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if strings.Contains(string(body), `"initialize"`) {
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}}`)
			return
		}
		f.ServeHTTP(w, r)
	})
	for range 2 {
		s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_orders"}}`, "Mcp-Protocol-Version", "2025-11-25")
		check(t, s.list("servers")[0], "2025-11-25", "protocol")
		s.pay(202)
		s.until("ok")
		s.noneOpen()
		check(t, s.call(), modern, "protocol")
	}
}

// What a person calls is never taken for a call of an agent.
func TestCall_NotTheAgents(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	s := shop(t, f.ServeHTTP)
	s.refresh(`{}`, 200)
	s.post(callOrders, "Mcp-Method", "tools/call")
	s.send("call", fmt.Sprintf(`{"server":%q,"tool":"find_orders","confirm":true}`, s.id()), 202)
	s.until("ok")
	s.noneOpen()

	check(t, s.list("calls")[0], "form", "source")
	check(t, s.list("calls")[1], "agent", "source")
	status := s.api("GET", "status", 200)
	check(t, status, 1, "calls")
	check(t, status, 1, "person_calls")
	check(t, status, at(s.list("calls")[1], "started_at"), "last_call_at")
	check(t, status, true, "repeat")
	card := s.list("servers")[0]
	check(t, card, 1, "calls")
	check(t, card, 1, "person_calls")
	check(t, card, []any{"claude-code"}, "clients")
	check(t, s.list("servers/" + s.id() + "/tools")[0], 1, "calls")
	runs := s.list("runs")
	if len(runs) != 2 {
		t.Fatalf("%d runs", len(runs))
	}
	check(t, runs[0], "person", "by")
	check(t, runs[0], nil, "client")
	check(t, runs[0], 1, "calls_total")
	check(t, runs[1], "time", "by")
	check(t, runs[1], 1, "calls_total")
	check(t, s.api("GET", "runs/"+at(runs[0], "id").(string)+"/timeline", 200), "person", "run", "by")

	// And the other way round: the agent is still in its run.
	s.post(callOrders, "Mcp-Method", "tools/call")
	check(t, s.list("calls")[0], at(runs[1], "id"), "run_id")
}

func TestCall_Confirm(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	tool := func(name, hints string) string {
		return fmt.Sprintf(`{"name":%q,"inputSchema":{"type":"object"},"annotations":%s}`, name, hints)
	}
	f.tools = [][]string{{tool("reads", `{"readOnlyHint":true}`), tool("adds", `{"destructiveHint":false}`), tool("both", `{"readOnlyHint":true,"destructiveHint":true}`),
		tool("writes", `{"readOnlyHint":false}`), tool("drops", `{"destructiveHint":true}`), tool("silent", `{}`)}}
	s := shop(t, f.ServeHTTP)
	// Without a list nothing is known.
	s.send("call", fmt.Sprintf(`{"server":%q,"tool":"reads"}`, s.id()), 409)
	s.refresh(`{}`, 200)
	for name, want := range map[string]any{"reads": false, "adds": false, "both": false, "writes": nil, "drops": true, "silent": nil, "unknown": nil} {
		f.mu.Lock()
		f.got = nil
		f.mu.Unlock()
		body := fmt.Sprintf(`{"server":%q,"tool":%q,"confirm":%%t}`, s.id(), name)
		if want != false {
			check(t, s.send("call", fmt.Sprintf(body, false), 409), "confirm_required", "reason")
			if n := len(f.calls("tools/call")); n != 0 {
				t.Errorf("%s was called before the yes", name)
			}
		}
		s.send("call", fmt.Sprintf(body, want != false), 202)
		s.until("ok")
		check(t, s.call(), want, "repeat", "destructive")
	}
	for _, it := range s.list("servers/" + s.id() + "/tools") {
		name := at(it, "name").(string)
		check(t, it, !slices.Contains([]string{"reads", "adds", "both"}, name), "confirm")
	}
}

func TestCall_QuestionModern(t *testing.T) {
	const form = `{"method":"elicitation/create","params":{"mode":"form","message":"Really?","requestedSchema":{"type":"object","properties":{"sure":{"type":"boolean"}}}}}`
	f := newToolServer(false, nil)
	f.on = func(w http.ResponseWriter, _ *http.Request, h heard) {
		switch len(f.calls("tools/call")) {
		case 1:
			h.answer(w, `{"resultType":"input_required","inputRequests":{"a":`+form+`,"b":`+form+`},"requestState":"s-1"}`)
		case 2:
			h.answer(w, `{"resultType":"input_required","requestState":"s-2"}`)
		default:
			h.answer(w, fine)
		}
	}
	s := shop(t, f.ServeHTTP)
	id := at(s.pay(202), "call", "id").(string)
	s.until("waiting")
	check(t, s.call(), "a", "questions", 0, "key")
	check(t, s.call(), "Really?", "questions", 0, "text")
	check(t, s.call(), nil, "questions", 0, "action")
	reply := func(replies string, want int) map[string]any {
		t.Helper()
		return s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":%s}`, id, replies), want)
	}
	for _, bad := range []string{`{}`, `{"a":{"action":"decline"}}`, `{"a":{"action":"decline"},"c":{"action":"decline"}}`, `{"a":{"action":"yes"},"b":{"action":"decline"}}`, `{"a":{"action":"accept","content":[]},"b":{"action":"decline"}}`, `[]`} {
		reply(bad, 400)
	}
	check(t, reply(`{"a":{"action":"accept","content":{"sure":true}},"b":{"action":"decline"}}`, 202), id, "call", "id")
	eventually(t, "the second round", func() bool {
		return at(s.call(), "call", "rounds") == 2.0 && at(s.call(), "call", "state") == "waiting"
	})
	check(t, s.call(), "accept", "questions", 0, "action")
	check(t, s.call(), map[string]any{"sure": true}, "questions", 0, "reply")
	check(t, s.call(), "decline", "questions", 1, "action")
	// Nothing is asked: the server only wants to be called again.
	reply(`{}`, 202)
	s.until("ok")
	check(t, reply(`{}`, 409), "not_running", "reason")
	s.noneOpen()

	sent := f.calls("tools/call")
	if len(sent) != 3 {
		t.Fatalf("%d rounds", len(sent))
	}
	check(t, sent[1].Params, map[string]any{"a": map[string]any{"action": "accept", "content": map[string]any{"sure": true}}, "b": map[string]any{"action": "decline"}}, "inputResponses")
	check(t, sent[1].Params, "s-1", "requestState")
	check(t, sent[2].Params, "s-2", "requestState")
	check(t, sent[2].Params, map[string]any{"id": 7}, "arguments")
	if len(s.list("calls")) != 1 || string(sent[0].ID) == string(sent[1].ID) {
		t.Errorf("the rounds are %d calls, ids %s and %s", len(s.list("calls")), sent[0].ID, sent[1].ID)
	}
}

func TestCall_QuestionLegacy(t *testing.T) {
	f := newToolServer(true, nil)
	f.on = func(w http.ResponseWriter, _ *http.Request, h heard) {
		say(w, `{"jsonrpc":"2.0","id":"q1","method":"elicitation/create","params":{"message":"Really?","requestedSchema":{"type":"object"}}}`)
		say(w, `{"jsonrpc":"2.0","id":5,"method":"roots/list"}`)
		say(w, `{"jsonrpc":"2.0","id":6,"method":"ping"}`)
		for len(f.calls("")) < 3 {
			time.Sleep(time.Millisecond)
		}
		say(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, h.ID, fine)
	}
	s := shop(t, f.ServeHTTP)
	id := at(s.pay(202), "call", "id").(string)
	s.until("waiting")
	key := at(s.call(), "questions", 0, "key").(string)
	s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{}}`, id), 400)
	got := s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{%q:{"action":"accept","content":{"sure":true}}}}`, id, key), 202)
	check(t, got, "running", "call", "state")
	s.until("ok")
	check(t, s.call(), "accept", "questions", 0, "action")
	s.noneOpen()
	for _, a := range f.calls("") {
		switch string(a.ID) {
		case `"q1"`:
			check(t, a.Result, map[string]any{"action": "accept", "content": map[string]any{"sure": true}})
		case "5":
			check(t, a.Error, -32601, "code")
		case "6":
			check(t, a.Result, map[string]any{})
		}
		if a.header.Get("Mcp-Session-Id") != "s1" {
			t.Errorf("the answer to %s is out of the session", a.ID)
		}
	}
	if n := len(f.calls("tools/call")); n != 1 {
		t.Errorf("%d calls", n)
	}
}

// Many a legacy server asks on the stream of the session, not on that of the
// call. Progress may come there, and the answer.
func TestCall_StreamBeside(t *testing.T) {
	for _, last := range []string{"on the call", "beside"} {
		t.Run(last, func(t *testing.T) {
			f := newToolServer(true, nil)
			beside, end := make(chan string), make(chan struct{})
			f.on = func(w http.ResponseWriter, r *http.Request, h heard) {
				beside <- fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%v,"progress":1}}`, at(h.Params, "_meta", "progressToken"))
				beside <- `{"jsonrpc":"2.0","id":0,"method":"elicitation/create","params":{"message":"Really?","requestedSchema":{"type":"object"}}}`
				eventually(t, "the reply", func() bool { return len(f.calls("")) == 1 })
				if last == "beside" {
					beside <- fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, h.ID, fine)
					<-r.Context().Done()
					return
				}
				h.answer(w, fine)
			}
			s := shop(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					f.ServeHTTP(w, r)
					return
				}
				defer close(end)
				if r.Header.Get("Mcp-Session-Id") != "s1" || r.Header.Get("Mcp-Protocol-Version") != "2025-06-18" {
					t.Errorf("headers %v", r.Header)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				for {
					select {
					case m := <-beside:
						say(w, "%s", m)
					case <-r.Context().Done():
						return
					}
				}
			})
			id := at(s.pay(202), "call", "id").(string)
			s.until("waiting")
			check(t, s.call(), 1, "call", "progress", "done")
			check(t, s.call(), "Really?", "questions", 0, "text")
			s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{%q:{"action":"decline"}}}`, id, at(s.call(), "questions", 0, "key")), 202)
			s.until("ok")
			check(t, s.call(), "fine", "answer", "text")
			check(t, s.call(), "decline", "questions", 0, "action")
			s.noneOpen()
			<-end // the stream is closed with the call
			check(t, f.calls("")[0].ID, 0)
			if n := len(f.calls("tools/call")); n != 1 {
				t.Errorf("%d calls", n)
			}
		})
	}
}

// A question nobody can answer here ends the call.
func TestCall_QuestionForAModel(t *testing.T) {
	f := newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) {
		h.answer(w, `{"resultType":"input_required","inputRequests":{"a":{"method":"sampling/createMessage","params":{}}}}`)
	})
	s := shop(t, f.ServeHTTP)
	s.pay(202)
	if text, _ := at(s.until("lost"), "error", "text").(string); !strings.Contains(text, "sampling/createMessage") {
		t.Errorf("error %q", text)
	}
	s.noneOpen()
}

func TestCall_Stop(t *testing.T) {
	bothVersions(t, func(t *testing.T, legacy bool) {
		left := make(chan struct{})
		f := newToolServer(legacy, func(w http.ResponseWriter, r *http.Request, _ heard) {
			say(w, `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"working"}}`)
			<-r.Context().Done()
			close(left)
		})
		s := shop(t, f.ServeHTTP)
		id := at(s.pay(202), "call", "id").(string)
		eventually(t, "the call is there", func() bool { return len(f.calls("tools/call")) == 1 })
		check(t, s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{}}`, id), 409), "not_running", "reason")
		stop := fmt.Sprintf(`{"call_id":%q}`, id)
		check(t, s.send("repeat/stop", stop, 202), "cancelled", "call", "state")
		<-left
		s.noneOpen()
		s.until("cancelled")
		check(t, s.send("repeat/stop", stop, 409), "not_running", "reason")
		told := f.calls("notifications/cancelled")
		if want := map[bool]int{true: 1, false: 0}[legacy]; len(told) != want {
			t.Fatalf("told %d times, want %d", len(told), want)
		}
		if legacy {
			check(t, told[0].Params, json.RawMessage(f.calls("tools/call")[0].ID), "requestId")
		}
		check(t, s.list("runs")[0], 0, "failed")
	})
}

const asksFirst = `{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":{"message":"Really?"}}},"requestState":"s"}`

// waits is a stand with a call that waits for a person.
func waits(t *testing.T) (s *stand, f *toolServer, id string) {
	t.Helper()
	f = newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) { h.answer(w, asksFirst) })
	s = added(t, f.ServeHTTP)
	id = at(s.pay(202), "call", "id").(string)
	s.until("waiting")
	return s, f, id
}

func TestCall_LeftWhileWaiting(t *testing.T) {
	over := func(s *stand, id string) {
		t.Helper()
		s.noneOpen()
		check(t, s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{"a":{"action":"decline"}}}`, id), 409), "not_running", "reason")
	}
	s, _, id := waits(t)
	check(t, s.send("repeat/stop", fmt.Sprintf(`{"call_id":%q}`, id), 202), "cancelled", "call", "state")
	over(s, id)
	s.until("cancelled")

	s, _, id = waits(t)
	s.api("DELETE", "calls", 200)
	over(s, id)
	check(t, s.list("calls"), []any{})

	s, _, id = waits(t)
	s.api("DELETE", "servers/"+s.id(), 200)
	over(s, id)
	check(t, s.list("calls"), []any{})

	// An agent that answers a question of its own does not take it.
	s, f, id := waits(t)
	s.post(strings.Replace(callOrders, `"name":"find_orders","arguments":{"status":"paid"}`, `"name":"pay_order","arguments":{"id":7},"inputResponses":{"a":{"action":"accept"}},"requestState":"s"`, 1), "Mcp-Method", "tools/call")
	check(t, s.api("GET", "calls/"+id, 200), 1, "call", "rounds")
	if n := len(f.calls("tools/call")); n != 2 {
		t.Errorf("%d calls", n)
	}
}

func TestCall_DeletedWhileRunning(t *testing.T) {
	bothVersions(t, func(t *testing.T, legacy bool) {
		goOn := make(chan struct{})
		f := newToolServer(legacy, func(w http.ResponseWriter, r *http.Request, h heard) {
			select {
			case <-goOn:
				h.answer(w, fine)
			case <-r.Context().Done():
			}
		})
		s := added(t, f.ServeHTTP)
		s.pay(202)
		eventually(t, "the call is there", func() bool { return len(f.calls("tools/call")) == 1 })
		s.api("DELETE", "calls", 200) // one that runs is kept, as an agent's
		close(goOn)
		s.until("ok")
		s.noneOpen()

		goOn = make(chan struct{})
		s.pay(202)
		eventually(t, "the call is there", func() bool { return len(f.calls("tools/call")) == 2 })
		s.api("DELETE", "servers/"+s.id(), 200)
		s.noneOpen()
		check(t, s.list("calls"), []any{})
	})
}

func TestCall_TimeLimit(t *testing.T) {
	old := callTime
	callTime = 300 * time.Millisecond
	defer func() { callTime = old }()
	s, _, _ := waits(t)
	if text, _ := at(s.until("lost"), "error", "text").(string); !strings.Contains(text, "nobody answered") {
		t.Errorf("error %q", text)
	}
	s.noneOpen()

	bothVersions(t, func(t *testing.T, legacy bool) {
		f := newToolServer(legacy, func(_ http.ResponseWriter, r *http.Request, _ heard) { <-r.Context().Done() })
		s := shop(t, f.ServeHTTP)
		s.pay(202)
		if text, _ := at(s.until("lost"), "error", "text").(string); !strings.Contains(text, "no answer within") {
			t.Errorf("error %q", text)
		}
		s.noneOpen()
		if n := len(f.calls("tools/call")); n != 1 {
			t.Errorf("%d calls", n)
		}
	})
}

// A call is sent once, whatever breaks: the server may have done it.
func TestCall_SentOnce(t *testing.T) {
	bothVersions(t, func(t *testing.T, legacy bool) {
		for _, headers := range []string{`{}`, `{"Idempotency-Key":"k-1"}`, `{"X-Idempotency-Key":"k-1"}`} {
			f := newToolServer(legacy, func(w http.ResponseWriter, _ *http.Request, _ heard) {
				c, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					c.Close()
				}
			})
			s := shop(t, f.ServeHTTP)
			// The handshake leaves a connection that is used again: only on such
			// a one Go's client would repeat a request.
			s.send("call", fmt.Sprintf(`{"server":%q,"tool":"pay_order","confirm":true,"headers":%s}`, s.id(), headers), 202)
			s.until("lost")
			s.noneOpen()
			if n := len(f.calls("tools/call")); n != 1 {
				t.Errorf("%s: sent %d times", headers, n)
			}
		}
	})
}

func TestCall_Key(t *testing.T) {
	const key = "Bearer zebra-4417/quartz"
	bothVersions(t, func(t *testing.T, legacy bool) {
		refuse := false
		f := newToolServer(legacy, func(w http.ResponseWriter, _ *http.Request, h heard) {
			if refuse {
				w.WriteHeader(401)
				return
			}
			h.answer(w, `{"content":[{"type":"text","text":"you are zebra-4417/quartz"}]}`)
		})
		f.key = key
		s := shop(t, f.ServeHTTP)
		check(t, s.pay(409), "key_needed", "reason")
		check(t, s.list("calls"), []any{})
		with := func(want int) map[string]any {
			t.Helper()
			return s.send("call", fmt.Sprintf(`{"server":%q,"tool":"pay_order","confirm":true,"headers":{"authorization":%q}}`, s.id(), key), want)
		}
		with(202)
		s.until("ok")
		check(t, s.call(), "you are ***", "answer", "text")
		s.noneOpen()
		s.nowhere("zebra")
		check(t, s.pay(409), "key_needed", "reason") // it was for that call only

		// A key the server takes for the handshake and not for the call.
		f.fakeMCP.mu.Lock()
		f.key = ""
		f.fakeMCP.mu.Unlock()
		refuse = true
		u := s.m.servers["shop"]
		s.m.rec.mu.Lock()
		u.key = &credentials{u.url.String(), http.Header{"Authorization": {key}}}
		s.m.rec.mu.Unlock()
		check(t, s.call(), "in_memory", "repeat", "key")
		s.pay(202)
		check(t, s.until("protocol_error"), 401, "http_status")
		s.noneOpen()
		check(t, s.call(), "none", "repeat", "key")
	})
}

func TestCall_Busy(t *testing.T) {
	f := newToolServer(false, func(_ http.ResponseWriter, r *http.Request, _ heard) { <-r.Context().Done() })
	s := shop(t, f.ServeHTTP)
	var first string
	for i := range maxOwnCalls {
		if id := at(s.pay(202), "call", "id").(string); i == 0 {
			first = id
		}
	}
	check(t, s.pay(429), "busy", "reason")
	s.send("repeat/stop", fmt.Sprintf(`{"call_id":%q}`, first), 202)
	s.pay(202)
	// Buggregator stops with calls open.
	s.stop()
	s.m.Close()
	s.noneOpen()
}

func TestCall_ParamHeaders(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	f.tools = [][]string{{`{"name":"поиск","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object","properties":{
		"region":{"type":"string","x-mcp-header":"Region"},"note":{"type":"string","x-mcp-header":"Note"},"n":{"type":"integer","x-mcp-header":"N"},
		"on":{"type":"boolean","x-mcp-header":"On"},"no":{"type":"string","x-mcp-header":"Absent"},"odd":{"type":"string","x-mcp-header":"a b"},
		"deep":{"type":"object","properties":{"id":{"type":"string","x-mcp-header":"Deep"}}}}}}`}}
	s := shop(t, f.ServeHTTP)
	s.refresh(`{}`, 200)
	s.send("call", fmt.Sprintf(`{"server":%q,"tool":"поиск","arguments":{"region":"eu","note":" два ","n":12,"on":true,"odd":"x","deep":{"id":"d"}}}`, s.id()), 202)
	s.until("ok")
	h := f.calls("tools/call")[0].header
	for name, want := range map[string]string{"Mcp-Name": "=?base64?0L/QvtC40YHQug==?=", "Mcp-Param-Region": "eu", "Mcp-Param-Note": "=?base64?INC00LLQsCA=?=", "Mcp-Param-N": "12", "Mcp-Param-On": "true", "Mcp-Param-Absent": "", "Mcp-Param-Deep": "d"} {
		if got := h.Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// A repeat never sends «***» or half of the arguments.
func TestRepeat_Arguments(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	s := shop(t, f.ServeHTTP)
	for args, kept := range map[string]string{
		`{"password":"hunter2"}`:                                "hidden",
		`{"text":"` + strings.Repeat("x ", maxBody/2+10) + `"}`: "cut",
	} {
		s.post(strings.Replace(callOrders, `{"status":"paid"}`, args, 1), "Mcp-Method", "tools/call")
		id := at(s.call(), "call", "id").(string)
		check(t, s.call(), kept, "repeat", "arguments")
		before := len(f.calls("tools/call"))
		check(t, s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true}`, id), 409), "arguments_needed", "reason")
		check(t, s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true,"arguments":{"password":"***"}}`, id), 409), "arguments_needed", "reason")
		if n := len(f.calls("tools/call")); n != before {
			t.Errorf("%s: the server was called", kept)
		}
		s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true,"arguments":{"password":"hunter3"}}`, id), 202)
		s.until("ok")
		sent := f.calls("tools/call")
		check(t, sent[len(sent)-1].Params, "hunter3", "arguments", "password")
		s.noneOpen()
	}
	s.nowhere("hunter")

	s = newStand(t, Config{Names: true, Servers: []ServerConfig{{Name: "shop", URL: upstream(t, f.ServeHTTP)}}})
	s.post(callOrders, "Mcp-Method", "tools/call")
	check(t, s.call(), "none", "repeat", "arguments")
}

// Resources and prompts are repeated, too, and need no yes.
func TestRepeat_ResourceAndPrompt(t *testing.T) {
	f := newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) { h.answer(w, `{"contents":[],"messages":[]}`) })
	s := shop(t, f.ServeHTTP)
	for method, params := range map[string]string{"resources/read": `"uri":"shop://rules"`, "prompts/get": `"name":"hello","arguments":{"to":"me"}`} {
		s.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{%s}}`, method, params), "Mcp-Method", method)
		check(t, s.call(), false, "repeat", "destructive")
		s.send("repeat", fmt.Sprintf(`{"call_id":%q}`, at(s.call(), "call", "id")), 202)
		s.until("ok")
		s.noneOpen()
		sent := f.calls(method)
		if len(sent) != 2 {
			t.Fatalf("%s: %d calls", method, len(sent))
		}
		delete(sent[1].Params, "_meta")
		var want map[string]any
		_ = json.Unmarshal([]byte("{"+params+"}"), &want)
		check(t, sent[1].Params, want)
		if name := sent[1].header.Get("Mcp-Name"); name != "shop://rules" && name != "hello" {
			t.Errorf("Mcp-Name %q", name)
		}
	}
}

func TestCall_Refused(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	s := shop(t, f.ServeHTTP)
	s.send("call", `{}`, 400)
	s.send("call", `[`, 400)
	s.send("call", `{"server":"x","tool":"y"}`, 404)
	s.send("call", fmt.Sprintf(`{"server":%q,"tool":"y","arguments":[1]}`, s.id()), 400)
	s.send("call", fmt.Sprintf(`{"server":%q,"tool":"y","headers":{"Host":"x"}}`, s.id()), 400)
	s.send("repeat", `{}`, 400)
	s.send("repeat", `{"call_id":"x"}`, 404)
	s.send("repeat/stop", `{}`, 400)
	check(t, s.send("repeat/stop", `{"call_id":"x"}`, 409), "not_running", "reason")
	s.refresh(`{}`, 200)
	service := at(s.list("calls?service=1&limit=1")[0], "id").(string)
	check(t, s.send("repeat", fmt.Sprintf(`{"call_id":%q}`, service), 409), "service", "reason")
	check(t, s.api("GET", "calls/"+service, 200), "service", "repeat", "why_not")

	s = newStand(t, Config{NoRepeat: true, Servers: []ServerConfig{{Name: "shop", URL: upstream(t, f.ServeHTTP)}}})
	s.post(callOrders, "Mcp-Method", "tools/call")
	id := at(s.call(), "call", "id").(string)
	check(t, s.pay(403), "repeat_off", "reason")
	check(t, s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true}`, id), 403), "repeat_off", "reason")
	check(t, s.call(), "repeat_off", "repeat", "why_not")
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), "repeat_off", "call", "why_not")
	check(t, s.api("GET", "status", 200), false, "repeat")
	s.refresh(`{}`, 200) // that is another thing

	s = shop(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	check(t, s.pay(502), "bad_answer", "reason")
	s.noneOpen()
}

// A page reads the call as soon as it has the answer.
func TestCall_StoredAtOnce(t *testing.T) {
	f := newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) { h.answer(w, asksFirst) })
	s := shop(t, f.ServeHTTP)
	state := func(id any) any {
		t.Helper()
		resp, err := http.Get(fmt.Sprintf("%s/api/mcp/calls/%s", s.url, id)) // not api, which waits
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&v)
		return at(v, "call", "state")
	}
	for range 20 {
		id := at(s.pay(202), "call", "id")
		if got := state(id); got != "running" && got != "waiting" {
			t.Fatalf("after the call: %v", got)
		}
		s.send("repeat/stop", fmt.Sprintf(`{"call_id":%q}`, id), 202)
		if got := state(id); got != "cancelled" {
			t.Fatalf("after the stop: %v", got)
		}
	}
}

// A hint of a wrong type says nothing: the person is asked.
func TestCall_OddHint(t *testing.T) {
	for _, hints := range []string{`{"destructiveHint":"true"}`, `{"destructiveHint":1}`, `{"readOnlyHint":"true","destructiveHint":"yes"}`} {
		f := newToolServer(false, fineAnswer)
		f.tools = [][]string{{`{"name":"wipe","annotations":` + hints + `,"inputSchema":{"type":"object"}}`}}
		s := shop(t, f.ServeHTTP)
		s.refresh(`{}`, 200)
		check(t, s.list("servers/" + s.id() + "/tools")[0], true, "confirm")
		check(t, s.send("call", fmt.Sprintf(`{"server":%q,"tool":"wipe"}`, s.id()), 409), "confirm_required", "reason")
		if n := len(f.calls("tools/call")); n != 0 {
			t.Errorf("%s: called %d times", hints, n)
		}
	}
}

// The key as the method of a question is not stored either.
func TestCall_KeyInRefusedQuestion(t *testing.T) {
	f := newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) {
		h.answer(w, `{"resultType":"input_required","inputRequests":{"a":{"method":"zebra-4417/quartz","params":{}}}}`)
	})
	s := shop(t, f.ServeHTTP)
	s.send("call", fmt.Sprintf(`{"server":%q,"tool":"pay_order","confirm":true,"headers":{"X-Api-Key":"zebra-4417/quartz"}}`, s.id()), 202)
	s.until("lost")
	s.noneOpen()
	s.nowhere("zebra-4417/quartz")
}

// A question is readable whatever key the server gave it.
func TestCall_QuestionNamedPassword(t *testing.T) {
	f := newToolServer(false, nil)
	f.on = func(w http.ResponseWriter, _ *http.Request, h heard) {
		if h.Params["inputResponses"] != nil {
			h.answer(w, fine)
			return
		}
		h.answer(w, `{"resultType":"input_required","inputRequests":{"password":{"method":"elicitation/create","params":{"message":"Really?"}}}}`)
	}
	s := shop(t, f.ServeHTTP)
	id := at(s.pay(202), "call", "id")
	s.until("waiting")
	check(t, s.call(), "Really?", "questions", 0, "text")
	s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{"password":{"action":"accept","content":{"password":"hunter2"}}}}`, id), 202)
	s.until("ok")
	check(t, s.call(), "accept", "questions", 0, "action")
	s.nowhere("hunter2")
}

// Contents are not stored: the person still sees the question they answer, from
// memory.
func TestCall_QuestionWithNames(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		f := newToolServer(legacy, nil)
		f.on = func(w http.ResponseWriter, _ *http.Request, h heard) {
			switch {
			case legacy:
				say(w, `{"jsonrpc":"2.0","id":"a","method":"elicitation/create","params":{"message":"Really?"}}`)
				eventually(t, "the reply", func() bool { return len(f.calls("")) == 1 })
				say(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, h.ID, fine)
			case h.Params["inputResponses"] == nil:
				h.answer(w, asksFirst)
			default:
				h.answer(w, fine)
			}
		}
		s := newStand(t, Config{Names: true, Servers: []ServerConfig{{Name: "shop", URL: upstream(t, f.ServeHTTP)}}})
		id := at(s.pay(202), "call", "id")
		s.until("waiting")
		check(t, s.call(), "Really?", "questions", 0, "text")
		check(t, s.call(), nil, "questions", 0, "action")
		s.nowhere("Really")
		s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{%q:{"action":"decline"}}}`, id, at(s.call(), "questions", 0, "key")), 202)
		s.until("ok")
		check(t, s.call(), []any{}, "questions")
		s.noneOpen()
	}
}

// The server names the secret only in the key of its question.
func TestCall_SecretReplyOfPerson(t *testing.T) {
	f := newToolServer(false, nil)
	f.on = func(w http.ResponseWriter, _ *http.Request, h heard) {
		if h.Params["inputResponses"] != nil {
			h.answer(w, fine)
			return
		}
		h.answer(w, `{"resultType":"input_required","inputRequests":{"api_key":{"method":"elicitation/create","params":{"message":"Your key?","requestedSchema":{"type":"object","properties":{"value":{"type":"string"}}}}}}}`)
	}
	s := shop(t, f.ServeHTTP)
	id := at(s.pay(202), "call", "id")
	s.until("waiting")
	s.send("repeat/reply", fmt.Sprintf(`{"call_id":%q,"replies":{"api_key":{"action":"accept","content":{"value":"hunter2"}}}}`, id), 202)
	s.until("ok")
	check(t, s.call(), "accept", "questions", 0, "action")
	s.nowhere("hunter2")
}

func TestCall_SecretReplyOfAgent(t *testing.T) {
	for name, reply := range map[string]string{
		"form": `{"action":"accept","content":{"value":"hunter2"}}`,
		"bare": `"hunter2"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) {
				if h.Params["inputResponses"] != nil {
					h.answer(w, fine)
					return
				}
				h.answer(w, `{"resultType":"input_required","requestState":"s","inputRequests":{"api_key":{"method":"elicitation/create","params":{"message":"Your key?"}}}}`)
			})
			s := shop(t, f.ServeHTTP)
			s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay_order","arguments":{"id":7}}}`, "Mcp-Method", "tools/call")
			s.until("waiting")
			s.post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pay_order","arguments":{"id":7},"requestState":"s","inputResponses":{"api_key":`+reply+`}}}`, "Mcp-Method", "tools/call")
			s.until("ok")
			s.nowhere("hunter2")
		})
	}
}
