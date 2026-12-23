package genai

import (
	"strings"
	"time"
)

// Call is one request to a language model with its answer, whatever API or
// SDK it came from.
type Call struct {
	ID     string `json:"id"`
	Source string `json:"source"` // SourceProxy or SourceSpan
	// EventUUID is the HTTP dump of a proxied call.
	EventUUID      string `json:"event_uuid"`
	TraceID        string `json:"trace_id"`
	SpanID         string `json:"span_id"`
	ConversationID string `json:"conversation_id"`
	ResponseID     string `json:"response_id"`
	Project        string `json:"project"`
	Service        string `json:"service"`

	Provider     string `json:"provider"`
	API          string `json:"api"` // chat, responses, messages, generate_content, ollama; a span's operation name
	Host         string `json:"host"`
	Model        string `json:"model"` // the model that answered, else the requested one
	RequestModel string `json:"request_model"`
	Stream       bool   `json:"stream"`

	StatusCode   int    `json:"status_code"` // 0: no HTTP answer, or a span
	Error        string `json:"error"`
	FinishReason string `json:"finish_reason"`

	Usage
	// CostUSD is an estimate from the price list; null when the price or the
	// token counts are not known.
	CostUSD *float64 `json:"cost_usd"`

	StartedAt  time.Time `json:"started_at"`
	DurationMs int64     `json:"duration_ms"`
	// TTFTMs is the time to the first output token of a streamed answer.
	TTFTMs    *int64 `json:"ttft_ms"`
	ToolCalls int    `json:"tool_calls"` // tool calls in the answer

	Prompt string `json:"prompt"` // start of the last user message
	Answer string `json:"answer"` // start of the answer's text

	// ChatID is the chat the call belongs to, named by one of its calls.
	ChatID string `json:"chat_id"`
	// ParentID is the call this one continues, empty when it is not known.
	ParentID string `json:"parent_id"`

	Detail Detail `json:"-"`

	// serviceTier and fast change the price of the tokens.
	serviceTier string
	fast        bool
	// partial: the answer was cut, its token counts are not final.
	partial bool

	history history
	// knownMessages is how many of the messages the parent has already.
	knownMessages int
	// serverHistory: the provider keeps the chat, the messages are only the new
	// ones (OpenAI's conversation).
	serverHistory bool
}

// Usage counts tokens the way the OpenTelemetry conventions do: Input includes
// Cached and CacheWrite, Output includes Reasoning. Null: not reported.
type Usage struct {
	Input      *int64 `json:"input_tokens"`
	Output     *int64 `json:"output_tokens"`
	Cached     *int64 `json:"cached_tokens"`
	CacheWrite *int64 `json:"cache_write_tokens"`
	Reasoning  *int64 `json:"reasoning_tokens"`

	// cacheWrite1h is the part of CacheWrite kept for an hour (Anthropic),
	// which costs more.
	cacheWrite1h int64
}

// Detail is the conversation of a call, in the message format of the
// OpenTelemetry GenAI conventions.
type Detail struct {
	// Messages are what was sent, the system prompt first.
	Messages []Message `json:"messages"`
	Output   []Message `json:"output"`
	Tools    []Tool    `json:"tools"`
	// Params are the request's other settings: temperature, max_tokens…
	Params map[string]any `json:"params"`
	// OmittedMessages counts messages left out of a very long conversation,
	// after the system prompt.
	OmittedMessages int `json:"omitted_messages"`
	// Truncated: the exchange was larger than what is captured.
	Truncated bool `json:"truncated"`
}

// Message is one turn.
type Message struct {
	Role         string `json:"role"` // system, user, assistant, tool
	Parts        []Part `json:"parts"`
	FinishReason string `json:"finish_reason,omitempty"`
}

// Part types.
const (
	PartText         = "text"
	PartReasoning    = "reasoning"
	PartToolCall     = "tool_call"
	PartToolResponse = "tool_call_response"
	PartBlob         = "blob" // inline media; its bytes are not kept
	PartURI          = "uri"
	PartFile         = "file"
)

// Part is a piece of a message.
type Part struct {
	Type    string `json:"type"`
	Content string `json:"content,omitempty"`

	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments any    `json:"arguments,omitempty"`
	Response  any    `json:"response,omitempty"`

	Modality string `json:"modality,omitempty"` // image, audio, video, document
	MimeType string `json:"mime_type,omitempty"`
	URI      string `json:"uri,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Size     int    `json:"size,omitempty"` // bytes of a blob

	Truncated bool `json:"truncated,omitempty"`
}

// Tool is a tool the model may call.
type Tool struct {
	Type        string `json:"type,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

// What is stored of a conversation. Agents send the whole history with every
// call, so it is bounded.
const (
	maxPartText   = 64 << 10
	maxDetailText = 1 << 20
	previewRunes  = 200
)

// finalize fills what follows from the conversation and bounds its size.
func (c *Call) finalize() {
	c.Detail.Messages = systemFirst(c.Detail.Messages)
	if c.Model == "" {
		c.Model = c.RequestModel
	}
	c.ToolCalls = 0
	for _, m := range c.Detail.Output {
		for _, p := range m.Parts {
			if p.Type == PartToolCall {
				c.ToolCalls++
			}
		}
	}
	for i := len(c.Detail.Messages) - 1; i >= 0; i-- {
		if m := c.Detail.Messages[i]; m.Role == "user" {
			if c.Prompt = preview(messageText(m)); c.Prompt != "" {
				break
			}
		}
	}
	for _, m := range c.Detail.Output {
		if c.Answer = preview(messageText(m)); c.Answer != "" {
			break
		}
	}
	c.readHistory()
	c.Detail.bound()
}

// systemFirst names OpenAI's "developer" role system, like the other APIs.
func systemFirst(msgs []Message) []Message {
	for i := range msgs {
		if msgs[i].Role == "developer" {
			msgs[i].Role = "system"
		}
	}
	return msgs
}

// bound cuts long texts and, in a very long conversation, leaves out the
// oldest messages after the system prompt.
func (d *Detail) bound() {
	size := func(m *Message) int {
		n := 0
		for i := range m.Parts {
			p := &m.Parts[i]
			if cut, ok := cutText(p.Content, maxPartText); ok {
				p.Content, p.Truncated = cut, true
			}
			p.Arguments = boundValue(p.Arguments, &p.Truncated)
			p.Response = boundValue(p.Response, &p.Truncated)
			n += len(p.Content) + valueSize(p.Arguments) + valueSize(p.Response)
		}
		return n
	}
	for i := range d.Output {
		size(&d.Output[i])
	}
	system := 0
	for system < len(d.Messages) && d.Messages[system].Role == "system" {
		size(&d.Messages[system])
		system++
	}
	total, keep := 0, len(d.Messages)
	for keep > system {
		total += size(&d.Messages[keep-1])
		if total > maxDetailText && keep < len(d.Messages) {
			break
		}
		keep--
	}
	if n := keep - system; n > 0 {
		d.OmittedMessages = n
		d.Messages = append(d.Messages[:system:system], d.Messages[keep:]...)
	}
}

func boundValue(v any, truncated *bool) any {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		if cut, ok := cutText(s, maxPartText); ok {
			*truncated = true
			return cut
		}
		return v
	}
	if s := jsonText(v); len(s) > maxPartText {
		*truncated = true
		cut, _ := cutText(s, maxPartText)
		return cut
	}
	return v
}

func valueSize(v any) int {
	switch t := v.(type) {
	case nil:
		return 0
	case string:
		return len(t)
	}
	return len(jsonText(v))
}

// cutText cuts s to limit bytes on a rune boundary.
func cutText(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	return strings.ToValidUTF8(s[:limit], ""), true
}

func messageText(m Message) string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Type == PartText && p.Content != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(p.Content)
			if b.Len() > 8*previewRunes {
				break
			}
		}
	}
	return b.String()
}

// preview is the start of a text on one line.
func preview(s string) string {
	s, _ = cutText(s, 16*previewRunes)
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > previewRunes {
		return string(r[:previewRunes]) + "…"
	}
	return string(r)
}
