package genai

// Ollama's own API: /api/chat and /api/generate, streamed as JSON lines.
type ollama struct {
	msg  Message
	done bool
}

func (p *ollama) request(c *Call, body object) {
	// Ollama streams unless told not to.
	c.Stream = body["stream"] == nil || boolean(body["stream"])
	if s := str(body["system"]); s != "" {
		c.Detail.Messages = append(c.Detail.Messages, Message{Role: "system", Parts: []Part{{Type: PartText, Content: s}}})
	}
	if s, ok := body["prompt"].(string); ok {
		m := Message{Role: "user", Parts: []Part{{Type: PartText, Content: s}}}
		m.Parts = append(m.Parts, ollamaImages(body["images"])...)
		c.Detail.Messages = append(c.Detail.Messages, m)
	}
	for _, e := range arr(body["messages"]) {
		c.Detail.Messages = append(c.Detail.Messages, ollamaMessage(obj(e)))
	}
	c.Detail.Tools = openAITools(body["tools"])
	c.Detail.Params = params(body, "format", "think", "keep_alive")
	for k, v := range obj(body["options"]) {
		c.Detail.Params[k] = v
	}
}

func ollamaMessage(o object) Message {
	m := Message{Role: str(o["role"])}
	if t := str(o["thinking"]); t != "" {
		m.Parts = append(m.Parts, Part{Type: PartReasoning, Content: t})
	}
	if m.Role == "tool" {
		m.Parts = append(m.Parts, Part{Type: PartToolResponse, ID: str(o["tool_call_id"]), Name: str(o["tool_name"]), Response: str(o["content"])})
		return m
	}
	if t := str(o["content"]); t != "" {
		m.Parts = append(m.Parts, Part{Type: PartText, Content: t})
	}
	m.Parts = append(m.Parts, ollamaImages(o["images"])...)
	for _, t := range arr(o["tool_calls"]) {
		m.Parts = append(m.Parts, chatToolCall(obj(t)))
	}
	return m
}

func ollamaImages(v any) []Part {
	var out []Part
	for _, e := range arr(v) {
		out = append(out, Part{Type: PartBlob, Modality: "image", Size: base64Size(str(e))})
	}
	return out
}

func (p *ollama) response(c *Call, body object) {
	p.event(c, "", body)
	p.end(c)
}

func (p *ollama) event(c *Call, _ string, data object) bool {
	if data["error"] != nil {
		c.Error = first(errorText(data), "error")
		return false
	}
	c.Model = first(str(data["model"]), c.Model)
	chunk := obj(data["message"])
	if chunk == nil { // /api/generate
		chunk = object{"content": data["response"], "thinking": data["thinking"], "tool_calls": data["tool_calls"]}
	}
	parts := ollamaMessage(chunk).Parts
	for _, part := range parts {
		if n := len(p.msg.Parts); n > 0 && part.Type != PartToolCall && p.msg.Parts[n-1].Type == part.Type {
			p.msg.Parts[n-1].Content += part.Content
			continue
		}
		p.msg.Parts = append(p.msg.Parts, part)
	}
	if boolean(data["done"]) {
		p.done = true
		c.FinishReason = first(str(data["done_reason"]), "stop")
		c.Input = count(data["prompt_eval_count"])
		c.Cached = count(data["prompt_eval_cached_count"])
		c.Output = count(data["eval_count"])
	}
	return len(parts) > 0
}

func (p *ollama) end(c *Call) (complete bool) {
	if len(p.msg.Parts) > 0 {
		p.msg.Role, p.msg.FinishReason = "assistant", c.FinishReason
		c.Detail.Output = []Message{p.msg}
	}
	return p.done
}
