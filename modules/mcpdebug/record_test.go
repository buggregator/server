package mcpdebug

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/buggregator/server/v2/internal/storage"
)

// talk is a part of a real one between Claude Code and a small shop, and of a
// script that provokes errors (#14615).
type talk struct {
	Run     string            `json:"run"`
	Headers map[string]string `json:"headers"`
	Request json.RawMessage   `json:"request"`
	Status  int               `json:"status"`
	Type    string            `json:"type"`
	Answers []json.RawMessage `json:"answers"`
}

func readTalk(t *testing.T, run string) []talk {
	t.Helper()
	raw, err := os.ReadFile("testdata/talk.json")
	if err != nil {
		t.Fatal(err)
	}
	var all, out []talk
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	for _, x := range all {
		if x.Run == run {
			out = append(out, x)
		}
	}
	return out
}

// replay sends the talk through Buggregator.
func replay(t *testing.T, list []talk) *stand {
	t.Helper()
	var now talk
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", now.Type)
		w.WriteHeader(now.Status)
		for _, a := range now.Answers {
			if strings.HasPrefix(now.Type, "text/event-stream") {
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", oneLine(a))
			} else {
				_, _ = w.Write(oneLine(a))
			}
		}
	})
	for _, now = range list {
		var headers []string
		for k, v := range now.Headers {
			headers = append(headers, k, v)
		}
		s.post(string(oneLine(now.Request)), headers...)
	}
	return s
}

func oneLine(raw json.RawMessage) []byte {
	var b bytes.Buffer
	_ = json.Compact(&b, raw)
	return b.Bytes()
}

func TestRecord_ClaudeCode(t *testing.T) {
	s := replay(t, readTalk(t, "normal"))

	runs := s.list("runs")
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	run := runs[0]
	check(t, run, "find_orders, sales_report, export_orders", "title")
	check(t, run, "time", "by")
	check(t, run, map[string]any{"name": "claude-code", "title": "Claude Code", "version": "2.1.358"}, "client")
	check(t, run, 5, "calls_total")
	check(t, run, 1, "failed")
	check(t, run, []string{"shop"}, "servers")
	check(t, run, 0, "calls_more")
	calls := at(run, "calls").([]any)
	if len(calls) != 5 {
		t.Fatalf("%d calls in the run", len(calls))
	}

	// Newest first: the first call is the last.
	first := calls[4]
	check(t, first, "find_orders", "name")
	check(t, first, "tool_error", "state")
	check(t, first, map[string]any{"code": nil, "text": "Invalid input"}, "error")
	check(t, first, `{"status":"paid","limit":3}`, "args_start")
	one := s.api("GET", "calls/"+at(first, "id").(string), 200)
	check(t, one, map[string]any{"status": "paid", "limit": 3}, "request", "arguments")
	check(t, one, "Invalid input", "answer", "text")
	check(t, one, []any{map[string]any{"type": "text", "size": 13}}, "answer", "blocks")
	check(t, one, modern, "protocol")
	check(t, one, "***", "headers", "Authorization")
	check(t, one, map[string]any{"status": "PAID", "limit": 3}, "next_ok", "arguments")
	check(t, one, nil, "explain")
	if id, _ := at(one, "tool_use_id").(string); !strings.HasPrefix(id, "toolu_") {
		t.Errorf("tool_use_id = %q", id)
	}

	report := s.api("GET", "calls/"+at(calls[3], "id").(string), 200)
	check(t, report, "sales_report", "call", "name")
	check(t, report, "ok", "call", "state")
	check(t, report, map[string]any{"done": 6, "total": 6, "message": "week 6"}, "call", "progress")
	if n := len(at(report, "progress").([]any)); n != 6 {
		t.Errorf("%d progress reports, want 6", n)
	}

	// The talk around the calls.
	service := s.list("calls?service=1&limit=50")
	states := map[string]any{}
	for _, c := range service {
		states[at(c, "method").(string)] = at(c, "state")
		check(t, c, nil, "run_id")
	}
	for _, method := range []string{"server/discover", "tools/list", "prompts/list", "resources/list", "subscriptions/listen"} {
		if states[method] != "ok" {
			t.Errorf("%s is %v", method, states[method])
		}
	}
	var title, version, protocol, instructions string
	if err := s.db.QueryRow(`SELECT title, version, protocol, instructions FROM mcp_servers`).Scan(&title, &version, &protocol, &instructions); err != nil {
		t.Fatal(err)
	}
	if title != "shop" || version != "0.3.0" || protocol != modern || !strings.HasPrefix(instructions, "Orders of") {
		t.Errorf("the server is %q %q %q %q", title, version, protocol, instructions)
	}
}

// TestRecord_Errors: every protocol error by its key, and a question to a
// person with its answer as one call.
func TestRecord_Errors(t *testing.T) {
	s := replay(t, readTalk(t, "script"))
	calls := s.list("calls?limit=50")
	type want struct{ name, state, key string }
	wants := []want{ // newest first
		{"find_orders", "protocol_error", "header_mismatch"},
		{"refund_order", "protocol_error", "missing_capability"},
		{"refund_order", "ok", ""},
		{"find_orders", "tool_error", ""},
		{"nope", "protocol_error", "unknown_tool"},
	}
	if len(calls) != len(wants) {
		t.Fatalf("%d calls, want %d", len(calls), len(wants))
	}
	for i, w := range wants {
		one := s.api("GET", "calls/"+at(calls[i], "id").(string), 200)
		check(t, one, w.name, "call", "name")
		check(t, one, w.state, "call", "state")
		if w.key != "" {
			check(t, one, w.key, "explain", "key")
		}
		if w.name == "refund_order" && w.state == "ok" {
			check(t, one, 2, "call", "rounds")
			check(t, one, "Refund order 1004?", "questions", 0, "text")
			check(t, one, "accept", "questions", 0, "action")
			check(t, one, map[string]any{"sure": true}, "questions", 0, "reply")
			check(t, one, "Order 1004 refunded", "answer", "text")
		}
	}
	keys := map[string]any{}
	for _, c := range s.list("calls?service=1&limit=50") {
		one := s.api("GET", "calls/"+at(c, "id").(string), 200)
		keys[fmt.Sprint(at(c, "method"), " ", at(c, "http_status"))] = at(one, "explain", "key")
		check(t, c, "protocol_error", "state")
	}
	if keys["tools/list 400"] != "unsupported_version" || keys["ping 404"] != "method_not_found" {
		t.Errorf("keys of the service messages: %v", keys)
	}
	if _, ok := keys["tools/list 401"]; !ok {
		t.Errorf("the 401 is not recorded: %v", keys)
	}
}

const (
	secretCall   = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay","arguments":{"api_key":"KEY-ONE","note":"use password=KEY-TWO"},"requestState":"KEY-THREE"}}`
	secretAnswer = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"token\":\"KEY-FOUR\",\"id\":7}"}],"structuredContent":{"token":"KEY-FOUR","id":7},"requestState":"KEY-FIVE"}}`
)

// stored is everything the module has in the database.
func (s *stand) stored() string {
	s.t.Helper()
	s.m.rec.queue.Flush()
	var all strings.Builder
	for _, table := range []string{"mcp_servers", "mcp_runs", "mcp_calls", "mcp_parts"} {
		rows, err := s.db.Query(`SELECT * FROM ` + table)
		if err != nil {
			s.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			row := make([]any, len(columns))
			for i := range row {
				row[i] = new(any)
			}
			if err := rows.Scan(row...); err != nil {
				s.t.Fatal(err)
			}
			for _, v := range row {
				if v := *v.(*any); v != nil {
					if b, ok := v.([]byte); ok {
						v = string(b)
					}
					fmt.Fprintln(&all, v)
				}
			}
		}
		rows.Close()
	}
	return all.String()
}

func TestRecord_SecretsAreHidden(t *testing.T) {
	url := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, secretAnswer) })
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: strings.Replace(url, "http://", "http://bob:KEY-SIX@", 1) + "/mcp?token=KEY-SEVEN"}}})
	s.post(secretCall, "Authorization", "ApiKey KEY-EIGHT", "X-Shop", "KEY-NINE", "Mcp-Param-Token", "KEY-TEN")
	if all := s.stored(); strings.Contains(all, "KEY-") {
		t.Errorf("a secret is stored:\n%s", all)
	}
	one := s.call()
	check(t, one, map[string]any{"api_key": "***", "note": "use password=***"}, "request", "arguments")
	check(t, one, []string{"headers.Authorization", "headers.Mcp-Param-Token", "headers.X-Shop", "arguments.api_key"}, "request", "hidden")
	check(t, one, `{"token":"***","id":7}`, "answer", "text")
	check(t, one, true, "answer", "twice")
}

// TestRecord_NamesOnly: content: names keeps nothing of what was said.
func TestRecord_NamesOnly(t *testing.T) {
	answers := []string{
		`{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"SAID"}]}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"SAID"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{"params":{"message":"SAID"}}}}}`,
		`SAID`,
	}
	for i, all := range []bool{true, false} {
		next := 0
		url := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
			status := 200
			if answers[next] == "SAID" {
				status = 500
			}
			answerJSONBody(w, status, answers[next])
		})
		s := newStand(t, Config{Names: all, Servers: []ServerConfig{{Name: "shop", URL: url, Names: !all}}})
		for next = range answers {
			s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay","arguments":{"note":"SAID"},"inputResponses":{"a":{"content":{"b":"SAID"}}}}}`, "Mcp-Param-Note", "SAID")
		}
		if got := s.stored(); strings.Contains(got, "SAID") || !strings.Contains(got, "pay") {
			t.Errorf("case %d: stored:\n%s", i, got)
		}
		call := s.list("calls")[1] // the last answer ends the call that was asked
		check(t, call, map[string]any{"code": -32602, "text": nil}, "error")
		check(t, call, nil, "args_start")
		check(t, call, false, "content")
		one := s.api("GET", "calls/"+at(call, "id").(string), 200)
		check(t, one, nil, "request")
		check(t, one, nil, "answer")
	}
}

// TestRecord_Legacy: the client is known from initialize, the version from
// its answer, a call is cancelled by a notification.
func TestRecord_Legacy(t *testing.T) {
	cancelled := make(chan struct{})
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(body), `"initialize"`):
			w.Header().Set("Mcp-Session-Id", "s1")
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"old","version":"1"},"capabilities":{}}}`)
		case strings.Contains(string(body), "notifications/cancelled"):
			w.WriteHeader(202)
			close(cancelled)
		case strings.Contains(string(body), "slow"):
			w.Header().Set("Content-Type", "text/event-stream")
			_ = http.NewResponseController(w).Flush()
			<-cancelled
		case body[0] == '[':
			answerJSONBody(w, 200, `[{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"two"}]}},{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"one"}]}}]`)
		default:
			answerJSONBody(w, 200, okAnswer)
		}
	})
	s.post(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"cursor","version":"3"}}}`, "Mcp-Protocol-Version", "")
	legacy := []string{"Mcp-Session-Id", "s1", "Mcp-Protocol-Version", "2025-06-18"}
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`, legacy...)
	one := s.call()
	check(t, one, "cursor", "client", "name")
	check(t, one, "2025-06-18", "protocol")
	check(t, one, "ok", "call", "state")

	s.post(`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a"}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"b"}}]`, legacy...)
	got := map[any]any{}
	for _, c := range s.list("calls?limit=2") {
		got[at(c, "name")] = at(c, "answer_start")
	}
	if got["a"] != "one" || got["b"] != "two" {
		t.Errorf("the answers of a batch: %v", got)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"slow"}}`, legacy...))
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
	}()
	s.until("running")
	s.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`, legacy...)
	<-done
	check(t, s.call(), "cancelled", "call", "state")
	check(t, s.list("runs?limit=1")[0], 0, "failed")
}

// TestRecord_AnswerOnAnotherStream: a legacy stream breaks, the agent takes it
// up again with GET and the answer comes there.
func TestRecord_AnswerOnAnotherStream(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Method == "GET" {
			fmt.Fprintf(w, "data: %s\n\n", okAnswer)
			return
		}
		fmt.Fprint(w, "id: 1\ndata: \n\n")
	})
	legacy := []string{"Mcp-Session-Id", "s1", "Mcp-Protocol-Version", "2025-11-25"}
	s.post(callFind, legacy...)
	check(t, s.call(), "lost", "call", "state")
	check(t, s.list("runs")[0], 1, "failed")
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "GET", "/mcp/shop", "", append(legacy, "Last-Event-Id", "1")...))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	check(t, s.call(), "ok", "call", "state")
	check(t, s.list("runs")[0], 0, "failed")
}

const callFind = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`

// TestRecord_Runs: a trace is a run; without one the same agent within a
// minute is.
func TestRecord_Runs(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	now := time.Now()
	var mu sync.Mutex
	s.m.rec.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	later := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	call := func(name, client, trace string) {
		s.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"_meta":{"io.modelcontextprotocol/clientInfo":{"name":%q,"version":"1"},"traceparent":%q}}}`, name, client, trace))
		later(time.Second)
	}
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	call("a", "one", "")
	call("b", "two", "")
	call("c", "one", trace)
	call("d", "one", "")
	later(30 * time.Second)
	call("e", "one", "")
	later(2 * time.Minute)
	call("f", "one", "")
	call("g", "one", trace)
	got := map[string]string{}
	for _, r := range s.list("runs") {
		got[at(r, "title").(string)] = at(r, "by").(string)
	}
	want := map[string]string{"a, d, e": "time", "b": "time", "c, g": "trace", "f": "time"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("runs %v, want %v", got, want)
	}
	check(t, s.list("calls?trace_id=0af7651916cd43dd8448eb211c80319c")[0], "g", "name")
}

// TestRecord_LongAnswer: it is stored cut, readable and with its true size.
func TestRecord_LongAnswer(t *testing.T) {
	long := strings.Repeat("order 77, ", 300_000)
	answer := `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"` + long + `"},{"type":"image","data":"` + strings.Repeat("A", 5000) + `"}]}}`
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, answer) })
	if _, body := s.post(callFind); body != answer {
		t.Error("the agent got another answer")
	}
	one := s.call()
	check(t, one, true, "answer", "truncated")
	check(t, one, len(answer), "answer", "size")
	check(t, one, len(long), "answer", "chars")
	check(t, one, []any{map[string]any{"type": "text", "size": len(long)}, map[string]any{"type": "image", "size": 5000}}, "answer", "blocks")
	if n := len(at(one, "answer", "text").(string)); n != shownText {
		t.Errorf("%d bytes are shown", n)
	}
	resp, err := http.Get(s.url + "/api/mcp/calls/" + at(one, "call", "id").(string) + "/answer")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	if len(text) < maxBody*9/10 || !strings.HasPrefix(long, string(text)) || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("the download has %d bytes, %v", len(text), resp.Header)
	}
}

// TestRecord_ManyReports: of many progress reports and log lines the first
// and the last stay.
func TestRecord_ManyReports(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 1; i <= 300; i++ {
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progressToken\":7,\"progress\":%d}}\n\n", i)
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"level\":\"info\",\"data\":\"line %d\"}}\n\n", i)
		}
		fmt.Fprintf(w, "data: %s\n\n", okAnswer)
	})
	s.post(callOrders)
	one := s.call()
	for _, name := range []string{"progress", "log"} {
		if n := len(at(one, name).([]any)); n != 2*keptEnds {
			t.Errorf("%d of %s, want %d", n, name, 2*keptEnds)
		}
	}
	last := at(one, "log").([]any)
	check(t, last[0], "line 1", "text")
	check(t, one, 1, "progress", 0, "done")
	check(t, one, 300, "call", "progress", "done")
}

// TestRecord_Restart: a call that was open is lost, the run goes on.
func TestRecord_Restart(t *testing.T) {
	db, err := storage.Open("file:" + t.TempDir() + "/b.db")
	if err != nil {
		t.Fatal(err)
	}
	answer := `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{}}}`
	url := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, answer) })
	cfg := Config{Servers: []ServerConfig{{Name: "shop", URL: url}}, SlowMs: 5000}
	s := standOn(t, db, cfg)
	s.post(callFind)
	check(t, s.call(), "waiting", "call", "state")

	again := New(cfg)
	if err := again.OnInit(db); err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	check(t, s.call(), "lost", "call", "state")
	check(t, s.list("runs")[0], 1, "failed")
	if len(again.rec.runs) != 1 || again.rec.runs[0].Title != "find" || again.servers["shop"].row.ID != s.m.servers["shop"].row.ID {
		t.Errorf("runs %+v, server %q", again.rec.runs, again.servers["shop"].row.ID)
	}
}

// TestRecord_AtOnce is for the race detector: agents, readers and a clear.
func TestRecord_AtOnce(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progressToken\":7,\"progress\":1}}\n\n")
		fmt.Fprintf(w, "data: %s\n\n", okAnswer)
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				s.post(callOrders)
			}
		})
	}
	wg.Go(func() {
		for range 5 {
			s.list("runs")
			s.api("DELETE", "calls", 200)
		}
	})
	wg.Wait()
	s.api("DELETE", "calls", 200)
	for range 3 {
		s.post(callOrders)
	}
	run := s.list("runs")[0]
	check(t, run, 3, "calls_total")
	if n := len(at(run, "calls").([]any)); n != 3 {
		t.Errorf("%d calls after the clear", n)
	}
}

// TestRecord_ErrorOfAList: only a list of tools itself is kept as it is.
func TestRecord_ErrorOfAList(t *testing.T) {
	answer := `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"login failed: password=KEY-ONE","data":{"api_key":"KEY-TWO"}}}`
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, answer) })
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	s.post(list)
	answer = `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{"params":{"api_key":"KEY-THREE"}}}}}`
	s.post(list)
	answer = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"login","inputSchema":{"properties":{"password":{"type":"string","description":"yours"}}}}]}}`
	s.post(list)
	all := s.stored()
	if strings.Contains(all, "KEY-") {
		t.Errorf("a secret is stored:\n%s", all)
	}
	if !strings.Contains(all, `"password":{"type":"string","description":"yours"}`) {
		t.Errorf("the list of tools is changed:\n%s", all)
	}
}

func TestRecord_HeadersInBase64(t *testing.T) {
	packed := func(s string) string { return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?=" }
	for _, tt := range []struct{ value, want string }{
		{"find_orders", "find_orders"},
		{packed("Größe"), "Größe"},
		{packed("https://bob:hunter2@x.example/a"), "https://***@x.example/a"},
		{strings.ToUpper("=?base64?") + base64.StdEncoding.EncodeToString([]byte("password=hunter2")) + "?=", "password=***"},
		{packed("a") + ", " + packed("password=hunter2"), "***"},
		{"=?base64?not base64?=", "***"},
		{"=?base64?=", "***"},
		{packed("\xff\xfe"), "***"},
	} {
		for _, name := range []string{"Mcp-Name", "Mcp-Param-Region"} {
			kept, hidden := (&link{headers: http.Header{name: {tt.value}}}).keptHeaders()
			if kept[name] != tt.want || (tt.want == "***") != (len(hidden) == 1) {
				t.Errorf("%s: %s is kept as %q, hidden %v, want %q", name, tt.value, kept[name], hidden, tt.want)
			}
		}
	}
}

// TestRecord_OtherEscapes: a server may write the same JSON its own way.
func TestRecord_OtherEscapes(t *testing.T) {
	answers := []string{
		`{"jsonrpc":"2.0","id":"a\/1","result":{"resultType":"input_required","requestState":"ab\/cd==","inputRequests":{"a":{}}}}`,
		"data: " + `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"p\/1","progress":1}}` + "\n\n" +
			"data: " + `{"jsonrpc":"2.0","id":2.0,"result":{"content":[]}}` + "\n\n",
	}
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		if len(answers) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		_, _ = io.WriteString(w, answers[0])
		answers = answers[1:]
	})
	s.post(`{"jsonrpc":"2.0","id":"a/1","method":"tools/call","params":{"name":"pay"}}`)
	check(t, s.call(), "waiting", "call", "state")
	s.post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pay","requestState":"ab/cd==","inputResponses":{"a":{}},"_meta":{"progressToken":"p/1"}}}`)
	if n := len(s.list("calls")); n != 1 {
		t.Errorf("%d calls, want one of two rounds", n)
	}
	one := s.call()
	check(t, one, "ok", "call", "state")
	check(t, one, 2, "call", "rounds")
	check(t, one, 1, "call", "progress", "done")
}

func TestIDKey(t *testing.T) {
	for _, same := range [][2]string{{`"a/1"`, `"a\/1"`}, {`"<"`, `"\u003c"`}, {`1`, `1.0`}, {``, `null`}} {
		if a, b := idKey([]byte(same[0])), idKey([]byte(same[1])); a != b {
			t.Errorf("%s is %q, %s is %q", same[0], a, same[1], b)
		}
	}
	for _, other := range [][2]string{{`1`, `"1"`}, {`null`, `"null"`}, {`0`, `null`}, {`""`, `null`}, {`9007199254740993`, `9007199254740992`}} {
		if idKey([]byte(other[0])) == idKey([]byte(other[1])) {
			t.Errorf("%s and %s are the same", other[0], other[1])
		}
	}
}

// TestRecord_ClosedThenCancelled: a legacy agent closes the stream before it
// says that it cancels.
func TestRecord_ClosedThenCancelled(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "cancelled") {
			w.WriteHeader(202)
			return
		}
		<-r.Context().Done()
	})
	legacy := []string{"Mcp-Session-Id", "s1", "Mcp-Protocol-Version", "2025-11-25"}
	ctx, leave := context.WithCancel(t.Context())
	go func() { s.until("running"); leave() }()
	if _, err := http.DefaultClient.Do(s.request(ctx, "POST", "/mcp/shop", callFind, legacy...)); err == nil {
		t.Error("an answer came")
	}
	s.until("lost")
	s.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`, legacy...)
	check(t, s.call(), "cancelled", "call", "state")
	check(t, s.call(), nil, "call", "error")
	check(t, s.list("runs")[0], 0, "failed")
}

// TestRecord_BrokenIsLetGo: a call without an answer is not kept for ever.
func TestRecord_BrokenIsLetGo(t *testing.T) {
	now := time.Now()
	r := &recorder{now: func() time.Time { return now }, broken: []*call{{ended: now.Add(-resumeFor)}, {id: "1", ended: now}}}
	if r.takeBroken("", "", false) != nil || len(r.broken) != 1 || r.takeBroken("", "1", false) == nil || len(r.broken) != 0 {
		t.Errorf("%d are kept", len(r.broken))
	}
}

// TestStart_LetsGo: the beginning of a text must not hold all of it in memory.
func TestStart_LetsGo(t *testing.T) {
	long := strings.Repeat("a", 1000)
	for name, got := range map[string]string{"start": start(long, 5), "cutBytes": cutBytes(long, 5)} {
		if got != "aaaaa" || unsafe.StringData(got) == unsafe.StringData(long) {
			t.Errorf("%s gives %q, a part of the whole text", name, got)
		}
	}
}

func TestClose_AfterFailedInit(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := New(Config{})
	if m.OnInit(db) == nil {
		t.Error("it began without its tables")
	}
	m.Close()
}

// TestRecord_BrokenThenTimeout: the server breaks the stream, and the agent
// cancels when its own time is out. The break stays the end of the call.
func TestRecord_BrokenThenTimeout(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "cancelled") {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": hi\n\n")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	legacy := []string{"Mcp-Session-Id", "s1", "Mcp-Protocol-Version", "2025-11-25"}
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callFind, legacy...))
	if err == nil {
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	s.until("lost")
	s.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"Request timed out"}}`, legacy...)
	check(t, s.call(), "lost", "call", "state")
	check(t, s.call(), "unexpected EOF", "call", "error", "text")
	check(t, s.list("runs")[0], 1, "failed")
}

// TestRecord_ReplyBeforeQuestion: over HTTP a question passes before it is
// recorded, so a fast answer may be recorded first. It finds its question.
func TestRecord_ReplyBeforeQuestion(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA), f.msg(100, "in", read),
		f.msg(110, "in", `{"jsonrpc":"2.0","id":7,"result":{}}`), // to a ping
		f.msg(120, "in", `{"jsonrpc":"2.0","id":"q","result":{"action":"accept"}}`),
		f.msg(130, "out", `{"jsonrpc":"2.0","id":"q","method":"elicitation/create","params":{"message":"Really?"}}`))
	c := s.call()
	check(t, c, "running", "call", "state")
	check(t, c, 2, "call", "rounds")
	check(t, c, "Really?", "questions", 0, "text")
	check(t, c, "accept", "questions", 0, "action")
	f.send(f.msg(200, "out", readA))
	check(t, s.call(), "ok", "call", "state")
}
