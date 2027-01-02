package mcpdebug

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

// rule makes a rule for shop and returns its id. more are the other fields, as
// JSON.
func (s *stand) rule(more string) string {
	s.t.Helper()
	return at(s.send("rules", `{"server":"shop",`+more+`}`, 200), "id").(string)
}

func (s *stand) putRule(id, body string, want int) map[string]any {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), "PUT", "/api/mcp/rules/"+id, body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || resp.StatusCode != want {
		s.t.Fatalf("PUT %s: %d %v %v, want %d", body, resp.StatusCode, v, err, want)
	}
	return v
}

// TestRules_Actions: what the agent gets, whether the server was asked, and the
// mark in the record.
func TestRules_Actions(t *testing.T) {
	const both = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"привет, 900 orders"},{"type":"image","data":"eA=="}],"structuredContent":{"n":900},"_meta":{"big":12345678901234567890}}}`
	for _, tt := range []struct {
		name, rule, got   string
		asked             int32
		state, what, text string
		code              any
	}{
		{"error", `"tool":"find_orders","action":"error","text":"503 <busy>"`,
			`{"id":1,"jsonrpc":"2.0","result":{"content":[{"text":"503 <busy>","type":"text"}],"isError":true,"resultType":"complete"}}`,
			0, "tool_error", "error", "answer replaced by an error", nil},
		{"hide", `"tool":"find_orders","action":"hide"`, `{"error":{"code":-32602,"message":"Tool find_orders not found"},"id":1,"jsonrpc":"2.0"}`,
			0, "protocol_error", "hide", "tool hidden", -32602},
		{"cut", `"action":"cut"`,
			`{"id":1,"jsonrpc":"2.0","result":{"_meta":{"big":12345678901234567890},"content":[{"text":"привет, 9","type":"text"},{"type":"image","data":"eA=="}]}}`,
			1, "ok", "cut", "text cut in half", nil},
		{"delay", `"action":"delay","delay_ms":60`, both, 1, "ok", "delay", "held back for 60 ms", nil},
		{"drop", `"action":"drop"`, "", 0, "lost", "drop", "connection cut", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked atomic.Int32
			s := shop(t, func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); answerJSONBody(w, 200, both) }).feed()
			id := s.rule(`"name":"Spoiled",` + tt.rule)
			check(t, s.api("GET", "status", 200), 1, "rules_on")
			resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callOrders))
			if (err != nil) != (tt.what == "drop") {
				t.Fatalf("the exchange: %v", err)
			}
			if err == nil {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if string(body) != tt.got {
					t.Errorf("the agent got\n%s, want\n%s", body, tt.got)
				}
			}
			s.until(tt.state)
			if n := asked.Load(); n != tt.asked {
				t.Errorf("the server was asked %d times, want %d", n, tt.asked)
			}
			one := s.call()
			mark := map[string]any{"rule_id": id, "name": "Spoiled", "what": tt.what, "text": tt.text}
			check(t, one, mark, "call", "changed")
			check(t, one, nil, "explain")
			if tt.code != nil {
				check(t, one, tt.code, "call", "error", "code")
			}
			if took := at(one, "call", "duration_ms").(float64); tt.what == "delay" && took < 60 {
				t.Errorf("it took %v ms", took)
			}
			check(t, s.api("GET", "rules", 200), 1, "data", 0, "hits")
			check(t, s.api("GET", "wait?server=shop", 200), mark, "changed")
			// A made fault is no fault of the server.
			check(t, s.list("problems"), []any{})
			state := "never_called"
			if tt.asked > 0 {
				state = "answers"
			}
			check(t, s.list("servers"), state, 0, "state")
			if isFailed(tt.state) && tt.what != "drop" { // the card of that one waits, see cardDelay
				for _, card := range s.cards() {
					check(t, card, mark, "changed")
				}
			}
			// The mark outlives the rule.
			s.api("DELETE", "rules/"+id, 200)
			check(t, s.call(), mark, "call", "changed")
			check(t, s.api("GET", "status", 200), 0, "rules_on")
			run := at(s.list("runs")[0], "id").(string)
			check(t, s.api("GET", "runs/"+run+"/timeline", 200), mark, "rows", 0, "changed")
		})
	}
}

// TestRules_NothingToDo: with no rule for it an exchange is the same to the
// byte.
func TestRules_NothingToDo(t *testing.T) {
	const answer = "{ \"id\":1, \"jsonrpc\" : \"2.0\",\n\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"a<b & \\u00e9\"}],\"structuredContent\":{\"z\":1,\"a\":2}}}\n"
	const stream = ": hello\r\nid: 5\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"abcd\"}]}}\r\n\r\n:\n\nodd: field\n\n"
	for _, rule := range []string{"", `"action":"drop","enabled":false`, `"action":"cut","tool":"other"`, `"action":"hide","tool":"other"`} {
		for contentType, body := range map[string]string{"application/json": answer, "text/event-stream": stream} {
			t.Run(rule+" "+contentType, func(t *testing.T) {
				var gotBody string
				s := shop(t, func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					gotBody = string(b)
					w.Header().Set("Content-Type", contentType)
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					_, _ = io.WriteString(w, body)
				})
				if rule != "" {
					s.rule(rule)
				}
				request := " " + callOrders + "\n"
				resp, got := s.post(request)
				if got != body || gotBody != request || resp.ContentLength != int64(len(body)) {
					t.Errorf("the agent got %d bytes, %q, the server %q", resp.ContentLength, got, gotBody)
				}
				check(t, s.call(), nil, "call", "changed")
			})
		}
	}
}

// TestRules_CutInStream: only the answer changes, the rest of the stream comes
// as it is and at once.
func TestRules_CutInStream(t *testing.T) {
	next := make(chan struct{})
	const progress = ": hi\n\ndata: {\"jsonrpc\":\"2.0\", \"method\":\"notifications/progress\",\"params\":{\"progressToken\":7,\"progress\":1}}\n\n"
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, progress)
		_ = http.NewResponseController(w).Flush()
		<-next
		fmt.Fprintf(w, "id: 9\ndata: %s\n\n", okAnswer)
	})
	s.rule(`"action":"cut"`)
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callOrders))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, len(progress))
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != progress {
		t.Fatalf("%q %v", first, err)
	}
	close(next)
	rest, _ := io.ReadAll(resp.Body)
	if want := "id: 9\ndata: {\"id\":1,\"jsonrpc\":\"2.0\",\"result\":{\"content\":[{\"text\":\"two o\",\"type\":\"text\"}]}}\n\n"; string(rest) != want {
		t.Errorf("%q, want %q", rest, want)
	}
	one := s.until("ok")
	check(t, one, "two o", "answer_start")
	check(t, one, "cut", "changed", "what")
}

func TestSpoiledBody_Chunks(t *testing.T) {
	change := func(data []byte) ([]byte, bool) { return []byte("NEW"), string(data) == "a\nb" }
	for _, tt := range []struct {
		stream   bool
		in, want string
	}{
		{true, "data: x\r\n\r\ndata: a\r\ndata: b\r\n\r\ndata: a\n\ndata: a\ndata: b", "data: x\r\n\r\ndata: NEW\r\n\r\ndata: a\n\ndata: a\ndata: b"},
		{true, "data: a\rdata: b\r\rdata: a\r\r", "data: NEW\r\rdata: a\r\r"},
		{false, "a\nb", "NEW"},
		{false, "a\nb\n", "a\nb\n"},
	} {
		for name, src := range map[string]io.Reader{"whole": strings.NewReader(tt.in), "by one": iotest.OneByteReader(strings.NewReader(tt.in)), "with the end": iotest.DataErrReader(strings.NewReader(tt.in))} {
			got, err := io.ReadAll(&spoiledBody{ReadCloser: io.NopCloser(src), stream: tt.stream, change: change})
			if err != nil || string(got) != tt.want {
				t.Errorf("%s: %q %v, want %q", name, got, err, tt.want)
			}
		}
	}
	broken := io.MultiReader(strings.NewReader("a\nb"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if got, err := io.ReadAll(&spoiledBody{ReadCloser: io.NopCloser(broken), change: change}); string(got) != "a\nb" || err != io.ErrUnexpectedEOF {
		t.Errorf("broken: %q %v", got, err)
	}
	long := bytes.Repeat([]byte("x"), maxKept+10)
	if got, err := io.ReadAll(&spoiledBody{ReadCloser: io.NopCloser(bytes.NewReader(long)), change: change}); err != nil || !bytes.Equal(got, long) {
		t.Errorf("too long: %d bytes %v", len(got), err)
	}
}

// TestSpoiledBody_AtOnce: an event goes on when it ends, whatever ends its lines.
func TestSpoiledBody_AtOnce(t *testing.T) {
	for _, end := range []string{"\n", "\r\n", "\r"} {
		in, out := io.Pipe()
		b := &spoiledBody{ReadCloser: in, stream: true, change: func([]byte) ([]byte, bool) { return []byte("NEW"), true }}
		go func() { _, _ = io.WriteString(out, "data: a"+end+end) }()
		got := make(chan string, 1)
		go func() {
			p := make([]byte, 100)
			n, _ := b.Read(p)
			got <- string(p[:n])
		}()
		select {
		case s := <-got:
			if want := "data: NEW" + end + end; s != want {
				t.Errorf("%q, want %q", s, want)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("an event with %q is held", end)
		}
		out.Close()
	}
}

func BenchmarkSpoiledBody_ManyLines(b *testing.B) {
	in := strings.Repeat("data: "+strings.Repeat("x", 90)+"\n", 80_000)
	for b.Loop() {
		body := &spoiledBody{ReadCloser: io.NopCloser(strings.NewReader(in)), stream: true, change: func([]byte) ([]byte, bool) { return nil, false }}
		for p := make([]byte, 4096); ; {
			if _, err := body.Read(p); err != nil {
				break
			}
		}
	}
}

func TestCutInHalf(t *testing.T) {
	for in, want := range map[string]string{
		`{"contents":[{"uri":"a","text":"abcd"},{"uri":"b","blob":"eA=="}]}`:                               `{"contents":[{"text":"ab","uri":"a"},{"uri":"b","blob":"eA=="}]}`,
		`{"messages":[{"role":"user","content":{"type":"text","text":"abcd"}}]}`:                           `{"messages":[{"content":{"text":"ab","type":"text"},"role":"user"}]}`,
		`{"content":[{"type":"resource","resource":{"uri":"a","text":"abcd"}}]}`:                           `{"content":[{"resource":{"text":"ab","uri":"a"},"type":"resource"}]}`,
		`{"content":[],"structuredContent":{"a":1}}`:                                                       `{"content":[]}`,
		`{"content":[{"type":"image","data":"eA=="}]}`:                                                     ``,
		`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","text":"b"}}}`: ``,
	} {
		var result map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &result); err != nil {
			t.Fatal(err)
		}
		if got := cutInHalf(result); got != (want != "") || got && string(marshal(result)) != want {
			t.Errorf("%s: %v %s, want %s", in, got, marshal(result), want)
		}
	}
}

// TestRules_Hide: the agent does not see the tool, the record knows the server
// has it, and Buggregator itself is not fooled.
func TestRules_Hide(t *testing.T) {
	f := &fakeMCP{tools: [][]string{{findOrders, payOrder}}}
	s := shop(t, f.ServeHTTP)
	s.rule(`"tool":"pay_order","action":"hide"`)
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	_, body := s.post(list, "Mcp-Method", "tools/list")
	if !strings.Contains(body, "find_orders") || strings.Contains(body, "pay_order") {
		t.Errorf("the agent got %s", body)
	}
	seen := s.list("calls?service=1")[0]
	check(t, seen, "hidden: pay_order", "changed", "text")
	before := s.api("GET", "servers/"+s.id()+"/tools", 200)
	check(t, before, 2, "count")
	check(t, before, "pay_order", "data", 1, "name")
	after := s.send("refresh", fmt.Sprintf(`{"server":%q}`, s.id()), 200)
	check(t, after, false, "lists", "tools", "changed")
	check(t, s.list("calls?service=1")[0], nil, "changed")
}

// TestRules_Person: a call from the page is spoiled as well, that is how a rule
// is tried.
func TestRules_Person(t *testing.T) {
	bothVersions(t, func(t *testing.T, legacy bool) {
		f := newToolServer(legacy, fineAnswer)
		s := shop(t, f.ServeHTTP)
		id := s.rule(`"tool":"pay_order","action":"error","text":"no money"`)
		s.pay(202)
		check(t, s.until("tool_error"), "no money", "error", "text")
		check(t, s.call(), "error", "call", "changed", "what")
		s.noneOpen()
		s.putRule(id, `{"action":"drop"}`, 200)
		s.pay(202)
		check(t, s.until("lost"), errDropped.Error(), "error", "text")
		s.noneOpen()
		s.putRule(id, `{"enabled":false}`, 200)
		s.pay(202)
		check(t, s.until("ok"), nil, "changed")
		if n := len(f.calls("tools/call")); n != 1 {
			t.Errorf("the server was called %d times", n)
		}
	})
}

// TestRules_LeftWhileHeld: a call taken back before its time never reaches the
// server.
func TestRules_LeftWhileHeld(t *testing.T) {
	for _, how := range []string{"closed", "cancelled"} {
		t.Run(how, func(t *testing.T) {
			var asked atomic.Int32
			s := shop(t, func(w http.ResponseWriter, r *http.Request) {
				if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), "tools/call") {
					asked.Add(1)
				}
				w.WriteHeader(202)
			})
			s.rule(`"action":"delay","delay_ms":300`)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			over := make(chan struct{})
			go func() {
				defer close(over)
				if resp, err := http.DefaultClient.Do(s.request(ctx, "POST", "/mcp/shop", callOrders)); err == nil {
					resp.Body.Close()
				}
			}()
			s.until("running")
			if how == "closed" {
				leave()
			} else {
				s.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
			}
			<-over
			time.Sleep(400 * time.Millisecond)
			check(t, s.until("cancelled"), "delay", "changed", "what")
			if asked.Load() != 0 {
				t.Error("the server was asked")
			}
			check(t, s.list("problems"), []any{})
		})
	}
}

func TestRules_Wins(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	s.rule(`"action":"error","text":"server"`)
	first := s.rule(`"tool":"find_orders","action":"error","text":"tool"`)
	s.rule(`"tool":"find_orders","action":"error","text":"younger"`)
	s.post(callOrders)
	check(t, s.call(), first, "call", "changed", "rule_id")
	hide := s.rule(`"tool":"find_orders","action":"hide"`)
	s.post(callOrders)
	check(t, s.call(), hide, "call", "changed", "rule_id")
	s.post(strings.ReplaceAll(callOrders, "find_orders", "other"))
	check(t, s.call(), "server", "call", "error", "text")
	s.post(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"shop://find_orders"}}`)
	check(t, s.call(), map[string]any{"code": serverError, "text": "server"}, "call", "error")
}

func TestRules_API(t *testing.T) {
	db := openDB(t)
	s := standOn(t, db, Config{})
	s.put("shop", `{"url":"http://127.0.0.1:1/mcp"}`, 200)
	made := s.send("rules", fmt.Sprintf(`{"server":%q,"tool":"find_orders","action":"delay","delay_ms":3000}`, s.id()), 200)
	for field, want := range map[string]any{"name": "delay find_orders", "server": s.id(), "server_name": "shop", "project": "default", "tool": "find_orders",
		"action": "delay", "delay_ms": 3000, "text": "", "enabled": true, "hits": 0, "why_not": nil} {
		check(t, made, want, field)
	}
	if n := s.told.count("events.project.default", RulesEvent); n != 1 {
		t.Errorf("the pages were told %d times", n)
	}
	id := at(made, "id").(string)

	// What the list shows can be sent back whole.
	made["enabled"] = false
	check(t, s.putRule(id, string(marshal(made)), 200), made)
	check(t, s.api("GET", "rules", 200), 0, "on")
	check(t, s.putRule(id, `{"enabled":true,"tool":"","name":" Slow "}`, 200), "Slow", "name")

	for body, want := range map[string]int{
		`{`:                                 400,
		`{"action":"drop"}`:                 400,
		`{"server":"shop"}`:                 400,
		`{"server":"shop","action":"x"}`:    400,
		`{"server":"shop","action":"hide"}`: 400,
		`{"server":"shop","action":"error","text":" "}`:                400,
		`{"server":"shop","action":"delay"}`:                           400,
		`{"server":"shop","action":"delay","delay_ms":600001}`:         400,
		`{"server":"shop","action":"drop","delay_ms":-1}`:              400,
		`{"server":"nobody","action":"drop"}`:                          404,
		`{"server":"shop","action":"drop","name":"` + long(101) + `"}`: 400,
	} {
		s.send("rules", body, want)
	}
	s.putRule("none", `{"enabled":false}`, 404)
	s.api("DELETE", "rules/none", 404)

	// Rules live through a restart and go with their server.
	s.m.Close()
	m := New(Config{})
	m.SetBroadcaster(s.told)
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if got := m.rules.of(m.servers["shop"]); len(got) != 1 || got[0].DelayMs != 3000 || got[0].Tool != "" {
		t.Errorf("after a restart: %+v", got)
	}
	r := s.request(t.Context(), "DELETE", "/", "")
	r.SetPathValue("id", m.servers["shop"].row.ID)
	srv := m.servers["shop"]
	if _, err := m.deleteServer(r); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM mcp_rules`).Scan(&left); err != nil || left != 0 || len(m.rules.of(srv)) != 0 {
		t.Errorf("%d rules are left, %v", left, err)
	}
}

func long(n int) string { return strings.Repeat("x", n) }

// TestRules_WhereTheyCannotWork: a rule that would do nothing is refused, and
// one that stopped working says why and is not counted.
func TestRules_WhereTheyCannotWork(t *testing.T) {
	s := shop(t, func(http.ResponseWriter, *http.Request) {})
	id := s.rule(`"action":"drop"`)
	if _, err := s.db.Exec(`UPDATE mcp_servers SET transport = 'sse'`); err != nil {
		t.Fatal(err)
	}
	list := s.api("GET", "rules", 200)
	check(t, list, 0, "on")
	check(t, list, "old_sse", "data", 0, "why_not")
	check(t, s.send("rules", `{"server":"shop","action":"drop"}`, 409), "old_sse", "reason")
	s.putRule(id, `{"enabled":true}`, 409)
	check(t, s.putRule(id, `{"enabled":false}`, 200), false, "enabled")
}

// TestRules_Usage: what a rule did is not in the numbers of a tool.
func TestRules_Usage(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	s := shop(t, f.ServeHTTP)
	s.send("refresh", fmt.Sprintf(`{"server":%q}`, s.id()), 200)
	s.rule(`"action":"error","text":"no"`)
	s.post(callOrders, "Mcp-Method", "tools/call")
	tool := at(s.api("GET", "servers/"+s.id()+"/tools", 200), "data", 0)
	check(t, tool, 1, "calls")
	check(t, tool, 0, "failed")
	check(t, tool, nil, "median_ms")
}

// TestRules_StoredIsInForce: who asked for a change may leave before the answer.
func TestRules_StoredIsInForce(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
		id := s.rule(`"action":"error","text":"made"`)
		if enabled {
			s.putRule(id, `{"enabled":false}`, 200)
		}
		body := `{"enabled":false}`
		if enabled {
			body = `{"enabled":true}`
		}
		for range 3000 { // the writer is busy, as with a talkative agent
			s.m.rec.queue.Put(write{parts: []part{{call: newID(), kind: "log", body: strings.Repeat("x", 5000)}}}, 5000, false)
		}
		ctx, leave := context.WithCancel(t.Context())
		go func() {
			defer leave()
			for range 200000 {
				s.m.rec.queue.Put(write{parts: []part{{call: newID(), kind: "log", body: strings.Repeat("x", 5000)}}}, 5000, false)
				var is bool
				if s.db.QueryRow(`SELECT enabled FROM mcp_rules WHERE id = ?`, id).Scan(&is) == nil && is == enabled {
					return
				}
			}
		}()
		resp, err := http.DefaultClient.Do(s.request(ctx, "PUT", "/api/mcp/rules/"+id, body))
		if err == nil {
			resp.Body.Close()
		}
		s.m.edit.Lock() // the change is over
		list := s.api("GET", "rules", 200)
		s.m.edit.Unlock()
		_, got := s.post(callOrders)
		if acts := strings.Contains(got, "made"); acts != enabled {
			t.Errorf("PUT %s (client: %v): the list says enabled=%v, on=%v, the agent got %s", body, err, at(list, "data", 0, "enabled"), at(list, "on"), got)
		}
	}
}

// TestRules_HiddenIsNotUnused: no agent can call a tool it does not see, and
// none pays for its description.
func TestRules_HiddenIsNotUnused(t *testing.T) {
	f := &fakeMCP{tools: [][]string{{findOrders, `{"name":"refund","description":"` + strings.Repeat("how to refund ", 300) + `"}`}}}
	s := shop(t, f.ServeHTTP)
	s.send("refresh", fmt.Sprintf(`{"server":%q}`, s.id()), 200)
	s.post(callOrders, "Mcp-Method", "tools/call")
	s.until("protocol_error") // it has lists only
	if s.problems("")["costly_unused shop refund"] == nil {
		t.Fatal("not reported without a rule")
	}
	s.rule(`"tool":"refund","action":"hide"`)
	if p := s.problems("")["costly_unused shop refund"]; p != nil {
		t.Errorf("reported for a hidden tool: %v", p)
	}
}

// TestRules_ServerDeleted: the pages hear of it also when its rules were off.
func TestRules_ServerDeleted(t *testing.T) {
	s := newStand(t, Config{})
	s.put("shop", `{"url":"http://127.0.0.1:1/mcp"}`, 200)
	s.rule(`"action":"drop","enabled":false`)
	before := s.told.count("events.project.default", RulesEvent)
	s.api("DELETE", "servers/"+s.id(), 200)
	if n := s.told.count("events.project.default", RulesEvent) - before; n != 1 {
		t.Errorf("the pages were told %d times", n)
	}
}
