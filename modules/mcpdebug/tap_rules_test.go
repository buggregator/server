package mcpdebug

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcptap"
	"github.com/buggregator/server/v2/internal/mcpwire"
)

const (
	listT  = `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`
	listTA = `{"jsonrpc":"2.0","id":5,"result":{"tools":[{"name":"read","inputSchema":{"type":"object"}},{"name":"write","inputSchema":{"type":"object"}}]}}`
)

// program is an MCP server behind mcp-tap with this module behind it. say sends
// a line and returns the answer, "" when the connection ended.
func (s *stand) program() (say func(line string) string) {
	s.t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mcptap.Command([]string{"-to", s.url, "-name", "files", "--", "sh", "-c",
			`while read -r x; do case "$x" in *initialize*) echo '` + helloA + `';; *tools/list*) echo '` + listTA + `';; *) echo '` + readA + `';; esac; done`}, inR, outW, io.Discard, "test")
		outW.Close()
	}()
	s.t.Cleanup(func() { inW.Close(); outR.Close(); <-done })
	out := bufio.NewReader(outR)
	say = func(line string) string {
		_, _ = io.WriteString(inW, line+"\n")
		got, _ := out.ReadString('\n')
		return got
	}
	if got := say(hello); got != helloA+"\n" {
		s.t.Fatalf("%q", got)
	}
	waitFor(s.t, func() bool { return len(s.list("servers")) == 1 })
	return say
}

// tapAsks is a question of the tap for its rules.
func (s *stand) tapAsks(ctx context.Context, start, rev string, want int) (rules mcpwire.Rules) {
	s.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", s.url+mcpwire.RulesPath+"?start="+start+"&rev="+rev, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			s.t.Error(err)
		}
		return rules
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		s.t.Errorf("%d, want %d", resp.StatusCode, want)
	}
	_ = json.NewDecoder(resp.Body).Decode(&rules)
	return rules
}

// TestTapRules_Actions: a program is spoiled as a server over HTTP is, and the
// call has the same mark. The rule comes while the program runs.
func TestTapRules_Actions(t *testing.T) {
	for _, tt := range []struct{ name, rule, got, state, what, text string }{
		{"error", `"tool":"read","action":"error","text":"503"`, `{"id":1,"jsonrpc":"2.0","result":{"content":[{"text":"503","type":"text"}],"isError":true}}` + "\n",
			"tool_error", "error", "answer replaced by an error"},
		{"hide", `"tool":"read","action":"hide"`, `{"error":{"code":-32602,"message":"Tool read not found"},"id":1,"jsonrpc":"2.0"}` + "\n", "protocol_error", "hide", "tool hidden"},
		{"cut", `"action":"cut"`, `{"id":1,"jsonrpc":"2.0","result":{"content":[{"text":"text","type":"text"}]}}` + "\n", "ok", "cut", "text cut in half"},
		{"delay", `"action":"delay","delay_ms":60`, readA + "\n", "ok", "delay", "held back for 60 ms"},
		{"drop", `"action":"drop"`, "", "lost", "drop", "connection cut"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newStand(t, Config{}).feed()
			say := s.program()
			id := at(s.send("rules", `{"server":"files","name":"Spoiled",`+tt.rule+`}`, 200), "id").(string)
			check(t, s.api("GET", "rules", 200), nil, "data", 0, "why_not")
			check(t, s.api("GET", "status", 200), 1, "rules_on")
			s.tapHas(1)
			if got := say(read); got != tt.got {
				t.Errorf("the agent got %q, want %q", got, tt.got)
			}
			s.until(tt.state)
			c := s.call()
			mark := map[string]any{"rule_id": id, "name": "Spoiled", "what": tt.what, "text": tt.text}
			check(t, c, mark, "call", "changed")
			if took := at(c, "call", "duration_ms").(float64); tt.what == "delay" && took < 60 {
				t.Errorf("it took %v ms", took)
			}
			if tt.what == "drop" {
				check(t, c, mcpwire.Dropped, "call", "error", "text")
			}
			check(t, s.api("GET", "rules", 200), 1, "data", 0, "hits")
			check(t, s.list("problems"), []any{})
			for _, card := range s.cards() {
				check(t, card, mark, "changed")
			}
		})
	}
}

// tapHas waits until the tap has n rules: it holds a question then.
func (s *stand) tapHas(n int) {
	s.t.Helper()
	// The tap learns of them over the loopback: it is asked what it knows by what
	// it does, so this only gives the answer its time.
	for range 200 {
		s.m.taps.mu.Lock()
		for _, one := range s.m.taps.starts {
			if rules := s.m.rules.of(one.link.srv); len(rules) == n && one.knows.Load() == rulesRev(rules) {
				s.m.taps.mu.Unlock()
				return
			}
		}
		s.m.taps.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatal("the tap does not have the rules")
}

// TestTapRules_Hide: the agent does not see the tool, the record has the whole
// list of the server; switched off, it is back without a restart.
func TestTapRules_Hide(t *testing.T) {
	s := newStand(t, Config{})
	say := s.program()
	id := at(s.send("rules", `{"server":"files","tool":"write","action":"hide"}`, 200), "id").(string)
	s.tapHas(1)
	if got, want := say(listT), `{"id":5,"jsonrpc":"2.0","result":{"tools":[{"name":"read","inputSchema":{"type":"object"}}]}}`+"\n"; got != want {
		t.Errorf("the agent got %s", got)
	}
	s.putRule(id, `{"enabled":false}`, 200)
	s.tapHas(0)
	if got := say(listT); got != listTA+"\n" {
		t.Errorf("the agent got %s", got)
	}
	s.m.rec.queue.Flush()
	waitFor(t, func() bool { return len(s.list("servers/"+at(s.list("servers")[0], "id").(string)+"/tools")) == 2 })
	waitFor(t, func() bool {
		for _, c := range s.list("calls?service=1") {
			if at(c, "changed") != nil {
				return at(c, "changed", "text") == "hidden: write"
			}
		}
		return false
	})
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for range 300 {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("it did not come")
}

// TestTapRules_Drop: what was open beside the call is marked too, the fault of
// none of them is the program's.
func TestTapRules_Drop(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	before := []mcpwire.Frame{f.msg(10, "in", hello), f.msg(200, "out", helloA), f.msg(1000, "in", read)}
	dropped := f.msg(1100, "in", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"write"}}`)
	dropped.Did = &mcpwire.Change{RuleID: "r", Name: "n", What: "drop", Text: "connection cut"}
	code := 1
	f.send(append(before, dropped, f.after(1200, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))...)
	if n := len(s.list("calls")); n != 2 {
		t.Errorf("%d calls, want 2", n)
	}
	for _, c := range s.list("calls") {
		check(t, c, "lost", "state")
		check(t, c, "drop", "changed", "what")
	}
	check(t, s.list("problems"), []any{})
	check(t, s.starts("files")[0], "SIGTERM", "signal")
}

// TestTapRules_Question: what a tap is told, and when.
func TestTapRules_Question(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	s.tapAsks(t.Context(), f.head.Start, "", 404)
	f.send()
	none := s.tapAsks(t.Context(), f.head.Start, "", 200)
	if len(none.Rules) != 0 || none.Rev == "" {
		t.Errorf("%+v", none)
	}
	got := make(chan mcpwire.Rules, 1)
	go func() { got <- s.tapAsks(t.Context(), f.head.Start, none.Rev, 200) }()
	select {
	case r := <-got:
		t.Fatalf("it did not wait: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	// One for another server is none for this.
	s.tap("other").send()
	s.send("rules", `{"server":"other","action":"cut"}`, 200)
	s.send("rules", `{"server":"files","tool":"read","action":"delay","delay_ms":5}`, 200)
	if r := <-got; len(r.Rules) != 1 || r.Rules[0].Tool != "read" || r.Rules[0].DelayMs != 5 || r.Rev == none.Rev {
		t.Errorf("%+v", r)
	}
	// It does not hold up the stop.
	rev := s.tapAsks(t.Context(), f.head.Start, "", 200).Rev
	time.AfterFunc(50*time.Millisecond, s.stop)
	began := time.Now()
	s.tapAsks(t.Context(), f.head.Start, rev, 503)
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("it took %v", d)
	}
}
