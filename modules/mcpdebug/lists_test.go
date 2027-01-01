package mcpdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMCP is an MCP server with two pages of tools, one resource and no
// prompts.
type fakeMCP struct {
	legacy, stream bool
	key            string

	mu    sync.Mutex
	tools [][]string // pages of JSON
	heard []string   // methods, with the session
	pages string     // "loop": the last page has a next one
	fails string     // the method that gets an error
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.key != "" && r.Header.Get("Authorization") != f.key {
		w.WriteHeader(401)
		return
	}
	if r.Method == http.MethodDelete {
		f.heard = append(f.heard, "DELETE "+r.Header.Get("Mcp-Session-Id"))
		return
	}
	var m struct {
		ID     json.RawMessage
		Method string
		Params struct {
			Cursor string
			Meta   map[string]any `json:"_meta"`
		}
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &m)
	f.heard = append(f.heard, strings.TrimSpace(m.Method+" "+r.Header.Get("Mcp-Session-Id")))
	fail := func(status, code int, text string) {
		answerJSONBody(w, status, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, m.ID, code, text))
	}
	version := r.Header.Get("Mcp-Protocol-Version")
	switch {
	case f.legacy && m.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "s1":
		answerJSONBody(w, 400, `{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"Bad Request: Server not initialized"}}`)
		return
	case f.legacy && m.Method != "initialize" && version != "2025-06-18",
		!f.legacy && (version != modern || r.Header.Get("Mcp-Method") != m.Method || m.Params.Meta["io.modelcontextprotocol/protocolVersion"] != modern || m.Params.Meta["io.modelcontextprotocol/clientCapabilities"] == nil):
		fail(400, -32020, "header mismatch")
		return
	case m.Method == f.fails:
		fail(200, -32603, "it broke")
		return
	}
	var result string
	switch m.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "s1")
		result = `{"protocolVersion":"2025-06-18","serverInfo":{"name":"old","version":"1"},"capabilities":{"tools":{},"resources":{}}}`
	case "notifications/initialized":
		w.WriteHeader(202)
		return
	case "server/discover":
		result = `{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{},"resources":{}},"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"new","version":"2"}}}`
	case "tools/list":
		n := 0
		_, _ = fmt.Sscanf(m.Params.Cursor, "p%d", &n)
		next := ""
		if n+1 < len(f.tools) {
			next = fmt.Sprintf(`,"nextCursor":"p%d"`, n+1)
		} else if f.pages == "loop" {
			next = `,"nextCursor":"p0"`
		} else if f.legacy {
			next = `,"nextCursor":""`
		}
		result = fmt.Sprintf(`{"tools":[%s]%s}`, strings.Join(f.tools[n], ","), next)
	case "resources/list":
		result = `{"resources":[{"uri":"shop://rules?token=hunter2","name":"rules","mimeType":"text/plain"}]}`
	default:
		fail(404, -32601, "Method not found")
		return
	}
	answer := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, m.ID, result)
	if f.stream {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ": hi\n\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"data\":\"x\"}}\n\ndata: %s\n\n", answer)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // some leave the stream open
		return
	}
	answerJSONBody(w, 200, answer)
}

const (
	findOrders = `{"name":"find_orders","title":"Find","description":"Find orders by status.","inputSchema":{"type":"object","properties":{"zeta":{"type":"string"},"password":{"type":"string"}}}}`
	payOrder   = `{"name":"pay_order","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}}`
)

func newFake() *fakeMCP { return &fakeMCP{tools: [][]string{{findOrders}, {payOrder}}} }

func (s *stand) id() string {
	s.t.Helper()
	return at(s.list("servers")[0], "id").(string)
}

// refresh asks POST /api/mcp/refresh.
func (s *stand) refresh(headers string, want int) map[string]any {
	s.t.Helper()
	body := fmt.Sprintf(`{"server":%q,"headers":%s}`, s.id(), headers)
	resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", "/api/mcp/refresh", body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		s.t.Fatal(err)
	}
	if resp.StatusCode != want {
		s.t.Fatalf("refresh: %d %v, want %d", resp.StatusCode, v, want)
	}
	return v
}

func TestRefresh_BothVersions(t *testing.T) {
	for name, f := range map[string]*fakeMCP{
		"modern": {}, "modern stream": {stream: true}, "legacy": {legacy: true}, "legacy stream": {legacy: true, stream: true},
	} {
		t.Run(name, func(t *testing.T) {
			f.tools = newFake().tools
			s := shop(t, f.ServeHTTP)
			list := s.api("GET", "servers/"+s.id()+"/tools", 200)
			check(t, list, nil, "hash")
			check(t, list, map[string]any{"can": true, "why_not": nil, "key": "none"}, "refresh")

			got := s.refresh(`{}`, 200)
			check(t, got, 2, "lists", "tools", "count")
			check(t, got, nil, "lists", "tools", "changed")
			check(t, got, 1, "lists", "resources", "count")
			check(t, got, 0, "lists", "prompts", "count")
			check(t, got, 2, "server", "tools")
			check(t, got, "answers", "server", "state")
			check(t, got, []any{}, "server", "clients")
			check(t, got, 0, "server", "calls")

			list = s.api("GET", "servers/"+s.id()+"/tools", 200)
			check(t, list, "buggregator", "by")
			check(t, list, len(findOrders)+len(payOrder), "size")
			check(t, list, "find_orders", "data", 0, "name")
			check(t, list, map[string]any{"type": "string"}, "data", 0, "input_schema", "properties", "password")
			check(t, list, nil, "data", 0, "annotations")
			check(t, list, true, "data", 1, "annotations", "destructiveHint")
			check(t, s.list("servers/" + s.id() + "/resources")[0], "shop://rules?token=***", "uri")
			check(t, s.list("servers/"+s.id()+"/prompts"), []any{})

			check(t, s.list("calls"), []any{})
			check(t, s.list("runs"), []any{})
			for _, c := range s.list("calls?service=1") {
				check(t, c, "buggregator", "source")
			}
			check(t, s.refresh(`{}`, 200), false, "lists", "tools", "changed")
			f.mu.Lock()
			defer f.mu.Unlock()
			heard := strings.Join(f.heard, ", ")
			want := "server/discover, tools/list, tools/list, resources/list"
			if f.legacy {
				want = "initialize, notifications/initialized s1, tools/list s1, tools/list s1, resources/list s1, DELETE s1"
				heard, _ = strings.CutPrefix(heard, "server/discover, ") // only before it is known
			}
			if heard != want+", "+want {
				t.Errorf("the server heard %s", heard)
			}
		})
	}
}

func TestRefresh_Key(t *testing.T) {
	f := newFake()
	f.key = "Bearer hunter2-hunter2"
	s := shop(t, f.ServeHTTP)
	check(t, s.refresh(`{}`, 409), "key_needed", "reason")
	check(t, s.list("servers")[0], "needs_key", "state")
	// Given with the request, it is not kept.
	s.refresh(`{"authorization":"Bearer hunter2-hunter2"}`, 200)
	check(t, s.refresh(`{}`, 409), "key_needed", "reason")
	// A key the server refused is not remembered, one it took is.
	s.post(callOrders, "Authorization", "Bearer wrong")
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), "none", "refresh", "key")
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":%q,"io.modelcontextprotocol/clientCapabilities":{}}}}`, modern)
	s.post(body, "Authorization", f.key, "Mcp-Method", "tools/list")
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), "in_memory", "refresh", "key")
	s.refresh(`{}`, 200)
	for _, table := range []string{"mcp_parts WHERE body", "mcp_calls WHERE args_start || answer_start || error", "mcp_lists WHERE items", "mcp_servers WHERE url || target"} {
		if n := s.count(`SELECT COUNT(*) FROM ` + table + ` LIKE '%hunter2%'`); n != 0 {
			t.Errorf("the key is stored: %s", table)
		}
	}
	// The key has run out: it is asked for, not tried again.
	f.mu.Lock()
	f.key = "Bearer other"
	f.mu.Unlock()
	check(t, s.refresh(`{}`, 409), "key_needed", "reason")
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), "none", "refresh", "key")

	for _, bad := range []string{`{"Host":"x"}`, `{"Mcp-Session-Id":"x"}`, `{"X-Key":"a\nb"}`, `{"a b":"x"}`, `[]`} {
		s.refresh(bad, 400)
	}
}

// The key of an agent is for its address only, and for nobody with sign-in.
func TestRefresh_KeyNotUsed(t *testing.T) {
	var got []string
	u := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path+" "+r.Header.Get("Authorization"))
		answerJSONBody(w, 200, okAnswer)
	})
	call := func(s *stand) {
		req := s.request(context.Background(), "POST", "/mcp/shop", callOrders, "Authorization", "Bearer abc")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		got = nil
	}
	s := newStand(t, Config{SignIn: true, Servers: []ServerConfig{{Name: "shop", URL: u + "/a"}}})
	call(s)
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), "none", "refresh", "key")
	check(t, s.refresh(`{}`, 502), "bad_answer", "reason")
	if len(got) == 0 || got[0] != "/a " {
		t.Errorf("with sign-in the server got %v", got)
	}

	s = newStand(t, Config{})
	s.put("shop", fmt.Sprintf(`{"url":"%s/a"}`, u), 200)
	call(s)
	s.put("shop", fmt.Sprintf(`{"url":"%s/b"}`, u), 200)
	s.refresh(`{}`, 502)
	if len(got) == 0 || got[0] != "/b " {
		t.Errorf("another address got %v", got)
	}
}

func TestRefresh_Errors(t *testing.T) {
	reason := func(cfg ServerConfig, forward string, status int, want string) {
		t.Helper()
		s := newStand(t, Config{Forward: forward, Servers: []ServerConfig{cfg}})
		got := s.refresh(`{}`, status)
		check(t, got, want, "reason")
		if at(got, "message") == "" || at(got, "kind") == nil {
			t.Errorf("the error is %v", got)
		}
	}
	gone := upstream(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	away := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.2:1/", http.StatusTemporaryRedirect)
	})
	page := upstream(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") })
	reason(ServerConfig{Name: "a", URL: gone}, "any", 502, "bad_answer")
	reason(ServerConfig{Name: "a", URL: page}, "any", 502, "bad_answer")
	reason(ServerConfig{Name: "a", URL: away}, "any", 502, "not_reached")
	reason(ServerConfig{Name: "a", URL: "http://127.0.0.1:1/mcp"}, "any", 502, "not_reached")
	reason(ServerConfig{Name: "a", URL: gone}, "off", 403, "forward_off")
	// The address is checked when it is dialled.
	reason(ServerConfig{Name: "a", URL: "http://169.254.169.254/mcp"}, "any", 502, "not_reached")
	reason(ServerConfig{Name: "a", URL: gone}, "public", 502, "not_reached")

	old := askTime
	askTime = 100 * time.Millisecond
	defer func() { askTime = old }()
	slow := upstream(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		<-r.Context().Done()
	})
	reason(ServerConfig{Name: "a", URL: slow}, "any", 502, "not_reached")

	s := newStand(t, Config{})
	f := s.tap("files")
	f.send(f.msg(1, "in", hello), f.msg(2, "out", helloA), f.msg(3, "in", `{"id":8,"method":"tools/list"}`), f.msg(4, "out", `{"id":8,"result":{"tools":[`+payOrder+`]}}`))
	check(t, s.refresh(`{}`, 409), "program", "reason")
	list := s.api("GET", "servers/"+s.id()+"/tools", 200)
	check(t, list, map[string]any{"can": false, "why_not": "program", "key": "none"}, "refresh")
	check(t, list, "agent", "by")
	check(t, list, "claude-code", "client")
	check(t, list, "pay_order", "data", 0, "name")
	s.api("GET", "servers/nope/tools", 404)
}

// One list that fails does not take the others along.
func TestRefresh_OneListFails(t *testing.T) {
	f := newFake()
	s := shop(t, f.ServeHTTP)
	s.refresh(`{}`, 200)
	f.mu.Lock()
	f.fails = "resources/list"
	f.mu.Unlock()
	got := s.refresh(`{}`, 200)
	check(t, got, map[string]any{"code": -32603, "text": "it broke"}, "lists", "resources", "error")
	check(t, got, 2, "lists", "tools", "count")
	check(t, s.list("servers/" + s.id() + "/resources")[0], "rules", "name")

	f.mu.Lock()
	f.fails, f.pages = "", "loop"
	f.mu.Unlock()
	got = s.refresh(`{}`, 200)
	if text, _ := at(got, "lists", "tools", "error", "text").(string); !strings.Contains(text, "do not end") {
		t.Errorf("a list without an end: %v", got)
	}
}

func TestLists_Versions(t *testing.T) {
	f := newFake()
	s := shop(t, f.ServeHTTP)
	tools := func(pages ...[]string) map[string]any {
		t.Helper()
		f.mu.Lock()
		f.tools = pages
		f.mu.Unlock()
		time.Sleep(2 * time.Millisecond) // versions are told apart by their time
		return s.refresh(`{}`, 200)
	}
	first := at(tools([]string{findOrders, payOrder}), "lists", "tools", "hash")
	check(t, tools([]string{payOrder}, []string{findOrders}), false, "lists", "tools", "changed") // shuffled
	told := s.told.count("events.project.default", ServerEvent)
	check(t, tools([]string{findOrders}), true, "lists", "tools", "changed")
	if n := s.told.count("events.project.default", ServerEvent); n != told+1 {
		t.Errorf("another list was told %d times", n-told)
	}
	// Back to the first one: it is the current one again, not a third.
	check(t, tools([]string{findOrders, payOrder}), first, "lists", "tools", "hash")
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), 2, "versions")
	for i := range maxVersions + 3 {
		tools([]string{fmt.Sprintf(`{"name":"t%d"}`, i)})
	}
	list := s.api("GET", "servers/"+s.id()+"/tools", 200)
	check(t, list, maxVersions, "versions")
	check(t, list, fmt.Sprintf("t%d", maxVersions+2), "data", 0, "name")

	// By age all but the newest go, with the server all.
	if _, err := s.m.PruneBefore(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := s.count(`SELECT COUNT(*) FROM mcp_lists WHERE kind = 'tools'`); n != 1 {
		t.Errorf("%d versions are left", n)
	}
}

func TestLists_GoWithTheServerAndItsAddress(t *testing.T) {
	a, b := upstream(t, newFake().ServeHTTP), upstream(t, newFake().ServeHTTP)
	s := newStand(t, Config{})
	s.put("shop", fmt.Sprintf(`{"url":%q}`, a), 200)
	s.refresh(`{}`, 200)
	s.put("shop", fmt.Sprintf(`{"url":%q}`, b), 200)
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), nil, "hash")
	s.put("shop", fmt.Sprintf(`{"url":%q}`, a), 200)
	check(t, s.api("GET", "servers/"+s.id()+"/tools", 200), 2, "count")
	s.api("DELETE", "servers/"+s.id(), 200)
	if n := s.count(`SELECT COUNT(*) FROM mcp_lists`); n != 0 {
		t.Errorf("%d lists are left", n)
	}
}

func TestLists_Usage(t *testing.T) {
	f := newFake()
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") != "" {
			f.ServeHTTP(w, r)
			return
		}
		answerJSONBody(w, 200, okAnswer)
	})
	for range 3 {
		s.post(callOrders)
	}
	s.refresh(`{}`, 200)
	s.m.rec.queue.Flush()
	if _, err := s.db.Exec(`UPDATE mcp_calls SET duration_ms = 10 * (SELECT COUNT(*) FROM mcp_calls n WHERE n.service = 0 AND n.id <= mcp_calls.id),
		state = CASE WHEN id = (SELECT MAX(id) FROM mcp_calls WHERE service = 0) THEN 'tool_error' ELSE state END WHERE service = 0`); err != nil {
		t.Fatal(err)
	}
	tool := s.list("servers/" + s.id() + "/tools")[0]
	check(t, tool, 3, "calls")
	check(t, tool, 1, "failed")
	check(t, tool, 20, "median_ms")
	check(t, s.list("servers/" + s.id() + "/tools")[1], nil, "median_ms")
}

// Without contents only names and sizes are kept, and a huge list keeps the
// names of its end.
func TestLists_NamesAndHuge(t *testing.T) {
	f := newFake()
	s := newStand(t, Config{Names: true, Servers: []ServerConfig{{Name: "shop", URL: upstream(t, f.ServeHTTP)}}})
	s.refresh(`{}`, 200)
	list := s.api("GET", "servers/"+s.id()+"/tools", 200)
	check(t, list, false, "content")
	check(t, list, "find_orders", "data", 0, "name")
	check(t, list, len(findOrders), "data", 0, "size")
	check(t, list, nil, "data", 0, "description")
	check(t, list, nil, "data", 0, "input_schema")
	if n := s.count(`SELECT COUNT(*) FROM mcp_lists WHERE items LIKE '%by status%'`); n != 0 {
		t.Error("contents are stored")
	}

	big := fmt.Sprintf(`{"name":"big","description":%q}`, strings.Repeat("x", maxListBytes))
	f = &fakeMCP{tools: [][]string{{findOrders, big, payOrder}}}
	s = shop(t, f.ServeHTTP)
	s.refresh(`{}`, 200)
	list = s.api("GET", "servers/"+s.id()+"/tools", 200)
	check(t, list, true, "truncated")
	check(t, list, nil, "data", 1, "description")
	check(t, list, len(big), "data", 1, "size")
	check(t, list, true, "data", 2, "annotations", "destructiveHint")
}

// The same entries seen again bring what is known of them now.
func TestLists_SeenAgain(t *testing.T) {
	const page = `{"resources":[{"uri":"shop://rules","name":"rules"}]}`
	up := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		result := page
		if m.Method == "server/discover" {
			result = `{"supportedVersions":["2026-07-28"],"capabilities":{"resources":{}}}`
		}
		answerJSONBody(w, 200, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, m.ID, result))
	})
	db := openDB(t)
	for _, names := range []bool{true, false} {
		s := standOn(t, db, Config{Names: names, Servers: []ServerConfig{{Name: "shop", URL: up}}})
		s.refresh(`{}`, 200)
		for _, kind := range []string{"resources", "prompts"} {
			check(t, s.api("GET", "servers/"+s.id()+"/"+kind, 200), !names, "content")
		}
	}

	s := newStand(t, Config{})
	const ask = `{"id":8,"method":"resources/list"}`
	for i, content := range []string{"names", ""} {
		f := s.tap("files")
		if content != "" {
			f.head.Content = content
		}
		n := 10 * i
		f.send(f.msg(n+1, "in", hello), f.msg(n+2, "out", helloA), f.msg(n+3, "in", ask), f.msg(n+4, "out", `{"id":8,"result":`+page+`}`))
	}
	list := s.api("GET", "servers/"+s.id()+"/resources", 200)
	check(t, list, true, "content")
	check(t, list, 1, "versions")
	check(t, list, 37, "size")
	check(t, list, 37, "data", 0, "size")
}

// What is beyond the limits is counted, and another number is another list.
func TestLists_Counted(t *testing.T) {
	many := func(n int) (page []string) {
		for i := range n {
			page = append(page, fmt.Sprintf(`{"name":"t%d"}`, i))
		}
		return page
	}
	f := &fakeMCP{tools: [][]string{many(maxListItems + 1)}}
	s := shop(t, f.ServeHTTP)
	s.refresh(`{}`, 200)
	f.mu.Lock()
	f.tools = [][]string{many(maxListItems + 500)}
	f.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	got := s.refresh(`{}`, 200)
	check(t, got, maxListItems+500, "lists", "tools", "count")
	check(t, got, true, "lists", "tools", "changed")
	check(t, got, maxListItems+500, "server", "tools")
}

// A list nobody reads to its end does not stay in memory, nor do names of any
// length.
func TestLists_Unfinished(t *testing.T) {
	old := pagesFor
	pagesFor = 300 * time.Millisecond
	defer func() { pagesFor = old }()
	began := time.Now()
	r := &recorder{now: func() time.Time { return began }} // all in one tick of the clock
	l := r.link(&server{}, http.Header{})
	page := make([]json.RawMessage, 30)
	for i := range page {
		page[i] = json.RawMessage(fmt.Sprintf(`{"name":"%d%s"}`, i, strings.Repeat("n", 300<<10)))
	}
	r.mu.Lock()
	for i := range 2 * maxOpenPages {
		l.listed(&call{callRow: callRow{Method: "tools/list"}}, tools, tools.readItems(page, true, true, nil), fmt.Sprint(i))
	}
	total := 0
	for _, p := range r.pages {
		total += p.bytes
		if p.count != len(page) || !p.cut || p.bytes > maxListBytes+maxNameBytes {
			t.Errorf("a list of %d, %d bytes, cut: %v", p.count, p.bytes, p.cut)
		}
	}
	if len(r.pages) == 0 || total > maxOpenBytes {
		t.Errorf("%d lists of %d bytes are open", len(r.pages), total)
	}
	r.mu.Unlock()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r.mu.Lock()
		n := len(r.pages)
		r.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d lists are still open", n)
		}
	}
}

// Over the old HTTP+SSE a list is what an agent asked for: its answers come on
// the stream. Buggregator does not ask such a server itself.
func TestLists_OldSSE(t *testing.T) {
	u := oldServer(t, func(*http.Request) string { return "/messages/?session_id=s%201" }, func(body string, say func(string)) {
		switch {
		case strings.Contains(body, "initialize"):
			say(oldHelloA)
		case strings.Contains(body, `"cursor"`):
			say(`{"jsonrpc":"2.0","id":2,"result":{"tools":[` + payOrder + `]}}`)
		case strings.Contains(body, "tools/list"):
			say(`{"jsonrpc":"2.0","id":1,"result":{"tools":[` + findOrders + `],"nextCursor":"p1"}}`)
		}
	})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}}})
	a := s.connect()
	for _, body := range []string{oldHello, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"cursor":"p1"}}`} {
		a.post(body, 202)
		a.event()
	}
	var list map[string]any
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) { // the record is beside the talk
		if list = s.api("GET", "servers/"+s.id()+"/tools", 200); list["hash"] != nil || time.Now().After(end) {
			break
		}
	}
	check(t, list, 2, "count")
	check(t, list, "agent", "by")
	check(t, list, "cursor", "client")
	check(t, list, map[string]any{"can": false, "why_not": "old_sse", "key": "none"}, "refresh")
	check(t, s.refresh(`{}`, 409), "old_sse", "reason")
}
