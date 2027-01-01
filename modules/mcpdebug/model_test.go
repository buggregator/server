package mcpdebug

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/genai"
)

// modelStand is a stand whose agent asks its model through the proxy.
type modelStand struct {
	*stand
	g       *genai.Module
	answers int
	history []any
	dump    string // the event of the next answers
}

func newModelStand(t *testing.T, cfg Config) *modelStand {
	t.Helper()
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/bad") {
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"no"}]}}`)
			return
		}
		answerJSONBody(w, 200, okAnswer)
	})
	db := openDB(t)
	g := genai.New(nil)
	reg := module.NewRegistry()
	reg.Register(g)
	if err := reg.Init(db, http.NewServeMux(), storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	cfg.Servers = []ServerConfig{{Name: "shop", URL: url + "/mcp"}, {Name: "bad", URL: url + "/bad"}, {Name: "quiet", URL: url + "/mcp", Names: true}}
	s := &modelStand{stand: standOn(t, db, cfg), g: g}
	s.m.WatchModels(g)
	return s
}

// asks begins a request to the model that goes on with the talk; the answer is
// stored when the returned function is called with it: uses of tools as «id
// name», or a text.
func (s *modelStand) asks(words string) func(answer ...string) {
	s.t.Helper()
	if words != "" {
		s.history = append(s.history, map[string]any{"role": "user", "content": words})
	}
	body, _ := json.Marshal(map[string]any{"model": "claude-opus-5-6", "max_tokens": 100, "messages": s.history})
	r, err := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	ex := s.g.Observe(r)
	_, _ = ex.RequestBody().Write(body)
	return func(answer ...string) {
		var content, results []any
		for _, a := range answer {
			id, name, ok := strings.Cut(a, " ")
			if !ok || strings.Contains(name, " ") {
				content = append(content, map[string]any{"type": "text", "text": a})
				continue
			}
			content = append(content, map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}})
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": id, "content": "result of " + id})
		}
		s.answers++
		out, _ := json.Marshal(map[string]any{"id": fmt.Sprint("msg_", s.answers), "type": "message", "role": "assistant", "model": "claude-opus-5-6", "content": content,
			"stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 10, "cache_read_input_tokens": 90, "output_tokens": 7}})
		_, _ = ex.ResponseBody(200, http.Header{"Content-Type": {"application/json"}}).Write(out)
		ex.Done(s.dump, "")
		s.history = append(s.history, map[string]any{"role": "assistant", "content": content})
		if len(results) > 0 {
			s.history = append(s.history, map[string]any{"role": "user", "content": results})
		}
	}
}

var nextID atomic.Int64

// use is an id of a tool use that no other has.
func use() string { return fmt.Sprintf("toolu_01Bmj%016d", nextID.Add(1)) }

func (s *modelStand) calls(server, tool, id string, meta ...string) {
	s.t.Helper()
	req := s.request(s.t.Context(), "POST", "/mcp/"+server, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"_meta":{"claudecode/toolUseId":%q%s}}}`, tool, id, strings.Join(meta, "")))
	exchange, over := newID(), make(chan struct{})
	s.over.Store(exchange, over)
	req.Header.Set(exchangeHeader, exchange)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	<-over
}

// runs are the runs as «by title calls/failed», the newest first.
func (s *modelStand) runs() (list []any, text string) {
	s.t.Helper()
	list = s.list("runs")
	var all []string
	for _, r := range list {
		all = append(all, fmt.Sprint(at(r, "by"), " ", at(r, "title"), " ", at(r, "calls_total"), "/", at(r, "failed"), " ", len(at(r, "calls").([]any))))
	}
	return list, strings.Join(all, "; ")
}

// timeline is the timeline of a run and its rows as «kind title asked_by.tie».
func (s *modelStand) timeline(run any) (map[string]any, string) {
	s.t.Helper()
	v := s.api("GET", "runs/"+at(run, "id").(string)+"/timeline", 200)
	var all []string
	ids := map[any]bool{}
	last := -1.0
	for _, row := range at(v, "rows").([]any) {
		ids[at(row, "id")] = true
		line := fmt.Sprint(at(row, "kind"), " ", at(row, "title"))
		if by := at(row, "asked_by"); by != nil {
			line += " " + at(by, "tie").(string)
			if !ids[at(by, "row")] {
				s.t.Errorf("%v is asked by %v, which is not above it", at(row, "title"), at(by, "row"))
			}
		}
		if from := at(row, "start_ms").(float64); from < last || from < 0 {
			s.t.Errorf("rows out of order: %v", at(v, "rows"))
		} else {
			last = from
		}
		all = append(all, line)
	}
	return v, strings.Join(all, ", ")
}

// TestModel_Runs: a question is a run, with its answers of the model and its
// calls, whichever of the two was stored first.
func TestModel_Runs(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint("the answer is stored late ", late), func(t *testing.T) {
			s := newModelStand(t, Config{})
			a, b, c, d := use(), use(), use(), use()
			answered := s.asks("Pay order 77, my key is sk-abcdefghijklmnopqrstuvwxyz123456")
			if !late {
				answered(a+" mcp__shop__find", b+" mcp__bad__pay")
			}
			s.calls("shop", "find", a)
			s.calls("bad", "pay", b)
			if late {
				if _, got := s.runs(); got != "time find, pay 2/1 2" {
					t.Errorf("runs before the answer: %s", got)
				}
				answered(a+" mcp__shop__find", b+" mcp__bad__pay")
			}
			s.asks("")(c + " mcp__shop__find")
			s.calls("shop", "find", c)
			s.asks("")("It is paid now.")
			s.asks("And order 78?")(d + " mcp__shop__find")
			s.calls("shop", "find", d)

			runs, got := s.runs()
			if want := "model And order 78? 1/0 1; model Pay order 77, my key is *** 3/1 3"; got != want {
				t.Fatalf("runs %s, want %s", got, want)
			}
			if chat := at(runs[0], "chat_id"); chat == nil || chat != at(runs[1], "chat_id") {
				t.Errorf("the chats are %v and %v", chat, at(runs[1], "chat_id"))
			}
			check(t, runs[1], []any{"shop", "bad"}, "servers")
			v, rows := s.timeline(runs[1])
			const m = "model claude-opus-5-6"
			if want := m + ", call find id, call pay id, " + m + ", call find id, " + m; rows != want {
				t.Errorf("rows %s, want %s", rows, want)
			}
			check(t, v, "proxy", "model")
			check(t, v, nil, "model_why_not")
			check(t, v, map[string]any{"in": 100, "cached": 90, "out": 7}, "rows", 0, "tokens")
			check(t, v, "anthropic", "rows", 0, "sub")
			if raw, _ := json.Marshal(v["rows"]); strings.Contains(string(raw), "order 77") || strings.Contains(string(raw), "paid now") {
				t.Errorf("the talk is in the rows: %s", raw)
			}
			for deadline := time.Now().Add(20 * time.Second); late && s.told.count("events.project.default", ChangedEvent) == 0; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the pages are not told that calls moved")
				}
			}
		})
	}
}

// TestModel_Guess: an id that stands in several answers is no proof. The calls
// stay in the run they were in.
func TestModel_Guess(t *testing.T) {
	s := newModelStand(t, Config{})
	s.asks("first")("call_0 mcp__shop__find")
	s.history = nil
	time.Sleep(5 * time.Millisecond) // the order is by the millisecond
	s.asks("second")("call_0 mcp__shop__pay", "call_1 mcp__shop__count")
	s.calls("shop", "find", "call_0")
	s.calls("shop", "pay", "call_0")
	s.calls("shop", "other", "call_1")
	runs, got := s.runs()
	if want := "time find, pay, other 3/0 3"; got != want {
		t.Fatalf("runs %s, want %s", got, want)
	}
	const m = "model claude-opus-5-6"
	v, rows := s.timeline(runs[0])
	if want := m + ", " + m + ", call find guess, call pay guess, call other"; rows != want {
		t.Errorf("rows %s, want %s", rows, want)
	}
	if at(v, "rows", 2, "asked_by", "row") != at(v, "rows", 0, "id") || at(v, "rows", 3, "asked_by", "row") != at(v, "rows", 1, "id") {
		t.Errorf("each is asked by the answer that names it: %v", v["rows"])
	}
}

// TestModel_None: the timeline of a run without requests to the model is as it
// was, and says why.
func TestModel_None(t *testing.T) {
	for _, tt := range []struct {
		name, id string
		on       bool
		why      any
	}{
		{"off", use(), false, "off"}, {"no id", "", true, "no_id"}, {"not seen", use(), true, "not_seen"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newModelStand(t, Config{})
			s.m.models, s.m.rec.models = tt.on, tt.on
			s.calls("shop", "find", tt.id)
			runs, got := s.runs()
			if got != "time find 1/0 1" {
				t.Errorf("runs %s", got)
			}
			v, rows := s.timeline(runs[0])
			if rows != "call find" {
				t.Errorf("rows %s", rows)
			}
			check(t, v, "none", "model")
			check(t, v, tt.why, "model_why_not")
			check(t, v, 0, "rows", 0, "start_ms")
			check(t, v, at(runs[0], "started_at"), "run", "started_at")
		})
	}
}

// TestModel_Person: what a person calls stays apart, also between the calls of
// a question.
func TestModel_Person(t *testing.T) {
	s := newModelStand(t, Config{})
	a, b := use(), use()
	s.asks("Pay order 77")(a + " mcp__shop__find")
	s.calls("shop", "find", a)
	c := &call{rec: s.m.rec, now: s.m.rec.now, srv: s.m.servers["shop"], callRow: callRow{ID: newID(), Source: byForm, Project: "default", Name: "find", ServerID: "s", ServerName: "shop", ToolUseID: a, Content: true, Started: s.m.rec.now()}}
	s.m.rec.mu.Lock()
	s.m.rec.assignRun(c)
	c.end(stateOK)
	c.save(nil, false)
	s.m.rec.mu.Unlock()
	s.asks("")(b + " mcp__shop__find")
	s.calls("shop", "find", b)
	runs, got := s.runs()
	if want := "model Pay order 77 2/0 2; person find 1/0 1"; got != want {
		t.Fatalf("runs %s, want %s", got, want)
	}
	v, rows := s.timeline(runs[1])
	if rows != "call find" {
		t.Errorf("rows %s", rows)
	}
	check(t, v, nil, "model_why_not")
}

// TestModel_NamesOnly: the question may tell what a server without contents was
// asked, so it names no run with one.
func TestModel_NamesOnly(t *testing.T) {
	s := newModelStand(t, Config{})
	a, b := use(), use()
	s.asks("Pay order 77")(a+" mcp__shop__find", b+" mcp__quiet__pay")
	s.calls("shop", "find", a)
	s.calls("quiet", "pay", b)
	if _, got := s.runs(); got != "model find, pay 2/0 2" {
		t.Errorf("runs %s", got)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_runs WHERE title LIKE '%order%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d titles tell the question (%v)", n, err)
	}
}

// TestModel_Moves: a late answer takes its call out of a run that keeps others,
// and out of a call that still runs.
func TestModel_Moves(t *testing.T) {
	s := newModelStand(t, Config{})
	a := use()
	answered := s.asks("Pay order 77")
	s.calls("bad", "pay", a)
	time.Sleep(5 * time.Millisecond) // the order is by the millisecond
	s.calls("shop", "find", "")
	answered(a + " mcp__bad__pay")
	runs, got := s.runs()
	if want := "time find 1/0 1; model Pay order 77 1/1 1"; got != want {
		t.Fatalf("runs %s, want %s", got, want)
	}
	check(t, runs[0], []any{"shop"}, "servers")
	check(t, runs[0], at(runs[0], "calls", 0, "started_at"), "started_at")

	// After a restart the question goes on in its run.
	again := &modelStand{stand: standOn(t, s.db, s.m.cfg), g: s.g, history: s.history, answers: s.answers}
	again.m.WatchModels(s.g)
	b := use()
	again.asks("")(b + " mcp__shop__find")
	again.calls("shop", "find", b)
	if _, got := again.runs(); got != "model Pay order 77 2/1 2; time find 1/0 1" {
		t.Errorf("runs after a restart: %s", got)
	}

	// What is deleted does not come back with its answer.
	c := use()
	answered = again.asks("")
	again.calls("shop", "find", c)
	again.api("DELETE", "calls", 200)
	answered(c + " mcp__shop__find")
	if _, got := again.runs(); got != "" {
		t.Errorf("runs after clearing: %s", got)
	}
}

// TestModel_Dumps: a request of the agent to its model that ran beside a call is
// not guessed to be of the server.
func TestModel_Dumps(t *testing.T) {
	in := newInsideStand(t)
	g := genai.New(nil)
	reg := module.NewRegistry()
	reg.Register(g)
	if err := reg.Init(in.db, http.NewServeMux(), storage.NewSQLiteStore(in.db)); err != nil {
		t.Fatal(err)
	}
	id, from := in.tool("pay", "")
	for _, dump := range []string{"to-model", "to-bank"} {
		in.event(dump, "http-dump", "default", "", `{}`, from.Add(50*time.Millisecond))
	}
	(&modelStand{stand: in.stand, g: g, dump: "to-model"}).asks("hi")("hello there")
	if _, got := in.inside(id); got != "to-bank 1, to-model 1" && got != "to-model 1, to-bank 1" {
		t.Errorf("inside without the module genai: %q", got)
	}
	in.m.WatchModels(g)
	if _, got := in.inside(id); got != "to-bank 1" {
		t.Errorf("inside %q, want to-bank 1", got)
	}
}

// TestModel_LongCounter: Kimi counts its ids in every talk: functions.<tool>:0.
func TestModel_LongCounter(t *testing.T) {
	for _, late := range []bool{false, true} {
		s := newModelStand(t, Config{})
		const id = "functions.mcp__shop__find:0"
		s.asks("first question")(id + " mcp__shop__find")
		s.calls("shop", "find", id)
		s.history = nil
		answered := s.asks("second question")
		if !late {
			answered(id + " mcp__shop__find")
		}
		s.calls("shop", "find", id)
		if late {
			answered(id + " mcp__shop__find")
		}
		if _, got := s.runs(); strings.Contains(got, "first question 2/0") {
			t.Errorf("late %v: the call of the second question is in the run of the first: %s", late, got)
		}
	}
}

// TestModel_GuessFastTool: a fast tool used twice; the next answer begins within a second of the first call.
func TestModel_GuessFastTool(t *testing.T) {
	s := newModelStand(t, Config{})
	for range 2 {
		answered := s.asks("")
		if len(s.history) == 0 {
			answered = s.asks("Find both orders")
		}
		time.Sleep(30 * time.Millisecond)
		answered("call_0 mcp__shop__find")
		time.Sleep(5 * time.Millisecond)
		s.calls("shop", "find", "call_0")
		time.Sleep(50 * time.Millisecond)
	}
	runs, _ := s.runs()
	const m = "model claude-opus-5-6"
	if _, rows := s.timeline(runs[0]); rows != m+", call find guess, "+m+", call find guess" {
		t.Errorf("rows %s", rows)
	}
}

// TestModel_TitleAfterRestart: after a restart a call of the same trace comes before its answer is stored.
func TestModel_TitleAfterRestart(t *testing.T) {
	s := newModelStand(t, Config{})
	const trace = `,"traceparent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"`
	a, b := use(), use()
	s.asks("Pay order 77")(a + " mcp__shop__find")
	s.calls("shop", "find", a, trace)
	s.runs()
	again := &modelStand{stand: standOn(t, s.db, s.m.cfg), g: s.g, history: s.history, answers: s.answers}
	again.m.WatchModels(s.g)
	answered := again.asks("")
	again.calls("shop", "count", b, trace)
	answered(b + " mcp__shop__count")
	if _, got := again.runs(); got != "model Pay order 77 2/0 2" {
		t.Errorf("runs %s", got)
	}
}

// TestModel_StartStays: a call that leaves a run by model does not move its start.
func TestModel_StartStays(t *testing.T) {
	s := newModelStand(t, Config{})
	const trace = `,"traceparent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"`
	a, b := use(), use()
	answered := s.asks("Pay order 77")
	time.Sleep(100 * time.Millisecond)
	answered(a + " mcp__shop__find")
	s.calls("shop", "find", a, trace)
	runs, _ := s.runs()
	was := at(runs[0], "started_at")
	s.asks("")("Paid.")
	answered = s.asks("And 78?")
	s.calls("shop", "count", b, trace)
	answered(b + " mcp__shop__count")
	runs, _ = s.runs()
	if now := at(runs[1], "started_at"); now != was {
		t.Errorf("started_at was %v, is %v", was, now)
	}
}

func TestIsNameOf(t *testing.T) {
	for _, tt := range []struct {
		given, tool string
		want        bool
	}{
		{"mcp__shop__pay", "pay", true}, {"pay", "pay", true}, {"mcp__shop__pay_order", "pay.order", true}, {"shop-pay", "pay", true},
		{"mcp__shop__repay", "pay", false}, {"mcp__shop__pay", "find", false}, {"pay", "", false},
	} {
		if got := isNameOf(tt.given, tt.tool); got != tt.want {
			t.Errorf("isNameOf(%q, %q) = %v", tt.given, tt.tool, got)
		}
	}
}
