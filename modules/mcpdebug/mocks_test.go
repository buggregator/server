package mcpdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const mockedTools = `{"jsonrpc":"2.0","id":1,"result":{"tools":[
	{"name":"find_orders","title":"Find","description":"Find orders.","inputSchema":{"type":"object","properties":{"status":{"type":"string"},"token":{"type":"string"}}},"outputSchema":{"type":"object"},"annotations":{"readOnlyHint":true},"_meta":{"limit":5}},
	{"name":"pay_order","inputSchema":{"type":"object"}}]}}`

// mockOfShop is a stand whose shop has answered some calls, is off now, and has
// a mock.
func mockOfShop(t *testing.T, cfg Config) *stand {
	t.Helper()
	off := false
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if off {
			panic(http.ErrAbortHandler)
		}
		raw, _ := io.ReadAll(r.Body)
		var q struct {
			Method string
			Params struct{ Arguments map[string]any }
		}
		_ = json.Unmarshal(raw, &q)
		args := q.Params.Arguments
		switch {
		case q.Method == "tools/list":
			answerJSONBody(w, 200, mockedTools)
		case args["status"] == "bad":
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"no such status"}],"isError":true}}`)
		default:
			n := fmt.Sprint(args["status"], " ", args["limit"])
			answerJSONBody(w, 200, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":%q}],"structuredContent":{"of":%q,"api_key":"topsecret1","auth":%q}}}`,
				n, n, r.Header.Get("Authorization")))
		}
	})
	cfg.Servers = []ServerConfig{{Name: "shop", URL: url + "/mcp"}}
	s := newStand(t, cfg)
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, args := range []string{`{}`, `{"status":"paid"}`, `{"status":"paid","limit":5}`, `{"status":"bad"}`, `{"status":"new","token":"agentsecret1"}`} {
		s.post(findCall(args), "Authorization", "Bearer headersecret1")
	}
	off = true
	return s
}

func findCall(args string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_orders","arguments":` + args + `}}`
}

// say posts a message to an address and returns the status and the answer.
func (s *stand) say(path, body string, headers ...string) (*http.Response, map[string]any) {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", path, body, headers...))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var v map[string]any
	if len(raw) > 0 && json.Unmarshal(raw, &v) != nil {
		s.t.Fatalf("%s: %s", path, raw)
	}
	return resp, v
}

// do is a request with a body to the API.
func (s *stand) do(method, path, body string, want int) map[string]any {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), method, "/api/mcp/"+path, body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || resp.StatusCode != want {
		s.t.Fatalf("%s %s: %d %v %v, want %d", method, path, resp.StatusCode, v, err, want)
	}
	return v
}

// TestMock_OfCaught: the tools and the answers by arguments of a server that is
// off, without its keys.
func TestMock_OfCaught(t *testing.T) {
	s := mockOfShop(t, Config{})
	made := s.do("POST", "mocks", `{"from_server":"shop"}`, 200)
	check(t, made, "shop", "name")
	check(t, made, s.url+"/mcp/mock/shop", "address")
	check(t, made, "shop", "made_from")
	check(t, made, 2, "tools_count")
	check(t, made, 5, "answers_count")
	check(t, made, "Find", "tools", 0, "title")
	check(t, made, map[string]any{"_meta": map[string]any{"limit": 5}}, "tools", 0, "more")
	check(t, made, []any{}, "tools", 1, "answers")
	raw := string(marshal(made))
	for _, key := range []string{"topsecret1", "agentsecret1", "headersecret1"} {
		if strings.Contains(raw, key) {
			t.Errorf("the key %s is in the mock", key)
		}
	}

	_, list := s.say("/mcp/mock/shop", `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
	var real any
	_ = json.Unmarshal([]byte(mockedTools), &real)
	check(t, list, at(real, "result", "tools"), "result", "tools")
	for args, want := range map[string]string{
		`{}`: "<nil> <nil>", `{"status":"paid"}`: "paid <nil>", `{"limit":5.0,"status":"paid"}`: "paid 5", `{"status":"bad"}`: "no such status",
		`{"status":"new","token":"other"}`: "new <nil>", `{"status":"paid","limit":6}`: "paid <nil>",
		`{"status":"gone"}`: "«shop» is a mock in Buggregator and has no answer of find_orders for these arguments. Add one there.",
	} {
		_, got := s.say("/mcp/mock/shop", findCall(args))
		check(t, got, want, "result", "content", 0, "text")
		if isError := want == "no such status" || strings.Contains(want, "no answer"); (at(got, "result", "isError") == true) != isError {
			t.Errorf("%s: isError %v", args, at(got, "result", "isError"))
		}
	}
	s.do("POST", "mocks", `{"from_server":"shop"}`, 409)
	s.do("POST", "mocks", `{"from_server":"nobody"}`, 404)
	s.do("POST", "mocks", `{"from_server":"shop","name":"Shop 2"}`, 400)
	// A mock of a mock has no answers: nobody real gave them.
	check(t, s.do("POST", "mocks", `{"from_server":"mock/shop","name":"again"}`, 200), 0, "answers_count")
}

// TestMock_Marked: nobody takes its calls for those of the real server.
func TestMock_Marked(t *testing.T) {
	s := mockOfShop(t, Config{}).feed()
	s.do("POST", "mocks", `{"from_server":"shop"}`, 200)
	before := at(s.list("servers"), 0)
	if at(before, "name") != "mock/shop" { // by name
		t.Fatal(before)
	}
	s.say("/mcp/mock/shop", findCall(`{"status":"bad"}`))
	s.until("tool_error")
	one := s.call()
	mark := map[string]any{"rule_id": "", "name": "shop", "what": "mock", "text": "answered by a mock"}
	check(t, one, mark, "call", "changed")
	check(t, one, "mock/shop", "call", "server", "name")
	check(t, one, "mock", "call", "server", "transport")
	check(t, one, "agent", "call", "source")
	servers := s.list("servers")
	check(t, servers, "mock", 0, "transport")
	check(t, servers, 1, 0, "calls")
	check(t, servers, 5, 1, "calls")
	for _, p := range s.list("problems") {
		if at(p, "server", "name") != "shop" {
			t.Errorf("a problem of a mock: %v", p)
		}
	}
	for key, card := range s.cards() {
		check(t, card, "mock", "changed", "what")
		if !strings.HasPrefix(key, "mcp:run:") {
			t.Errorf("a card %s", key)
		}
	}
	// A rule works on it too, and is the mark then.
	id := at(s.do("POST", "rules", `{"server":"mock/shop","action":"error","text":"503"}`, 200), "id")
	_, got := s.say("/mcp/mock/shop", findCall(`{}`))
	check(t, got, "503", "result", "content", 0, "text")
	s.until("tool_error")
	check(t, s.call(), id, "call", "changed", "rule_id")
}

// TestMock_Legacy: a talk in the older protocol, and by persons, with passing on
// to real servers switched off.
func TestMock_Legacy(t *testing.T) {
	s := newStand(t, Config{Forward: "off"})
	made := s.do("PUT", "mocks/shop", `{"title":"Shop","version":"1","instructions":"Be kind.","tools":[{"name":"get_order","annotations":{"readOnlyHint":true},"answers":[{"when":{"id":1004},"text":"order 1004"},{"text":"some order","delay_ms":40}]}]}`, 200)
	old := []string{"Mcp-Protocol-Version", ""}
	resp, hi := s.say("/mcp/mock/shop", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"old-agent","version":"3"}}}`, old...)
	check(t, hi, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": "Be kind.",
		"serverInfo": map[string]any{"name": "shop", "title": "Shop", "version": "1"}}, "result")
	old = []string{"Mcp-Protocol-Version", "2025-06-18", "Mcp-Session-Id", resp.Header.Get("Mcp-Session-Id")}
	if resp, _ := s.say("/mcp/mock/shop", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, old...); resp.StatusCode != 202 {
		t.Errorf("a notification: %d", resp.StatusCode)
	}
	const call = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_order","arguments":{"id":%d}}}`
	_, got := s.say("/mcp/mock/shop", fmt.Sprintf(call, 1004), old...)
	check(t, got, map[string]any{"content": []any{map[string]any{"type": "text", "text": "order 1004"}}}, "result")
	s.until("ok")
	check(t, s.call(), "old-agent", "client", "name")
	_, got = s.say("/mcp/mock/shop", fmt.Sprintf(call, 5), old...)
	check(t, got, "some order", "result", "content", 0, "text")
	s.until("ok")
	if took := at(s.call(), "call", "duration_ms").(float64); took < 40 {
		t.Errorf("delay_ms: it took %v ms", took)
	}
	resp, got = s.say("/mcp/mock/shop", `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`, old...)
	check(t, []any{resp.StatusCode, at(got, "error", "code")}, []any{200, -32601})
	for method, want := range map[string]int{"GET": 405, "DELETE": 200} {
		resp, err := http.DefaultClient.Do(s.request(t.Context(), method, "/mcp/mock/shop", ""))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d", method, resp.StatusCode)
		}
	}
	// A person tries it.
	s.do("POST", "call", fmt.Sprintf(`{"server":%q,"tool":"get_order","arguments":{"id":1004}}`, at(made, "server")), 202)
	s.until("ok")
	one := s.call()
	check(t, one, "order 1004", "answer", "text")
	check(t, one, "form", "call", "source")
	check(t, one, "mock", "call", "changed", "what")
}

func TestMock_Modern(t *testing.T) {
	s := newStand(t, Config{})
	s.do("PUT", "mocks/shop", `{"tools":[{"name":"get_order","answers":[{"content":[{"type":"image","data":"eA==","mimeType":"image/png"}],"structured":{"n":1}}]}]}`, 200)
	_, got := s.say("/mcp/mock/shop", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	check(t, got, modern, "result", "supportedVersions", 0)
	check(t, got, "shop", "result", "_meta", "io.modelcontextprotocol/serverInfo", "name")
	for _, field := range []string{"resultType", "ttlMs", "cacheScope", "capabilities"} {
		if at(got, "result", field) == nil {
			t.Errorf("server/discover without %s", field)
		}
	}
	_, got = s.say("/mcp/mock/shop", `{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"get_order"}}`)
	check(t, got, "complete", "result", "resultType")
	check(t, got, "image", "result", "content", 0, "type")
	check(t, got, 1, "result", "structuredContent", "n")
	check(t, got, "a", "id")
	for _, tt := range []struct {
		path, body, version string
		status, code        int
	}{
		{"shop", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope"}}`, modern, 200, -32602},
		{"shop", `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen"}`, modern, 404, -32601},
		{"shop", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "2099-01-01", 400, -32022},
		{"shop", `{"jsonrpc"`, modern, 400, -32700},
		{"nobody", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, modern, 404, -32000},
		{"shop/more", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, modern, 404, -32000},
	} {
		resp, got := s.say("/mcp/mock/"+tt.path, tt.body, "Mcp-Protocol-Version", tt.version)
		check(t, []any{resp.StatusCode, at(got, "error", "code")}, []any{tt.status, tt.code})
	}
}

// TestMock_Edit: a change acts at once, what was read can be sent back, all of
// it outlives a restart and goes with its deletion.
func TestMock_Edit(t *testing.T) {
	db := openDB(t)
	s := standOn(t, db, Config{})
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t"}}`
	made := s.do("PUT", "mocks/shop", `{"project":"p","tools":[{"name":"t","answers":[{"text":"one"}]}]}`, 200)
	s.say("/mcp/mock/shop", call)
	again := s.do("PUT", "mocks/shop", string(marshal(made)), 200)
	for _, field := range []string{"tools", "server", "created_at", "project"} {
		check(t, again, at(made, field), field)
	}
	s.do("PUT", "mocks/shop", strings.Replace(string(marshal(made)), `"one"`, `"two"`, 1), 200)
	s.do("PUT", "mocks/shop", `{"project":"q","tools":[]}`, 409)
	for _, bad := range []string{`{}`, `{"tools":[{}]}`, `{"tools":[{"name":"t"},{"name":"t"}]}`, `{"tools":[{"name":"t","input_schema":[]}]}`, `[`,
		`{"tools":[{"name":"t","answers":[{"text":"a","content":[]}]}]}`, `{"tools":[{"name":"t","answers":[{"content":["a"]}]}]}`,
		`{"tools":[{"name":"t","answers":[{"delay_ms":-1}]}]}`, `{"tools":[{"name":"t","answers":[null]}]}`} {
		s.do("PUT", "mocks/shop", bad, 400)
	}
	s.m.rec.queue.Flush()

	s2 := &stand{t: t, m: New(Config{SlowMs: 5000}), db: db, told: &notices{}}
	if err := s2.m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer s2.m.Close()
	if k, row := s2.m.mockOf("shop"); k == nil || k.Tools[0].Answers[0].Text != "two" || row.ID != made["server"] || row.Project != "p" {
		t.Errorf("after a restart: %+v %+v", k, row)
	}

	_, got := s.say("/mcp/mock/shop", call)
	check(t, got, "two", "result", "content", 0, "text")
	check(t, s.api("GET", "mocks", 200), "shop", "data", 0, "name")
	s.api("DELETE", "mocks/shop", 200)
	s.api("GET", "mocks/shop", 404)
	check(t, s.list("mocks"), []any{})
	check(t, s.list("servers"), []any{})
	check(t, s.list("calls"), []any{})
	if resp, _ := s.say("/mcp/mock/shop", call); resp.StatusCode != 404 {
		t.Errorf("a deleted mock answers %d", resp.StatusCode)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM mcp_mocks`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d mocks are left, %v", left, err)
	}
}

// TestMock_NothingCaught: why there is nothing to make one of.
func TestMock_NothingCaught(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, mockedTools) })
	s.do("POST", "mocks", `{"from_server":"shop"}`, 409)
	s.do("POST", "mocks", `{}`, 400)
	s = mockOfShop(t, Config{Names: true})
	s.do("POST", "mocks", `{"from_server":"shop"}`, 409)
}

// TestMock_AgentLeaves: a held answer does not outlive the exchange.
func TestMock_AgentLeaves(t *testing.T) {
	s := newStand(t, Config{})
	s.do("PUT", "mocks/shop", `{"tools":[{"name":"t","answers":[{"text":"late","delay_ms":600000}]}]}`, 200)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if resp, err := http.DefaultClient.Do(s.request(ctx, "POST", "/mcp/mock/shop", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t"}}`)); err == nil {
		resp.Body.Close()
		t.Fatal("it answered")
	}
	s.until("cancelled")
}

// TestMock_MadeDuringCleaning: one that is stored, but not yet behind its
// address, is not idle.
func TestMock_MadeDuringCleaning(t *testing.T) {
	s := newStand(t, Config{})
	s.do("PUT", "mocks/shop", `{"tools":[]}`, 200)
	s.m.rec.mu.Lock()
	delete(s.m.servers, "mock/shop")
	s.m.rec.mu.Unlock()
	if _, err := s.m.PruneBefore(t.Context(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_mocks`).Scan(&left); err != nil || left != 1 {
		t.Errorf("%d mocks are stored, %v, want 1", left, err)
	}
}

// TestMock_TakenBack: PUT takes what was made of a server whose empty objects
// are lists, as those of PHP.
func TestMock_TakenBack(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"t","inputSchema":{"type":"object"},"annotations":[]}]}}`)
	})
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	made := s.do("POST", "mocks", `{"from_server":"shop"}`, 200)
	s.do("PUT", "mocks/shop", string(marshal(made)), 200)
}
