package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/sentry"
)

const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"

// spanEnv takes spans through the real Sentry module.
type spanEnv struct {
	m    *Module
	db   *sql.DB
	http module.HTTPIngestionHandler
}

func newSpanEnv(t *testing.T) *spanEnv {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m, s := New(nil), sentry.New()
	m.WatchSpans(s)
	reg := module.NewRegistry()
	reg.Register(m)
	reg.Register(s)
	if err := reg.Init(db, http.NewServeMux(), storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	return &spanEnv{m: m, db: db, http: s.HTTPHandler()}
}

func (e *spanEnv) post(t *testing.T, path, contentType, body string) {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	if !e.http.Match(r) {
		t.Fatalf("%s is not matched", path)
	}
	inc, err := e.http.Handle(r)
	if err != nil {
		t.Fatal(err)
	}
	if inc != nil && inc.Respond != nil {
		rec := httptest.NewRecorder()
		if inc.Respond(rec); rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
}

// otlpSpan is a span in OTLP/JSON. Attributes are Go values.
func otlpSpan(spanID, parent, name string, attrs map[string]any, events ...any) map[string]any {
	return map[string]any{
		"traceId": traceID, "spanId": spanID, "parentSpanId": parent, "name": name, "kind": 3,
		"startTimeUnixNano": "1766466000000000000", "endTimeUnixNano": "1766466001500000000",
		"attributes": otlpAttrs(attrs), "events": events,
	}
}

func otlpAttrs(attrs map[string]any) []any {
	var out []any
	for k, v := range attrs {
		out = append(out, map[string]any{"key": k, "value": otlpValue(v)})
	}
	return out
}

func otlpValue(v any) map[string]any {
	switch t := v.(type) {
	case string:
		return map[string]any{"stringValue": t}
	case int:
		return map[string]any{"intValue": fmt.Sprint(t)}
	case float64:
		return map[string]any{"doubleValue": t}
	case bool:
		return map[string]any{"boolValue": t}
	case []any:
		var list []any
		for _, e := range t {
			list = append(list, otlpValue(e))
		}
		return map[string]any{"arrayValue": map[string]any{"values": list}}
	case map[string]any:
		return map[string]any{"kvlistValue": map[string]any{"values": otlpAttrs(t)}}
	}
	panic(fmt.Sprintf("%T", v))
}

func (e *spanEnv) otlp(t *testing.T, spans ...any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": otlpAttrs(map[string]any{"service.name": "agent"})},
		"scopeSpans": []any{map[string]any{"spans": spans}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	e.post(t, "/v1/traces", "application/json", string(body))
}

// envelope sends one item of a Sentry envelope.
func (e *spanEnv) envelope(t *testing.T, itemType, payload string) {
	t.Helper()
	e.post(t, "/api/1/envelope/", "application/x-sentry-envelope", fmt.Sprintf("{}\n{\"type\":%q,\"length\":%d}\n%s\n", itemType, len(payload), payload))
}

const (
	otelInput  = `[{"role":"user","parts":[{"type":"text","content":"Weather in Paris?"}]},{"role":"assistant","parts":[{"type":"tool_call","id":"c1","name":"get_weather","arguments":{"city":"Paris"}}]},{"role":"tool","parts":[{"type":"tool_call_response","id":"c1","response":"rainy"}]}]`
	otelOutput = `[{"role":"assistant","parts":[{"type":"reasoning","content":"Use it."},{"type":"text","content":"Rain."}],"finish_reason":"stop"}]`

	wantMessages = "system text You are terse.\nuser text Weather in Paris?\nassistant tool_call get_weather {\"city\":\"Paris\"}\ntool tool_call_response \"rainy\""
)

// The names of the attributes over the years and SDKs, through OTLP.
func TestSpans_Conventions(t *testing.T) {
	tests := []struct {
		name                    string
		attrs                   map[string]any
		events                  []any
		provider, model         string
		messages, output, usage string
		finish                  string
	}{
		{
			name: "current OpenTelemetry",
			attrs: map[string]any{
				"gen_ai.operation.name": "chat", "gen_ai.provider.name": "gcp.gemini", "gen_ai.request.model": "gemini-2.5-flash",
				"gen_ai.system_instructions": `[{"type":"text","content":"You are terse."}]`,
				"gen_ai.input.messages":      otelInput, "gen_ai.output.messages": otelOutput,
				"gen_ai.response.finish_reasons": []any{"stop"},
				"gen_ai.usage.input_tokens":      100, "gen_ai.usage.output_tokens": 20, "gen_ai.usage.cache_read.input_tokens": 40,
				"gen_ai.usage.reasoning.output_tokens": 5,
			},
			provider: "gemini", model: "gemini-2.5-flash", messages: wantMessages, output: "assistant reasoning Use it.\nassistant text Rain.",
			usage: "in 100 out 20 cached 40 write - reasoning 5", finish: "stop",
		},
		{
			name: "content on an event",
			attrs: map[string]any{
				"gen_ai.operation.name": "chat", "gen_ai.provider.name": "openai", "gen_ai.request.model": "gpt-4o", "gen_ai.response.model": "gpt-4o-2024-08-06",
			},
			events: []any{map[string]any{"name": "gen_ai.client.inference.operation.details", "timeUnixNano": "1766466001000000000",
				"attributes": otlpAttrs(map[string]any{
					"gen_ai.system_instructions": []any{map[string]any{"type": "text", "content": "You are terse."}},
					"gen_ai.input.messages":      []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "Hi"}}}},
					"gen_ai.output.messages":     otelOutput,
				})}},
			provider: "openai", model: "gpt-4o-2024-08-06", messages: "system text You are terse.\nuser text Hi",
			output: "assistant reasoning Use it.\nassistant text Rain.", usage: "in - out - cached - write - reasoning -",
		},
		{
			name: "OpenLLMetry",
			attrs: map[string]any{
				"llm.request.type": "chat", "gen_ai.system": "Anthropic", "gen_ai.request.model": "claude-sonnet-4-5",
				"gen_ai.prompt.0.role": "system", "gen_ai.prompt.0.content": "You are terse.",
				"gen_ai.prompt.1.role": "user", "gen_ai.prompt.1.content": "Weather in Paris?",
				"gen_ai.prompt.2.role": "assistant", "gen_ai.prompt.2.tool_calls.0.name": "get_weather", "gen_ai.prompt.2.tool_calls.0.arguments": `{"city":"Paris"}`,
				"gen_ai.prompt.3.role": "tool", "gen_ai.prompt.3.content": "rainy", "gen_ai.prompt.3.tool_call_id": "c1",
				"gen_ai.completion.0.role": "assistant", "gen_ai.completion.0.content": `{"answer":"Rain."}`, "gen_ai.completion.0.finish_reason": "end_turn",
				// Anthropic's own count, without the cache.
				"gen_ai.usage.prompt_tokens": 10, "gen_ai.usage.completion_tokens": 20, "gen_ai.usage.cache_read_input_tokens": 90,
			},
			provider: "anthropic", model: "claude-sonnet-4-5", messages: wantMessages, output: `assistant text {"answer":"Rain."}`,
			usage: "in 100 out 20 cached 90 write - reasoning -",
		},
		{
			name: "plain texts",
			attrs: map[string]any{
				"gen_ai.operation.name": "text_completion", "gen_ai.system": "openai", "gen_ai.request.model": "gpt-4o",
				"gen_ai.prompt": "6 times 7?", "gen_ai.completion": "42",
			},
			provider: "openai", model: "gpt-4o", messages: "user text 6 times 7?", output: "assistant text 42", usage: "in - out - cached - write - reasoning -",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSpanEnv(t)
			e.otlp(t, otlpSpan("00f067aa0ba902b7", "", "chat", tt.attrs, tt.events...))
			c := onlyCall(t, e.db)
			if c.Source != SourceSpan || c.Provider != tt.provider || c.Model != tt.model || c.Service != "agent" {
				t.Errorf("source %q provider %q model %q service %q", c.Source, c.Provider, c.Model, c.Service)
			}
			if c.TraceID != traceID || c.SpanID != "00f067aa0ba902b7" || c.DurationMs != 1500 || c.StartedAt.Unix() != 1766466000 {
				t.Errorf("trace %s span %s, %d ms from %s", c.TraceID, c.SpanID, c.DurationMs, c.StartedAt)
			}
			if got := outline(c.Messages); got != tt.messages {
				t.Errorf("messages:\n%s\nwant:\n%s", got, tt.messages)
			}
			if got := outline(c.Output); got != tt.output {
				t.Errorf("output:\n%s\nwant:\n%s", got, tt.output)
			}
			if got := usageLine(c.Call); got != tt.usage {
				t.Errorf("usage %s, want %s", got, tt.usage)
			}
			if c.FinishReason != tt.finish {
				t.Errorf("finish_reason %q, want %q", c.FinishReason, tt.finish)
			}
		})
	}
}

// Agent, workflow and tool spans repeat the tokens of the calls inside them.
func TestSpans_OnlyModelCallsCount(t *testing.T) {
	e := newSpanEnv(t)
	usage := func(op string) map[string]any {
		return map[string]any{"gen_ai.operation.name": op, "gen_ai.provider.name": "openai", "gen_ai.request.model": "gpt-4o",
			"gen_ai.usage.input_tokens": 100, "gen_ai.usage.output_tokens": 10}
	}
	spans := []any{otlpSpan("0000000000000001", "", "agent", usage("invoke_agent"))}
	for i, op := range []string{"chat", "execute_tool", "chat", "embeddings", "invoke_workflow"} {
		spans = append(spans, otlpSpan(fmt.Sprintf("%016x", i+2), "0000000000000001", op, usage(op)))
	}
	e.otlp(t, spans...)
	e.otlp(t, spans...) // a retried export

	res, err := stats(context.Background(), e.db, url.Values{"trace_id": {strings.ToUpper(traceID)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := res["total"].(totals); got.Calls != 2 || got.Input != 200 || got.Output != 20 {
		t.Errorf("%d calls, %d in, %d out; want 2, 200, 20", got.Calls, got.Input, got.Output)
	}
}

// What is not known is counted apart and never shown as a cost of 0.
func TestStats_UnknownCostAndTokens(t *testing.T) {
	m, db := newModule(t)
	call := func(id, model string, u Usage) *Call {
		return &Call{ID: id, Source: SourceSpan, SpanID: id, TraceID: id, Provider: "openai", RequestModel: model, StartedAt: start, Usage: u}
	}
	record(t, m,
		call("a", "gpt-4o", Usage{Input: ptr(1000), Output: ptr(100), CacheWrite: ptr(5), Reasoning: ptr(7)}),
		call("b", "gpt-4o", Usage{}),
		call("c", "my-model", Usage{Input: ptr(10), Output: ptr(1)}))
	for _, tt := range []struct {
		model               string
		priced              bool
		unpriced, untokened int
	}{{"", true, 2, 1}, {"gpt-4o", true, 1, 1}, {"my-model", false, 1, 0}, {"none", false, 0, 0}} {
		res, err := stats(context.Background(), db, url.Values{"model": {tt.model}})
		if err != nil {
			t.Fatal(err)
		}
		got := res["total"].(totals)
		if (got.CostUSD != nil) != tt.priced || got.UnpricedCalls != tt.unpriced || got.UntokenedCalls != tt.untokened {
			t.Errorf("%q: cost %v, %d unpriced, %d untokened", tt.model, got.CostUSD, got.UnpricedCalls, got.UntokenedCalls)
		}
		if tt.model == "" && (got.Input != 1010 || got.CacheWrite != 5 || got.Reasoning != 7) {
			t.Errorf("in %d, cache write %d, reasoning %d", got.Input, got.CacheWrite, got.Reasoning)
		}
	}
}

// Sentry SDKs: a child span and the root span of a transaction, and Span v2.
func TestSpans_Sentry(t *testing.T) {
	const data = `"gen_ai.system":"openai","gen_ai.request.model":"gpt-4o-mini","gen_ai.request.temperature":0.2,
		"gen_ai.request.messages":"[{\"role\":\"system\",\"content\":\"You are terse.\"},{\"role\":\"user\",\"content\":\"Hi\"}]",
		"gen_ai.response.text":"Hello.","gen_ai.response.tool_calls":"[{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Paris\\\"}\"}]",
		"gen_ai.usage.input_tokens":10,"gen_ai.usage.output_tokens":4`
	const v2 = `"gen_ai.system":{"type":"string","value":"openai"},"gen_ai.request.model":{"type":"string","value":"gpt-4o-mini"},
		"gen_ai.request.temperature":{"type":"double","value":0.2},
		"gen_ai.request.messages":{"type":"string","value":"[{\"role\":\"system\",\"content\":\"You are terse.\"},{\"role\":\"user\",\"content\":\"Hi\"}]"},
		"gen_ai.response.text":{"type":"string","value":"Hello."},
		"gen_ai.response.tool_calls":{"type":"string","value":"[{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Paris\\\"}\"}]"},
		"gen_ai.usage.input_tokens":{"type":"integer","value":10},"gen_ai.usage.output_tokens":{"type":"integer","value":4}`
	txn := func(rootOp, rootData, spans string) string {
		return `{"type":"transaction","event_id":"a","transaction":"/chat","start_timestamp":1766466000,"timestamp":1766466001.5,"platform":"python",
			"contexts":{"trace":{"trace_id":"` + traceID + `","span_id":"00f067aa0ba902b7","op":"` + rootOp + `","status":"ok","data":{` + rootData + `}}},"spans":[` + spans + `]}`
	}
	tests := []struct{ name, item, payload string }{
		{"child span", "transaction", txn("http.server", "", `{"span_id":"00f067aa0ba902b8","parent_span_id":"00f067aa0ba902b7","op":"gen_ai.chat",
			"description":"chat gpt-4o-mini","status":"ok","start_timestamp":1766466000,"timestamp":1766466001.5,"data":{`+data+`}}`)},
		{"root span", "transaction", txn("gen_ai.chat", data, "")},
		{"span v2", "span", `{"items":[{"trace_id":"` + traceID + `","span_id":"00f067aa0ba902b7","name":"chat gpt-4o-mini","status":"ok",
			"start_timestamp":1766466000,"end_timestamp":1766466001.5,"attributes":{"sentry.op":{"type":"string","value":"gen_ai.chat"},` + v2 + `}}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSpanEnv(t)
			e.envelope(t, tt.item, tt.payload)
			c := onlyCall(t, e.db)
			if c.TraceID != traceID || c.SpanID == "" || c.DurationMs != 1500 || c.Provider != "openai" || c.Error != "" {
				t.Errorf("trace %q span %q %d ms provider %q error %q", c.TraceID, c.SpanID, c.DurationMs, c.Provider, c.Error)
			}
			if got := outline(c.Messages); got != "system text You are terse.\nuser text Hi" {
				t.Errorf("messages:\n%s", got)
			}
			if got := outline(c.Output); got != "assistant text Hello.\nassistant tool_call get_weather {\"city\":\"Paris\"}" {
				t.Errorf("output:\n%s", got)
			}
			if got := usageLine(c.Call); got != "in 10 out 4 cached - write - reasoning -" {
				t.Errorf("usage %s", got)
			}
			if c.CostUSD == nil || c.ToolCalls != 1 || c.Prompt != "Hi" || c.Answer != "Hello." || len(c.Params) != 1 {
				t.Errorf("cost %v tool calls %d prompt %q answer %q params %v", c.CostUSD, c.ToolCalls, c.Prompt, c.Answer, c.Params)
			}
		})
	}
}

func TestSpans_Error(t *testing.T) {
	e := newSpanEnv(t)
	s := otlpSpan("00f067aa0ba902b7", "", "chat", map[string]any{"gen_ai.operation.name": "chat", "gen_ai.provider.name": "openai",
		"gen_ai.request.model": "gpt-4o", "error.type": "RateLimitError"})
	s["status"] = map[string]any{"code": 2, "message": "Rate limit reached"}
	e.otlp(t, s)
	if c := onlyCall(t, e.db); c.Error != "Rate limit reached" {
		t.Errorf("error %q", c.Error)
	}
}

var start = time.UnixMilli(1766466000000)

func testCall(id, source string, at time.Time) *Call {
	c := &Call{Source: source, ResponseID: "resp_1", Provider: "openai", Model: "gpt-4o", StartedAt: at, DurationMs: 100}
	c.Detail.Messages = []Message{{Role: "user", Parts: []Part{{Type: PartText, Content: "from the " + source}}}}
	if source == SourceProxy {
		c.EventUUID = id
	} else {
		c.SpanID, c.TraceID, c.ConversationID, c.Project, c.Service = id, traceID, "conv", "shop", "api"
		c.Input, c.Output = ptr(7), ptr(3)
	}
	return c
}

func record(t *testing.T, m *Module, calls ...*Call) {
	t.Helper()
	for _, c := range calls {
		if err := m.record(c); err != nil {
			t.Fatal(err)
		}
	}
}

func rowCount(t *testing.T, db *sql.DB) (n int) {
	t.Helper()
	if err := db.QueryRow(`SELECT COUNT(*) FROM genai_calls`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An app with tracing behind the proxy: one call, whichever is seen first.
func TestJoin_ProxyAndSpan(t *testing.T) {
	for _, order := range [][]string{{SourceProxy, SourceSpan}, {SourceSpan, SourceProxy}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			m, db := newModule(t)
			for _, source := range order {
				record(t, m, testCall(source+"-id", source, start))
			}
			record(t, m, testCall("span-id", SourceSpan, start)) // sent again
			c := onlyCall(t, db)
			if c.Source != SourceProxy || c.EventUUID != "proxy-id" || c.SpanID != "span-id" || c.TraceID != traceID ||
				c.Project != "shop" || c.Service != "api" || c.ConversationID != "conv" {
				t.Errorf("%+v", c.Call)
			}
			if got := outline(c.Messages); got != "user text from the proxy" {
				t.Errorf("messages %s", got)
			}
			// The proxied stream had no usage, the span knows it.
			if got := usageLine(c.Call); got != "in 7 out 3 cached - write - reasoning -" || c.CostUSD == nil {
				t.Errorf("usage %s, cost %v", got, c.CostUSD)
			}
		})
	}
}

// A test server that gives every answer the same id must not merge calls that
// are not one, nor lose any.
func TestJoin_RepeatedResponseID(t *testing.T) {
	m, db := newModule(t)
	record(t, m,
		testCall("old", SourceProxy, start.Add(-time.Hour)),
		testCall("p1", SourceProxy, start),
		testCall("p2", SourceProxy, start.Add(10*time.Second)),
		testCall("s2", SourceSpan, start.Add(10*time.Second)),
		testCall("s2", SourceSpan, start.Add(10*time.Second)), // sent again while p1 is free
	)
	if n := rowCount(t, db); n != 3 {
		t.Errorf("%d rows, want 3", n)
	}
	var event string
	if err := db.QueryRow(`SELECT event_uuid FROM genai_calls WHERE span_id = 's2'`).Scan(&event); err != nil || event != "p2" {
		t.Errorf("the span joined %q (%v), want p2", event, err)
	}
}

// An SDK with tracing of its own under an instrumentation: two spans, one call.
func TestJoin_TwoSpansOfOneCall(t *testing.T) {
	outer := func() *Call {
		c := testCall("outer", SourceSpan, start)
		c.Detail.Output = []Message{{Role: "assistant", Parts: []Part{{Type: PartText, Content: "Rain."}}}}
		return c
	}
	inner := func() *Call {
		c := testCall("inner", SourceSpan, start.Add(time.Millisecond))
		c.Host, c.StatusCode, c.TTFTMs, c.DurationMs, c.Detail = "api.anthropic.com", 200, ptr(5), 98, Detail{}
		return c
	}
	proxied := func() *Call { return testCall("proxy-id", SourceProxy, start.Add(2*time.Millisecond)) }
	for name, calls := range map[string][]*Call{
		"outer first":       {outer(), inner(), outer(), inner()},
		"inner first":       {inner(), outer(), inner(), outer()},
		"the proxy first":   {proxied(), inner(), outer(), inner()},
		"the proxy between": {inner(), proxied(), outer()},
		"the proxy last":    {inner(), outer(), proxied()},
	} {
		t.Run(name, func(t *testing.T) {
			m, db := newModule(t)
			record(t, m, calls...)
			c := onlyCall(t, db)
			if c.Answer != "Rain." || c.Host != "api.anthropic.com" || c.StatusCode != 200 || num(c.TTFTMs) != "5" || c.Prompt == "" || val(c.Input) != 7 {
				t.Errorf("%+v", c.Call)
			}
			if want := strings.Contains(name, "proxy"); (c.EventUUID != "") != want {
				t.Errorf("event_uuid %q", c.EventUUID)
			}
		})
	}
	// The same id one after another, or in another trace, is another call.
	m, db := newModule(t)
	other := testCall("s3", SourceSpan, start)
	other.TraceID = "t2"
	record(t, m, testCall("s1", SourceSpan, start), testCall("s2", SourceSpan, start.Add(100*time.Millisecond)),
		testCall("parallel", SourceSpan, start.Add(20*time.Millisecond)), other)
	if n := rowCount(t, db); n != 4 {
		t.Errorf("%d rows, want 4", n)
	}
}

// Sentry's OpenAI spans of Python carry no id of the answer.
func TestJoin_WithoutResponseID(t *testing.T) {
	span := func(id string, at time.Duration, prompt string) *Call {
		c := testCall(id, SourceSpan, start.Add(at))
		c.ResponseID, c.RequestModel = "", "gpt-4o"
		c.Detail.Messages[0].Parts[0].Content = prompt
		return c
	}
	proxied := func(id string, at time.Duration, prompt string) *Call {
		c := testCall(id, SourceProxy, start.Add(at))
		c.RequestModel, c.Input, c.Output = "gpt-4o", ptr(7), ptr(3)
		c.Detail.Messages[0].Parts[0].Content = prompt
		return c
	}
	otherModel := proxied("p", 0, "a")
	otherModel.RequestModel = "o3"
	otherTrace := proxied("p", 0, "a")
	otherTrace.TraceID = "t2"
	otherCounts := proxied("p", 0, "b")
	otherCounts.Input = ptr(8)
	refused := proxied("p1", 0, "a")
	refused.ResponseID, refused.Usage, refused.StatusCode, refused.Error = "", Usage{}, 429, "Rate limit"
	failedSpan := span("s", 0, "a")
	failedSpan.Usage, failedSpan.Error = Usage{}, "Rate limit"
	noCounts := proxied("p", 0, "a")
	noCounts.Usage = Usage{}
	tests := []struct {
		name  string
		calls []*Call
		want  string // event_uuid:span_id of the rows
	}{
		{"proxy first", []*Call{proxied("p", 5*time.Millisecond, "a"), span("s", 0, "a"), span("s", 0, "a")}, "p:s"},
		{"span first", []*Call{span("s", 0, "a"), proxied("p", 5*time.Millisecond, "a")}, "p:s"},
		{"prompt without counts", []*Call{noCounts, span("s", 0, "a")}, "p:s"},
		{"counts without prompt", []*Call{proxied("p", 0, "a"), span("s", 0, "")}, "p:s"},
		{"parallel calls", []*Call{proxied("p1", 0, "a"), proxied("p2", time.Millisecond, "b"), span("s2", 0, "b"), span("s1", time.Millisecond, "a")}, "p1:s1 p2:s2"},
		{"retry after a refusal", []*Call{refused, proxied("p2", 50*time.Millisecond, "a"), span("s", 0, "a")}, "p1: p2:s"},
		{"retry, the span before its answer", []*Call{refused, span("s", 0, "a"), proxied("p2", 50*time.Millisecond, "a")}, "p1: p2:s"},
		{"span before the refusal", []*Call{span("s", 0, "a"), refused}, ":s p1:"},
		{"both failed", []*Call{refused, failedSpan}, "p1:s"},
		{"another model", []*Call{otherModel, span("s", 0, "a")}, ":s p:"},
		{"another trace", []*Call{otherTrace, span("s", 0, "a")}, ":s p:"},
		{"nothing in common", []*Call{otherCounts, span("s", 0, "a")}, ":s p:"},
		{"another time", []*Call{proxied("p", 5*time.Second, "a"), span("s", 0, "a")}, ":s p:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			record(t, m, tt.calls...)
			var got string
			if err := db.QueryRow(`SELECT group_concat(v, ' ') FROM (SELECT event_uuid || ':' || span_id AS v FROM genai_calls ORDER BY v)`).Scan(&got); err != nil || got != tt.want {
				t.Errorf("rows %q (%v), want %q", got, err, tt.want)
			}
		})
	}
}

func TestJoin_ByTraceWhenTokensAndPromptAreMissing(t *testing.T) {
	// A streamed call without usage, and its span without prompts.
	views := func(n int) (proxied, span *Call) {
		at := start.Add(time.Duration(n) * 200 * time.Millisecond)
		proxied, span = testCall(fmt.Sprint("p", n), SourceProxy, at.Add(5*time.Millisecond)), testCall(fmt.Sprint("s", n), SourceSpan, at)
		proxied.TraceID, proxied.RequestModel, span.RequestModel = traceID, "gpt-4o", "gpt-4o"
		proxied.ResponseID, proxied.StatusCode = fmt.Sprint("resp", n), 200
		span.ResponseID, span.Detail.Messages = "", nil
		return proxied, span
	}
	tests := []struct {
		name string
		edit func(proxied, span *Call)
		want int
	}{
		{"stream without usage", func(_, _ *Call) {}, 1},
		{"refused", func(p, s *Call) {
			p.StatusCode, p.Error, s.Error, s.Input, s.Output = 401, "bad key", "AuthenticationError", nil, nil
		}, 1},
		{"other trace", func(p, _ *Call) { p.TraceID = "11111111111111111111111111111111" }, 2},
		{"no trace on the request", func(p, _ *Call) { p.TraceID = "" }, 2},
		{"other model", func(p, _ *Call) { p.RequestModel = "gpt-4o-mini" }, 2},
		{"other tokens", func(p, _ *Call) { p.Input, p.Output = ptr(9), ptr(9) }, 2},
		{"other prompt", func(_, s *Call) {
			s.Detail.Messages = []Message{{Role: "user", Parts: []Part{{Type: PartText, Content: "else"}}}}
		}, 2},
		{"refused, then answered in one span", func(p, _ *Call) { p.StatusCode, p.Error = 429, "slow down" }, 2},
	}
	for _, tt := range tests {
		for _, proxyFirst := range []bool{true, false} {
			t.Run(fmt.Sprint(tt.name, ", proxy first ", proxyFirst), func(t *testing.T) {
				m, db := newModule(t)
				p, s := views(0)
				tt.edit(p, s)
				if proxyFirst {
					record(t, m, p, s)
				} else {
					record(t, m, s, p)
				}
				if n := rowCount(t, db); n != tt.want {
					t.Errorf("%d rows, want %d", n, tt.want)
				}
			})
		}
	}

	// An agent's calls one after the other, the spans sent together at the end.
	m, db := newModule(t)
	var spans []*Call
	for n := range 4 {
		p, s := views(n)
		record(t, m, p)
		spans = append(spans, s)
	}
	record(t, m, spans...)
	var pairs string
	if err := db.QueryRow(`SELECT group_concat(event_uuid || span_id, ' ') FROM (SELECT * FROM genai_calls ORDER BY started_at)`).Scan(&pairs); err != nil {
		t.Fatal(err)
	}
	if pairs != "p0s0 p1s1 p2s2 p3s3" {
		t.Errorf("joined %s", pairs)
	}
}

// The Python SDK sends OpenAI's message as the text of the answer.
func TestSpans_SentryPythonMessage(t *testing.T) {
	for text, want := range map[string]string{
		`{"content":"Rain, 14C.","refusal":"None","role":"assistant","tool_calls":"None"}`: "assistant text Rain, 14C.",
		`{"content":"None","refusal":"None","role":"assistant","tool_calls":"[...]"}`:      "",
		`{"city":"Paris"}`: `assistant text {"city":"Paris"}`,
	} {
		if got := outline(sentryOutput(attributes{"gen_ai.response.text": text})); got != want {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
}

func TestRetention(t *testing.T) {
	ctx := context.Background()
	m, db := newModule(t)
	if at, err := m.OldestShare(ctx, 0.5); err != nil || !at.IsZero() {
		t.Errorf("empty table: %v %v", at, err)
	}
	if _, err := db.Exec(`INSERT INTO events (uuid, type, payload, timestamp, project) VALUES ('kept', 'http-dump', '{}', '1', 'default')`); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"kept", "gone", "s1", "s2", "s3"} {
		source := SourceSpan
		if i < 2 {
			source = SourceProxy
		}
		c := testCall(id, source, start.Add(time.Duration(i)*time.Minute))
		c.ResponseID = ""
		record(t, m, c)
	}
	if at, err := m.OldestShare(ctx, 0.5); err != nil || !at.Equal(start.Add(2*time.Minute)) {
		t.Errorf("oldest half ends at %v (%v)", at, err)
	}
	if n, err := m.PruneBefore(ctx, start.Add(3*time.Minute)); err != nil || n != 2 { // gone, s1
		t.Errorf("pruned %d (%v), want 2", n, err)
	}
	m.OnEventsDeleted([]string{"other", "kept"})
	if n := rowCount(t, db); n != 2 { // s2, s3
		t.Errorf("%d rows left, want 2", n)
	}
}

func apiEnv(t *testing.T) (*Module, func(method, path string) (int, map[string]any)) {
	t.Helper()
	m, db := newModule(t)
	a := testCall("a", SourceProxy, start)
	a.ResponseID, a.Error, a.RequestModel, a.Host = "", "Overloaded <now>", "gpt-latest", "api.openai.com"
	a.Detail.Output = []Message{{Role: "assistant", Parts: []Part{{Type: PartToolCall, Name: "find", Arguments: object{"city": "Paris"}}}}}
	b := testCall("b", SourceSpan, start.Add(time.Minute))
	b.ResponseID, b.TTFTMs, b.DurationMs = "", ptr(20), 300
	b.Detail.Output = []Message{{Role: "assistant", Parts: []Part{{Type: PartText, Content: "say \"hi\"\n<b>100%</b>"}}}}
	c := testCall("c", SourceSpan, start.Add(2*time.Minute))
	c.ResponseID, c.Provider, c.Model, c.Project, c.TraceID = "", "ollama", "llama", "blog", "t2"
	record(t, m, a, b, c)
	mux := http.NewServeMux()
	registerAPI(mux, db, func(h http.Handler) http.Handler { return h })
	return m, func(method, path string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v: %s", path, err, rec.Body)
		}
		return rec.Code, body
	}
}

func TestAPI_Filters(t *testing.T) {
	_, call := apiEnv(t)
	tests := []struct {
		query string
		want  string // the ids given by apiEnv, newest first
	}{
		{"", "c b a"},
		{"project=shop", "b"},
		{"provider=ollama", "c"},
		{"model=gpt-4o", "b a"},
		{"model=gpt-latest", "a"},
		{"trace_id=" + strings.ToUpper(traceID), "b"},
		{"conversation_id=conv", "c b"},
		{"service=api&source=span&project=blog", "c"},
		{"event_uuid=a", "a"},
		{"has_error=true", "a"},
		{"has_error=0", "c b"},
		{"has_tool_calls=1", "a"},
		{"from=1766466060", "c b"},
		{"to=" + url.QueryEscape(start.Add(time.Minute).UTC().Format(time.RFC3339)), "b a"},
		{"window=1h", ""},
		{"window=1h&from=1766466120", "c"},
		{"q=" + url.QueryEscape(`say "hi"`), "b"},
		{"q=" + url.QueryEscape("\"hi\"\n<b>"), "b"},
		{"q=" + url.QueryEscape(`"city":"Paris"`), "a"},
		{"q=" + url.QueryEscape("overloaded <now>"), "a"},
		{"q=" + url.QueryEscape("0%<"), "b"},
		{"q=" + url.QueryEscape("fro_"), ""},
		{"limit=1&page=2", "b"},
	}
	for _, tt := range tests {
		code, body := call("GET", "/api/genai/calls?"+tt.query)
		var got []string
		for _, row := range arr(body["data"]) {
			got = append(got, first(str(obj(row)["event_uuid"]), str(obj(row)["span_id"])))
		}
		if code != 200 || strings.Join(got, " ") != tt.want {
			t.Errorf("%s: %d %v, want %s", tt.query, code, got, tt.want)
		}
	}
	for _, bad := range []string{"has_error=yes", "from=yesterday", "window=soon", "limit=0", "page=x"} {
		if code, _ := call("GET", "/api/genai/calls?"+bad); code != 400 {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}
	if code, _ := call("GET", "/api/genai/calls/nope"); code != 404 {
		t.Errorf("unknown call: %d", code)
	}
}

func TestAPI_StatsAndDelete(t *testing.T) {
	_, call := apiEnv(t)
	_, body := call("GET", "/api/genai/stats")
	total := obj(body["total"])
	for k, want := range map[string]float64{"calls": 3, "errors": 1, "tool_calls": 1, "input_tokens": 14, "output_tokens": 6, "unpriced_calls": 2} {
		if total[k] != want {
			t.Errorf("%s = %v, want %v", k, total[k], want)
		}
	}
	if d := obj(total["duration_ms"]); d["p50"] != 100.0 || d["p95"] != 300.0 {
		t.Errorf("duration %v", d)
	}
	if d := obj(total["ttft_ms"]); d["p50"] != 20.0 {
		t.Errorf("ttft %v", d)
	}
	models := arr(body["models"])
	if len(models) != 2 || obj(models[0])["model"] != "gpt-4o" || obj(models[0])["calls"] != 2.0 {
		t.Errorf("models %v", models)
	}
	if _, body := call("GET", "/api/genai/stats?project=none"); obj(obj(body["total"])["ttft_ms"])["p50"] != nil || len(arr(body["models"])) != 0 {
		t.Errorf("no calls: %v", body)
	}

	// Read as absent, a project that cannot be decoded would delete all calls.
	for _, q := range []string{"project=%zz", "project=a;b"} {
		if code, _ := call("DELETE", "/api/genai/calls?"+q); code != 400 {
			t.Errorf("delete %s: %d, want 400", q, code)
		}
	}
	if _, body := call("GET", "/api/genai/calls"); obj(body["meta"])["total"] != 3.0 {
		t.Errorf("after the refused deletes: %v", body["meta"])
	}
	call("DELETE", "/api/genai/calls?project=blog")
	if _, body := call("GET", "/api/genai/calls"); obj(body["meta"])["total"] != 2.0 {
		t.Errorf("after the project's delete: %v", body["meta"])
	}
	call("DELETE", "/api/genai/calls")
	if _, body := call("GET", "/api/genai/calls"); obj(body["meta"])["total"] != 0.0 || body["data"] == nil {
		t.Errorf("after the delete: %v", body)
	}
}

func TestMCPTools(t *testing.T) {
	m, _ := apiEnv(t)
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	m.RegisterMCPTools(server)
	ct, st := sdkmcp.NewInMemoryTransports()
	ss, err := server.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "c", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(name string, args map[string]any) (object, string, bool) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		text := res.Content[0].(*sdkmcp.TextContent).Text
		var out object
		_ = json.Unmarshal([]byte(text), &out)
		return out, text, !res.IsError
	}

	list, _, _ := call("genai_calls_list", map[string]any{"query": "100%", "project": "shop"})
	rows := arr(list["data"])
	if len(rows) != 1 || obj(rows[0])["span_id"] != "b" {
		t.Fatalf("genai_calls_list = %v", list)
	}
	if one, text, ok := call("genai_call_get", map[string]any{"id": obj(rows[0])["id"]}); !ok || len(arr(one["output"])) != 1 || !strings.Contains(text, "<b>100%</b>") {
		t.Errorf("genai_call_get = %s", text)
	}
	if _, text, ok := call("genai_call_get", map[string]any{"id": "nope"}); ok || !strings.Contains(text, "not found") {
		t.Errorf("unknown id: %s", text)
	}
	if s, _, _ := call("genai_stats", map[string]any{"errors": true}); obj(s["total"])["calls"] != 1.0 {
		t.Errorf("genai_stats = %v", s)
	}
}
