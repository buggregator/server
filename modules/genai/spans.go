package genai

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/modules/sentry"
)

// Spans of AI SDKs (Sentry's AI integrations, OpenTelemetry instrumentations,
// OpenLLMetry) follow the gen_ai.* conventions, which have been renamed several
// times: each value is looked up under its current name, then the older ones.

// callOperations are the span operations that are one model call. Agent,
// workflow and tool spans are not: an agent's span repeats the token totals of
// the calls inside it.
var callOperations = map[string]bool{
	"chat": true, "generate_content": true, "text_completion": true, "responses": true,
	"completion": true, "messages": true, "message": true,
	"generate_text": true, "stream_text": true, "generate_object": true, "stream_object": true,
}

// spanProviders maps provider names of the conventions to the short ones used
// for proxied calls.
var spanProviders = map[string]string{
	"gcp.gemini": "gemini", "gcp.gen_ai": "gemini", "google": "gemini", "google_genai": "gemini",
	"google.generativeai": "gemini", "google.generative-ai": "gemini",
	"gcp.vertex_ai": "vertex", "vertex_ai": "vertex", "google.vertex": "vertex",
	"azure.ai.openai": "azure", "azure.ai.inference": "azure", "az.ai.openai": "azure", "az.ai.inference": "azure", "azure_openai": "azure",
	"x_ai": "xai", "mistral_ai": "mistral", "mistralai": "mistral",
	"openai.chat": "openai", "openai.responses": "openai", "anthropic.messages": "anthropic",
}

type attributes map[string]any

func (a attributes) get(keys ...string) any {
	for _, k := range keys {
		if v, ok := a[k]; ok && v != nil && v != "" {
			return v
		}
	}
	return nil
}

func (a attributes) text(keys ...string) string { return str(a.get(keys...)) }

// value reads a structured attribute, also one sent as a JSON text.
func (a attributes) value(keys ...string) any {
	v := a.get(keys...)
	if s, ok := v.(string); ok {
		return jsonValue(s)
	}
	return v
}

// content reads an attribute that is messages, parts or plain text: a list, an
// object with messages or a role, else the text as it came. An answer that is
// itself a number or a JSON object is text.
func (a attributes) content(keys ...string) any {
	v := a.value(keys...)
	switch t := v.(type) {
	case nil, string, []any:
		return v
	case object:
		if t["messages"] != nil || t["role"] != nil {
			return v
		}
	}
	return first(a.text(keys...), jsonText(v))
}

func (m *Module) observeSpans(spans []sentry.ObservedSpan) {
	for i := range spans {
		c := spanCall(&spans[i])
		if c == nil {
			continue
		}
		if err := m.record(c); err != nil {
			slog.Error("genai: failed to store a span's call", "err", err)
		}
	}
}

// spanCall reads a model call from a span; nil when the span is not one.
func spanCall(s *sentry.ObservedSpan) *Call {
	a := attributes(s.Attrs)
	op := a.text("gen_ai.operation.name")
	if op == "" {
		op = a.text("llm.request.type") // OpenLLMetry
	}
	if op == "" {
		if rest, ok := strings.CutPrefix(s.Op, "gen_ai."); ok {
			op = rest
		}
	}
	if kind := a.text("gen_ai.operation.type"); kind != "" && kind != "ai_client" {
		return nil
	}
	if !callOperations[op] {
		return nil
	}

	c := &Call{
		Source: SourceSpan, API: op, TraceID: s.TraceID, SpanID: s.SpanID,
		Project: s.Project, Service: s.Service, StartedAt: s.Start,
		ConversationID: a.text("gen_ai.conversation.id"),
		ResponseID:     a.text("gen_ai.response.id"),
		RequestModel:   a.text("gen_ai.request.model"),
		Model:          a.text("gen_ai.response.model"),
		Stream:         boolean(a.get("gen_ai.request.stream", "gen_ai.response.streaming", "gen_ai.is_streaming", "llm.is_streaming")),
		serviceTier:    a.text("gen_ai.response.service_tier", "openai.response.service_tier", "gen_ai.openai.response.service_tier", "anthropic.response.service_tier"),
	}
	if a.get("otel.kind") != nil { // Sentry SDKs put the app's own machine here
		c.Host = a.text("server.address")
	}
	c.Provider = strings.ToLower(a.text("gen_ai.provider.name", "gen_ai.system"))
	if short, ok := spanProviders[c.Provider]; ok {
		c.Provider = short
	}
	if !s.End.IsZero() && s.End.After(s.Start) {
		c.DurationMs = sentry.RoundMS(s.End.Sub(s.Start))
	}
	if f, ok := float(a.get("gen_ai.response.time_to_first_chunk", "gen_ai.response.time_to_first_token")); ok && f > 0 {
		ms := sentry.RoundMS(time.Duration(f * float64(time.Second)))
		c.TTFTMs = &ms
	}
	if code, ok := float(a.get("http.response.status_code")); ok {
		c.StatusCode = int(code)
	}

	c.Input = count(a.get("gen_ai.usage.input_tokens", "gen_ai.usage.prompt_tokens"))
	c.Output = count(a.get("gen_ai.usage.output_tokens", "gen_ai.usage.completion_tokens"))
	c.Cached = count(a.get("gen_ai.usage.cache_read.input_tokens", "gen_ai.usage.cache_read_input_tokens", "gen_ai.usage.input_tokens.cached"))
	c.CacheWrite = count(a.get("gen_ai.usage.cache_write.input_tokens", "gen_ai.usage.cache_creation.input_tokens",
		"gen_ai.usage.cache_creation_input_tokens", "gen_ai.usage.input_tokens.cache_write"))
	c.Reasoning = count(a.get("gen_ai.usage.reasoning.output_tokens", "gen_ai.usage.output_tokens.reasoning"))
	c.cacheWrite1h = val(count(a.get("anthropic.usage.cache_creation.ephemeral_1h_input_tokens")))
	// Some SDKs still report Anthropic's own input count, without the cache.
	if cache := val(c.Cached) + val(c.CacheWrite); c.Input != nil && *c.Input < cache {
		c.Input = sum(c.Input, c.Cached, c.CacheWrite)
	}
	if usd, ok := float(a.get("gen_ai.cost.total_tokens")); ok {
		c.CostUSD = &usd
	}

	switch r := a.value("gen_ai.response.finish_reasons", "gen_ai.response.finish_reason", "anthropic.message.stop_reason").(type) {
	case string:
		c.FinishReason = r
	case []any:
		if len(r) > 0 {
			c.FinishReason = str(r[0])
		}
	}
	if s.Status != "" && s.Status != "ok" && s.Status != "unset" {
		c.Error = first(a.text("otel.status_description", "error.message", "exception.message"), a.text("error.type"), s.Status)
	}
	spanConversation(c, a)
	return c
}

// spanConversation reads the messages, which SDKs send only when told to
// record prompts.
func spanConversation(c *Call, a attributes) {
	// OTel may put the content on an event of the span instead.
	for _, e := range eventList(a["otel.events"]) {
		if e["name"] == "gen_ai.client.inference.operation.details" {
			for k, v := range obj(e["attributes"]) {
				if a.get(k) == nil {
					a = a.with(k, v)
				}
			}
		}
	}

	d := &c.Detail
	switch sys := a.content("gen_ai.system_instructions", "gen_ai.system.message").(type) {
	case string:
		d.Messages = append(d.Messages, Message{Role: "system", Parts: []Part{{Type: PartText, Content: sys}}})
	case []any:
		d.Messages = append(d.Messages, Message{Role: "system", Parts: spanParts(sys)})
	}
	switch in := a.content("gen_ai.input.messages", "gen_ai.request.messages", "gen_ai.prompt").(type) {
	case string:
		d.Messages = append(d.Messages, Message{Role: "user", Parts: []Part{{Type: PartText, Content: in}}})
	case []any:
		d.Messages = append(d.Messages, spanMessages(in, "user")...)
	case object:
		list := arr(in["messages"])
		if in["role"] != nil {
			list = []any{in}
		}
		d.Messages = append(d.Messages, spanMessages(list, "user")...)
	case nil:
		d.Messages = append(d.Messages, indexedMessages(a, "gen_ai.prompt.", "user")...)
	}

	switch out := a.content("gen_ai.output.messages", "gen_ai.completion").(type) {
	case string:
		d.Output = []Message{{Role: "assistant", Parts: []Part{{Type: PartText, Content: out}}}}
	case []any:
		d.Output = spanMessages(out, "assistant")
	case object:
		d.Output = spanMessages([]any{out}, "assistant")
	case nil:
		if d.Output = indexedMessages(a, "gen_ai.completion.", "assistant"); d.Output == nil {
			d.Output = sentryOutput(a)
		}
	}

	d.Tools = openAITools(a.value("gen_ai.tool.definitions", "gen_ai.request.available_tools"))
	d.Params = object{}
	for k, v := range a {
		name, ok := strings.CutPrefix(k, "gen_ai.request.")
		if ok && name != "model" && name != "messages" && name != "available_tools" && name != "stream" && !strings.HasPrefix(name, "messages.") {
			d.Params[name] = v
		}
	}
}

func (a attributes) with(k string, v any) attributes {
	out := make(attributes, len(a)+1)
	for key, value := range a {
		out[key] = value
	}
	out[k] = v
	return out
}

func eventList(v any) []object {
	switch t := v.(type) {
	case []object:
		return t
	case []any:
		var out []object
		for _, e := range t {
			out = append(out, obj(e))
		}
		return out
	}
	return nil
}

// sentryOutput reads the answer from Sentry's own attributes.
func sentryOutput(a attributes) []Message {
	m := Message{Role: "assistant"}
	switch t := a.content("gen_ai.response.text").(type) {
	case string:
		m.Parts = append(m.Parts, Part{Type: PartText, Content: t})
	case object: // the Python SDK sends OpenAI's message, its nulls as "None"
		if t["content"] != "None" {
			m.Parts = spanMessages([]any{t}, m.Role)[0].Parts
		}
	case []any:
		for _, e := range t {
			m.Parts = append(m.Parts, Part{Type: PartText, Content: first(str(e), str(obj(e)["text"]), str(obj(e)["content"]))})
		}
	}
	for _, e := range arr(a.value("gen_ai.response.tool_calls")) {
		m.Parts = append(m.Parts, spanToolCall(obj(e)))
	}
	if len(m.Parts) == 0 {
		return nil
	}
	return []Message{m}
}

// spanToolCall reads a tool call of any SDK: {name, arguments}, OpenAI's
// {function: {name, arguments}}, the AI SDK's {toolCallId, toolName, input}.
func spanToolCall(o object) Part {
	if obj(o["function"]) != nil {
		return chatToolCall(o)
	}
	args := get(o, "arguments", "input", "args")
	if s, ok := args.(string); ok {
		args = jsonValue(s)
	}
	return Part{
		Type: PartToolCall, ID: first(str(o["id"]), str(o["call_id"]), str(o["toolCallId"])),
		Name: first(str(o["name"]), str(o["toolName"])), Arguments: args,
	}
}

// spanMessages reads messages with OTel's parts, or with a content like the
// providers' own.
func spanMessages(list []any, role string) []Message {
	var out []Message
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, Message{Role: role, Parts: []Part{{Type: PartText, Content: s}}})
			continue
		}
		o := obj(e)
		m := Message{Role: first(str(o["role"]), role), FinishReason: str(o["finish_reason"])}
		switch content := o["content"].(type) {
		case string:
			m.Parts = append(m.Parts, Part{Type: PartText, Content: content})
			if m.Role == "tool" {
				m.Parts = []Part{{Type: PartToolResponse, ID: str(o["tool_call_id"]), Name: str(o["name"]), Response: content}}
			}
		case []any:
			m.Parts = append(m.Parts, spanParts(content)...)
		case object:
			m.Parts = append(m.Parts, Part{
				Type: PartToolResponse, ID: str(content["toolCallId"]), Name: str(content["toolName"]), Response: get(content, "output", "result"),
			})
		}
		m.Parts = append(m.Parts, spanParts(arr(o["parts"]))...)
		for _, t := range arr(o["tool_calls"]) {
			m.Parts = append(m.Parts, spanToolCall(obj(t)))
		}
		out = append(out, m)
	}
	return out
}

func spanParts(list []any) []Part {
	var out []Part
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, Part{Type: PartText, Content: s})
			continue
		}
		o := obj(e)
		switch t := str(o["type"]); t {
		case "", PartText, "input_text", "output_text":
			out = append(out, Part{Type: PartText, Content: first(str(o["content"]), str(o["text"]))})
		case PartReasoning, "thinking":
			out = append(out, Part{Type: PartReasoning, Content: first(str(o["content"]), str(o["text"]), str(o["thinking"]))})
		case PartToolCall, "tool-call", "tool_use", "function_call":
			out = append(out, spanToolCall(o))
		case PartToolResponse, "tool-result", "tool_result":
			out = append(out, Part{
				Type: PartToolResponse, ID: first(str(o["id"]), str(o["toolCallId"]), str(o["tool_use_id"])),
				Name: first(str(o["name"]), str(o["toolName"])), Response: get(o, "response", "result", "output", "content"),
			})
		case PartBlob:
			out = append(out, Part{Type: t, Modality: str(o["modality"]), MimeType: str(o["mime_type"]), Size: base64Size(first(str(o["content"]), str(o["data"])))})
		case PartURI:
			out = append(out, Part{Type: t, Modality: str(o["modality"]), MimeType: str(o["mime_type"]), URI: str(o["uri"])})
		case PartFile:
			out = append(out, Part{Type: t, Modality: str(o["modality"]), MimeType: str(o["mime_type"]), FileID: str(o["file_id"])})
		default: // a provider's own part: image_url, image…
			if part := openAIContent([]any{o}); part[0].Type != t {
				out = append(out, part...)
			} else {
				out = append(out, anthropicPart(o))
			}
		}
	}
	return out
}

// indexedMessages reads OpenLLMetry's flat attributes: gen_ai.prompt.0.role,
// gen_ai.prompt.0.content, gen_ai.completion.0.tool_calls.0.name.
func indexedMessages(a attributes, prefix, role string) []Message {
	var out []Message
	for i := 0; i < 1000; i++ {
		p := prefix + strconv.Itoa(i) + "."
		m := Message{Role: first(a.text(p+"role"), role), FinishReason: a.text(p + "finish_reason")}
		switch content := a.value(p + "content").(type) {
		case nil:
		case []any:
			m.Parts = append(m.Parts, spanParts(content)...)
		case string:
			m.Parts = append(m.Parts, Part{Type: PartText, Content: content})
		default: // an answer that is JSON itself
			m.Parts = append(m.Parts, Part{Type: PartText, Content: a.text(p + "content")})
		}
		for n := 0; n < 100; n++ {
			t := p + "tool_calls." + strconv.Itoa(n) + "."
			name := a.text(t + "name")
			if name == "" {
				break
			}
			m.Parts = append(m.Parts, Part{Type: PartToolCall, ID: a.text(t + "id"), Name: name, Arguments: a.value(t + "arguments")})
		}
		if len(m.Parts) == 0 && a.get(p+"role") == nil {
			break
		}
		if m.Role == "tool" && len(m.Parts) == 1 && m.Parts[0].Type == PartText {
			m.Parts[0] = Part{Type: PartToolResponse, ID: a.text(p + "tool_call_id"), Response: m.Parts[0].Content}
		}
		out = append(out, m)
	}
	return out
}
