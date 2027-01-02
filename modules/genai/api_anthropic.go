package genai

// Anthropic Messages.
type anthropicMessages struct {
	usage  object
	blocks map[int]*anthropicBlock
	done   bool
}

type anthropicBlock struct {
	start object
	text  string // text, thinking or the tool input's JSON
}

func (p *anthropicMessages) request(c *Call, body object) {
	c.Stream = boolean(body["stream"])
	if parts := anthropicContent(body["system"]); len(parts) > 0 {
		c.Detail.Messages = append(c.Detail.Messages, Message{Role: "system", Parts: parts})
	}
	for _, e := range arr(body["messages"]) {
		m := obj(e)
		role, parts := str(m["role"]), anthropicContent(m["content"])
		// Tool results come inside a user turn; they are the tool's.
		var results, rest []Part
		for _, part := range parts {
			if role == "user" && part.Type == PartToolResponse {
				results = append(results, part)
			} else {
				rest = append(rest, part)
			}
		}
		if len(results) > 0 {
			c.Detail.Messages = append(c.Detail.Messages, Message{Role: "tool", Parts: results})
		}
		if len(rest) > 0 || len(results) == 0 {
			c.Detail.Messages = append(c.Detail.Messages, Message{Role: role, Parts: rest})
		}
	}
	for _, e := range arr(body["tools"]) {
		o := obj(e)
		c.Detail.Tools = append(c.Detail.Tools, Tool{
			Type: str(o["type"]), Name: str(o["name"]), Description: str(o["description"]), Parameters: o["input_schema"],
		})
	}
	c.Detail.Params = params(body, "max_tokens", "temperature", "top_p", "top_k", "stop_sequences", "thinking",
		"output_config", "tool_choice", "service_tier", "speed", "container")
	// Claude Code sends the history once, then only what is new after an answer.
	if previous := str(obj(body["thread"])["previous_message_id"]); previous != "" {
		c.Detail.Params["previous_message_id"] = previous
	}
}

func anthropicContent(v any) []Part {
	if s, ok := v.(string); ok {
		if s == "" {
			return nil
		}
		return []Part{{Type: PartText, Content: s}}
	}
	var out []Part
	for _, e := range arr(v) {
		out = append(out, anthropicPart(obj(e)))
	}
	return out
}

func anthropicPart(o object) Part {
	switch t := str(o["type"]); t {
	case "text":
		return Part{Type: PartText, Content: str(o["text"])}
	case "thinking":
		return Part{Type: PartReasoning, Content: str(o["thinking"])}
	case "redacted_thinking":
		return Part{Type: PartReasoning}
	case "tool_use", "server_tool_use", "mcp_tool_use":
		return Part{Type: PartToolCall, ID: str(o["id"]), Name: str(o["name"]), Arguments: o["input"]}
	case "image", "document":
		src := obj(o["source"])
		var p Part
		switch str(src["type"]) {
		case "url":
			p = mediaPart(t, str(src["url"]))
		case "file":
			p = Part{Type: PartFile, Modality: t, FileID: str(src["file_id"])}
		case "text":
			p = Part{Type: PartText, Content: str(src["data"])}
		default:
			p = Part{Type: PartBlob, Modality: t, MimeType: str(src["media_type"]), Size: base64Size(str(src["data"]))}
		}
		p.Name = str(o["title"])
		return p
	default:
		if id := str(o["tool_use_id"]); id != "" { // tool_result, web_search_tool_result…
			var res any = o["content"]
			if parts := anthropicContent(o["content"]); len(parts) == 1 && parts[0].Type == PartText {
				res = parts[0].Content
			} else if t == "tool_result" && len(parts) > 0 {
				res = parts
			}
			return Part{Type: PartToolResponse, ID: id, Response: res}
		}
		return Part{Type: first(t, "unknown"), Content: jsonText(o)}
	}
}

func (p *anthropicMessages) response(c *Call, body object) {
	p.done = true
	p.meta(c, body)
	c.FinishReason = str(body["stop_reason"])
	c.Detail.Output = []Message{{Role: "assistant", Parts: anthropicContent(body["content"]), FinishReason: c.FinishReason}}
	p.count(c)
}

func (p *anthropicMessages) meta(c *Call, msg object) {
	c.ResponseID = first(str(msg["id"]), c.ResponseID)
	c.Model = first(str(msg["model"]), c.Model)
	p.addUsage(obj(msg["usage"]))
}

// addUsage merges the counts of message_start with the running totals of
// message_delta, which may leave some out.
func (p *anthropicMessages) addUsage(u object) {
	if p.usage == nil && u != nil {
		p.usage = object{}
	}
	for k, v := range u {
		if v != nil {
			p.usage[k] = v
		}
	}
}

// count: Anthropic's input_tokens are the ones after the cache.
func (p *anthropicMessages) count(c *Call) {
	u := p.usage
	if u == nil {
		return
	}
	c.Cached = count(u["cache_read_input_tokens"])
	c.CacheWrite = count(u["cache_creation_input_tokens"])
	c.Input = sum(count(u["input_tokens"]), c.Cached, c.CacheWrite)
	c.Output = count(u["output_tokens"])
	c.Reasoning = count(obj(u["output_tokens_details"])["thinking_tokens"])
	c.cacheWrite1h = val(count(obj(u["cache_creation"])["ephemeral_1h_input_tokens"]))
	c.serviceTier = str(u["service_tier"])
	c.fast = str(u["speed"]) == "fast"
}

func (p *anthropicMessages) event(c *Call, name string, data object) bool {
	switch first(str(data["type"]), name) {
	case "message_start":
		p.meta(c, obj(data["message"]))
	case "content_block_start":
		if p.blocks == nil {
			p.blocks = map[int]*anthropicBlock{}
		}
		b := &anthropicBlock{start: obj(data["content_block"])}
		p.blocks[int(val(count(data["index"])))] = b
		return str(b.start["name"]) != ""
	case "content_block_delta":
		b := p.blocks[int(val(count(data["index"])))]
		if b == nil {
			return false
		}
		d := obj(data["delta"])
		text := first(str(d["text"]), str(d["thinking"]), str(d["partial_json"]))
		b.text += text
		return text != ""
	case "message_delta":
		c.FinishReason = first(str(obj(data["delta"])["stop_reason"]), c.FinishReason)
		p.addUsage(obj(data["usage"]))
	case "message_stop":
		p.done = true
	case "error":
		c.Error = first(errorText(data), "error")
	}
	return false
}

func (p *anthropicMessages) end(c *Call) (complete bool) {
	m := Message{Role: "assistant", FinishReason: c.FinishReason}
	for _, i := range sortedKeys(p.blocks) {
		b := p.blocks[i]
		part := anthropicPart(b.start)
		if b.text != "" {
			if part.Type == PartToolCall {
				part.Arguments = jsonValue(b.text)
			} else {
				part.Content += b.text
			}
		}
		m.Parts = append(m.Parts, part)
	}
	if len(m.Parts) > 0 {
		c.Detail.Output = []Message{m}
	}
	p.count(c)
	return p.done
}
