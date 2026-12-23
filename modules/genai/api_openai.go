package genai

import (
	"sort"
	"strings"
)

// OpenAI Chat Completions, and the many servers that speak it: Azure, Groq,
// Mistral, DeepSeek, OpenRouter, vLLM, LM Studio, Ollama's /v1.
type openAIChat struct {
	choices map[int]*chatChoice
}

type chatChoice struct {
	role, text, reasoning, refusal, finish string
	tools                                  map[int]*toolCall
}

type toolCall struct{ id, name, args string }

func (p *openAIChat) request(c *Call, body object) {
	c.Stream = boolean(body["stream"])
	for _, m := range arr(body["messages"]) {
		c.Detail.Messages = append(c.Detail.Messages, chatMessage(obj(m)))
	}
	c.Detail.Tools = openAITools(body["tools"])
	c.Detail.Params = params(body, "temperature", "top_p", "max_tokens", "max_completion_tokens", "n", "stop", "seed",
		"presence_penalty", "frequency_penalty", "reasoning_effort", "verbosity", "tool_choice", "parallel_tool_calls",
		"response_format", "service_tier", "stream_options")
}

func chatMessage(m object) Message {
	msg := Message{Role: str(m["role"])}
	if r := first(str(m["reasoning_content"]), str(m["reasoning"])); r != "" {
		msg.Parts = append(msg.Parts, Part{Type: PartReasoning, Content: r})
	}
	if msg.Role == "tool" || msg.Role == "function" {
		msg.Role = "tool"
		msg.Parts = append(msg.Parts, Part{
			Type: PartToolResponse, ID: str(m["tool_call_id"]), Name: str(m["name"]), Response: plainContent(m["content"]),
		})
		return msg
	}
	msg.Parts = append(msg.Parts, openAIContent(m["content"])...)
	if r := str(m["refusal"]); r != "" {
		msg.Parts = append(msg.Parts, Part{Type: PartText, Content: r})
	}
	for _, t := range arr(m["tool_calls"]) {
		msg.Parts = append(msg.Parts, chatToolCall(obj(t)))
	}
	if f := obj(m["function_call"]); f != nil {
		msg.Parts = append(msg.Parts, Part{Type: PartToolCall, Name: str(f["name"]), Arguments: jsonValue(str(f["arguments"]))})
	}
	return msg
}

func chatToolCall(t object) Part {
	if custom := obj(t["custom"]); custom != nil {
		return Part{Type: PartToolCall, ID: str(t["id"]), Name: str(custom["name"]), Arguments: str(custom["input"])}
	}
	f := obj(t["function"])
	args := f["arguments"]
	if s, ok := args.(string); ok {
		args = jsonValue(s)
	}
	return Part{Type: PartToolCall, ID: str(t["id"]), Name: str(f["name"]), Arguments: args}
}

// openAIContent reads a message's content of either API: a text or parts.
func openAIContent(v any) []Part {
	if s, ok := v.(string); ok {
		if s == "" {
			return nil
		}
		return []Part{{Type: PartText, Content: s}}
	}
	var out []Part
	for _, e := range arr(v) {
		o := obj(e)
		switch t := str(o["type"]); t {
		case "text", "input_text", "output_text":
			out = append(out, Part{Type: PartText, Content: str(o["text"])})
		case "refusal":
			out = append(out, Part{Type: PartText, Content: str(o["refusal"])})
		case "image_url", "input_image":
			url := str(o["image_url"])
			if url == "" {
				url = str(obj(o["image_url"])["url"])
			}
			if url == "" {
				out = append(out, Part{Type: PartFile, Modality: "image", FileID: str(o["file_id"])})
				continue
			}
			out = append(out, mediaPart("image", url))
		case "input_audio":
			a := obj(o["input_audio"])
			out = append(out, blobPart("audio/"+str(a["format"]), str(a["data"])))
		case "file", "input_file":
			f := o
			if inner := obj(o["file"]); inner != nil {
				f = inner
			}
			var p Part
			switch data, url := str(f["file_data"]), str(f["file_url"]); {
			case strings.HasPrefix(data, "data:"), url != "":
				p = mediaPart("document", first(data, url))
			case data != "":
				p = Part{Type: PartBlob, Modality: "document", Size: base64Size(data)}
			default:
				p = Part{Type: PartFile, FileID: str(f["file_id"])}
			}
			p.Name = str(f["filename"])
			out = append(out, p)
		default:
			out = append(out, Part{Type: first(t, "unknown"), Content: jsonText(o)})
		}
	}
	return out
}

// plainContent is a tool's result: its text when it is only text.
func plainContent(v any) any {
	parts := arr(v)
	if len(parts) == 0 {
		return v
	}
	var texts []string
	for _, e := range parts {
		o := obj(e)
		switch str(o["type"]) {
		case "text", "input_text", "output_text":
			texts = append(texts, str(o["text"]))
		default:
			return openAIContent(v)
		}
	}
	return strings.Join(texts, "\n")
}

// openAITools reads the tool list of Chat ({function:{name…}}) and of
// Responses ({type, name…}).
func openAITools(v any) []Tool {
	var out []Tool
	for _, e := range arr(v) {
		o := obj(e)
		def := o
		for _, k := range []string{"function", "custom"} {
			if inner := obj(o[k]); inner != nil {
				def = inner
			}
		}
		t := Tool{Type: str(o["type"]), Name: str(def["name"]), Description: str(def["description"]), Parameters: def["parameters"]}
		if t.Name == "" { // built-in: {"type":"web_search"}
			t.Name = first(str(o["server_label"]), t.Type)
		}
		out = append(out, t)
	}
	return out
}

func (p *openAIChat) response(c *Call, body object) {
	openAIMeta(c, body)
	for _, e := range arr(body["choices"]) {
		ch := obj(e)
		m := chatMessage(obj(ch["message"]))
		m.Role = first(m.Role, "assistant")
		m.FinishReason = str(ch["finish_reason"])
		c.Detail.Output = append(c.Detail.Output, m)
		c.FinishReason = first(c.FinishReason, m.FinishReason)
	}
}

// openAIMeta reads what an answer and every stream chunk share.
func openAIMeta(c *Call, body object) {
	c.ResponseID = first(c.ResponseID, str(body["id"]))
	c.Model = first(str(body["model"]), c.Model)
	c.serviceTier = first(str(body["service_tier"]), c.serviceTier)
	u := obj(body["usage"])
	if u == nil {
		u = obj(obj(body["x_groq"])["usage"])
	}
	if u == nil {
		return
	}
	in, out := obj(u["prompt_tokens_details"]), obj(u["completion_tokens_details"])
	c.Input = count(u["prompt_tokens"])
	c.Output = count(u["completion_tokens"])
	c.Cached = count(in["cached_tokens"])
	if c.Cached == nil {
		c.Cached = count(u["prompt_cache_hit_tokens"]) // DeepSeek
	}
	c.CacheWrite = count(in["cache_write_tokens"])
	c.Reasoning = count(out["reasoning_tokens"])
}

func (p *openAIChat) event(c *Call, _ string, data object) bool {
	if e := errorText(data); data["error"] != nil && e != "" {
		c.Error = e
		return false
	}
	openAIMeta(c, data)
	hasOutput := false
	for _, e := range arr(data["choices"]) {
		o := obj(e)
		i := int(val(count(o["index"])))
		if p.choices == nil {
			p.choices = map[int]*chatChoice{}
		}
		ch := p.choices[i]
		if ch == nil {
			ch = &chatChoice{tools: map[int]*toolCall{}}
			p.choices[i] = ch
		}
		ch.finish = first(str(o["finish_reason"]), ch.finish)
		d := obj(o["delta"])
		ch.role = first(ch.role, str(d["role"]))
		text, refusal := str(d["content"]), str(d["refusal"])
		reasoning := first(str(d["reasoning_content"]), str(d["reasoning"]))
		ch.text += text
		ch.refusal += refusal
		ch.reasoning += reasoning
		hasOutput = hasOutput || text+refusal+reasoning != ""
		for n, t := range arr(d["tool_calls"]) {
			to := obj(t)
			idx := n
			if v := count(to["index"]); v != nil {
				idx = int(*v)
			}
			tc := ch.tools[idx]
			if tc == nil {
				tc = &toolCall{}
				ch.tools[idx] = tc
			}
			f := obj(to["function"])
			tc.id = first(tc.id, str(to["id"]))
			tc.name = first(tc.name, str(f["name"]))
			tc.args += str(f["arguments"])
			hasOutput = hasOutput || str(f["name"])+str(f["arguments"]) != ""
		}
	}
	return hasOutput
}

func (p *openAIChat) end(c *Call) (complete bool) {
	for _, i := range sortedKeys(p.choices) {
		ch := p.choices[i]
		m := Message{Role: first(ch.role, "assistant"), FinishReason: ch.finish}
		if ch.reasoning != "" {
			m.Parts = append(m.Parts, Part{Type: PartReasoning, Content: ch.reasoning})
		}
		if t := ch.text + ch.refusal; t != "" {
			m.Parts = append(m.Parts, Part{Type: PartText, Content: t})
		}
		for _, k := range sortedKeys(ch.tools) {
			t := ch.tools[k]
			m.Parts = append(m.Parts, Part{Type: PartToolCall, ID: t.id, Name: t.name, Arguments: jsonValue(t.args)})
		}
		c.Detail.Output = append(c.Detail.Output, m)
		c.FinishReason = first(c.FinishReason, ch.finish)
	}
	return c.FinishReason != ""
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

// OpenAI Responses.
type openAIResponses struct {
	text string // of a stream that never completed
	done bool
}

func (p *openAIResponses) request(c *Call, body object) {
	c.Stream = boolean(body["stream"])
	if s := str(body["instructions"]); s != "" {
		c.Detail.Messages = append(c.Detail.Messages, Message{Role: "system", Parts: []Part{{Type: PartText, Content: s}}})
	}
	if s := str(body["input"]); s != "" {
		c.Detail.Messages = append(c.Detail.Messages, Message{Role: "user", Parts: []Part{{Type: PartText, Content: s}}})
	}
	c.Detail.Messages = append(c.Detail.Messages, responseItems(arr(body["input"]))...)
	c.Detail.Tools = openAITools(body["tools"])
	c.Detail.Params = params(body, "temperature", "top_p", "max_output_tokens", "reasoning", "text", "tool_choice",
		"parallel_tool_calls", "previous_response_id", "truncation", "store", "service_tier", "background")
	switch conv := body["conversation"].(type) {
	case string:
		c.ConversationID = conv
	case object:
		c.ConversationID = str(conv["id"])
	}
	c.serverHistory = c.ConversationID != ""
}

// responseItems reads input or output items. Items of the model that follow
// each other (reasoning, a text, tool calls) are one assistant message.
func responseItems(items []any) []Message {
	var out []Message
	add := func(role string, parts ...Part) {
		if n := len(out); n > 0 && role == "assistant" && out[n-1].Role == role {
			out[n-1].Parts = append(out[n-1].Parts, parts...)
			return
		}
		out = append(out, Message{Role: role, Parts: parts})
	}
	for _, e := range items {
		o := obj(e)
		switch t := str(o["type"]); {
		case t == "message" || (t == "" && o["role"] != nil):
			add(first(str(o["role"]), "assistant"), openAIContent(o["content"])...)
		case t == "reasoning":
			var texts []string
			for _, list := range []any{o["summary"], o["content"]} {
				for _, s := range arr(list) {
					texts = append(texts, str(obj(s)["text"]))
				}
			}
			add("assistant", Part{Type: PartReasoning, Content: strings.Join(texts, "\n")})
		case t == "function_call":
			add("assistant", Part{Type: PartToolCall, ID: first(str(o["call_id"]), str(o["id"])), Name: str(o["name"]), Arguments: jsonValue(str(o["arguments"]))})
		case t == "custom_tool_call":
			add("assistant", Part{Type: PartToolCall, ID: first(str(o["call_id"]), str(o["id"])), Name: str(o["name"]), Arguments: str(o["input"])})
		case strings.HasSuffix(t, "_call_output"):
			add("tool", Part{Type: PartToolResponse, ID: str(o["call_id"]), Response: plainContent(o["output"])})
		case strings.HasSuffix(t, "_call"): // built-in: web_search_call, mcp_call…
			rest := object{}
			for k, v := range o {
				if k != "type" && k != "id" && k != "status" && k != "result" {
					rest[k] = v
				}
			}
			add("assistant", Part{Type: PartToolCall, ID: str(o["id"]), Name: first(str(o["name"]), strings.TrimSuffix(t, "_call")), Arguments: rest})
		default:
			add("assistant", Part{Type: first(t, "unknown"), Content: jsonText(o)})
		}
	}
	return out
}

func (p *openAIResponses) response(c *Call, body object) {
	p.done = true
	c.ResponseID = first(str(body["id"]), c.ResponseID)
	c.Model = first(str(body["model"]), c.Model)
	c.serviceTier = str(body["service_tier"])
	c.Detail.Output = responseItems(arr(body["output"]))
	c.FinishReason = str(body["status"])
	if r := str(obj(body["incomplete_details"])["reason"]); r != "" {
		c.FinishReason = r
	}
	if body["error"] != nil {
		c.Error = first(errorText(body), c.Error)
	}
	if u := obj(body["usage"]); u != nil {
		in, out := obj(u["input_tokens_details"]), obj(u["output_tokens_details"])
		c.Input = count(u["input_tokens"])
		c.Output = count(u["output_tokens"])
		c.Cached = count(in["cached_tokens"])
		c.CacheWrite = count(in["cache_write_tokens"])
		c.Reasoning = count(out["reasoning_tokens"])
	}
}

func (p *openAIResponses) event(c *Call, name string, data object) bool {
	switch t := first(str(data["type"]), name); t {
	case "response.created", "response.in_progress", "response.queued":
		r := obj(data["response"])
		c.ResponseID = first(str(r["id"]), c.ResponseID)
		c.Model = first(str(r["model"]), c.Model)
	case "response.completed", "response.incomplete", "response.failed":
		p.response(c, obj(data["response"]))
	case "error":
		c.Error = first(errorText(data), str(data["message"]), "error")
	case "response.output_text.delta", "response.refusal.delta":
		p.text += str(data["delta"])
		return str(data["delta"]) != ""
	case "response.output_item.added":
		return strings.HasSuffix(str(obj(data["item"])["type"]), "_call")
	default:
		return strings.HasSuffix(t, ".delta") && str(data["delta"]) != ""
	}
	return false
}

func (p *openAIResponses) end(c *Call) (complete bool) {
	if !p.done && p.text != "" {
		c.Detail.Output = []Message{{Role: "assistant", Parts: []Part{{Type: PartText, Content: p.text}}}}
	}
	return p.done
}
