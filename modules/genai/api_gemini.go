package genai

// Google Gemini generateContent and streamGenerateContent.
type gemini struct {
	finish string
}

func (p *gemini) request(c *Call, body object) {
	if parts := geminiParts(get(body, "systemInstruction", "system_instruction")); len(parts) > 0 {
		c.Detail.Messages = append(c.Detail.Messages, Message{Role: "system", Parts: parts})
	}
	for _, e := range arr(body["contents"]) {
		o := obj(e)
		m := Message{Role: geminiRole(str(o["role"])), Parts: geminiParts(o)}
		if len(m.Parts) > 0 && m.Parts[0].Type == PartToolResponse {
			m.Role = "tool"
		}
		c.Detail.Messages = append(c.Detail.Messages, m)
	}
	for _, e := range arr(body["tools"]) {
		o := obj(e)
		decls := arr(get(o, "functionDeclarations", "function_declarations"))
		for _, d := range decls {
			f := obj(d)
			c.Detail.Tools = append(c.Detail.Tools, Tool{
				Type: "function", Name: str(f["name"]), Description: str(f["description"]),
				Parameters: get(f, "parameters", "parametersJsonSchema", "parameters_json_schema"),
			})
		}
		if decls == nil { // built-in: {"googleSearch":{}}
			for name := range o {
				c.Detail.Tools = append(c.Detail.Tools, Tool{Type: name, Name: name})
			}
		}
	}
	c.Detail.Params = object{}
	for k, v := range obj(get(body, "generationConfig", "generation_config")) {
		c.Detail.Params[k] = v
	}
	if v := get(body, "toolConfig", "tool_config"); v != nil {
		c.Detail.Params["toolConfig"] = v
	}
}

// get reads a field under its JSON name or its proto name: Gemini takes both.
func get(o object, names ...string) any {
	for _, n := range names {
		if v, ok := o[n]; ok {
			return v
		}
	}
	return nil
}

func geminiRole(r string) string {
	switch r {
	case "model":
		return "assistant"
	case "function":
		return "tool"
	}
	return first(r, "user")
}

func geminiParts(content any) []Part {
	if s := str(content); s != "" {
		return []Part{{Type: PartText, Content: s}}
	}
	var out []Part
	for _, e := range arr(obj(content)["parts"]) {
		o := obj(e)
		call := obj(get(o, "functionCall", "function_call"))
		res := obj(get(o, "functionResponse", "function_response"))
		blob := obj(get(o, "inlineData", "inline_data"))
		file := obj(get(o, "fileData", "file_data"))
		switch {
		case call != nil:
			out = append(out, Part{Type: PartToolCall, ID: str(call["id"]), Name: str(call["name"]), Arguments: call["args"]})
		case res != nil:
			out = append(out, Part{Type: PartToolResponse, ID: str(res["id"]), Name: str(res["name"]), Response: res["response"]})
		case blob != nil:
			out = append(out, blobPart(str(get(blob, "mimeType", "mime_type")), str(blob["data"])))
		case file != nil:
			mime := str(get(file, "mimeType", "mime_type"))
			out = append(out, Part{Type: PartURI, Modality: modalityOf(mime), MimeType: mime, URI: str(get(file, "fileUri", "file_uri"))})
		case o["text"] != nil:
			t := PartText
			if boolean(o["thought"]) {
				t = PartReasoning
			}
			out = append(out, Part{Type: t, Content: str(o["text"])})
		default:
			out = append(out, Part{Type: "unknown", Content: jsonText(o)})
		}
	}
	return out
}

func (p *gemini) response(c *Call, body object) {
	p.event(c, "", body)
	p.end(c)
}

// event adds a chunk: a streamed answer is a row of partial responses.
func (p *gemini) event(c *Call, _ string, data object) bool {
	if data["error"] != nil {
		c.Error = first(errorText(data), "error")
		return false
	}
	c.ResponseID = first(str(data["responseId"]), c.ResponseID)
	c.Model = first(str(data["modelVersion"]), c.Model)
	if r := str(obj(data["promptFeedback"])["blockReason"]); r != "" {
		p.finish = r
	}
	hasOutput := false
	for _, e := range arr(data["candidates"]) {
		o := obj(e)
		i := int(val(count(o["index"])))
		for len(c.Detail.Output) <= i && i < 16 {
			c.Detail.Output = append(c.Detail.Output, Message{Role: "assistant"})
		}
		if i >= len(c.Detail.Output) {
			continue
		}
		m := &c.Detail.Output[i]
		for _, part := range geminiParts(o["content"]) {
			hasOutput = hasOutput || part.Type != PartText && part.Type != PartReasoning || part.Content != ""
			if n := len(m.Parts); n > 0 && m.Parts[n-1].Type == part.Type && (part.Type == PartText || part.Type == PartReasoning) {
				m.Parts[n-1].Content += part.Content
				continue
			}
			m.Parts = append(m.Parts, part)
		}
		if r := str(o["finishReason"]); r != "" {
			m.FinishReason, p.finish = r, r
		}
	}
	if u := obj(data["usageMetadata"]); u != nil {
		c.Input = sum(count(u["promptTokenCount"]), count(u["toolUsePromptTokenCount"]))
		c.Cached = count(u["cachedContentTokenCount"])
		c.Reasoning = count(u["thoughtsTokenCount"])
		c.Output = sum(count(u["candidatesTokenCount"]), c.Reasoning)
		c.serviceTier = str(u["serviceTier"])
	}
	return hasOutput
}

func (p *gemini) end(c *Call) (complete bool) {
	c.FinishReason = p.finish
	return p.finish != ""
}
