package httpdumps

import (
	"context"
	"fmt"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP tools for the HTTP proxy rules, replay and export. They call the same
// store as the REST API.

type proxyRuleFields struct {
	Name        *string           `json:"name,omitempty" jsonschema:"Short name shown in the UI"`
	Host        *string           `json:"host,omitempty" jsonschema:"Host name; * is any text: api.stripe.com, *.stripe.com, localhost:3000. Empty = every host"`
	Method      *string           `json:"method,omitempty" jsonschema:"GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS or ANY (default ANY)"`
	Path        *string           `json:"path,omitempty" jsonschema:"Exact segments, {name} for one segment, a trailing * for the rest, e.g. /v1/charges/*. Default /*"`
	Conditions  *[]MockCondition  `json:"conditions,omitempty" jsonschema:"Request conditions, all must hold: in (header, body or form), name (header name, JSON body path a.b, items.0.id, or form key as sent, e.g. metadata[order_id]), op (equals by default, not_equals, exists, not_exists), value. [] clears them"`
	Action      *string           `json:"action,omitempty" jsonschema:"respond (default: answer with status, headers and body, the API is not called), pass (the real API answers, use it with delay_ms), reset (drop the connection) or timeout (never answer, the connection is closed after 5 minutes)"`
	Status      *int              `json:"status,omitempty" jsonschema:"For respond: 200-599, default 200. E.g. 500, or 429 with a Retry-After header"`
	Headers     map[string]string `json:"headers,omitempty" jsonschema:"For respond: response headers"`
	Body        *string           `json:"body,omitempty" jsonschema:"For respond: response body, at most 1 MB"`
	Template    *bool             `json:"template,omitempty" jsonschema:"For respond: body and header values are Go templates, the same helpers as mock rules (mock_template_helpers)"`
	Seed        *int64            `json:"seed,omitempty" jsonschema:"Not 0: the same fake data on every request"`
	DelayMs     *int              `json:"delay_ms,omitempty" jsonschema:"Wait before the action, 0-60000 ms"`
	JitterMs    *int              `json:"jitter_ms,omitempty" jsonschema:"Plus a random wait of up to this many ms, 0-60000"`
	Probability *int              `json:"probability,omitempty" jsonschema:"Percent of matching requests the rule acts on, 1-100 (default 100); the others go to the next rule"`
	Enabled     *bool             `json:"enabled,omitempty" jsonschema:"Default true"`
}

func setField[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func (f proxyRuleFields) apply(r *ProxyRule) {
	setField(&r.Name, f.Name)
	setField(&r.Host, f.Host)
	setField(&r.Method, f.Method)
	setField(&r.Path, f.Path)
	setField(&r.Conditions, f.Conditions)
	setField(&r.Action, f.Action)
	setField(&r.Status, f.Status)
	if f.Headers != nil {
		r.Headers = f.Headers
	}
	setField(&r.Body, f.Body)
	setField(&r.Template, f.Template)
	setField(&r.Seed, f.Seed)
	setField(&r.DelayMs, f.DelayMs)
	setField(&r.JitterMs, f.JitterMs)
	setField(&r.Probability, f.Probability)
	setField(&r.Enabled, f.Enabled)
}

type proxyRuleIDInput struct {
	ID string `json:"id" jsonschema:"Rule id from proxy_rules_list"`
}

type proxyRuleUpdateInput struct {
	ID string `json:"id" jsonschema:"Rule id from proxy_rules_list"`
	proxyRuleFields
}

type replayToolInput struct {
	UUID string `json:"uuid" jsonschema:"uuid of an http-dump event"`
	ReplayInput
}

type exportToolInput struct {
	UUIDs  []string `json:"uuids" jsonschema:"uuids of http-dump events, at most 100"`
	Format string   `json:"format" jsonschema:"curl, http (a .http file for JetBrains IDEs and VS Code) or har (HAR 1.2)"`
}

func (m *Module) registerProxyTools(server *sdkmcp.Server) {
	rules := m.proxyRules

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "proxy_rules_list",
		Description: "List the HTTP proxy's rules in matching order: config rules (read-only) first, then stored ones. " +
			"An application that sends its calls through the proxy (HTTP_PROXY/HTTPS_PROXY, port 8080) gets the first enabled matching rule's action; other requests reach the real API. " +
			"An http-dump event whose request met a rule has proxy_rule: rule_id, rule_name, action, delay_ms.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in struct{}) (*sdkmcp.CallToolResult, any, error) {
		return mockToolResult(map[string]any{"rules": rules.list()}), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "http_dump_export",
		Description: "Write captured HTTP requests as curl commands, an .http file or HAR 1.2. The text holds the captured headers, credentials included; only the API keys of language model calls and of other requests to a model provider are masked.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in exportToolInput) (*sdkmcp.CallToolResult, any, error) {
		out, _, err := m.export(ctx, in.Format, in.UUIDs)
		if err != nil {
			return nil, nil, err
		}
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(out)}}}, nil, nil
	})

	if !m.mcpMockWrite {
		return
	}

	if m.replayClient != nil {
		sdkmcp.AddTool(server, &sdkmcp.Tool{
			Name: "http_dump_replay",
			Description: "Send a captured HTTP request again, as it was or with another url, method, headers or body. This is a real request with the captured credentials: a POST may charge, create or delete something again. " +
				"The API key of a language model call, or of any request to a model provider, is stored masked: give it again in headers or url, and the body if it held a key. " +
				"Returns the answer; the exchange is stored as a new http-dump event (uuid) with replayed_from.",
		}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in replayToolInput) (*sdkmcp.CallToolResult, any, error) {
			res, err := m.replay(ctx, in.UUID, in.ReplayInput)
			if err != nil {
				return nil, nil, err
			}
			return mockToolResult(res), nil, nil
		})
	}

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "proxy_rule_create",
		Description: fmt.Sprintf("Make the HTTP proxy answer, delay or break matching requests, to test how an application copes with a failing API. "+
			"Examples: {host: api.stripe.com, path: /v1/*, status: 429, headers: {Retry-After: 30}}; {host: api.stripe.com, action: pass, delay_ms: 3000}; {host: *.github.com, action: reset, probability: 20}. "+
			"The rule works at once and stays until deleted. At most %d rules.", MaxProxyRules),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in proxyRuleFields) (*sdkmcp.CallToolResult, any, error) {
		rule := ProxyRule{Enabled: true, Probability: 100}
		in.apply(&rule)
		r, err := rules.create(rule, "mcp")
		if err != nil {
			return nil, nil, err
		}
		return mockToolResult(r), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "proxy_rule_update",
		Description: "Change a stored proxy rule: only the given fields change. Config rules are read-only.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in proxyRuleUpdateInput) (*sdkmcp.CallToolResult, any, error) {
		rule, err := rules.writable(in.ID)
		if err != nil {
			return nil, nil, err
		}
		in.apply(&rule)
		if rule, err = rules.update(in.ID, rule); err != nil {
			return nil, nil, err
		}
		return mockToolResult(rule), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "proxy_rule_delete",
		Description: "Delete a stored proxy rule. Config rules are read-only.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in proxyRuleIDInput) (*sdkmcp.CallToolResult, any, error) {
		if err := rules.delete(in.ID); err != nil {
			return nil, nil, err
		}
		return mockToolResult(map[string]any{"deleted": in.ID}), nil, nil
	})
}
