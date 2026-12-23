package genai

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type filterInput struct {
	Project        string `json:"project,omitempty" jsonschema:"Project key. Calls through the HTTP proxy are in default unless a span gave them a project"`
	Provider       string `json:"provider,omitempty" jsonschema:"openai, anthropic, gemini, ollama, azure, groq, mistral, deepseek, xai, openrouter, openai-compatible…"`
	Model          string `json:"model,omitempty" jsonschema:"Exact model name, requested or answered"`
	TraceID        string `json:"trace_id,omitempty" jsonschema:"Only calls of this trace"`
	ConversationID string `json:"conversation_id,omitempty" jsonschema:"Only calls of this conversation (gen_ai.conversation.id)"`
	Service        string `json:"service,omitempty" jsonschema:"Only calls of this service (spans only)"`
	Window         string `json:"window,omitempty" jsonschema:"Only calls started within this period: 15m, 1h, 24h, 7d"`
	Errors         bool   `json:"errors,omitempty" jsonschema:"Only failed calls"`
}

func (in filterInput) query() url.Values {
	q := url.Values{}
	for k, v := range map[string]string{
		"project": in.Project, "provider": in.Provider, "model": in.Model, "trace_id": in.TraceID,
		"conversation_id": in.ConversationID, "service": in.Service, "window": in.Window,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if in.Errors {
		q.Set("has_error", "true")
	}
	return q
}

type listInput struct {
	filterInput
	Query string `json:"query,omitempty" jsonschema:"Only calls whose conversation or error contains this text"`
	Limit int    `json:"limit,omitempty" jsonschema:"Calls to return (default 20, max 500)"`
}

type getInput struct {
	ID string `json:"id" jsonschema:"The call's id, from genai_calls_list"`
}

// RegisterMCPTools adds the genai_* tools, all of them reads.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "genai_calls_list",
		Description: "Calls the app made to language models (OpenAI, Anthropic, Gemini, Ollama and compatible servers), newest first, " +
			"seen through the HTTP proxy or gen_ai spans. Each has its model, the start of the prompt and of the answer, tokens, " +
			"estimated cost in USD, duration, time to the first token (ttft_ms), number of tool calls and error. " +
			"null tokens or cost: not known. Call genai_call_get for the whole conversation.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in listInput) (*sdkmcp.CallToolResult, any, error) {
		q := in.query()
		if in.Query != "" {
			q.Set("q", in.Query)
		}
		if in.Limit <= 0 {
			in.Limit = 20
		}
		q.Set("limit", strconv.Itoa(in.Limit))
		res, err := listCalls(ctx, m.db, q)
		return toolResult(res, err)
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "genai_call_get",
		Description: "One language model call with its conversation: system prompt and messages sent, tool definitions, request settings, " +
			"the answer with its reasoning and tool calls, tokens, cost, timing and error. Images and files are described, their bytes are not kept.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in getInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := getCall(ctx, m.db, in.ID)
		return toolResult(res, err)
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "genai_stats",
		Description: "Totals of language model calls, overall and by model: calls, errors, tokens, estimated cost in USD, p50 and p95 of duration " +
			"and time to the first token. Filter by trace_id or conversation_id to see what one request or one agent run cost. " +
			"unpriced_calls are not in the cost, which is null when no call has a price; untokened_calls are not in the tokens.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in filterInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := stats(ctx, m.db, in.query())
		return toolResult(res, err)
	})
}

func toolResult(v any, err error) (*sdkmcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // code in a conversation stays readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, nil, err
	}
	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: b.String()}}}, nil, nil
}
