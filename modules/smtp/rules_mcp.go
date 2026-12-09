package smtp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP tools for the SMTP mock rules (#531): the same store as the REST API,
// so the UI shows an agent's rules at once (source "mcp").

// RegisterMCPTools adds the smtp_rule* tools. The write tools exist only
// when mcp.mock_write is on (the default).
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	registerRuleTools(server, m.rules, m.mcpRuleWrite)
}

const smtpRuleHelp = "An SMTP mock rule answers one step of an SMTP session sent to Buggregator's SMTP port: " +
	"stage auth (AUTH), mail (MAIL FROM), rcpt (RCPT TO, once per recipient) or data (after the message). " +
	"Rules are tried in order; the first enabled one whose stage, project and conditions match and that fires decides. probability (1-100 %, default 100) says how often a matching rule fires; when it does not, the next rules are tried, and with none the step goes as usual. " +
	"action reply (default) answers reply.code (4xx temporary, 5xx permanent), reply.enhanced (e.g. 5.1.1) and reply.message; " +
	"disconnect drops the connection; accept only pauses (needs delay_ms). delay_ms (0-60000) pauses before the answer. " +
	"A refused message still shows in the feed: refused at data it is stored whole with payload.rejected; refused before data it is stored as an attempt (payload.attempt, no body); refused recipients are in payload.rejected_recipients."

type ruleFields struct {
	Project     *string          `json:"project,omitempty" jsonschema:"Project key (the SMTP AUTH username before @); empty = every project"`
	Name        *string          `json:"name,omitempty" jsonschema:"Short name shown in the UI"`
	Stage       *string          `json:"stage,omitempty" jsonschema:"auth, mail, rcpt or data (default data)"`
	Action      *string          `json:"action,omitempty" jsonschema:"reply (default), disconnect or accept"`
	Reply       *RuleReply       `json:"reply,omitempty" jsonschema:"For action reply: code (400-599), enhanced (e.g. 4.2.2, optional), message"`
	DelayMs     *int             `json:"delay_ms,omitempty" jsonschema:"Pause before the answer, 0-60000 ms"`
	Probability *int             `json:"probability,omitempty" jsonschema:"Percent of matching steps the rule fires for (rolled per step: each RCPT TO, each MAIL, each message; a lost roll passes on to the next rule), 1-100 (default 100)"`
	Enabled     *bool            `json:"enabled,omitempty" jsonschema:"Default true"`
	Conditions  *[]RuleCondition `json:"conditions,omitempty" jsonschema:"All must hold. Each: field (from: MAIL FROM, stage mail on; to: the recipient at rcpt, any accepted recipient at data; subject and header: stage data only), name (header name, for field header), op (equals, not_equals, contains, exists, not_exists), value. equals/not_equals take * as any text (*@example.com). Case-insensitive. [] clears them."`
}

func (f ruleFields) apply(r *Rule) {
	if f.Project != nil {
		r.Project = *f.Project
	}
	if f.Name != nil {
		r.Name = *f.Name
	}
	if f.Stage != nil {
		r.Stage = *f.Stage
	}
	if f.Action != nil {
		r.Action = *f.Action
	}
	if f.Reply != nil {
		r.Reply = *f.Reply
	}
	if f.DelayMs != nil {
		r.DelayMs = *f.DelayMs
	}
	if f.Probability != nil {
		r.Probability = *f.Probability
	}
	if f.Enabled != nil {
		r.Enabled = *f.Enabled
	}
	if f.Conditions != nil {
		r.Conditions = *f.Conditions
	}
}

type ruleIDInput struct {
	ID string `json:"id" jsonschema:"Rule id from smtp_rules_list"`
}

type ruleListInput struct {
	Project string `json:"project,omitempty" jsonschema:"Only rules that answer this project (its own and those for every project)"`
}

type ruleUpdateInput struct {
	ID string `json:"id" jsonschema:"Rule id from smtp_rules_list"`
	ruleFields
	Position *int `json:"position,omitempty" jsonschema:"Move the rule to this index among the stored rules (0 = first)"`
}

func registerRuleTools(server *sdkmcp.Server, rules *ruleStore, write bool) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "smtp_rules_list",
		Description: "List the SMTP mock rules in matching order: config rules (source config, read-only) first, then stored ones by position.\n" + smtpRuleHelp,
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in ruleListInput) (*sdkmcp.CallToolResult, any, error) {
		out := []Rule{}
		for _, r := range rules.list() {
			if in.Project == "" || r.Project == "" || r.Project == in.Project {
				out = append(out, r)
			}
		}
		return ruleToolResult(map[string]any{"rules": out}), nil, nil
	})

	if !write {
		return
	}

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "smtp_rule_create",
		Description: "Create an SMTP mock rule; it applies to the next SMTP session and shows in the UI at once. At most 500 rules per project.\n" + smtpRuleHelp,
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in ruleFields) (*sdkmcp.CallToolResult, any, error) {
		rule := Rule{Enabled: true}
		in.apply(&rule)
		r, err := rules.create(rule, "mcp")
		if err != nil {
			return nil, nil, err
		}
		return ruleToolResult(r), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "smtp_rule_update",
		Description: "Change a stored SMTP mock rule: only the given fields change. position moves it among the stored rules. Config rules are read-only.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in ruleUpdateInput) (*sdkmcp.CallToolResult, any, error) {
		old, err := rules.get(in.ID)
		if err != nil {
			return nil, nil, err
		}
		if old.ReadOnly {
			return nil, nil, errRuleReadOnly
		}
		r := old
		in.apply(&r)
		if r, err = rules.update(in.ID, r); err != nil {
			return nil, nil, err
		}
		if in.Position != nil {
			if err := rules.move(in.ID, *in.Position); err != nil {
				return nil, nil, err
			}
			r, _ = rules.get(in.ID)
		}
		return ruleToolResult(r), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "smtp_rule_delete",
		Description: "Delete a stored SMTP mock rule. Config rules (source config) are read-only.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in ruleIDInput) (*sdkmcp.CallToolResult, any, error) {
		if err := rules.delete(in.ID); err != nil {
			return nil, nil, err
		}
		return ruleToolResult(map[string]any{"deleted": in.ID}), nil, nil
	})
}

func ruleToolResult(v any) *sdkmcp.CallToolResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: strings.TrimRight(buf.String(), "\n")}}}
}
