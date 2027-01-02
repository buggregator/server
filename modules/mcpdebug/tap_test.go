package mcpdebug

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcptap"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/storage"
)

// fakeTap sends frames as mcp-tap does.
type fakeTap struct {
	s     *stand
	head  mcpwire.Frame
	seq   int
	began time.Time
}

func (s *stand) tap(name string) *fakeTap {
	f := &fakeTap{s: s, seq: 1, began: time.Now().Add(-10 * time.Second)}
	f.head = mcpwire.Frame{V: 1, Start: newID(), Seq: 1, At: f.began, Kind: mcpwire.Start, Server: name, Project: "default", Command: []string{"npx", "-y", name}, PPID: 100}
	return f
}

// after makes a frame of what happened ms after the start.
func (f *fakeTap) after(ms int, frame mcpwire.Frame) mcpwire.Frame {
	f.seq++
	frame.V, frame.Start, frame.Seq, frame.At = 1, f.head.Start, f.seq, f.began.Add(time.Duration(ms)*time.Millisecond)
	return frame
}

func (f *fakeTap) msg(ms int, dir, text string) mcpwire.Frame {
	return f.after(ms, mcpwire.Frame{Kind: mcpwire.Message, Dir: dir, Size: len(text), Msg: json.RawMessage(text)})
}

func (f *fakeTap) send(frames ...mcpwire.Frame) {
	f.s.t.Helper()
	body := string(marshal(f.head)) + "\n"
	for _, x := range frames {
		body += string(marshal(x)) + "\n"
	}
	f.s.sendRaw(body, 200)
}

func (s *stand) sendRaw(body string, want int) string {
	s.t.Helper()
	resp, err := http.Post(s.url+mcpwire.Path, "application/x-ndjson", strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		s.t.Fatalf("%d %s, want %d", resp.StatusCode, got, want)
	}
	return string(got)
}

func (s *stand) starts(server string) []any {
	s.t.Helper()
	return s.list("servers/" + server + "/starts")
}

const (
	hello  = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"claude-code","version":"2"}}}`
	helloA = `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"files","version":"1"},"capabilities":{}}}`
	read   = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"path":"a.txt","token":"t0p"},"_meta":{"progressToken":1}}}`
	readA  = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"text of a"}]}}`
)

func TestTap_Calls(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	batch := []mcpwire.Frame{
		f.msg(10, "in", hello), f.msg(200, "out", helloA),
		f.msg(1000, "in", read),
		// A legacy server asks with an id of its own, which is not the agent's.
		f.msg(1010, "out", `{"jsonrpc":"2.0","id":1,"method":"elicitation/create","params":{"message":"Which one?","requestedSchema":{"type":"object"}}}`),
		f.msg(1030, "in", `{"jsonrpc":"2.0","id":1,"result":{"action":"accept","content":{"path":"a.txt"}}}`),
		f.msg(1100, "out", `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":1,"progress":1,"total":2}}`),
		f.msg(1200, "out", `{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"half done"}}`),
	}
	f.send(batch...)
	check(t, s.call(), "running", "call", "state")
	f.send(batch...) // sent again
	f.send(f.msg(1500, "out", readA))

	c := s.call()
	for path, want := range map[string]any{"state": "ok", "name": "read", "duration_ms": 480, "bytes_in": len(read), "answer_start": "text of a", "http_status": nil, "rounds": 2} {
		check(t, c, want, "call", path)
	}
	check(t, c, "stdio", "call", "server", "transport")
	check(t, c, stamp(f.began.Add(time.Second)), "call", "started_at")
	check(t, c, "claude-code", "client", "name")
	check(t, c, "***", "request", "arguments", "token")
	check(t, c, 1, "progress", 0, "done")
	check(t, at(c, "questions"), []any{map[string]any{"key": "1", "text": "Which one?", "schema": map[string]any{"type": "object"}, "asked_after_ms": 10,
		"action": "accept", "reply": map[string]any{"path": "a.txt"}}})
	check(t, c, 200, "log", 0, "at_ms")
	if n := len(s.list("calls")); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	st := s.starts("files")[0]
	for path, want := range map[string]any{"state": "answers", "first_answer_ms": 200, "last_method": "tools/call", "client": "claude-code", "command": "npx -y files", "ended_at": nil, "stderr": ""} {
		check(t, st, want, path)
	}

	// The program ends with a call open.
	code := 1
	f.send(f.msg(2000, "in", strings.Replace(read, `"id":1`, `"id":2`, 1)), f.after(2300, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	c = s.call()
	check(t, c, "lost", "call", "state")
	check(t, c, "the program ended with code 1", "call", "error", "text")
	check(t, c, 300, "call", "duration_ms")
	st = s.starts("files")[0]
	check(t, st, "ended", "state")
	check(t, st, 2300, "lived_ms")
}

func TestTap_DidNotStart(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("stock")
	code := 1
	f.send(
		f.after(5, mcpwire.Frame{Kind: mcpwire.Stray, Size: 10, Text: "Connecting password=hunter22"}),
		f.after(6, mcpwire.Frame{Kind: mcpwire.Stray, Size: 100, Count: 7}),
		f.after(300, mcpwire.Frame{Kind: mcpwire.Stderr, Size: 90_000, Text: strings.Repeat("a line of a log\n", 5000) + "Error: ECONNREFUSED\n"}),
		f.after(330, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	st := s.starts("stock")[0]
	for path, want := range map[string]any{"state": "did_not_start", "exit_code": 1, "signal": nil, "lived_ms": 330, "first_answer_ms": nil, "stray_count": 8, "stderr_size": 90_000} {
		check(t, st, want, path)
	}
	check(t, st, []string{"Connecting password=***"}, "stray")
	log := at(st, "stderr").(string)
	if len(log) > maxStderr || !strings.HasPrefix(log, "a line") || !strings.HasSuffix(log, "ECONNREFUSED\n") {
		t.Errorf("stderr: %d bytes, %.20q … %q", len(log), log, log[len(log)-20:])
	}

	f = s.tap("stock")
	code = 127
	f.send(f.after(1, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code, Error: "executable file not found in $PATH"}))
	list := s.starts("stock")
	if len(list) != 2 {
		t.Fatalf("%d starts", len(list))
	}
	reasons := fmt.Sprint(at(list[0], "error"), at(list[1], "error"))
	if !strings.Contains(reasons, "executable file not found in $PATH") {
		t.Errorf("errors: %s", reasons)
	}
	s.api("GET", "servers/nobody/starts", 404)

	s.api("DELETE", "calls", 200)
	if n := len(s.starts("stock")); n != 0 {
		t.Errorf("%d starts after a clear", n)
	}
}

// Buggregator restarts under a program that runs on.
func TestTap_Restart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.db")
	open := func() *stand {
		db, err := storage.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return standOn(t, db, Config{})
	}
	s := open()
	f := s.tap("files")
	f.send(f.msg(1, "in", hello), f.msg(2, "out", helloA), f.msg(3, "in", read))
	id := at(s.starts("files")[0], "id")
	s.m.Close()
	s.db.Close()

	s = open()
	st := s.starts("files")[0]
	check(t, st, "ended", "state")
	check(t, st, nil, "exit_code")
	f.s = s
	f.send() // a beat
	st = s.starts("files")[0]
	check(t, st, id, "id")
	check(t, st, "answers", "state")
	f.send(f.msg(50, "in", strings.Replace(read, `"id":1`, `"id":9`, 1)), f.msg(60, "out", strings.Replace(readA, `"id":1`, `"id":9`, 1)))
	check(t, s.call(), "ok", "call", "state")
	if n := len(s.starts("files")); n != 1 {
		t.Errorf("%d starts", n)
	}
}

// Killed, the tap says no last word.
func TestTap_Silent(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	f.send(f.msg(1, "in", read))
	one := s.m.taps.starts[f.head.Start]
	one.gone() // too early
	check(t, s.starts("files")[0], "running", "state")
	one.mu.Lock()
	one.row.Last = time.Now().Add(-silentFor)
	one.mu.Unlock()
	one.gone()
	check(t, s.starts("files")[0], "did_not_start", "state")
	check(t, s.call(), "lost", "call", "state")
	f.send(f.msg(20, "out", readA)) // it only slept
	check(t, s.starts("files")[0], nil, "ended_at")
}

// A batch long on its way is no clock that differs: a call keeps its length and
// its time.
func TestTap_SlowBatch(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	late, now := time.Now().Add(-3*time.Second), time.Now()
	f.head.Now = &late
	f.send(f.msg(1000, "in", read))
	f.head.Now = &now
	f.send(f.msg(1100, "out", readA))
	c := s.call()
	check(t, c, 100, "call", "duration_ms")
	check(t, c, stamp(f.began.Add(time.Second)), "call", "started_at")
	check(t, s.starts("files")[0], stamp(f.began), "started_at")

	f.send(f.msg(2000, "in", strings.Replace(read, `"id":1`, `"id":2`, 1)))
	f.head.Now = &late
	f.send(f.msg(2100, "out", strings.Replace(readA, `"id":1`, `"id":2`, 1)))
	check(t, s.call(), 100, "call", "duration_ms")
}

// With -trace each call has an id of its own. That makes no run.
func TestTap_TraceIsNoRun(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf(`"id":%d`, i)
		in := f.msg(i*100, "in", strings.NewReplacer(`"id":1`, id, `"progressToken":1`, fmt.Sprintf(`"traceparent":"00-%032d-%016d-01"`, i, i)).Replace(read))
		in.Traced = true
		f.send(in, f.msg(i*100+50, "out", strings.Replace(readA, `"id":1`, id, 1)))
	}
	s.call()
	if n := len(s.list("runs")); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
}

// A program is in the list of servers, with the state of its newest start.
func TestTap_IsAServer(t *testing.T) {
	db := openDB(t)
	s := standOn(t, db, Config{})
	one := func() map[string]any {
		t.Helper()
		s.m.rec.queue.Flush()
		list := s.list("servers")
		if len(list) != 1 {
			t.Fatalf("servers: %v", list)
		}
		return list[0].(map[string]any)
	}
	f := s.tap("files")
	f.send()
	check(t, one(), "running", "state")
	f.send(f.msg(1, "in", hello), f.msg(2, "out", helloA), f.msg(3, "in", `{"id":8,"method":"tools/list"}`), f.msg(4, "out", `{"id":8,"result":{"tools":[{},{}]}}`))
	for path, want := range map[string]any{"state": "answers", "transport": "stdio", "source": "tap", "target": "npx -y files", "tools": 2, "address": nil, "read_only": false} {
		check(t, one(), want, path)
	}
	id := one()["id"].(string)
	s.put("files", `{"url":"http://127.0.0.1:3000/mcp"}`, 409)

	// A second agent starts it too. The end of the first is not that of the server.
	code := 0
	g := s.tap("files")
	g.began, g.head.At = f.began.Add(time.Second), f.began.Add(time.Second)
	g.send(g.msg(1, "in", hello), g.msg(2, "out", helloA))
	f.send(f.after(3000, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	check(t, one(), "answers", "state")
	check(t, one(), 2, "tools")
	card := s.api("GET", "servers/"+id, 200)
	check(t, card, "answers", "starts", 0, "state")
	check(t, card, "ended", "starts", 1, "state")

	// Restarted, Buggregator did not see the end; the program goes on.
	s = standOn(t, db, Config{})
	check(t, one(), "ended", "state")
	g.s = s
	g.send()
	check(t, one(), "answers", "state")
	check(t, one(), id, "id")

	// Deleted: what still runs is not recorded any more, the next start is.
	g.send(g.msg(5, "in", read))
	s.api("DELETE", "servers/"+id, 200)
	g.send(g.msg(6, "out", readA), g.msg(7, "in", read))
	for _, table := range []string{"mcp_servers", "mcp_starts", "mcp_calls", "mcp_runs"} {
		if n := s.count(`SELECT COUNT(*) FROM ` + table); n != 0 {
			t.Errorf("%d rows are left in %s", n, table)
		}
	}
	h := s.tap("files")
	h.send(h.after(5, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	check(t, one(), "did_not_start", "state")

	// Starts have an age as calls do, and keep their server.
	if err := s.m.dropIdleServers(t.Context()); err != nil {
		t.Fatal(err)
	}
	one()
	if _, err := s.m.PruneBefore(t.Context(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := s.count(`SELECT (SELECT COUNT(*) FROM mcp_starts) + (SELECT COUNT(*) FROM mcp_servers)`); n != 0 {
		t.Errorf("%d rows are left", n)
	}
}

// Two agents run one server, the newer without contents. It is one server.
func TestTap_MixedContent(t *testing.T) {
	s := newStand(t, Config{})
	code := 0
	f, g := s.tap("files"), s.tap("files")
	g.head.Content = "names"
	g.began, g.head.At = f.began.Add(time.Second), f.began.Add(time.Second)
	f.send(f.msg(1, "in", hello), f.msg(2, "out", helloA), f.msg(3, "in", read), f.msg(4, "out", readA))
	check(t, s.call(), true, "call", "content")
	g.send(g.msg(1, "in", hello), g.msg(2, "out", helloA), g.msg(3, "in", `{"id":8,"method":"tools/list"}`), g.msg(4, "out", `{"id":8,"result":{"tools":[{},{}]}}`))
	f.send(f.after(5000, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	s.m.rec.queue.Flush()
	list := s.list("servers")
	if len(list) != 1 {
		t.Fatalf("servers: %v", list)
	}
	check(t, list[0], "answers", "state")
	check(t, list[0], 2, "tools")
	starts := s.starts("files")
	check(t, starts[0], false, "content")
	check(t, starts[1], true, "content")
	g.send(g.msg(6000, "in", read), g.msg(6001, "out", readA))
	check(t, s.call(), false, "call", "content")
}

// Hiding makes an answer shorter than it was. That is not one cut on its way:
// what it says about the call still counts.
func TestTap_HiddenIsNotCut(t *testing.T) {
	for _, content := range []string{"", "names"} {
		s := newStand(t, Config{})
		f := s.tap("files")
		f.head.Content = content
		short := func(ms int, text string) mcpwire.Frame {
			m := f.msg(ms, "out", text)
			m.Size += 100
			return m
		}
		f.send(f.msg(1, "in", hello), short(2, helloA), f.msg(3, "in", read),
			short(5, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"no *** here"}]}}`))
		c := s.call()
		check(t, c, "tool_error", "call", "state")
		check(t, c, "2025-06-18", "protocol")
		if content == "" {
			check(t, c, "no *** here", "call", "answer_start")
		}
	}
}

func TestTap_NamesOnly(t *testing.T) {
	code := 1
	run := func(cfg Config, content string) {
		s := newStand(t, cfg)
		f := s.tap("files")
		f.head.Content, f.head.Command = content, []string{"npx", "SECRETS"}
		f.send(f.msg(1, "in", strings.Replace(read, "a.txt", "SECRETS", 1)), f.msg(5, "out", strings.Replace(readA, "text of a", "SECRETS", 1)),
			f.after(6, mcpwire.Frame{Kind: mcpwire.Stderr, Size: 9, Text: "SECRETS"}), f.after(6, mcpwire.Frame{Kind: mcpwire.Stray, Size: 9, Text: "SECRETS"}),
			f.after(7, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
		c, st := s.call(), s.starts("files")[0]
		check(t, c, "read", "call", "name")
		check(t, c, false, "call", "content")
		check(t, st, 1, "stray_count")
		check(t, st, nil, "stderr")
		all, _ := json.Marshal([]any{c, st})
		if strings.Contains(string(all), "SECRETS") && content == "names" {
			t.Errorf("%s", all)
		}
	}
	run(Config{}, "names")
	run(Config{Names: true}, "names")
	run(Config{Names: true}, "")
}

func TestTap_NameOfAnHTTPServer(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	s.post(callOrders)
	f := s.tap("shop")
	f.send(f.msg(1, "in", read), f.msg(2, "out", readA))
	s.post(callOrders)
	names := map[any]int{}
	for _, c := range s.list("calls") {
		names[at(c, "server", "name")]++
	}
	if names["shop"] != 2 || names["shop-stdio"] != 1 {
		t.Errorf("%v", names)
	}
}

// Two agents of one name are told apart by their process.
func TestTap_Runs(t *testing.T) {
	s := newStand(t, Config{})
	a, b, c := s.tap("files"), s.tap("git"), s.tap("files")
	c.head.PPID = 200
	for i, f := range []*fakeTap{a, c, b, a} {
		f.send(f.msg(10*i, "in", read), f.msg(10*i+1, "out", readA))
	}
	var sizes []any
	for _, r := range s.list("runs") {
		sizes = append(sizes, at(r, "calls_total"))
	}
	if fmt.Sprint(sizes) != "[3 1]" {
		t.Errorf("runs of %v calls, want 3 and 1", sizes)
	}
}

// What «mcp repeat» calls is a person's, as over HTTP. The name of the client
// says nothing: without the mark it is an agent, as with an older mcp-tap.
func TestTap_Repeat(t *testing.T) {
	s := newStand(t, Config{}).feed()
	repeatHello := strings.Replace(hello, "claude-code", "buggregator-repeat", 1)
	failed := `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"no such file"}]}}`
	const list, listA = `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`, `{"jsonrpc":"2.0","id":5,"result":{"tools":[{"name":"read","inputSchema":{"type":"object"}}]}}`
	agent := s.tap("files")
	agent.send(agent.msg(10, "in", hello), agent.msg(20, "out", helloA), agent.msg(100, "in", read), agent.msg(150, "out", readA))
	last := at(s.api("GET", "status", 200), "last_call_at")

	for i := range 2 { // from two terminals
		f := s.tap("files")
		f.head.PPID, f.head.Source = 200+i, "repeat"
		f.send(f.msg(1000, "in", repeatHello), f.msg(1010, "out", helloA), f.msg(1020, "in", list), f.msg(1030, "out", listA), f.msg(1100, "in", read))
		f.send(f.msg(3000, "out", failed))
	}
	calls := s.list("calls")
	check(t, calls[0], "repeat", "source")
	check(t, calls[1], "repeat", "source")
	check(t, calls[2], "agent", "source")
	by := map[any]int{}
	for _, c := range s.list("calls?service=1") {
		if at(c, "service") == true {
			by[at(c, "source")]++
		}
	}
	if by["agent"] != 1 || by["buggregator"] != 4 || len(by) != 2 {
		t.Errorf("service messages by %v", by)
	}
	runs := s.list("runs")
	if len(runs) != 2 {
		t.Fatalf("%d runs, want one of the person and one of the agent", len(runs))
	}
	check(t, runs[0], "person", "by")
	check(t, runs[0], nil, "client")
	check(t, runs[0], 2, "calls_total")
	check(t, runs[1], "time", "by")
	check(t, runs[1], 1, "calls_total")

	status := s.api("GET", "status", 200)
	check(t, status, 1, "calls")
	check(t, status, 2, "person_calls")
	check(t, status, last, "last_call_at")
	card := s.list("servers")[0]
	check(t, card, 1, "calls")
	check(t, card, 2, "person_calls")
	check(t, card, []any{"claude-code"}, "clients")
	tools := s.api("GET", "servers/"+at(card, "id").(string)+"/tools", 200)
	check(t, tools, "buggregator", "by")
	tool := at(tools, "data", 0)
	check(t, tool, 1, "calls")
	check(t, tool, 0, "failed")
	check(t, tool, 50, "median_ms")

	// It did not start: the terminal says so, no card.
	code := 1
	f := s.tap("broken")
	f.head.Source = "repeat"
	f.send(f.after(10, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	check(t, s.starts("broken")[0], "did_not_start", "state")
	if cards := s.cards(); len(cards) != 0 {
		t.Errorf("cards of what a person did: %v", cards)
	}

	for _, source := range []string{"", "form", "buggregator"} {
		f := s.tap("files")
		f.head.Source = source
		f.send(f.msg(5000, "in", repeatHello), f.msg(5010, "out", helloA), f.msg(5100, "in", read), f.msg(5110, "out", readA))
		check(t, s.list("calls")[0], "agent", "source")
		check(t, s.call(), "buggregator-repeat", "client", "name")
	}
	check(t, s.api("GET", "status", 200), 4, "calls")
}

func TestTap_ManyCallsAreLetGo(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	for i := range 50 {
		id := fmt.Sprintf(`"id":%d`, i+1)
		f.send(f.msg(i, "in", strings.Replace(read, `"id":1`, id, 1)), f.msg(i, "out", strings.Replace(readA, `"id":1`, id, 1)))
	}
	if n := len(s.m.taps.starts[f.head.Start].link.calls); n != 0 {
		t.Errorf("%d calls are held", n)
	}
	// A message too long to be sent: its size is all there is.
	f.send(f.msg(100, "in", read), f.after(101, mcpwire.Frame{Kind: mcpwire.Message, Dir: "out", Size: 40 << 20}))
	c := s.call()
	check(t, c, "ok", "call", "state")
	check(t, c, 40<<20, "call", "bytes_out")
	check(t, c, true, "answer", "truncated")
}

func TestTap_ClockOfAnotherMachine(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	f.began = f.began.Add(-time.Hour)
	now := time.Now().Add(-time.Hour)
	f.head.At, f.head.Now = f.began, &now
	f.send(f.msg(0, "in", read))
	started, err := time.Parse(time.RFC3339, at(s.call(), "call", "started_at").(string))
	if d := time.Since(started); err != nil || d < 5*time.Second || d > 40*time.Second {
		t.Errorf("the call was %v ago", d)
	}
}

func TestTap_Refused(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	newer := f.head
	newer.V = 2
	odd := f.head
	odd.Start = "x"
	for _, body := range []string{"", "no JSON", string(marshal(newer)), string(marshal(odd)), string(marshal(f.msg(1, "in", read)))} {
		s.sendRaw(body, 400)
	}
	if resp, _ := http.Get(s.url + mcpwire.Path); resp.StatusCode != 404 {
		t.Errorf("GET: %d", resp.StatusCode)
	}
}

// TestTap_Whole is mcp-tap itself with this module behind it.
func TestTap_Whole(t *testing.T) {
	s := newStand(t, Config{})
	t.Setenv("SHOP_TOKEN", "a token nobody may see")
	var out strings.Builder
	stdin, agent := io.Pipe() // left open: the program ends by itself, and the last send has its time
	defer agent.Close()
	go func() { _, _ = io.WriteString(agent, read+"\n") }()
	code := mcptap.Command([]string{"-to", s.url, "-name", "sh", "--", "sh", "-c",
		`read x; echo "log line"; echo "$SHOP_TOKEN" >&2; echo '` + readA + `'; exit 4`}, stdin, &out, io.Discard, "test")
	if code != 4 || out.String() != "log line\n"+readA+"\n" {
		t.Errorf("code %d, %q", code, out.String())
	}
	c, st := s.call(), s.starts("sh")[0]
	check(t, c, "ok", "call", "state")
	check(t, c, "***", "request", "arguments", "token")
	check(t, c, []string{"arguments.token"}, "request", "hidden")
	check(t, st, "ended", "state")
	check(t, st, 4, "exit_code")
	check(t, st, "***\n", "stderr")
	check(t, st, []string{"log line"}, "stray")
}

// The server starts no programs: nothing here may, nor lead to the package that
// does.
func TestModuleStartsNoPrograms(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 10 {
		t.Fatal(files, err)
	}
	err = filepath.WalkDir("../../internal", func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".go") && !strings.Contains(filepath.ToSlash(path), "/mcptap/") && !strings.Contains(filepath.ToSlash(path), "/mcpcli/") {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range f.Imports {
			name := strings.Trim(i.Path.Value, `"`)
			if strings.HasSuffix(name, "internal/mcptap") || strings.HasSuffix(name, "internal/mcpcli") || name == "os/exec" && !strings.Contains(path, "/") {
				t.Errorf("%s imports %s", path, name)
			}
		}
	}
}
