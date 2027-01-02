package mcptap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// ruler is a Buggregator with rules.
type ruler struct {
	*buggregator
	mu     sync.Mutex
	rules  mcpwire.Rules
	others chan struct{}
	asked  chan string // the rev of each question
	revs   int
}

func newRuler(t *testing.T, rules ...*mcpwire.Rule) *ruler {
	r := &ruler{buggregator: &buggregator{seen: map[int]bool{}}, others: make(chan struct{}), asked: make(chan string, 1000)}
	r.set(rules...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != mcpwire.RulesPath {
			body, _ := io.ReadAll(req.Body)
			r.take(t, body)
			_, _ = io.WriteString(w, `{"ok":true,"rules":true}`)
			return
		}
		rev := req.URL.Query().Get("rev")
		r.asked <- rev
		for {
			r.mu.Lock()
			rules, others := r.rules, r.others
			r.mu.Unlock()
			if rules.Rev != rev {
				_ = json.NewEncoder(w).Encode(rules)
				return
			}
			select {
			case <-others:
			case <-req.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	r.url = srv.URL
	return r
}

func (r *ruler) set(rules ...*mcpwire.Rule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revs++ // not the time: two in one tick of the clock of Windows are the same
	r.rules = mcpwire.Rules{Rev: fmt.Sprint(r.revs), Rules: rules}
	close(r.others)
	r.others = make(chan struct{})
}

// inForce waits until the tap has the rules of now: it asks with their rev.
func (r *ruler) inForce(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	rev := r.rules.Rev
	r.mu.Unlock()
	late := time.After(20 * time.Second)
	for {
		select {
		case got := <-r.asked:
			if got == rev {
				return
			}
		case <-late:
			t.Fatal("the tap does not ask for the rules")
		}
	}
}

// session is an agent with a program behind the tap.
type session struct {
	t      *testing.T
	in     *io.PipeWriter
	out    *bufio.Reader
	stderr safeBuffer
	done   chan int
}

func newSession(t *testing.T, mode, to string, options ...string) *session {
	t.Helper()
	t.Setenv(helper, mode)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &session{t: t, in: inW, out: bufio.NewReader(outR), done: make(chan int, 1)}
	go func() {
		s.done <- Command(append([]string{"-to", to}, append(options, "--", self(t))...), inR, outW, &s.stderr, "test")
		outW.Close()
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return s
}

func (s *session) say(line string) { _, _ = io.WriteString(s.in, line+"\n") }

func (s *session) hear(want string) {
	s.t.Helper()
	if got, err := s.out.ReadString('\n'); got != want+"\n" {
		s.t.Fatalf("the agent got %q %v\nwant %q", got, err, want)
	}
}

func call(id int, tool string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q}}`, id, tool)
}

const (
	list     = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	listFull = `{"id":1, "jsonrpc":"2.0","result":{"tools":[{"name":"pay"},{"name":"find"}]}}`
)

func full(id int) string {
	return fmt.Sprintf(`{"id":%d, "jsonrpc":"2.0","result":{"content":[{"type":"text","text":"abcd"}]}}`, id)
}

// TestRules_Actions: what the agent gets, what the program is asked and what
// the record is told.
func TestRules_Actions(t *testing.T) {
	for _, tt := range []struct {
		name string
		rule mcpwire.Rule
		ask  string
		got  string // "": the connection ends
		ran  bool
		did  string // on a frame of this direction
		dir  string
	}{
		{"error", mcpwire.Rule{Tool: "pay", Action: "error", Text: "503 <busy>"}, call(1, "pay"),
			`{"id":1,"jsonrpc":"2.0","result":{"content":[{"text":"503 <busy>","type":"text"}],"isError":true}}`, false, "answer replaced by an error", "in"},
		{"hidden", mcpwire.Rule{Tool: "pay", Action: "hide"}, call(1, "pay"),
			`{"error":{"code":-32602,"message":"Tool pay not found"},"id":1,"jsonrpc":"2.0"}`, false, "tool hidden", "in"},
		{"list", mcpwire.Rule{Tool: "pay", Action: "hide"}, list, `{"id":1,"jsonrpc":"2.0","result":{"tools":[{"name":"find"}]}}`, true, "hidden: pay", "out"},
		{"cut", mcpwire.Rule{Action: "cut"}, call(1, "pay"), `{"id":1,"jsonrpc":"2.0","result":{"content":[{"text":"ab","type":"text"}]}}`, true, "text cut in half", "out"},
		{"delay", mcpwire.Rule{Action: "delay", DelayMs: 80}, call(1, "pay"), full(1), true, "held back for 80 ms", "in"},
		{"drop", mcpwire.Rule{Action: "drop"}, call(1, "pay"), "", false, "connection cut", "in"},
		{"other tool", mcpwire.Rule{Tool: "find", Action: "drop"}, call(1, "pay"), full(1), true, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.rule.ID, tt.rule.Name = "r1", "Spoiled"
			b := newRuler(t, &tt.rule)
			s := newSession(t, "server", b.url)
			b.inForce(t)
			began := time.Now()
			s.say(tt.ask)
			if tt.got != "" {
				s.hear(tt.got)
			} else if got, err := s.out.ReadString('\n'); err != io.EOF || got != "" {
				t.Errorf("the agent got %q %v", got, err)
			}
			if took := time.Since(began); tt.rule.Action == "delay" && took < 80*time.Millisecond {
				t.Errorf("it took %v", took)
			}
			if tt.got != "" {
				s.in.Close()
			}
			<-s.done
			if ran := strings.Contains(s.stderr.String(), "asked tools"); ran != tt.ran {
				t.Errorf("the program was asked: %v, want %v", ran, tt.ran)
			}
			marks := 0
			for _, f := range b.of(mcpwire.Message) {
				if f.Did != nil {
					marks++
					if *f.Did != (mcpwire.Change{RuleID: "r1", Name: "Spoiled", What: tt.rule.Action, Text: tt.did}) || f.Dir != tt.dir {
						t.Errorf("%s: %+v", f.Dir, *f.Did)
					}
				}
				if f.Own != (f.Dir == "out" && !tt.ran) {
					t.Errorf("%s: own %v", f.Dir, f.Own)
				}
				if f.Dir == "out" && tt.name == "list" && (!bytes.Contains(f.Msg, []byte("pay")) || f.Size != len(tt.got) || len(f.Hidden) != 1) {
					t.Errorf("the list in the record: %d bytes, %v, %s", f.Size, f.Hidden, f.Msg)
				}
			}
			if want := min(len(tt.did), 1); marks != want {
				t.Errorf("%d marks, want %d", marks, want)
			}
		})
	}
}

// TestRules_Held: others go by a call held back, and one taken back does not
// reach the program.
func TestRules_Held(t *testing.T) {
	b := newRuler(t, &mcpwire.Rule{ID: "r", Tool: "pay", Action: "delay", DelayMs: 400})
	s := newSession(t, "server", b.url)
	b.inForce(t)
	s.say(call(1, "pay"))
	s.say(call(2, "pay"))
	s.say(call(3, "find"))
	s.say(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1.0}}`)
	s.hear(full(3))
	s.hear(full(2))
	s.in.Close()
	<-s.done
	if got := s.stderr.String(); strings.Contains(got, "asked tools/call 1\n") || !strings.Contains(got, "asked notifications/cancelled") {
		t.Errorf("the program was asked:\n%s", got)
	}
}

// slow is a program that takes its time to read a big line.
type slow struct{ safeBuffer }

func (s *slow) Write(p []byte) (int, error) {
	if len(p) > 1000 {
		time.Sleep(5 * time.Millisecond)
	}
	return s.safeBuffer.Write(p)
}

// TestRules_TakenBackInTime: the delay ends while the program still reads
// another call, and the next line takes the call back.
func TestRules_TakenBackInTime(t *testing.T) {
	for range 50 {
		rec := &recorder{wake: make(chan struct{}, 1), off: true}
		rec.ruled.Store(&mcpwire.Rules{Rules: []*mcpwire.Rule{{ID: "r", Tool: "pay", Action: "delay", DelayMs: 2}}})
		program := &slow{}
		tk := &talk{rec: rec, toProgram: &outlet{w: program}, toAgent: &outlet{w: io.Discard}, seen: rec.lines(mcpwire.In),
			waiting: map[string]*mcpwire.Spoil{}, held: map[string]*time.Timer{}}
		c := newCopier(tk.toProgram, nil, tk.seen)
		c.wants, c.line = tk.agentLines, tk.fromAgent
		if err := c.take([]byte(call(1, "pay") + "\n" + call(2, strings.Repeat("x", 5000)) + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}` + "\n")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
		got := program.String()
		if asked := strings.Index(got, `"pay"`); asked > strings.Index(got, "cancelled") {
			t.Fatal("the program got the call after its cancel")
		}
	}
}

// TestRules_NoLineEnd: the last answer of a program is marked without one, too.
func TestRules_NoLineEnd(t *testing.T) {
	var got []passed
	seen := &lines{most: 1000, each: func(_ []byte, _ int, how passed) { got = append(got, how) }}
	c := newCopier(io.Discard, strings.NewReader("an answer"), seen)
	c.wants = func() bool { return true }
	c.line = func(line []byte) ([]byte, passed) { return line, passed{did: &mcpwire.Change{What: "cut"}} }
	if err := c.run(); err != nil || len(got) != 1 || got[0].did == nil {
		t.Errorf("%+v %v", got, err)
	}
}

// TestRules_TooLong: a line over the limit is not touched, in whatever pieces
// it came: the record could not say so.
func TestRules_TooLong(t *testing.T) {
	c := newCopier(io.Discard, nil, &lines{each: func([]byte, int, passed) {}})
	c.wants = func() bool { return true }
	c.line = func(line []byte) ([]byte, passed) { t.Errorf("offered %d bytes", len(line)); return line, passed{} }
	_ = c.take(bytes.Repeat([]byte("x"), mcpwire.MaxLine))
	_ = c.take([]byte("yz\n"))
}

// TestRules_Running: a rule acts on a program that runs, and stops to. It is
// gone with Buggregator.
func TestRules_Running(t *testing.T) {
	b := newRuler(t)
	s := newSession(t, "server", b.url)
	b.inForce(t)
	s.say(call(1, "pay"))
	s.hear(full(1))
	wrong := &mcpwire.Rule{ID: "r", Action: "error", Text: "no"}
	for id := 2; id < 6; id += 2 {
		b.set(wrong)
		b.inForce(t)
		s.say(call(id, "pay"))
		s.hear(fmt.Sprintf(`{"id":%d,"jsonrpc":"2.0","result":{"content":[{"text":"no","type":"text"}],"isError":true}}`, id))
		b.set()
		b.inForce(t)
		s.say(call(id+1, "pay"))
		s.hear(full(id + 1))
	}
}

func TestRules_BuggregatorGoes(t *testing.T) {
	var gone sync.Once
	away := make(chan struct{})
	rules := `{"rev":"1","rules":[{"id":"r","action":"error","text":"no"}]}`
	asked := make(chan bool, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-away:
			w.WriteHeader(502)
			return
		default:
		}
		switch {
		case r.URL.Path == mcpwire.Path:
			_, _ = io.WriteString(w, `{"ok":true,"rules":true}`)
		case r.URL.Query().Get("rev") == "":
			_, _ = io.WriteString(w, rules)
		default:
			asked <- true
			select {
			case <-away:
				w.WriteHeader(502)
			case <-r.Context().Done():
			}
		}
	}))
	defer func() { srv.CloseClientConnections(); srv.Close() }()
	defer gone.Do(func() { close(away) })
	s := newSession(t, "server", srv.URL)
	<-asked
	s.say(call(1, "pay"))
	s.hear(`{"id":1,"jsonrpc":"2.0","result":{"content":[{"text":"no","type":"text"}],"isError":true}}`)
	gone.Do(func() { close(away) })
	for id := 2; ; id++ { // it learns of it in a moment
		s.say(call(id, "pay"))
		got, err := s.out.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if got == full(id)+"\n" {
			return
		}
		if id > 500 {
			t.Fatalf("the rule still acts: %s", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRules_SameBytes: a rule for something else changes no byte, and nobody is
// asked for rules who does not say that there are some.
func TestRules_SameBytes(t *testing.T) {
	talk := "  " + call(1, "find") + "\r\n\n not JSON \x00\xff\n[" + call(2, "pay") + "]\n" + strings.Repeat("long ", 50_000) + "\n" + `{ "id" : 1.0 , "result":{} }` + "\nno end"
	b := newRuler(t, &mcpwire.Rule{ID: "r", Tool: "pay", Action: "drop"}, &mcpwire.Rule{ID: "c", Tool: "find", Action: "cut"})
	s := newSession(t, "cat", b.url)
	b.inForce(t)
	go func() { _, _ = io.WriteString(s.in, talk); s.in.Close() }()
	got, err := io.ReadAll(s.out)
	if err != nil || string(got) != talk {
		t.Errorf("%d bytes came of %d, or others: %v", len(got), len(talk), err)
	}
}

// TestCopier_Lines: whatever the pieces are and whenever lines are wanted, the
// same bytes come out, and only whole lines are offered.
func TestCopier_Lines(t *testing.T) {
	const talk = "one\ntwo and more\n\nthree\nfour"
	for size := 1; size < 12; size++ {
		for period := 1; period < 8; period++ {
			var out bytes.Buffer
			var kept []string
			seen := &lines{most: 100, each: func(line []byte, _ int, _ passed) { kept = append(kept, string(line)) }}
			c := newCopier(&out, &pieces{talk, size}, seen)
			n := 0
			c.wants = func() bool { n++; return n/period%2 == 1 }
			c.line = func(line []byte) ([]byte, passed) {
				if !strings.Contains("\n"+talk, "\n"+string(line)) || line[len(line)-1] != '\n' && string(line) != "four" {
					t.Errorf("a line %q", line)
				}
				return line, passed{}
			}
			if err := c.run(); err != nil || out.String() != talk {
				t.Fatalf("pieces of %d, period %d: %q %v", size, period, out.String(), err)
			}
			if got := strings.Join(kept, "\n"); got != talk {
				t.Fatalf("pieces of %d, period %d: the record has %q", size, period, got)
			}
		}
	}
}

type pieces struct {
	left string
	size int
}

func (p *pieces) Read(b []byte) (int, error) {
	if p.left == "" {
		return 0, io.EOF
	}
	n := copy(b[:min(len(b), p.size)], p.left)
	p.left = p.left[n:]
	return n, nil
}

// TestOutlet: a line of ours never stands in the middle of another.
func TestOutlet(t *testing.T) {
	var out bytes.Buffer
	o := &outlet{w: &out}
	for _, step := range []string{"+A\n", "be", "+B\n", "gun", "+C\n", " here\nand", " on\n", "+D\n"} {
		if ours, ok := strings.CutPrefix(step, "+"); ok {
			o.add([]byte(ours))
		} else if n, err := o.Write([]byte(step)); n != len(step) || err != nil {
			t.Errorf("%q: %d %v", step, n, err)
		}
	}
	if want := "A\nbegun here\nB\nC\nand on\nD\n"; out.String() != want {
		t.Errorf("%q, want %q", out.String(), want)
	}
}

// BenchmarkTap_Call is a call through the tap and back. Compare none, no rules,
// and a rule for another tool.
func BenchmarkTap_Call(b *testing.B) {
	for name, rules := range map[string][]*mcpwire.Rule{"none": nil, "other": {{ID: "r", Tool: "pay", Action: "drop"}}} {
		b.Run(name, func(b *testing.B) {
			rec := &recorder{wake: make(chan struct{}, 1), off: true}
			rec.ruled.Store(&mcpwire.Rules{Rules: rules})
			line := []byte(call(1, "find") + "\n")
			c := newCopier(io.Discard, nil, rec.lines(mcpwire.In))
			t := &talk{rec: rec}
			c.wants, c.line = t.agentLines, t.fromAgent
			for b.Loop() {
				_ = c.take(line)
			}
		})
	}
}

// TestCopier_QuestionFirst: who gets a question may answer before the write of
// it returns. The record has the question first all the same, both ways, and
// nothing of what comes when the connection is cut.
func TestCopier_QuestionFirst(t *testing.T) {
	for _, byLine := range []bool{false, true} {
		for _, asker := range []string{mcpwire.In, mcpwire.Out} {
			rec := &recorder{wake: make(chan struct{}, 1)}
			answerer := mcpwire.Out
			if asker == mcpwire.Out {
				answerer = mcpwire.In
			}
			back := &outlet{w: io.Discard}
			answers := newCopier(back, nil, rec.lines(answerer))
			asks := newCopier(writerFunc(func(b []byte) (int, error) {
				return len(b), answers.take([]byte("answer\n"))
			}), nil, rec.lines(asker))
			for _, c := range []*copier{asks, answers} {
				c.wants = func() bool { return byLine }
				c.line = func(line []byte) ([]byte, passed) { return line, passed{} }
			}
			if err := asks.take([]byte("question\n")); err != nil {
				t.Fatal(err)
			}
			if len(rec.items) != 2 || rec.items[0].kind != asker || rec.items[1].kind != answerer {
				t.Errorf("by line %v, %s asks: the record is %+v", byLine, asker, rec.items)
			}
			back.close()
			if err := answers.take([]byte("late\n")); err == nil || len(rec.items) != 2 {
				t.Errorf("after the cut: %v, %d items", err, len(rec.items))
			}
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// TestRules_NothingAfterDrop: a rule cut the connection. The agent's next call,
// sent along with the one that was cut, did not pass and is not recorded.
func TestRules_NothingAfterDrop(t *testing.T) {
	b := newRuler(t, &mcpwire.Rule{ID: "r", Tool: "pay", Action: mcpwire.DoDrop})
	s := newSession(t, "server", b.url)
	b.inForce(t)
	s.say(call(1, "pay") + "\n" + call(2, "find"))
	<-s.done
	if got := s.stderr.String(); strings.Contains(got, "asked tools/call 2") {
		t.Errorf("the program was asked:\n%s", got)
	}
	for _, f := range b.of(mcpwire.Message) {
		if f.Dir == mcpwire.In && strings.Contains(string(f.Msg), `"find"`) {
			t.Errorf("recorded, but it did not pass: %s", f.Msg)
		}
	}
}
