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

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/sentry"
)

const (
	agentTrace  = "0af7651916cd43dd8448eb211c80319c"
	agentSpan   = "b7ad6b7169203331"
	agentParent = "00-" + agentTrace + "-" + agentSpan + "-00"
)

func callWith(name, parent string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"_meta":{"traceparent":%q}}}`, name, parent)
}

// TestTrace_Headers: the server gets the trace of the agent, else one of ours,
// in headers only.
func TestTrace_Headers(t *testing.T) {
	const ours = "ours"
	plain := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay"}}`
	for _, tt := range []struct {
		name, body             string
		off                    bool
		headers                []string
		parent, sentry, by, id string
	}{
		{name: "none", body: plain, parent: ours, sentry: ours, by: "buggregator"},
		{name: "none, switched off", body: plain, off: true},
		{name: "broken", body: callWith("pay", "nonsense"), parent: ours, sentry: ours, by: "buggregator"},
		{name: "in _meta", body: callWith("pay", agentParent), parent: agentParent, sentry: agentTrace + "-" + agentSpan, by: "agent", id: agentTrace},
		{name: "in _meta, switched off", body: callWith("pay", agentParent), off: true, parent: agentParent, sentry: agentTrace + "-" + agentSpan, by: "agent", id: agentTrace},
		{name: "a header", body: plain, headers: []string{"Traceparent", agentParent}, parent: agentParent, sentry: agentTrace + "-" + agentSpan, by: "agent", id: agentTrace},
		{name: "a header of Sentry", body: plain, headers: []string{"Sentry-Trace", agentTrace + "-" + agentSpan + "-0"},
			parent: agentParent, sentry: agentTrace + "-" + agentSpan + "-0", by: "agent", id: agentTrace},
		{name: "a service message", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got http.Header
			var body string
			url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got, body = r.Header, string(b)
				answerJSONBody(w, 200, okAnswer)
			})
			s := newStand(t, Config{NoTrace: tt.off, Servers: []ServerConfig{{Name: "shop", URL: url}}})
			s.post(tt.body, tt.headers...)
			if body != tt.body {
				t.Errorf("the server got %s", body)
			}
			if strings.Contains(tt.body, "tools/list") {
				check(t, s.list("calls?service=1")[0], "tools/list", "method")
			} else {
				one := s.call()
				if tt.parent == ours {
					id, _ := at(one, "trace", "id").(string)
					tt.id = id
					parent := got.Get("Traceparent")
					if gotID, span := readTraceparent(parent); gotID != id || !strings.HasSuffix(parent, "-01") {
						t.Errorf("traceparent %q, the call has %q", parent, id)
					} else {
						tt.parent, tt.sentry = parent, id+"-"+span
					}
				}
				want := any(tt.id)
				if tt.id == "" {
					want = nil
				}
				check(t, one, want, "trace", "id")
				by := any(tt.by)
				if tt.by == "" {
					by = nil
				}
				check(t, one, by, "trace", "by")
			}
			if got.Get("Traceparent") != tt.parent || got.Get("Sentry-Trace") != tt.sentry {
				t.Errorf("traceparent %q, sentry-trace %q; want %q, %q", got.Get("Traceparent"), got.Get("Sentry-Trace"), tt.parent, tt.sentry)
			}
		})
	}
}

// TestTrace_Resumed: the rounds of one call have one trace, and a made trace
// makes no run of its own.
func TestTrace_Resumed(t *testing.T) {
	var got []string
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Traceparent"))
		if len(got) == 1 {
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{}},"requestState":"s"}}`)
			return
		}
		answerJSONBody(w, 200, okAnswer)
	})
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay"}}`)
	check(t, s.call(), "waiting", "call", "state")
	s.post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pay","requestState":"s","inputResponses":{"a":{}}}}`)
	check(t, s.call(), 2, "call", "rounds")
	s.post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"find"}}`)
	if len(got) != 3 || got[0] == "" || got[0] != got[1] || got[1] == got[2] {
		t.Errorf("traceparents %q", got)
	}
	runs := s.list("runs")
	if len(runs) != 1 {
		t.Fatalf("%d runs, want one", len(runs))
	}
	check(t, runs[0], "time", "by")
	check(t, runs[0], nil, "trace_id")
}

// insideStand has the tables of Sentry and a clock of its own. Each call takes
// 100 ms.
type insideStand struct {
	*stand
	mu     sync.Mutex
	now    time.Time
	heard  http.Header
	answer string
}

func newInsideStand(t *testing.T) *insideStand {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	reg := module.NewRegistry()
	reg.Register(sentry.New())
	if err := reg.Init(db, http.NewServeMux(), storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	s := &insideStand{now: time.UnixMilli(1_766_000_000_000), answer: okAnswer}
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		s.heard = r.Header
		s.began()
		s.pass(100 * time.Millisecond)
		answerJSONBody(w, 200, s.answer)
	})
	s.stand = standOn(t, db, Config{Servers: []ServerConfig{{Name: "shop", URL: url}}})
	s.m.rec.now = func() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.now }
	return s
}

// began waits until the request is recorded. That goes on beside the sending,
// and must read the clock before the answer moves it.
func (s *insideStand) began() {
	r := s.m.rec
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Microsecond) {
		r.mu.Lock()
		open := len(r.open)
		r.mu.Unlock()
		if open > 0 {
			return
		}
	}
	s.t.Error("the call is not recorded")
}

func (s *insideStand) pass(d time.Duration) { s.mu.Lock(); s.now = s.now.Add(d); s.mu.Unlock() }

// tool calls a tool. It returns the id of the call and when it began.
func (s *insideStand) tool(name, parent string) (string, time.Time) {
	s.t.Helper()
	from := s.now
	s.post(callWith(name, parent))
	id := at(s.call(), "call", "id").(string)
	s.pass(5 * time.Second)
	return id, from
}

func (s *insideStand) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		s.t.Fatal(err)
	}
}

func iso(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

// transaction is a request a server reported, with its own span id.
func (s *insideStand) transaction(id, trace, span, parent string, from time.Time) {
	s.t.Helper()
	s.exec(`INSERT INTO sentry_transactions (id, event_id, trace_id, parent_span_id, transaction_name, start_ts, end_ts, duration_ms, payload, project_id) VALUES (?, ?, ?, ?, ?, ?, ?, 20, ?, 'default')`,
		id, id, trace, parent, id, iso(from), iso(from.Add(20*time.Millisecond)), fmt.Sprintf(`{"contexts":{"trace":{"span_id":%q}}}`, span))
}

// span is a failed part of a request.
func (s *insideStand) span(id, trace, span, parent string, from time.Time) {
	s.t.Helper()
	s.exec(`INSERT INTO sentry_spans (id, span_id, trace_id, parent_span_id, description, start_ts, end_ts, duration_ms, is_error) VALUES (?, ?, ?, ?, ?, ?, ?, 2, 1)`,
		id, span, trace, parent, id, iso(from), iso(from.Add(2*time.Millisecond)))
}

func (s *insideStand) log(id, trace, span string, at time.Time) {
	s.t.Helper()
	s.exec(`INSERT INTO sentry_logs (id, trace_id, span_id, log_ts, level, body, project_id) VALUES (?, ?, ?, ?, 'info', ?, 'default')`, id, trace, span, iso(at), id)
}

func (s *insideStand) event(id, typ, project, trace, payload string, when time.Time) {
	s.t.Helper()
	ev := event.Event{UUID: id, Type: typ, Project: project, Payload: json.RawMessage(payload), Timestamp: float64(when.UnixMilli()) / 1000}
	if err := storage.NewSQLiteStore(s.db).Store(context.Background(), ev); err != nil {
		s.t.Fatal(err)
	}
	if trace != "" {
		s.exec(`INSERT INTO event_facets (uuid, key, value) VALUES (?, ?, ?)`, id, event.FacetTrace, trace)
	}
}

// inside is the answer, and its items as «id depth».
func (s *insideStand) inside(call string) (map[string]any, string) {
	s.t.Helper()
	v := s.api("GET", "calls/"+call+"/inside", 200)
	var got []string
	for _, it := range at(v, "items").([]any) {
		got = append(got, fmt.Sprint(at(it, "id"), " ", at(it, "depth")))
	}
	return v, strings.Join(got, ", ")
}

// TestInside_MadeTrace: all of a trace of ours is of its call, whenever it
// came, and hangs as its spans do.
func TestInside_MadeTrace(t *testing.T) {
	s := newInsideStand(t)
	id, from := s.tool("pay", "")
	trace, callSpan := readTraceparent(s.heard.Get("Traceparent"))
	s.transaction("request", trace, "aaaaaaaaaaaaaaaa", callSpan, from.Add(5*time.Millisecond))
	s.span("query", trace, "bbbbbbbbbbbbbbbb", "aaaaaaaaaaaaaaaa", from.Add(8*time.Millisecond))
	s.log("note", trace, "bbbbbbbbbbbbbbbb", from.Add(9*time.Millisecond))
	s.event("bank", "http-dump", "default", trace, `{"host":"bank","request":{"method":"POST","uri":"charge"},"response":{"status_code":404}}`, from.Add(30*time.Millisecond))
	s.event("late", "var-dump", "default", trace, `{}`, from.Add(3*time.Second))
	s.event("card", "mcp", "default", trace, `{}`, from.Add(40*time.Millisecond))
	s.event("beside", "var-dump", "default", "", `{}`, from.Add(10*time.Millisecond))

	v, got := s.inside(id)
	if want := "request 1, query 2, note 3, bank 1, late 1"; got != want {
		t.Errorf("inside %q, want %q", got, want)
	}
	check(t, v, "trace", "tie")
	check(t, v, trace, "trace_id")
	check(t, v, 0, "other_calls_at_once")
	check(t, v, false, "truncated")
	check(t, v, 5, "items", 0, "offset_ms")
	check(t, v, 20, "items", 0, "duration_ms")
	check(t, v, nil, "items", 0, "type")
	check(t, v, map[string]any{"kind": at(v, "items", 3, "kind"), "type": "http-dump", "id": "bank", "title": "POST bank/charge", "is_error": true, "word": "404",
		"offset_ms": 30, "duration_ms": nil, "depth": 1, "tie": "trace"}, "items", 3)
	s.api("GET", "calls/nope/inside", 404)
}

// TestInside_AgentTrace: one trace for a whole question. Each call shows what
// hangs under its span; what has no way up, what came during it.
func TestInside_AgentTrace(t *testing.T) {
	s := newInsideStand(t)
	const otherSpan = "c7ad6b7169203332"
	first, from := s.tool("find", agentParent)
	second, later := s.tool("pay", "00-"+agentTrace+"-"+otherSpan+"-01")
	s.transaction("first", agentTrace, "aaaaaaaaaaaaaaaa", agentSpan, from.Add(5*time.Millisecond))
	// The first call's span, though it came during the second call.
	s.log("first-late", agentTrace, "aaaaaaaaaaaaaaaa", later.Add(10*time.Millisecond))
	s.transaction("second", agentTrace, "dddddddddddddddd", otherSpan, later.Add(5*time.Millisecond))
	s.event("no-span", "var-dump", "default", agentTrace, `{}`, later.Add(20*time.Millisecond))
	s.log("lost-parent", agentTrace, "eeeeeeeeeeeeeeee", from.Add(20*time.Millisecond))
	s.event("between", "var-dump", "default", agentTrace, `{}`, from.Add(3*time.Second))

	for id, want := range map[string]string{first: "first 1, lost-parent 1, first-late 2", second: "second 1, no-span 1"} {
		v, got := s.inside(id)
		if got != want {
			t.Errorf("inside %q, want %q", got, want)
		}
		check(t, v, "trace", "tie")
	}
}

// TestInside_ByTime: nothing came with the trace. It is a guess and says so.
func TestInside_ByTime(t *testing.T) {
	s := newInsideStand(t)
	other, _ := s.tool("find", agentParent)
	id, from := s.tool("pay", "")
	for _, ev := range []struct {
		id, typ, project, trace string
		after                   time.Duration
	}{
		{"before", "var-dump", "default", "", -time.Second},
		{"during", "var-dump", "default", "", 50 * time.Millisecond},
		{"foreign", "var-dump", "default", "ffff0000000000000000000000000001", 60 * time.Millisecond}, // of no call
		{"of-another", "var-dump", "default", agentTrace, 70 * time.Millisecond},
		{"elsewhere", "var-dump", "sales", "", 50 * time.Millisecond},
		{"model", "genai", "default", "", 50 * time.Millisecond},
		{"card", "mcp", "default", "", 50 * time.Millisecond},
		{"just-after", "var-dump", "default", "", 550 * time.Millisecond},
		{"after", "var-dump", "default", "", 700 * time.Millisecond},
	} {
		s.event(ev.id, ev.typ, ev.project, ev.trace, `{}`, from.Add(ev.after))
	}
	v, got := s.inside(id)
	if want := "during 1, foreign 1, just-after 1"; got != want {
		t.Errorf("inside %q, want %q", got, want)
	}
	check(t, v, "time", "tie")
	check(t, v, "time", "items", 0, "tie")
	check(t, v, 0, "other_calls_at_once")

	// Another call at the same time makes the guess weak.
	s.exec(`UPDATE mcp_calls SET started_at = ? WHERE id = ?`, from.UnixMilli()+50, other)
	v, _ = s.inside(id)
	check(t, v, 1, "other_calls_at_once")

	s.exec(`DELETE FROM events`)
	v, got = s.inside(id)
	if got != "" {
		t.Errorf("inside %q, want nothing", got)
	}
	check(t, v, nil, "tie")
	check(t, v, []any{}, "items")
}

// TestInside_NotWhileAsked: the time a person thought is not of the call.
func TestInside_NotWhileAsked(t *testing.T) {
	for _, names := range []bool{false, true} {
		t.Run(fmt.Sprint("names only ", names), func(t *testing.T) { notWhileAsked(t, names) })
	}
}

func notWhileAsked(t *testing.T, names bool) {
	s := newInsideStand(t)
	srv, _, _ := s.m.find("shop")
	srv.keep = !names
	from := s.now
	s.answer = `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{}},"requestState":"s"}}`
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay"}}`)
	s.pass(9900 * time.Millisecond)
	s.answer = okAnswer
	s.post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pay","requestState":"s","inputResponses":{"a":{}}}}`)
	one := s.call()
	check(t, one, 2, "call", "rounds")
	id := at(one, "call", "id").(string)
	s.event("asked", "var-dump", "default", "", `{}`, from.Add(50*time.Millisecond))
	s.event("thinking", "var-dump", "default", "", `{}`, from.Add(5*time.Second))
	s.event("answered", "var-dump", "default", "", `{}`, from.Add(10050*time.Millisecond))
	if _, got := s.inside(id); got != "asked 1, answered 1" {
		t.Errorf("inside %q", got)
	}
}

// TestTimeline: the calls of a run and what was inside, each item once.
func TestTimeline(t *testing.T) {
	s := newInsideStand(t)
	id, from := s.tool("pay", "")
	trace, callSpan := readTraceparent(s.heard.Get("Traceparent"))
	s.tool("find", "")
	s.transaction("request", trace, "aaaaaaaaaaaaaaaa", callSpan, from.Add(5*time.Millisecond))
	s.exec(`INSERT INTO sentry_error_events (id, event_id, project_id, trace_id, span_id, level, fingerprint, event_ts, payload) VALUES ('x', 'boom', 'default', ?, 'aaaaaaaaaaaaaaaa', 'error', 'f', ?, '{}')`, trace, iso(from.Add(8*time.Millisecond)))
	s.event("boom", "sentry", "default", trace, `{"level":"error"}`, from.Add(8*time.Millisecond))

	run := at(s.list("runs")[0], "id").(string)
	v := s.api("GET", "runs/"+run+"/timeline", 200)
	check(t, v, run, "run", "id")
	check(t, v, "none", "model")
	check(t, v, false, "truncated")
	check(t, v, 5200, "total_ms")
	rows := at(v, "rows").([]any)
	if len(rows) != 4 {
		t.Fatalf("%d rows: %v", len(rows), rows)
	}
	check(t, rows, map[string]any{"id": "call:" + id, "parent": nil, "kind": "call", "title": "pay", "sub": "shop", "start_ms": 0, "duration_ms": 100,
		"is_error": false, "word": nil, "tie": nil, "call_id": id, "event": nil,
		"genai_call_id": nil, "model": nil, "tokens": nil, "asked_by": nil, "changed": nil}, 0)
	check(t, rows, "in:request", 1, "id")
	check(t, rows, "call:"+id, 1, "parent")
	check(t, rows, "inside", 1, "kind")
	check(t, rows, "error", 2, "kind")
	check(t, rows, "in:request", 2, "parent")
	check(t, rows, 8, 2, "start_ms")
	check(t, rows, 0, 2, "duration_ms")
	check(t, rows, map[string]any{"type": "sentry", "id": "boom"}, 2, "event")
	check(t, rows, "find", 3, "title")
	check(t, rows, 5100, 3, "start_ms")
	s.api("GET", "runs/nope/timeline", 404)
}

// TestInside_WithoutSentry: with that module off the feed is still read.
func TestInside_WithoutSentry(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	s.post(callOrders)
	v := s.api("GET", "calls/"+at(s.call(), "call", "id").(string)+"/inside", 200)
	check(t, v, nil, "tie")
}

// TestInside_BigAgentTrace: one agent trace covers many calls. Each call still
// shows its own items, however many the others have.
func TestInside_BigAgentTrace(t *testing.T) {
	s := newInsideStand(t)
	var ids []string
	for i := range 6 {
		span := fmt.Sprintf("c7ad6b71692033%02x", i+1)
		id, from := s.tool(fmt.Sprintf("tool%d", i), "00-"+agentTrace+"-"+span+"-01")
		ids = append(ids, id)
		for j := range 80 {
			s.log(fmt.Sprintf("log-%d-%d", i, j), agentTrace, span, from.Add(time.Duration(j)*time.Millisecond))
		}
	}
	for i, id := range ids {
		v := s.api("GET", "calls/"+id+"/inside", 200)
		if n := len(at(v, "items").([]any)); n != 80 {
			t.Errorf("call %d: %d items of 80, tie %v, truncated %v", i, n, at(v, "tie"), at(v, "truncated"))
		}
	}
}

// TestInside_TooManySpans: over what is read of a trace, its requests still tell
// the way up, and the answer says that something is missing, also when nothing
// is left for a call.
func TestInside_TooManySpans(t *testing.T) {
	s := newInsideStand(t)
	id, from := s.tool("find", agentParent)
	other, _ := s.tool("pay", "00-"+agentTrace+"-c7ad6b7169203332-01")
	s.exec(`INSERT INTO sentry_spans (id, span_id, trace_id, parent_span_id, start_ts) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 20001)
		SELECT 's' || i, 's' || i, ?, 'aaaaaaaaaaaaaaaa', ? FROM n`, agentTrace, iso(from))
	s.transaction("request", agentTrace, "aaaaaaaaaaaaaaaa", agentSpan, from.Add(5*time.Millisecond))
	s.log("late", agentTrace, "aaaaaaaaaaaaaaaa", from.Add(3*time.Second))
	v, got := s.inside(id)
	if got != "request 1, late 2" {
		t.Errorf("inside %q", got)
	}
	check(t, v, true, "truncated")
	v, got = s.inside(other)
	if got != "" {
		t.Errorf("inside the other %q", got)
	}
	check(t, v, true, "truncated")
}
