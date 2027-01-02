package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// said builds messages from lines: "u hello", "a hi", "s system", a tool call
// "c id name" and its result "r id text".
func said(lines ...string) []Message {
	var out []Message
	for _, l := range lines {
		kind, text, _ := strings.Cut(l, " ")
		id, rest, _ := strings.Cut(text, " ")
		switch kind {
		case "s", "u", "a":
			role := map[string]string{"s": "system", "u": "user", "a": "assistant"}[kind]
			out = append(out, Message{Role: role, Parts: []Part{{Type: PartText, Content: text}}})
		case "c":
			out = append(out, Message{Role: "assistant", Parts: []Part{{Type: PartToolCall, ID: id, Name: rest, Arguments: object{"q": "x"}}}})
		case "r":
			out = append(out, Message{Role: "tool", Parts: []Part{{Type: PartToolResponse, ID: id, Response: rest}}})
		default:
			panic(l)
		}
	}
	return out
}

func lines(msgs []Message) string {
	var out []string
	for _, m := range msgs {
		for _, p := range m.Parts {
			switch p.Type {
			case PartText:
				out = append(out, m.Role[:1]+" "+p.Content)
			case PartToolCall:
				out = append(out, "c "+p.ID+" "+p.Name)
			case PartToolResponse:
				out = append(out, "r "+p.ID+" "+str(p.Response))
			}
		}
	}
	return strings.Join(out, ", ")
}

// turnCall is a call named by its span, started at the given second.
func turnCall(name string, sec int, answer string, sent ...string) *Call {
	c := &Call{Source: SourceSpan, SpanID: name, TraceID: "trace-" + name, Provider: "openai", Model: "gpt-4o",
		StartedAt: start.Add(time.Duration(sec) * time.Second), DurationMs: 500}
	c.Detail.Messages = said(sent...)
	if answer != "" {
		c.Detail.Output = said(answer)
	}
	return c
}

func with(c *Call, change func(*Call)) *Call {
	change(c)
	return c
}

func failed(c *Call) *Call { c.Error = "Overloaded"; return c }

func trace(id string, c *Call) *Call { c.TraceID = id; return c }

func conversation(id string, c *Call) *Call { c.ConversationID = id; return c }

// drawChats writes the chats of the database, the oldest first: every call with
// its link, its parent and what it adds.
func drawChats(t *testing.T, db *sql.DB) string {
	t.Helper()
	ctx := context.Background()
	res, err := listChats(ctx, db, url.Values{"limit": {"500"}})
	if err != nil {
		t.Fatal(err)
	}
	list := res["data"].([]*chatSummary)
	slices.SortFunc(list, func(a, b *chatSummary) int { return a.StartedAt.Compare(b.StartedAt) })
	var b strings.Builder
	for _, s := range list {
		ch, err := getChat(ctx, db, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := getMessages(ctx, db, ch, url.Values{})
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString("chat\n")
		for i, m := range msgs["data"].([]chatMessages) {
			c := ch.Turns[i]
			if own, err := getChat(ctx, db, c.ID); err != nil || own.ID != ch.ID {
				t.Errorf("the id of %s does not open its chat: %v", c.SpanID, err)
			}
			parent := ""
			if j, ok := ch.index[c.ParentID]; ok {
				parent = "<" + ch.Turns[j].SpanID
			}
			var parts []string
			for _, l := range [][]Message{m.System, m.NewMessages} {
				if len(l) > 0 {
					parts = append(parts, lines(l))
				}
			}
			fmt.Fprintf(&b, "  %s%s %s: %s => %s\n", c.SpanID, parent, c.Link, strings.Join(parts, ", "), lines(m.Output))
		}
	}
	return b.String()
}

func TestChats_Linking(t *testing.T) {
	long := strings.Repeat("a long story ", 20)
	tests := []struct {
		name  string
		calls []*Call // in the order they arrive
		want  string
	}{
		{"history", []*Call{
			turnCall("1", 0, "a B", "s sys", "u A"),
			turnCall("2", 10, "a D", "s sys", "u A", "a B", "u C"),
			turnCall("3", 20, "a F", "s sys", "u A", "a B", "u C", "a D", "u E"),
		}, `chat
  1 first: s sys, u A => a B
  2<1 next: u C => a D
  3<2 next: u E => a F
`},
		{"tool results", []*Call{
			turnCall("1", 0, "c call-0001 find", "u A"),
			turnCall("2", 10, "c call-0002 track", "u A", "c call-0001 find", "r call-0001 found"),
			turnCall("3", 20, "a done", "u A", "c call-0001 find", "r call-0001 found", "c call-0002 track", "r call-0002 there"),
		}, `chat
  1 first: u A => c call-0001 find
  2<1 next: r call-0001 found => c call-0002 track
  3<2 next: r call-0002 there => a done
`},
		{"white space and reasoning do not count", []*Call{
			with(turnCall("1", 0, "", "u A"), func(c *Call) {
				c.Detail.Output = []Message{{Role: "assistant", Parts: []Part{{Type: PartReasoning, Content: "hm"}, {Type: PartText, Content: " {\"x\": 1}\n"}}}}
			}),
			turnCall("2", 10, "a D", "u A", `a {"x":1}`, "u C"),
		}, `chat
  1 first: u A => a  {"x": 1}

  2<1 next: u C => a D
`},
		{"changed system prompt and model", []*Call{
			turnCall("1", 0, "a B", "s one", "u A"),
			with(turnCall("2", 10, "a D", "s two", "u A", "a B", "u C"), func(c *Call) { c.Model = "claude" }),
			turnCall("3", 20, "a F", "s two", "u A", "a B", "u C", "a D", "u E"),
		}, `chat
  1 first: s one, u A => a B
  2<1 next: s two, u C => a D
  3<2 next: u E => a F
`},
		{"retry after a failure", []*Call{
			failed(turnCall("1", 0, "", "u A")),
			trace("trace-1", turnCall("2", 10, "a B", "u A")),
			failed(turnCall("3", 20, "a par", "u A", "a B", "u C")),
			turnCall("4", 30, "a D", "u A", "a B", "u C"),
			turnCall("5", 40, "a F", "u A", "a B", "u C", "a D", "u E"),
		}, `chat
  1 first: u A => 
  2 retry: u A => a B
  3<2 next: u C => a par
  4<2 retry: u C => a D
  5<4 next: u E => a F
`},
		{"the same question again is no retry", []*Call{
			failed(turnCall("1", 0, "", "u A")),
			failed(turnCall("2", 10, "", "u A")),                    // another trace
			failed(trace("trace-1", turnCall("3", 300, "", "u A"))), // too late
			turnCall("4", 310, "a B", "u other"),
			turnCall("5", 311, "a B", "u other"), // 4 did not fail
		}, `chat
  1 first: u A => 
chat
  2 first: u A => 
chat
  3 first: u A => 
chat
  4 first: u other => a B
chat
  5 first: u other => a B
`},
		{"a new chat soon after a failure that was retried", []*Call{
			failed(trace("", turnCall("a0", 0, "", "u hi"))),
			failed(trace("", turnCall("a1", 1, "", "u hi"))),
			trace("", turnCall("a2", 2, "a hello", "u hi")),
			trace("", turnCall("a3", 10, "a A", "u hi", "a hello", "u from a")),
			trace("", turnCall("b1", 60, "a hello", "u hi")),
			trace("", turnCall("b2", 70, "a B", "u hi", "a hello", "u from b")),
			trace("", turnCall("c1", 80, "a good day", "u hi")),
		}, `chat
  a0 first: u hi => 
  a1 retry: u hi => 
  a2 retry: u hi => a hello
  a3<a2 next: u from a => a A
chat
  b1 first: u hi => a hello
  b2<b1 next: u from b => a B
chat
  c1 first: u hi => a good day
`},
		{"going on after a failure", []*Call{
			failed(turnCall("1", 0, "", "u A")),
			turnCall("2", 10, "a B", "u A", "u again"),
			failed(turnCall("3", 20, "a cut off", "u A", "u again", "a B", "u C")),
			turnCall("4", 30, "a E", "u A", "u again", "a B", "u C", "a cut off", "u D"), // the app kept what it got
			turnCall("5", 40, "a G", "u A", "u again", "a B", "u C", "u F"),              // or did not
		}, `chat
  1 first: u A => 
  2<1 next: u again => a B
  3<2 next: u C => a cut off
  4<3 next: u D => a E
  5<3 fork: u F => a G
`},
		{"a failed question does not take in a chat with an answer to it", []*Call{
			failed(turnCall("1", 0, "", "u hi")),
			turnCall("2", 10, "a B", "u hi", "a hello", "u A"),
		}, `chat
  1 first: u hi => 
chat
  2 first: u hi, a hello, u A => a B
`},
		{"fork", []*Call{
			turnCall("1", 0, "a B", "u A"),
			turnCall("2", 10, "a D", "u A", "a B", "u C"),
			turnCall("3", 20, "a Y", "u A", "a B", "u X"),
			turnCall("4", 30, "a F", "u A", "a B", "u C", "a D", "u E"),
			turnCall("5", 40, "a D2", "u A", "a B", "u C"), // regenerated
		}, `chat
  1 first: u A => a B
  2<1 next: u C => a D
  3<1 fork: u X => a Y
  4<2 next: u E => a F
  5<1 retry: u C => a D2
`},
		{"chats side by side that begin alike", []*Call{
			turnCall("a1", 0, "a hello", "u hi"),
			turnCall("b1", 1, "a hello", "u hi"),
			turnCall("b2", 10, "a B", "u hi", "a hello", "u from b"),
			turnCall("a2", 11, "a A", "u hi", "a hello", "u from a"),
			turnCall("a3", 20, "a A3", "u hi", "a hello", "u from a", "a A", "u more"),
		}, `chat
  a1 first: u hi => a hello
  a2<a1 next: u from a => a A
  a3<a2 next: u more => a A3
chat
  b1 first: u hi => a hello
  b2<b1 next: u from b => a B
`},
		{"a twin that is stored late", []*Call{
			turnCall("a1", 0, "a hello", "u hi"),
			trace("", turnCall("a2", 10, "a A", "u hi", "a hello", "u from a")),
			trace("", turnCall("b2", 11, "a B", "u hi", "a hello", "u from b")),
			turnCall("b3", 20, "a B3", "u hi", "a hello", "u from b", "a B", "u more"),
			trace("", turnCall("b1", 1, "a hello", "u hi")),
		}, `chat
  a1 first: u hi => a hello
  a2<a1 next: u from a => a A
chat
  b1 first: u hi => a hello
  b2<b1 next: u from b => a B
  b3<b2 next: u more => a B3
`},
		{"a late twin takes the retries too", []*Call{
			turnCall("a1", 0, "a hello", "u hi"),
			trace("", turnCall("a2", 10, "a A", "u hi", "a hello", "u from a")),
			failed(trace("", turnCall("b2", 11, "", "u hi", "a hello", "u from b"))),
			trace("", turnCall("b3", 13, "a B", "u hi", "a hello", "u from b")),
			trace("", turnCall("b1", 1, "a hello", "u hi")),
			turnCall("b4", 20, "a B4", "u hi", "a hello", "u from b", "a B", "u more"),
		}, `chat
  a1 first: u hi => a hello
  a2<a1 next: u from a => a A
chat
  b1 first: u hi => a hello
  b2<b1 next: u from b => 
  b3<b1 retry: u from b => a B
  b4<b3 next: u more => a B4
`},
		{"a chat loses the call it is named after", []*Call{
			trace("", turnCall("b2", 11, "a B", "u hi", "a hello", "u from b")),
			trace("", turnCall("a1", 0, "a hello", "u hi")),
			trace("", turnCall("a2", 10, "a A", "u hi", "a hello", "u from a")),
			trace("", turnCall("b1", 1, "a hello", "u hi")),
		}, `chat
  a1 first: u hi => a hello
  a2<a1 next: u from a => a A
chat
  b1 first: u hi => a hello
  b2<b1 next: u from b => a B
`},
		{"a new chat does not take a fork of an older one", []*Call{
			trace("", turnCall("1", 0, "a hello", "u hi")),
			trace("", turnCall("2", 10, "a A", "u hi", "a hello", "u A")),
			trace("", turnCall("3", 20, "a C", "u hi", "a hello", "u C")),
			trace("", turnCall("new", 30, "a hello", "u hi")),
		}, `chat
  1 first: u hi => a hello
  2<1 next: u A => a A
  3<1 fork: u C => a C
chat
  new first: u hi => a hello
`},
		{"the trace and the system prompt tell twins apart", []*Call{
			trace("ta", turnCall("a1", 0, "a hello", "u hi")),
			turnCall("b1", 1, "a hello", "s bot", "u hi"),
			turnCall("c1", 2, "a hello", "u hi"),
			trace("ta", turnCall("a2", 10, "a A", "u hi", "a hello", "u from a")),
			turnCall("b2", 11, "a B", "s bot", "u hi", "a hello", "u from b"),
		}, `chat
  a1 first: u hi => a hello
  a2<a1 next: u from a => a A
chat
  b1 first: s bot, u hi => a hello
  b2<b1 next: u from b => a B
chat
  c1 first: u hi => a hello
`},
		{"an old twin does not take a fork", []*Call{
			turnCall("old", 0, "a hello", "u hi"),
			turnCall("1", 3600, "a hello", "u hi"),
			turnCall("2", 3610, "a B", "u hi", "a hello", "u A"),
			turnCall("3", 3620, "a D", "u hi", "a hello", "u C"),
		}, `chat
  old first: u hi => a hello
chat
  1 first: u hi => a hello
  2<1 next: u A => a B
  3<1 fork: u C => a D
`},
		{"one trace, two chats", []*Call{
			trace("t", turnCall("1", 0, "a B", "u A")),
			trace("t", turnCall("2", 10, "a D", "u C")),
		}, `chat
  1 first: u A => a B
chat
  2 first: u C => a D
`},
		{"an answer that had not come yet", []*Call{
			with(turnCall("1", 0, "a B", "u A"), func(c *Call) { c.DurationMs = 60000 }),
			turnCall("2", 10, "a D", "u A", "a B", "u C"),
		}, `chat
  1 first: u A => a B
chat
  2 first: u A, a B, u C => a D
`},
		{"another project", []*Call{
			turnCall("1", 0, "a B", "u A"),
			with(turnCall("2", 10, "a D", "u A", "a B", "u C"), func(c *Call) { c.Project = "shop" }),
		}, `chat
  1 first: u A => a B
chat
  2 first: u A, a B, u C => a D
`},
		{"arriving out of order", []*Call{
			turnCall("3", 20, "a F", "u A", "a B", "u C", "a D", "u E"),
			turnCall("1", 0, "a B", "u A"),
			turnCall("2", 10, "a D", "u A", "a B", "u C"),
			turnCall("4", 30, "a H", "u A", "a B", "u C", "a D", "u E", "a F", "u G"),
		}, `chat
  1 first: u A => a B
  2<1 next: u C => a D
  3<2 next: u E => a F
  4<3 next: u G => a H
`},
		{"a middle call that comes late", []*Call{
			turnCall("1", 0, "a B", "u A"),
			turnCall("3", 20, "a F", "u A", "a B", "u C", "a D", "u E"),
			turnCall("2", 10, "a D", "u A", "a B", "u C"),
		}, `chat
  1 first: u A => a B
  2<1 next: u C => a D
  3<2 next: u E => a F
`},
		{"a history without its beginning", []*Call{
			turnCall("1", 0, "a "+long, "u A"),
			turnCall("2", 10, "c call-0001 find", "u A", "a "+long, "u C"),
			turnCall("3", 20, "a F", "u C", "c call-0001 find", "r call-0001 found"),
			turnCall("4", 30, "a I", "u summary", "a ok", "u C", "c call-0001 find", "r call-0001 found", "a F", "u H"),
		}, `chat
  1 first: u A => a ` + long + `
  2<1 next: u C => c call-0001 find
  3<2 next: r call-0001 found => a F
  4<3 next: u H => a I
`},
		{"a short exchange in the middle proves nothing", []*Call{
			turnCall("1", 0, "a yes", "u ok?"),
			turnCall("2", 10, "a C", "u A", "a B", "u ok?", "a yes", "u D"),
		}, `chat
  1 first: u ok? => a yes
chat
  2 first: u A, a B, u ok?, a yes, u D => a C
`},
		{"conversation id", []*Call{
			conversation("x", turnCall("1", 0, "a B", "u A")),
			conversation("x", turnCall("2", 10, "a D", "u C")),
			conversation("y", turnCall("3", 20, "a D", "u A", "a B", "u C")),
			turnCall("4", 30, "a F", "u C", "a D", "u E"), // no id: its history
		}, `chat
  1 first: u A => a B
  2 first: u C => a D
  4<2 next: u E => a F
chat
  3 first: u A, a B, u C => a D
`},
		{"conversation id without messages", []*Call{
			conversation("x", turnCall("1", 0, "")),
			conversation("x", turnCall("2", 10, "")),
			turnCall("3", 20, ""),
		}, `chat
  1 first:  => 
  2 next:  => 
chat
  3 first:  => 
`},
		{"previous_response_id", []*Call{
			with(turnCall("1", 0, "a B", "s sys", "u A"), func(c *Call) { c.ResponseID = "r1" }),
			with(turnCall("3", 20, "a F", "s sys", "u E"), func(c *Call) {
				c.ResponseID, c.Detail.Params = "r3", object{"previous_response_id": "r2"}
			}),
			with(turnCall("2", 10, "a D", "s sys", "u C"), func(c *Call) {
				c.ResponseID, c.Detail.Params = "r2", object{"previous_response_id": "r1"}
			}),
			with(turnCall("4", 30, "a F", "u E"), func(c *Call) { c.Detail.Params = object{"previous_response_id": "gone"} }),
		}, `chat
  1 first: s sys, u A => a B
  2<1 next: u C => a D
  3<2 next: u E => a F
chat
  4 first: u E => a F
`},
		{"only what is new, then the whole history", []*Call{
			with(turnCall("1", 0, "c toolu_01 find", "s sys", "u A"), func(c *Call) { c.ResponseID = "m1" }),
			with(turnCall("2", 10, "a D", "s sys", "r toolu_01 C", "u Tool loaded."), func(c *Call) {
				c.ResponseID, c.Detail.Params = "m2", object{"previous_message_id": "m1"}
			}),
			with(turnCall("3", 20, "a F", "s sys", "u E"), func(c *Call) {
				c.ResponseID, c.Detail.Params = "m3", object{"previous_message_id": "m2"}
			}),
			turnCall("4", 30, "a H", "s sys", "u A", "c toolu_01 find", "r toolu_01 C", "u Tool loaded.", "a D", "u E", "a F", "u G"),
		}, `chat
  1 first: s sys, u A => c toolu_01 find
  2<1 next: r toolu_01 C, u Tool loaded. => a D
  3<2 next: u E => a F
  4<3 next: u G => a H
`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			record(t, m, tt.calls...)
			if got := drawChats(t, db); got != tt.want {
				t.Errorf("got\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

// The proxy and a span see the same calls: the chat must be one, with the span's
// project and conversation, whichever comes first.
func TestChats_ProxyAndSpans(t *testing.T) {
	view := func(source, name string, sec int, sent []string, answer string) *Call {
		c := turnCall(name, sec, answer, sent...)
		c.ResponseID, c.Source = "resp-"+name, source
		if source == SourceProxy {
			c.EventUUID, c.SpanID, c.TraceID = name, "", ""
		} else {
			c.Project, c.ConversationID = "shop", "conv"
		}
		return c
	}
	one, two, three := []string{"u A"}, []string{"u A", "a B", "u C"}, []string{"u A", "a B", "u C", "a D", "u E"}
	p1, s1 := view(SourceProxy, "1", 0, one, "a B"), view(SourceSpan, "1", 0, one, "a B")
	p2, s2 := view(SourceProxy, "2", 10, two, "a D"), view(SourceSpan, "2", 10, two, "a D")
	p3, s3 := view(SourceProxy, "3", 20, three, "a F"), view(SourceSpan, "3", 20, nil, "") // records no prompts
	want := `chat
  1 first: u A => a B
  2<1 next: u C => a D
  3<2 next: u E => a F
`
	for name, order := range map[string][]*Call{
		"spans at the end":         {p1, p2, p3, s1, s2, s3},
		"each span after its call": {p1, s1, p2, s2, p3, s3},
		"spans first":              {s1, s2, s3, p1, p2, p3},
		"spans backwards":          {p1, p2, p3, s3, s2, s1},
	} {
		t.Run(name, func(t *testing.T) {
			m, db := newModule(t)
			for _, c := range order {
				own := *c
				own.Detail.Messages = slices.Clone(c.Detail.Messages)
				record(t, m, &own)
			}
			if got := drawChats(t, db); got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
			if n := rowCount(t, db); n != 3 {
				t.Errorf("%d rows, want 3", n)
			}
		})
	}
}

// Every API's real answer is sent back the way its SDK does, whole and
// streamed: the second call must continue the first.
func TestChats_ProvidersThroughTheProxy(t *testing.T) {
	add := func(key string, msgs ...any) func(req object, res object) {
		return func(req, _ object) { req[key] = append(arr(req[key]), msgs...) }
	}
	tests := []struct {
		name, path string
		// goOn adds the answer and the next message to the request.
		goOn func(req, res object)
	}{
		{"openai_chat", "/v1/chat/completions", func(req, res object) {
			msg := obj(obj(arr(res["choices"])[0])["message"])
			add("messages", msg)(req, nil)
			for _, call := range arr(msg["tool_calls"]) {
				add("messages", object{"role": "tool", "tool_call_id": obj(call)["id"], "content": "42"})(req, nil)
			}
			add("messages", object{"role": "user", "content": "go on"})(req, nil)
		}},
		{"openai_responses", "/v1/responses", func(req, res object) {
			if s := str(req["input"]); s != "" {
				req["input"] = []any{object{"role": "user", "content": s}}
			}
			add("input", append(arr(res["output"]), object{"role": "user", "content": "go on"})...)(req, nil)
		}},
		{"anthropic", "/v1/messages", func(req, res object) {
			next := []any{object{"type": "text", "text": "go on"}}
			for _, b := range arr(res["content"]) {
				if id := obj(b)["id"]; obj(b)["type"] == "tool_use" {
					next = append([]any{object{"type": "tool_result", "tool_use_id": id, "content": "42"}}, next...)
				}
			}
			add("messages", object{"role": "assistant", "content": res["content"]}, object{"role": "user", "content": next})(req, nil)
		}},
		{"gemini", "/v1beta/models/gemini-2.5-flash:generateContent", func(req, res object) {
			add("contents", obj(arr(res["candidates"])[0])["content"], object{"role": "user", "parts": []any{object{"text": "go on"}}})(req, nil)
		}},
		{"ollama_chat", "/api/chat", func(req, res object) {
			add("messages", res["message"], object{"role": "user", "content": "go on"})(req, nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			client, d := startProxy(t, m)
			answer := fixture(t, tt.name+".response.json")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write(answer)
			}))
			defer upstream.Close()

			var req, res object
			if err := json.Unmarshal(fixture(t, tt.name+".request.json"), &req); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(answer, &res); err != nil {
				t.Fatal(err)
			}
			delete(req, "stream")
			delete(req, "previous_response_id")
			for i := 0; i < 2; i++ {
				if i > 0 {
					tt.goOn(req, res)
					// Only the test server gives two answers one id.
					if _, err := db.Exec(`UPDATE genai_calls SET response_id = 'first'`); err != nil {
						t.Fatal(err)
					}
				}
				r, err := client.Post(upstream.URL+tt.path, "application/json", strings.NewReader(jsonText(req)))
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, r.Body)
				r.Body.Close()
				d.next(t)
			}
			waitRows(t, db, 2)
			got := drawChats(t, db)
			if strings.Count(got, "chat\n") != 1 || !strings.Contains(got, " next: ") || !strings.Contains(got, "u go on") {
				t.Errorf("the second call does not continue the first:\n%s", got)
			}
		})
	}
}

func waitRows(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	for i := 0; i < 200 && rowCount(t, db) < n; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if got := rowCount(t, db); got != n {
		t.Fatalf("%d calls stored, want %d", got, n)
	}
}

func TestChats_LongHistory(t *testing.T) {
	m, db := newModule(t)
	sent := []string{"s sys"}
	for i := 0; i < 60; i++ {
		// 30 KB a turn: the later calls leave out their oldest messages.
		sent = append(sent, fmt.Sprintf("u question %d %s", i, strings.Repeat("x", 30<<10)))
		answer := fmt.Sprintf("a answer %d", i)
		record(t, m, turnCall(fmt.Sprint(i), i*10, answer, sent...))
		sent = append(sent, answer)
	}
	ctx := context.Background()
	res, err := listChats(ctx, db, url.Values{})
	if err != nil || len(res["data"].([]*chatSummary)) != 1 {
		t.Fatalf("%v %v", res["data"], err)
	}
	ch, err := getChat(ctx, db, res["data"].([]*chatSummary)[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := getMessages(ctx, db, ch, url.Values{"around": {ch.Turns[59].ID}, "limit": {"10"}})
	if err != nil {
		t.Fatal(err)
	}
	data := page["data"].([]chatMessages)
	if len(data) != 10 || data[9].CallID != ch.Turns[59].ID || page["meta"].(map[string]any)["offset"] != 50 {
		t.Fatalf("%d calls, meta %v", len(data), page["meta"])
	}
	for i, m := range data {
		if len(m.NewMessages) != 1 || !strings.HasPrefix(messageText(m.NewMessages[0]), fmt.Sprintf("question %d ", 50+i)) || m.OmittedMessages != 0 {
			t.Errorf("call %d adds %d messages, %d omitted", 50+i, len(m.NewMessages), m.OmittedMessages)
		}
	}
}

func TestChats_WithoutTheFirstCall(t *testing.T) {
	m, db := newModule(t)
	record(t, m,
		turnCall("1", 0, "a B", "s sys", "u A"),
		turnCall("2", 600, "a D", "s sys", "u A", "a B", "u C"))
	if _, err := m.PruneBefore(context.Background(), start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	want := "chat\n  2 first: s sys, u A, a B, u C => a D\n"
	if got := drawChats(t, db); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestChats_API(t *testing.T) {
	m, call := apiEnv(t)
	cost := 0.5
	record(t, m,
		with(turnCall("1", 1000, "a hello", "u hi"), func(c *Call) { c.CostUSD, c.Input, c.Output = &cost, ptr(10), ptr(2) }),
		with(turnCall("2", 1010, "a sunny", "u hi", "a hello", "u weather?"), func(c *Call) { c.Model = "gpt-5"; c.Provider = "azure" }),
		failed(turnCall("3", 1020, "", "u hi", "a hello", "u weather?", "a sunny", "u sure?")))

	code, body := call("GET", "/api/genai/chats")
	rows := arr(body["data"])
	if code != 200 || len(rows) != 4 || obj(body["meta"])["total"] != 4.0 { // and the three calls of apiEnv
		t.Fatalf("%d chats, %v", len(rows), body["meta"])
	}
	row := obj(rows[0])
	for k, want := range map[string]any{
		"calls": 3.0, "errors": 1.0, "prompt": "hi", "answer": "sunny", "last_error": "Overloaded", "matched_calls": 3.0,
		"cost_usd": 0.5, "unpriced_calls": 2.0, "untokened_calls": 2.0, "input_tokens": 10.0, "duration_ms": 20500.0, "model_ms": 1500.0,
	} {
		if row[k] != want {
			t.Errorf("%s = %v, want %v", k, row[k], want)
		}
	}
	if got := jsonText(row["models"]); got != `[{"calls":2,"model":"gpt-4o","provider":"openai"},{"calls":1,"model":"gpt-5","provider":"azure"}]` {
		t.Errorf("models %s", got)
	}
	last := obj(row["last_call"])
	if last["span_id"] != "3" || last["chat_id"] != row["id"] {
		t.Errorf("last_call %v", last)
	}

	// A chat is listed with all its numbers when one call matches.
	_, body = call("GET", "/api/genai/chats?model=gpt-5")
	if rows := arr(body["data"]); len(rows) != 1 || obj(rows[0])["calls"] != 3.0 || obj(rows[0])["matched_calls"] != 1.0 {
		t.Errorf("model=gpt-5: %v", body)
	}
	if _, body := call("GET", "/api/genai/chats?limit=1&page=9"); obj(body["meta"])["total"] != 4.0 || len(arr(body["data"])) != 0 {
		t.Errorf("past the end: %v", body)
	}
	if _, body := call("GET", "/api/genai/stats?model=gpt-5&by=chat"); obj(body["total"])["calls"] != 3.0 || obj(body["total"])["chats"] != 1.0 {
		t.Errorf("stats by chat: %v", body["total"])
	}
	if _, body := call("GET", "/api/genai/stats?model=gpt-5"); obj(body["total"])["calls"] != 1.0 {
		t.Errorf("stats by call: %v", body["total"])
	}
	if _, body := call("GET", "/api/genai/calls?chat_id="+str(row["id"])); len(arr(body["data"])) != 3 {
		t.Errorf("calls of the chat: %v", body["meta"])
	}

	// Any call opens the chat.
	path := "/api/genai/chats/" + str(last["id"])
	_, body = call("GET", path)
	turns := arr(body["turns"])
	if body["id"] != row["id"] || len(turns) != 3 || obj(turns[2])["link"] != "next" || obj(turns[2])["parent_id"] != obj(turns[1])["id"] || body["calls"] != 3.0 {
		t.Errorf("chat by its last call: %v", body)
	}
	_, body = call("GET", path+"/messages?offset=1&limit=1")
	if got := jsonText(body["data"]); !strings.Contains(got, `"new_messages":[{"parts":[{"content":"weather?","type":"text"}],"role":"user"}]`) || strings.Contains(got, `"hi"`) || !strings.Contains(got, `"system":[]`) {
		t.Errorf("messages: %s", got)
	}
	for path, want := range map[string]int{
		"/api/genai/chats/nope": 404, "/api/genai/chats/nope/messages": 404, "/api/genai/chats?limit=x": 400,
		"/api/genai/stats?by=day": 400, path + "/messages?offset=-1": 400, path + "/messages?around=nope": 400,
	} {
		if code, _ := call("GET", path); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}
