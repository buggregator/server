package mcpdebug

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// tool calls a tool as an agent does; failed is its error.
func (s *stand) tool(name string, args map[string]any) (v any, failed string) {
	s.t.Helper()
	s.m.rec.queue.Flush()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	s.m.RegisterMCPTools(server)
	ct, st := sdkmcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	defer ss.Close()
	cs, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		s.t.Fatal(err)
	}
	text := res.Content[0].(*sdkmcp.TextContent).Text
	if res.IsError {
		return nil, text
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		s.t.Fatalf("%v in %s", err, text)
	}
	return v, ""
}

func (s *stand) agent(name string, args map[string]any) any {
	s.t.Helper()
	v, failed := s.tool(name, args)
	if failed != "" {
		s.t.Fatalf("%s %v: %s", name, args, failed)
	}
	return v
}

// The reasons are in the first answer: a failed call, a program that did not
// start, a server nobody reaches, one that wants a key.
func TestMCP_Problems(t *testing.T) {
	locked := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 401, `{"error":"no token"}`) })
	s := newStand(t, Config{Servers: []ServerConfig{
		{Name: "shop", URL: upstream(t, byTool) + "/mcp"}, {Name: "off", URL: "http://127.0.0.1:1/mcp"}, {Name: "locked", URL: locked}, {Name: "idle", URL: locked}}})
	s.post(toolCall("refund"))
	s.post(toolCall("refund"))
	s.post(strings.Replace(toolCall("gone"), "paid", "other", 1))
	s.post(callOrders)
	s.post(`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	for _, name := range []string{"off", "locked"} {
		resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", "/mcp/"+name, callOrders))
		if err != nil {
			t.Fatal(err)
		}
		// An agent that leaves before the end of the answer has cancelled the call.
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	s.until(stateProtocol)
	f, one := s.tap("stock"), 1
	f.send(f.msg(10, "in", hello), f.after(20, mcpwire.Frame{Kind: mcpwire.Stderr, Text: "Error: Cannot find module 'pg'\n", Size: 31}),
		f.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	fine := s.tap("files")
	fine.send(fine.msg(10, "in", hello), fine.msg(200, "out", helloA), fine.after(300, mcpwire.Frame{Kind: mcpwire.End, Signal: "SIGTERM"}))

	v := s.agent("mcp_problems", nil)
	servers := map[string]any{}
	for _, one := range at(v, "servers").([]any) {
		servers[at(one, "name").(string)] = one
	}
	if len(servers) != 3 {
		t.Errorf("the bad servers are %v", at(v, "servers"))
	}
	check(t, servers, "did_not_start", "stock", "last_start", "state")
	check(t, servers, 1, "stock", "last_start", "exit_code")
	check(t, servers, "Error: Cannot find module 'pg'\n", "stock", "last_start", "stderr")
	check(t, servers, "unreachable", "off", "state")
	check(t, servers, "needs_key", "locked", "state")
	if why, _ := at(servers, "off", "error").(string); !strings.Contains(why, "refused") {
		t.Errorf("why off is not reached: %q", why)
	}
	check(t, v, "idle", "never_called", 0, "name")

	v = s.agent("mcp_problems", map[string]any{"server": "shop"})
	check(t, v, 2, "failures", 1, "count")
	check(t, v, "Bank answered 404", "failures", 1, "error", "text")
	check(t, v, "unknown_tool", "failures", 0, "explain")
	if n := len(at(v, "failures").([]any)); n != 2 {
		t.Errorf("%d kinds of failures, want 2: %v", n, at(v, "failures"))
	}
	id := at(v, "failures", 1, "last_call_id")
	check(t, s.agent("mcp_call", map[string]any{"id": id}), "Bank answered 404", "answer", "text")

	// After a fix only what is new counts.
	v = s.agent("mcp_problems", map[string]any{"server": "shop", "since": time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)})
	check(t, v, []any{}, "failures")
}

func TestMCP_CallsAndServers(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-List") != "" {
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"find_orders","description":"Finds orders. Use key sk-ant-api03-abcdefghijklmnopqrstuvwx",
				"inputSchema":{"type":"object","properties":{"status":{"enum":["PAID"]},"password":{"type":"string"}}}}]}}`)
			return
		}
		byTool(w, r)
	})
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "X-List", "1")
	for range 3 {
		s.post(callOrders)
	}
	v := s.agent("mcp_calls", map[string]any{"limit": 2})
	check(t, v, "shop", "calls", 0, "server")
	v = s.agent("mcp_calls", map[string]any{"limit": 2, "before": at(v, "next")})
	if n := len(at(v, "calls").([]any)); n != 1 || at(v, "next") != nil {
		t.Errorf("the second page has %d calls, want the last one: %v", n, v)
	}
	check(t, s.agent("mcp_calls", map[string]any{"service": true}), "tools/list", "calls", 0, "method")
	if v := s.agent("mcp_calls", map[string]any{"state": "failed"}); at(v, "hint") == nil {
		t.Errorf("no word about an empty answer: %v", v)
	}

	v = s.agent("mcp_servers", map[string]any{"server": "shop"})
	check(t, v, 3, "server", "tools", 0, "calls")
	check(t, v, "/mcp/shop on Buggregator", "server", "address")
	v = s.agent("mcp_servers", map[string]any{"server": "shop", "tool": "find_orders"})
	check(t, v, "string", "tool", "input_schema", "properties", "password", "type") // a name, no secret
	check(t, v, "PAID", "tool", "input_schema", "properties", "status", "enum", 0)
	check(t, s.agent("mcp_servers", nil), 1, "servers", 0, "tools")

	for _, bad := range []struct {
		tool, says string
		args       map[string]any
	}{
		{"mcp_calls", "there are: shop", map[string]any{"server": "shpo"}},
		{"mcp_calls", "state must be", map[string]any{"state": "bad"}},
		{"mcp_calls", "not a time", map[string]any{"since": "yesterday"}},
		{"mcp_calls", "before must be", map[string]any{"before": "1"}},
		{"mcp_servers", "it has: find_orders", map[string]any{"server": "shop", "tool": "find"}},
		{"mcp_call", "no call with this id", map[string]any{"id": "x"}},
		{"mcp_wait", "state must be", map[string]any{"state": "running"}},
	} {
		if _, failed := s.tool(bad.tool, bad.args); !strings.Contains(failed, bad.says) {
			t.Errorf("%s %v says %q, want %q", bad.tool, bad.args, failed, bad.says)
		}
	}
}

func TestMCP_NoServers(t *testing.T) {
	s := newStand(t, Config{})
	for _, name := range []string{"mcp_problems", "mcp_calls", "mcp_servers"} {
		if hint, _ := at(s.agent(name, nil), "hint").(string); !strings.Contains(hint, "mcp-tap") {
			t.Errorf("%s does not say how to connect a server: %q", name, hint)
		}
	}
}

func TestMCP_Wait(t *testing.T) {
	s := shop(t, byTool)
	s.post(toolCall("refund"))
	cursor := at(s.agent("mcp_calls", nil), "cursor")
	s.post(toolCall("ask"))
	v := s.agent("mcp_wait", map[string]any{"since": cursor, "timeout_sec": 1})
	check(t, v, true, "timed_out")
	check(t, v, "waiting", "open", 0, "state")

	// One after the other, none is passed over.
	s.post(callOrders)
	s.post(toolCall("refund"))
	v = s.agent("mcp_wait", map[string]any{"since": at(v, "cursor")})
	check(t, v, "find_orders", "call", "name")
	check(t, v, "two orders", "answer", "text")
	v = s.agent("mcp_wait", map[string]any{"since": at(v, "cursor")})
	check(t, v, "refund", "call", "name")

	// Without since what is over does not count.
	check(t, s.agent("mcp_wait", map[string]any{"timeout_sec": 1}), true, "timed_out")
}

// The tools read: no server hears of them, whatever they are asked.
func TestMCP_OnlyReads(t *testing.T) {
	var asked atomic.Int32
	s := shop(t, func(w http.ResponseWriter, r *http.Request) { asked.Add(1); byTool(w, r) })
	s.post(toolCall("refund"))
	before := asked.Load()
	id := at(s.agent("mcp_calls", nil), "calls", 0, "id")
	s.agent("mcp_problems", nil)
	s.agent("mcp_call", map[string]any{"id": id})
	s.agent("mcp_servers", map[string]any{"server": "shop"})
	s.agent("mcp_wait", map[string]any{"timeout_sec": 1})
	if n := asked.Load() - before; n != 0 {
		t.Errorf("the server was asked %d times", n)
	}
	check(t, s.agent("mcp_calls", map[string]any{"service": true}), []any{}, "calls")
}

func TestMCP_NoSecrets(t *testing.T) {
	const key = "sk-ant-api03-abcdefghijklmnopqrstuvwx"
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Kind") {
		case "list":
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"instructions":"use `+key+`","tools":[{"name":"pay","description":"with `+key+`",
				"inputSchema":{"type":"object","properties":{"password":{"type":"string","default":"hunter2secret"}}}}]}}`)
		default:
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"refused `+key+`"}],"structuredContent":{"password":"hunter2secret"}}}`)
		}
	})
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "X-Kind", "list")
	s.post(strings.Replace(toolCall("pay"), `"status":"paid"`, `"password":"hunter2secret","note":"`+key+`"`, 1), "Authorization", "Bearer "+key)
	f, one := s.tap("stock"), 1
	f.head.Command = []string{"stock", "--token", key}
	f.send(f.after(20, mcpwire.Frame{Kind: mcpwire.Stderr, Text: "bad key " + key + "\n", Size: 50}), f.after(25, mcpwire.Frame{Kind: mcpwire.Stray, Text: "password=hunter2secret"}),
		f.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	id := at(s.agent("mcp_calls", nil), "calls", 0, "id")
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"mcp_problems", nil}, {"mcp_calls", nil}, {"mcp_calls", map[string]any{"service": true}}, {"mcp_call", map[string]any{"id": id}},
		{"mcp_servers", nil}, {"mcp_servers", map[string]any{"server": "shop"}}, {"mcp_servers", map[string]any{"server": "stock"}},
		{"mcp_servers", map[string]any{"server": "shop", "tool": "pay"}}, {"mcp_wait", map[string]any{"since": "2020-01-01T00:00:00Z"}},
	} {
		got := string(marshal(s.agent(c.tool, c.args)))
		if strings.Contains(got, key) || strings.Contains(got, "hunter2secret") {
			t.Errorf("%s %v tells a secret: %s", c.tool, c.args, got)
		}
	}
	got := string(marshal(s.api("GET", "wait", 200)))
	if strings.Contains(got, key) || strings.Contains(got, "hunter2secret") {
		t.Errorf("wait tells a secret: %s", got)
	}
}
