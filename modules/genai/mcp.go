package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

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
	ChatID         string `json:"chat_id,omitempty" jsonschema:"Only calls of this chat, from genai_chats_list"`
	Errors         bool   `json:"errors,omitempty" jsonschema:"Only failed calls"`
}

func (in filterInput) query() url.Values {
	q := url.Values{}
	for k, v := range map[string]string{
		"project": in.Project, "provider": in.Provider, "model": in.Model, "trace_id": in.TraceID,
		"conversation_id": in.ConversationID, "service": in.Service, "window": in.Window, "chat_id": in.ChatID,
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

type chatInput struct {
	ID     string `json:"id" jsonschema:"The chat's id from genai_chats_list, or the id of any of its calls"`
	Offset int    `json:"offset,omitempty" jsonschema:"First call to return, 0 is the oldest"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Calls to return (default 50, max 200)"`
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
		Name: "genai_chats_list",
		Description: "Chats and agent runs: the calls to language models that continue each other, as one entry, the last active first. " +
			"Each has how it began, the last answer, number of calls and errors, models, tokens, cost and time. The filters take a chat " +
			"when one of its calls matches (matched_calls). Call genai_chat_get for the conversation.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in listInput) (*sdkmcp.CallToolResult, any, error) {
		q := in.query()
		if in.Query != "" {
			q.Set("q", in.Query)
		}
		if in.Limit <= 0 {
			in.Limit = 20
		}
		q.Set("limit", strconv.Itoa(in.Limit))
		res, err := listChats(ctx, m.db, q)
		return toolResult(res, err)
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "genai_chat_get",
		Description: "One chat as a conversation, call by call, oldest first: each call has only what is new in it (new_messages, then output) and " +
			"its link: first, next, retry (the same request again) or fork (another continuation of parent_id). meta.total is the number of calls; " +
			"use offset for the next ones. Settings and tool definitions of a call: genai_call_get.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in chatInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := chatConversation(ctx, m.db, in)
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

// chatConversation puts the calls of a chat and their messages together.
func chatConversation(ctx context.Context, db *sql.DB, in chatInput) (map[string]any, error) {
	ch, err := getChat(ctx, db, in.ID)
	if err != nil {
		return nil, err
	}
	q := url.Values{"offset": {strconv.Itoa(in.Offset)}}
	if in.Limit > 0 {
		q.Set("limit", strconv.Itoa(in.Limit))
	}
	res, err := getMessages(ctx, db, ch, q)
	if err != nil {
		return nil, err
	}
	type entry struct {
		CallID    string    `json:"call_id"`
		ParentID  string    `json:"parent_id"`
		Link      string    `json:"link"`
		Model     string    `json:"model"`
		StartedAt time.Time `json:"started_at"`
		Error     string    `json:"error,omitempty"`
		turn
	}
	entries := []entry{}
	for _, m := range res["data"].([]chatMessages) {
		t := ch.Turns[ch.index[m.CallID]]
		entries = append(entries, entry{m.CallID, t.ParentID, t.Link, t.Model, t.StartedAt, t.Error, m.turn})
	}
	return map[string]any{"chat": ch.chatSummary, "conversation": entries, "meta": res["meta"]}, nil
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
