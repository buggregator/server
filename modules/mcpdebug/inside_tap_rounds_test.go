package mcpdebug

import (
	"fmt"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// TestInside_TapRounds: with mcp-tap -trace every round of a call has a trace id
// of its own. What came in the second round is of the call, too.
func TestInside_TapRounds(t *testing.T) {
	s := newInsideStand(t)
	f := s.tap("stock")
	const t1, t2, span = "11111111111111111111111111111111", "22222222222222222222222222222222", "b7ad6b7169203331"
	ask := func(ms int, trace, rest string) mcpwire.Frame {
		in := f.msg(ms, mcpwire.In, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"pay"%s,"_meta":{"traceparent":"00-%s-%s-01"}}}`, ms, rest, trace, span))
		in.Traced = true
		return in
	}
	f.send(ask(1000, t1, ""),
		f.msg(1100, mcpwire.Out, `{"jsonrpc":"2.0","id":1000,"result":{"resultType":"input_required","inputRequests":{"a":{}},"requestState":"s"}}`),
		ask(9000, t2, `,"requestState":"s","inputResponses":{"a":{}}`),
		f.msg(9100, mcpwire.Out, `{"jsonrpc":"2.0","id":9000,"result":{"content":[]}}`))
	id := at(s.call(), "call", "id").(string)
	from := f.began.Add(time.Second)
	s.log("one", t1, span, from.Add(10*time.Millisecond))
	s.log("two", t2, span, from.Add(8010*time.Millisecond))
	if v, got := s.inside(id); got != "one 1, two 1" {
		t.Errorf("inside %q, tie %v, truncated %v", got, at(v, "tie"), at(v, "truncated"))
	}
}

// TestInside_RoundsOfAnAgent: the agent gave each round a span of its own in one
// trace. What hangs under the second is of the call, once, and of no other.
func TestInside_RoundsOfAnAgent(t *testing.T) {
	s := newInsideStand(t)
	const span2, otherSpan = "c7ad6b7169203332", "d7ad6b7169203333"
	from := s.now
	ask := func(span, rest string) {
		s.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay"%s,"_meta":{"traceparent":"00-%s-%s-01"}}}`, rest, agentTrace, span))
	}
	s.answer = `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{}},"requestState":"s"}}`
	ask(agentSpan, "")
	s.pass(5 * time.Second)
	s.answer = okAnswer
	ask(span2, `,"requestState":"s","inputResponses":{"a":{}}`)
	id := at(s.call(), "call", "id").(string)
	s.pass(5 * time.Second)
	other, later := s.tool("find", "00-"+agentTrace+"-"+otherSpan+"-01")
	s.transaction("two", agentTrace, "aaaaaaaaaaaaaaaa", span2, later.Add(5*time.Millisecond)) // after the call
	s.log("note", agentTrace, "aaaaaaaaaaaaaaaa", later.Add(6*time.Millisecond))
	s.log("one", agentTrace, agentSpan, from.Add(10*time.Millisecond))
	s.event("no-span", "var-dump", "default", agentTrace, `{}`, from.Add(20*time.Millisecond))
	if _, got := s.inside(id); got != "one 1, no-span 1, two 1, note 2" {
		t.Errorf("inside %q", got)
	}
	if _, got := s.inside(other); got != "" {
		t.Errorf("inside the other %q", got)
	}
}

// TestInside_ManyRounds: no other call guesses what is of a later round, the
// answer says when rounds are left out, and nothing stays of a deleted call.
func TestInside_ManyRounds(t *testing.T) {
	s := newInsideStand(t)
	f := s.tap("stock")
	const rounds, span = maxTraces + 3, "b7ad6b7169203331"
	trace := func(i int) string { return fmt.Sprintf("%032x", i+1) }
	for i := range rounds {
		rest, answer := `,"requestState":"s","inputResponses":{"a":{}}`, `{"resultType":"input_required","inputRequests":{"a":{}},"requestState":"s"}`
		if i == 0 {
			rest = ""
		}
		in := f.msg(i*100, mcpwire.In, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"pay"%s,"_meta":{"traceparent":"00-%s-%s-01"}}}`, i+1, rest, trace(i), span))
		in.Traced = true
		f.send(in, f.msg(i*100+50, mcpwire.Out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, i+1, answer)))
	}
	id := at(s.call(), "call", "id").(string)
	check(t, s.call(), rounds, "call", "rounds")
	// Another call ran all the time, and has no trace.
	f.send(f.msg(0, mcpwire.In, `{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"find"}}`),
		f.msg(rounds*100, mcpwire.Out, `{"jsonrpc":"2.0","id":"x","result":{"content":[]}}`))
	s.log("last", trace(maxTraces), span, f.began.Add(maxTraces*100*time.Millisecond+10*time.Millisecond))
	s.log("over", trace(maxTraces+1), span, f.began.Add((maxTraces+1)*100*time.Millisecond+10*time.Millisecond))
	v, got := s.inside(id)
	if got != "last 1" {
		t.Errorf("inside %q", got)
	}
	check(t, v, true, "truncated")
	for _, c := range s.list("calls") {
		if other := at(c, "id").(string); other != id {
			if _, got := s.inside(other); got != "" {
				t.Errorf("inside the other %q", got)
			}
		}
	}
	if n := s.count(`SELECT COUNT(*) FROM mcp_traces`); n != rounds-1 {
		t.Errorf("%d traces", n)
	}
	s.api("DELETE", "calls", 200)
	if n := s.count(`SELECT COUNT(*) FROM mcp_traces`); n != 0 {
		t.Errorf("%d traces of deleted calls", n)
	}
}

// TestInside_AgentSpans: the agent reports its own span around each round, in one trace. None of them
// is something the server did. rootKnown: the span above them was reported.
func TestInside_AgentSpans(t *testing.T) {
	for _, rootKnown := range []bool{true, false} {
		for _, lead := range []time.Duration{0, 2 * time.Millisecond} {
			t.Run(fmt.Sprint(rootKnown, lead), func(t *testing.T) {
				s := newInsideStand(t)
				const span2, root = "c7ad6b7169203332", "99ad6b7169203399"
				ask := func(span, rest string) {
					s.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay"%s,"_meta":{"traceparent":"00-%s-%s-01"}}}`, rest, agentTrace, span))
				}
				one := s.now
				s.answer = `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"a":{}},"requestState":"s"}}`
				ask(agentSpan, "")
				s.pass(5 * time.Second)
				two := s.now
				s.answer = okAnswer
				ask(span2, `,"requestState":"s","inputResponses":{"a":{}}`)
				id := at(s.call(), "call", "id").(string)
				if rootKnown {
					s.transaction("root", agentTrace, root, "", one.Add(-time.Second))
				}
				s.span("agent-1", agentTrace, agentSpan, root, one.Add(-lead))
				s.span("agent-2", agentTrace, span2, root, two.Add(-lead))
				s.transaction("server-1", agentTrace, "aaaaaaaaaaaaaaaa", agentSpan, one.Add(5*time.Millisecond))
				s.transaction("server-2", agentTrace, "bbbbbbbbbbbbbbbb", span2, two.Add(5*time.Millisecond))
				_, got := s.inside(id)
				if got != "server-1 1, server-2 1" {
					t.Errorf("the agent's own spans are inside: %q", got)
				}
			})
		}
	}
}
