package mcpdebug

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/testport"
)

// problems are those of the API, by server and tool.
func (s *stand) problems(query string) map[string]any {
	s.t.Helper()
	all := map[string]any{}
	for _, p := range s.list("problems" + query) {
		name := at(p, "kind").(string) + " " + at(p, "server", "name").(string)
		if tool, _ := at(p, "tool").(string); tool != "" {
			name += " " + tool
		}
		all[name] = p
	}
	return all
}

func (s *stand) mute(key any, muted bool, want int) {
	s.t.Helper()
	s.send("problems/mute", string(marshal(map[string]any{"key": key, "muted": muted})), want)
}

func TestProblems_Servers(t *testing.T) {
	locked := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 401, `{"error":"no token"}`) })
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "off", URL: "http://127.0.0.1:1/mcp"}, {Name: "locked", URL: locked}, {Name: "idle", URL: locked}}})
	for _, name := range []string{"off", "locked"} {
		resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", "/mcp/"+name, callOrders))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	s.until(stateProtocol)
	one := 1
	for range 2 {
		f := s.tap("stock")
		f.send(f.msg(10, "in", hello), f.after(15, mcpwire.Frame{Kind: mcpwire.Stray, Text: "Connecting to database"}),
			f.after(20, mcpwire.Frame{Kind: mcpwire.Stderr, Text: "ECONNREFUSED\n", Size: 13}), f.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	}
	broken := s.tap("broken")
	broken.send(broken.msg(10, "in", hello), broken.msg(20, "out", helloA), broken.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	done := s.tap("done")
	done.send(done.msg(10, "in", hello), done.msg(20, "out", helloA), done.after(30, mcpwire.Frame{Kind: mcpwire.End, Signal: "SIGTERM"}))
	mute := s.tap("silent")
	mute.send(mute.msg(10, "in", hello))

	all := s.problems("")
	check(t, all, "ECONNREFUSED\n", "did_not_start stock", "facts", "stderr")
	check(t, all, 2, "did_not_start stock", "facts", "failed_starts")
	check(t, all, at(s.starts("stock")[0], "id"), "did_not_start stock", "start_id")
	check(t, all, []any{}, "did_not_start stock", "calls")
	check(t, all, "Connecting to database", "stray_output stock", "facts", "lines", 0)
	check(t, all, 1, "broke_down broken", "facts", "exit_code")
	check(t, all, "warn", "no_answer silent", "level")
	check(t, all, 401, "needs_key locked", "facts", "http_status")
	if why, _ := at(all, "unreachable off", "facts", "text").(string); !strings.Contains(why, "refused") || at(all, "unreachable off", "call_id") == nil {
		t.Errorf("no proof why off is not reached: %v", all["unreachable off"])
	}
	for name := range all {
		if strings.HasSuffix(name, " done") || strings.HasSuffix(name, " idle") {
			t.Errorf("%s is no problem", name)
		}
	}
	// The initialize that got no answer is the third.
	if n := len(s.problems("?server=stock")); n != 3 {
		t.Errorf("%d problems of stock, want 3", n)
	}

	// What is hidden stays there, for the agent too.
	key := at(all, "did_not_start stock", "key")
	s.mute(key, true, 200)
	check(t, s.problems(""), true, "did_not_start stock", "muted")
	check(t, s.problems(""), false, "stray_output stock", "muted")
	v := s.agent("mcp_problems", map[string]any{"server": "stock"})
	check(t, v, []any{didNotStart}, "servers", 0, "muted_kinds")
	check(t, v, "ECONNREFUSED\n", "servers", 0, "last_start", "stderr")
	s.mute(key, false, 200)
	check(t, s.problems(""), false, "did_not_start stock", "muted")

	s.mute("did_not_start:nobody", true, 404)
	s.mute("did_not_start:nobody", false, 200)
	s.mute("other:"+at(all, "did_not_start stock", "server", "id").(string), true, 400)
	s.send("problems/mute", `{"key":"x"}`, 400)
	s.mute(key, true, 200)
	s.api("DELETE", "servers/"+at(all, "did_not_start stock", "server", "id").(string), 200)
	if left, err := s.m.texts(t.Context(), `SELECT key FROM mcp_muted`); err != nil || len(left) != 0 {
		t.Errorf("the mutes of a deleted server are left: %v %v", left, err)
	}
}

// What shows that a server is not reached is the call that met it, not one the
// agent left before. A notification leaves none.
func TestProblems_UnreachableProof(t *testing.T) {
	ln, err := net.Listen("tcp", testport.Hold(t))
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	up.Listener.Close()
	up.Listener = ln
	up.Start()
	defer up.Close()
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: up.URL + "/mcp"}}})
	old := []string{"Mcp-Protocol-Version", "2025-06-18"}
	legacy := strings.ReplaceAll(callOrders, "2026-07-28", "2025-06-18")
	left := &http.Client{Timeout: 300 * time.Millisecond}
	if resp, err := left.Do(s.request(t.Context(), "POST", "/mcp/shop", legacy, old...)); err == nil {
		resp.Body.Close()
	}
	s.until(stateLost)
	up.CloseClientConnections()
	up.Close()
	s.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, old...)
	p := s.problems("")["unreachable shop"]
	check(t, p, nil, "facts", "text")
	check(t, p, nil, "call_id")
	s.post(legacy, old...)
	p = s.problems("")["unreachable shop"]
	if text, _ := at(p, "facts", "text").(string); !strings.Contains(text, "refused") || at(p, "call_id") == nil {
		t.Errorf("the call that was refused is no proof: %v", p)
	}
}

// Two starts that failed began at two times.
func TestProblems_FirstStart(t *testing.T) {
	s, one := newStand(t, Config{}), 1
	for i := range 2 {
		f := s.tap("stock")
		f.began = time.Now().Add(time.Duration(i-2) * time.Hour)
		f.head.At = f.began
		f.send(f.msg(10, "in", hello), f.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	}
	if p := s.problems("")["did_not_start stock"]; at(p, "first_at") == at(p, "last_at") {
		t.Errorf("two starts are told as one: %v", p)
	}
}

// What is true of a tool is not told wrong: an order that is not there is no
// unknown tool and no wrong argument, calls of a person are not the agent's, and
// calls with a hidden argument may differ in it.
func TestProblems_NotSo(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("shop")
	f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA), f.msg(30, "in", `{"jsonrpc":"2.0","id":"l","method":"tools/list"}`),
		f.msg(40, "out", `{"jsonrpc":"2.0","id":"l","result":{"tools":[{"name":"listed"},{"name":"login"},{"name":"pay"}]}}`))
	id, ms := 1, 1000
	call := func(name, args, answer string) {
		id, ms = id+1, ms+3000
		f.send(f.msg(ms, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)),
			f.msg(ms+10, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,%s}`, id, answer)))
	}
	const good = `"result":{"content":[{"type":"text","text":"x"}]}`
	no := func(text string) string { return `"error":{"code":-32602,"message":"` + text + `"}` }
	call("worked", `{"id":77}`, no("worked: order 77 not found"))
	call("worked", `{"id":78}`, good)
	call("listed", `{"id":77}`, no("The tool says: not found"))
	call("unlisted", `{"id":77}`, no("Order 77 not found"))
	call("gone", `{"id":77}`, no("Tool gone not found"))
	call("login", `{"password":"aaaa1111"}`, good)
	call("login", `{"password":"bbbb2222"}`, good)
	f.send(f.msg(60_000, "in", `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"pay","arguments":{}}}`),
		f.msg(60_700, "in", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}`))
	s.m.rec.queue.Flush()
	server, err := s.m.texts(t.Context(), `SELECT id FROM mcp_servers`)
	if err != nil {
		t.Fatal(err)
	}
	now, took := time.Now(), int64(5)
	s.m.rec.queue.Put(write{call: &callRow{ID: newID(), Project: "default", ServerID: server[0], Source: "form", Method: "tools/call", Name: "pay", State: stateOK,
		Started: now, Ended: now, DurationMs: &took, Content: true}}, 0, true)

	all := s.problems("")
	for _, name := range []string{"worked", "listed", "unlisted"} {
		check(t, all, "invalid_params", "failed shop "+name, "facts", "explain")
		id := at(all, "failed shop "+name, "call_id").(string)
		check(t, s.api("GET", "calls/"+id, 200), "invalid_params", "explain", "key")
	}
	check(t, all, "unknown_tool", "unknown_tool shop gone", "facts", "explain")
	check(t, all, 1, "cancelled shop pay", "facts", "calls_total")
	if len(all) != 5 {
		t.Errorf("the problems are %v, want 5", all)
	}
}

// Nobody saw the end of a start that was open when Buggregator stopped.
func TestProblems_EndNotSeen(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("stock")
	f.send(f.msg(10, "in", hello))
	s.m.rec.queue.Flush()
	if err := s.m.inTx(t.Context(), func(tx *sql.Tx) error { return closeStarts(t.Context(), tx) }); err != nil {
		t.Fatal(err)
	}
	p := s.problems("")["did_not_start stock"]
	check(t, p, false, "sure")
	check(t, p, false, "facts", "end_seen")
}

func TestProblems_Calls(t *testing.T) {
	s := newStand(t, Config{SlowMs: 2000})
	f := s.tap("files")
	id, ms := 1, 1000
	call := func(name, args, answer string, took int) {
		t.Helper()
		id++
		frames := []mcpwire.Frame{f.msg(ms, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args))}
		if answer == "" {
			frames = append(frames, f.msg(ms+took, "in", fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`, id)))
		} else {
			frames = append(frames, f.msg(ms+took, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,%s}`, id, answer)))
		}
		f.send(frames...)
		ms += took + 2000 // the model thinks
	}
	text := func(s string) string { return `"result":{"content":[{"type":"text","text":"` + s + `"}]}` }
	f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA))
	call("export", `{"all":true}`, text(strings.Repeat("ж", claudeLimit)), 10) // over the limit in bytes only
	if p := s.problems("")["big_answer files export"]; p != nil {
		t.Errorf("an answer at the limit is too big: %v", p)
	}
	call("export", `{"all":1}`, text(strings.Repeat("x", claudeLimit+1)), 10)
	call("picture", `{"n":1}`, `"result":{"content":[{"type":"image","data":"`+strings.Repeat("A", claudeBytes+1)+`"}]}`, 10)
	call("list", `{"n":1}`, `"result":{"content":[{"type":"text","text":"{\"n\": 1}"}],"structuredContent":{"n":1}}`, 10)
	call("report", `{"n":1}`, text("done"), 2500)
	call("left", `{"n":1}`, "", 700)
	call("gone", `{"n":1}`, `"error":{"code":-32602,"message":"Unknown tool: gone"}`, 10)
	for range 2 {
		call("pay", `{"n":1}`, `"result":{"isError":true,"content":[{"type":"text","text":"Bank answered 404"}]}`, 10)
	}
	call("pay", `{"n":2}`, text("paid"), 10)

	all := s.problems("")
	check(t, all, claudeLimit+1, "big_answer files export", "facts", "chars")
	check(t, all, 1, "big_answer files export", "count")
	check(t, all, 1, "answered_twice files list", "count")
	check(t, all, 2500, "slow files report", "facts", "slowest_ms")
	check(t, all, 700, "cancelled files left", "facts", "longest_ms")
	check(t, all, "unknown_tool", "unknown_tool files gone", "facts", "explain")
	check(t, all, 2, "failed files pay", "count")
	check(t, all, "Bank answered 404", "failed files pay", "facts", "text")
	check(t, all, at(s.call(), "call", "id"), "failed files pay", "facts", "worked_call_id")
	// The order of 77 is not there, that of 78 is: nothing is wrong with the argument.
	if len(all) != 6 {
		t.Errorf("the problems are %v, want 6", all)
	}
	for _, p := range all {
		if calls := at(p, "calls").([]any); len(calls) != int(at(p, "count").(float64)) || at(p, "call_id") != calls[0] {
			t.Errorf("%v names the calls %v, %v", at(p, "kind"), calls, at(p, "call_id"))
		}
	}

	s.mute(at(all, "failed files pay", "key"), true, 200)
	s.mute(at(all, "slow files report", "key"), true, 200)
	v := s.agent("mcp_problems", nil)
	check(t, v, true, "failures", 0, "muted")
	check(t, v, "Bank answered 404", "failures", 0, "error", "text")
	check(t, v, nil, "failures", 1, "muted")
	check(t, v, true, "slow", 0, "muted")
	if n := len(at(v, "others").([]any)); n != 3 {
		t.Errorf("%d others, want 3: %v", n, at(v, "others"))
	}
}

func TestProblems_Guesses(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("shop")
	long := strings.Repeat("how to refund ", 200)
	f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA), f.msg(30, "in", `{"jsonrpc":"2.0","id":"l","method":"tools/list"}`),
		f.msg(40, "out", `{"jsonrpc":"2.0","id":"l","result":{"tools":[{"name":"report"},{"name":"read","annotations":{"readOnlyHint":true}},
			{"name":"find","inputSchema":{"type":"object","properties":{"status":{"type":"string"}}}},{"name":"pay","annotations":{"destructiveHint":true}},
			{"name":"refund","description":"`+long+`"}]}}`))
	id, ms := 1, 1000
	call := func(name, args string, ok bool, took, pause int) {
		id++
		f.send(f.msg(ms, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)),
			f.msg(ms+took, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"isError":%t,"content":[{"type":"text","text":"x"}]}}`, id, !ok)))
		ms += took + pause
	}
	for month := range 3 {
		call("report", fmt.Sprintf(`{"month":%d}`, month), true, 900, 5)
	}
	for month := range 3 {
		call("read", fmt.Sprintf(`{"month":%d}`, month), true, 900, 5)
	}
	ms += 2000
	call("read", `{"month":1}`, true, 10, 2000)
	call("find", `{"limit":2,"status":"paid"}`, false, 10, 2000)
	call("find", `{"limit":2,"status":"PAID"}`, true, 10, 2000)
	call("pay", `{"order":77}`, true, 10, 2000)
	call("pay", `{"order":77}`, true, 10, 2000)
	call("pay", `{"order":78}`, false, 10, 2000)
	call("pay", `{"order":79}`, true, 10, 2000)

	all := s.problems("")
	check(t, all, 3, "queue shop report", "facts", "in_a_row")
	check(t, all, 2710, "queue shop report", "facts", "total_ms")
	check(t, all, 900, "queue shop report", "facts", "longest_ms")
	check(t, all, "status", "wrong_argument shop find", "facts", "argument")
	check(t, all, "paid", "wrong_argument shop find", "facts", "sent")
	check(t, all, "PAID", "wrong_argument shop find", "facts", "worked")
	check(t, all, "string", "wrong_argument shop find", "facts", "schema", "type")
	check(t, all, "warn", "same_again shop pay", "level")
	check(t, all, 13, "costly_unused shop refund", "facts", "calls_of_server")
	guesses := 0
	for name, p := range all {
		if at(p, "sure") == false {
			guesses++
		} else if !strings.HasPrefix(name, "failed ") {
			t.Errorf("%s is a guess told as a fact", name)
		}
	}
	if guesses != 4 {
		t.Errorf("%d guesses, want 4: %v", guesses, all)
	}
	v := s.agent("mcp_problems", nil)
	if n := len(at(v, "guesses").([]any)); n != 4 {
		t.Errorf("the agent gets %d guesses, want 4", n)
	}
	// Since a fix nobody may have called a tool yet: that is no news.
	v = s.agent("mcp_problems", map[string]any{"since": f.began.Add(time.Duration(ms-3000) * time.Millisecond).UTC().Format(time.RFC3339Nano)})
	check(t, v, []any{}, "guesses")

	// Shown or not is for everyone; the texts of a call are never in a key.
	for name, p := range all {
		if key := at(p, "key").(string); strings.Contains(key, "status") || serverOfKey(key) != at(p, "server", "id") {
			t.Errorf("the key of %s is %s", name, key)
		}
	}
}

// The same value refused in several runs says enough, whatever worked then.
func TestProblems_WrongInSeveralRuns(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("shop")
	for run := range 2 {
		for i, args := range []string{`{"day":"today"}`, `{"day":"2027-01-01"}`} {
			id, ms := run*2+i, run*200_000+i*2000
			f.send(f.msg(ms+1, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"find","arguments":%s}}`, id, args)),
				f.msg(ms+9, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"isError":%t,"content":[]}}`, id, i == 0)))
		}
		if p := s.problems("")["wrong_argument shop find"]; (p != nil) != (run == 1) {
			t.Errorf("after %d runs: %v", run+1, p)
		}
	}
	check(t, s.problems(""), 2, "wrong_argument shop find", "facts", "runs")
}

// gone is an agent that took the head of an answer and left.
type gone struct{ http.ResponseWriter }

func (gone) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// An answer that says no is a failure, also when the agent does not read it.
func TestForward_RefusalNotRead(t *testing.T) {
	const noKey, toolSaysNo = `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"no key"}}`, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"no"}]}}`
	for _, c := range []struct {
		name, kind, body string
		status           int
		state, text      string
	}{
		{"401", "text/plain", "no token", 401, stateProtocol, "no token"},
		{"401 as JSON-RPC", "application/json", noKey, 401, stateProtocol, "no key"},
		{"500", "text/plain", "broken", 500, stateProtocol, "broken"},
		{"error", "application/json", noKey, 200, stateProtocol, "no key"},
		{"error of the tool", "application/json", toolSaysNo, 200, stateTool, "no"},
		{"error in a stream", "text/event-stream", "data: " + noKey + "\n\n", 200, stateProtocol, "no key"},
		{"a good answer", "application/json", okAnswer, 200, stateCancelled, ""},
		{"half an answer", "application/json", okAnswer[:20], 200, stateCancelled, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", c.kind)
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			})
			r := s.request(t.Context(), "POST", "/mcp/shop", callOrders)
			r.SetPathValue("name", "shop")
			s.m.forward(gone{httptest.NewRecorder()}, r)
			got := s.call()
			check(t, got, c.state, "call", "state")
			if text, _ := at(got, "call", "error", "text").(string); text != c.text {
				t.Errorf("the error is %q, want %q", text, c.text)
			}
		})
	}

	// As a real agent does it: it sees 401 and closes.
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(401)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callOrders))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	check(t, s.until(stateProtocol), "401 Unauthorized", "error", "text")
	check(t, s.problems(""), 401, "needs_key shop", "facts", "http_status")
}

func TestProblems_NoSecrets(t *testing.T) {
	const key = "sk-ant-api03-abcdefghijklmnopqrstuvwx"
	s := newStand(t, Config{})
	f, one := s.tap("shop"), 1
	f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA), f.msg(30, "in", `{"jsonrpc":"2.0","id":"l","method":"tools/list"}`),
		f.msg(40, "out", `{"jsonrpc":"2.0","id":"l","result":{"tools":[{"name":"pay","inputSchema":{"type":"object","properties":{"password":{"type":"string","default":"hunter2secret"},"note":{"type":"string","default":"`+key+`"}}}}]}}`))
	for i, args := range []string{`{"password":"hunter2secret"}`, `{}`, `{"note":"a ` + key + `"}`, `{"note":"A ` + key + `"}`} {
		f.send(f.msg(1000+i*2000, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"pay","arguments":%s}}`, i, args)),
			f.msg(1010+i*2000, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"isError":%t,"content":[{"type":"text","text":"refused %s"}]}}`, i, i%2 == 0, key)))
	}
	f.send(f.after(9900, mcpwire.Frame{Kind: mcpwire.Stderr, Text: "bad key " + key + "\n", Size: 50}), f.after(9910, mcpwire.Frame{Kind: mcpwire.Stray, Text: "password=hunter2secret"}),
		f.after(9920, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	arguments := 0
	for _, p := range s.list("problems") {
		if at(p, "kind") == wrongArgument {
			arguments++
		}
	}
	if arguments != 2 {
		t.Errorf("%d wrong arguments, want 2: there is nothing to hide", arguments)
	}
	for _, got := range []string{string(marshal(s.api("GET", "problems", 200))), string(marshal(s.agent("mcp_problems", nil)))} {
		if strings.Contains(got, key) || strings.Contains(got, "hunter2secret") {
			t.Errorf("the problems tell a secret: %s", got)
		}
	}
}

// Without contents there are no texts and nothing to guess from.
func TestProblems_NamesOnly(t *testing.T) {
	s := newStand(t, Config{Names: true, Servers: []ServerConfig{{Name: "shop", URL: upstream(t, byTool) + "/mcp"}}})
	s.post(toolCall("refund"))
	s.post(toolCall("refund"))
	p := s.problems("")["failed shop refund"]
	check(t, p, 2, "count")
	check(t, p, nil, "facts", "text")
	if got := string(marshal(s.api("GET", "problems", 200))); strings.Contains(got, "Bank") || strings.Contains(got, "paid") {
		t.Errorf("contents are told: %s", got)
	}
}

// The newest list says which tools there are. A call that went well says so only
// when it is newer, or when the list names not all of them.
func TestProblems_ToolGone(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("shop")
	id, ms := 1, 1000
	ask := func(method, params, answer string) {
		id, ms = id+1, ms+2000
		f.send(f.msg(ms, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params)),
			f.msg(ms+10, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,%s}`, id, answer)))
	}
	call := func(ok bool) {
		answer := `"result":{"content":[{"type":"text","text":"x"}]}`
		if !ok {
			answer = `"error":{"code":-32602,"message":"Tool pay not found"}`
		}
		ask("tools/call", `{"name":"pay","arguments":{}}`, answer)
	}
	told := func(when, kind, explain string) {
		t.Helper()
		all := s.problems("")
		p := all[kind+" shop pay"]
		if len(all) != 1 || at(p, "facts", "explain") != explain {
			t.Fatalf("%s: %v, want %s", when, all, explain)
		}
		check(t, s.api("GET", "calls/"+at(p, "call_id").(string), 200), explain, "explain", "key")
	}
	call(true)
	call(false)
	told("no list", "failed", "invalid_params")
	ask("tools/list", `{}`, `"result":{"tools":[{"name":"pay"}]}`)
	told("in the list", "failed", "invalid_params")
	ask("tools/list", `{}`, `"result":{"tools":[{"name":"list"}]}`)
	call(false)
	told("gone from the list", "unknown_tool", "unknown_tool")
	if _, err := s.db.Exec(`UPDATE mcp_lists SET count = count + 1, truncated = 1`); err != nil {
		t.Fatal(err)
	}
	told("a list cut short", "failed", "invalid_params")
	if _, err := s.db.Exec(`UPDATE mcp_lists SET count = count - 1, truncated = 0`); err != nil {
		t.Fatal(err)
	}
	call(true)
	told("worked after the list", "failed", "invalid_params")
}

// Failures of a server of which only names are kept do not take the place of
// those that have arguments to compare.
func TestProblems_NamesOnlyBeside(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("shop")
	for i, args := range []string{`{"order":"1"}`, `{"order":1}`} {
		f.send(f.msg(1000+i*2000, "in", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"pay","arguments":%s}}`, i, args)),
			f.msg(1010+i*2000, "out", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"isError":%t,"content":[]}}`, i, i == 0)))
	}
	s.m.rec.queue.Flush()
	from, took := time.Now().Add(time.Minute), int64(5)
	for i := range 2 * (readRetries + 1) {
		c := &callRow{ID: newID(), Project: "default", RunID: "quiet", ServerID: "quiet", Source: byAgents, Method: "tools/call", Name: "x", State: stateOK,
			Started: from.Add(time.Duration(i) * time.Millisecond), DurationMs: &took}
		if i%2 == 0 {
			c.State = stateTool
		}
		c.Ended = c.Started
		s.m.rec.queue.Put(write{call: c}, 0, true)
	}
	s.m.rec.queue.Flush()
	check(t, s.problems(""), "order", "wrong_argument shop pay", "facts", "argument")
}
