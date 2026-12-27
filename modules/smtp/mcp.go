package smtp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/htmltext"
	"github.com/buggregator/server/v2/internal/mcptool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP tools to read caught mail: the same filters, links and codes as the
// SMTP testing API (/api/smtp).

// RegisterMCPTools adds the mail tools and the smtp_rule* tools. The rule
// write tools exist only when mcp.mock_write is on (the default).
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	m.registerMailTools(server)
	registerRuleTools(server, m.rules, m.mcpRuleWrite)
}

const (
	mailTextDefault = 8000
	mailTextMax     = 100_000
	mailWaitDefault = 20 * time.Second
	mailWaitMax     = 30 * time.Second
)

type mailFilterInput struct {
	To              string `json:"to,omitempty" jsonschema:"Recipient address or name contains this text, any case"`
	From            string `json:"from,omitempty" jsonschema:"Sender address or name contains this text, any case"`
	SubjectContains string `json:"subject_contains,omitempty" jsonschema:"Subject contains this text, case-sensitive"`
	Since           string `json:"since,omitempty" jsonschema:"Only mail received at or after this moment: the cursor of an earlier smtp_list or smtp_wait, RFC 3339 or unix seconds"`
	Project         string `json:"project,omitempty" jsonschema:"Project key"`
}

func (in mailFilterInput) filter() (MessageFilter, error) {
	f := MessageFilter{To: in.To, From: in.From, SubjectContains: in.SubjectContains, Project: in.Project}
	if in.Since != "" {
		since, ok := mcptool.ParseTime(in.Since)
		if !ok {
			return f, fmt.Errorf("since: not a time: %q (use RFC 3339 or unix seconds)", in.Since)
		}
		f.Since = since
	}
	return f, nil
}

type mailListInput struct {
	mailFilterInput
	Limit int `json:"limit,omitempty" jsonschema:"Messages to return, newest first (default 20, max 100)"`
}

type mailGetInput struct {
	UUID        string `json:"uuid" jsonschema:"Message uuid from smtp_list or smtp_wait"`
	IncludeHTML bool   `json:"include_html,omitempty" jsonschema:"Also return the HTML source"`
	MaxChars    int    `json:"max_chars,omitempty" jsonschema:"Cut the text and the HTML to this many bytes each (default 8000, max 100000)"`
}

type mailWaitInput struct {
	mailFilterInput
	TimeoutSec int `json:"timeout_sec,omitempty" jsonschema:"How long to wait, in seconds (default 20, max 30)"`
}

type mailExtractInput struct {
	UUID        string `json:"uuid" jsonschema:"Message uuid from smtp_list or smtp_wait"`
	CodePattern string `json:"code_pattern,omitempty" jsonschema:"Regular expression (Go RE2) for the codes; default: 4 to 8 digits in a row"`
}

func (m *Module) registerMailTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "smtp_list",
		Description: "Mail caught by Buggregator's SMTP server, newest first: uuid, time, from, to, subject, no bodies. " +
			"cursor is the server's time now: pass it as since to see only mail that comes later.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in mailListInput) (*sdkmcp.CallToolResult, any, error) {
		f, err := in.filter()
		if err != nil {
			return nil, nil, err
		}
		cursor := mcptool.Now()
		events, complete, err := mcptool.Find(ctx, m.store, event.FindOptions{Type: "smtp", Project: f.Project, From: f.Since},
			mcptool.Limit(in.Limit, 20, 100), func(ev event.Event) bool { return matchesFilter(ev, f) })
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list mail: %w", err)
		}
		list := []map[string]any{}
		for _, ev := range events {
			list = append(list, mailSummary(ev))
		}
		res := map[string]any{"messages": list, "cursor": cursor}
		if !complete {
			res["incomplete"] = "only the newest messages were searched; narrow with since or project"
		}
		return mcptool.JSON(res), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "smtp_get",
		Description: "One caught mail: addresses, subject, the text version (made from the HTML when the mail has none) and the attachment list. " +
			"For confirmation links and one-time codes call smtp_extract.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in mailGetInput) (*sdkmcp.CallToolResult, any, error) {
		ev, email, err := m.findMail(ctx, in.UUID)
		if err != nil {
			return nil, nil, err
		}
		most := mcptool.Limit(in.MaxChars, mailTextDefault, mailTextMax)
		res := mailSummary(*ev)
		res["cc"], res["bcc"], res["reply_to"] = email.Cc, email.Bcc, email.ReplyTo
		text := email.Text
		if strings.TrimSpace(text) == "" && email.HTML != "" {
			text = strings.Join(strings.Fields(htmltext.FromHTML(email.HTML, len(email.HTML))), " ")
			res["text_from_html"] = true
		}
		put := func(key, s string) {
			cut, short := mcptool.Cut(s, most)
			res[key] = cut
			if short {
				res[key+"_total_bytes"] = len(s)
			}
		}
		put("text", text)
		if in.IncludeHTML {
			put("html", email.HTML)
		}
		if email.Calendar != nil {
			res["calendar"] = email.Calendar
		}
		if len(email.RejectedRecipients) > 0 {
			res["rejected_recipients"] = email.RejectedRecipients
		}
		if res["attachments"], err = m.mailAttachments(ctx, ev.UUID); err != nil {
			return nil, nil, err
		}
		return mcptool.JSON(res), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "smtp_wait",
		Description: "Wait until a mail that matches arrives, then return it like smtp_list does. A matching mail that is already stored is returned at once, newest first: " +
			"to get only the mail your next action sends, take cursor from smtp_list before the action and pass it as since. " +
			"No mail in time answers found=false; call again with the same since to wait longer.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in mailWaitInput) (*sdkmcp.CallToolResult, any, error) {
		f, err := in.filter()
		if err != nil {
			return nil, nil, err
		}
		timeout := mailWaitDefault
		if in.TimeoutSec > 0 {
			timeout = min(time.Duration(min(in.TimeoutSec, 3600))*time.Second, mailWaitMax)
		}
		ev, err := m.waitMessage(ctx, m.store, f, timeout)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to wait for mail: %w", err)
		}
		if ev == nil {
			return mcptool.JSON(map[string]any{"found": false, "waited_sec": timeout.Seconds()}), nil, nil
		}
		return mcptool.JSON(map[string]any{"found": true, "message": mailSummary(*ev)}), nil, nil
	})

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "smtp_extract",
		Description: "Every link and every code (one-time password, confirmation number) of one caught mail, from its HTML and text.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in mailExtractInput) (*sdkmcp.CallToolResult, any, error) {
		pattern := in.CodePattern
		if pattern == "" {
			pattern = defaultCodePattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, nil, fmt.Errorf("code_pattern: %w", err)
		}
		ev, email, err := m.findMail(ctx, in.UUID)
		if err != nil {
			return nil, nil, err
		}
		return mcptool.JSON(map[string]any{
			"uuid": ev.UUID, "subject": email.Subject,
			"links": extractLinks(email), "codes": extractCodes(email, re),
		}), nil, nil
	})
}

// findMail loads a caught mail; an unknown uuid or another type is an error.
func (m *Module) findMail(ctx context.Context, uuid string) (*event.Event, *ParsedEmail, error) {
	ev, err := m.store.FindByUUID(ctx, uuid)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load mail %s: %w", uuid, err)
	}
	if ev == nil || ev.Type != "smtp" {
		return nil, nil, fmt.Errorf("mail not found: %s", uuid)
	}
	var email ParsedEmail
	if err := json.Unmarshal(ev.Payload, &email); err != nil {
		return nil, nil, fmt.Errorf("failed to parse mail %s: %w", uuid, err)
	}
	return ev, &email, nil
}

func mailSummary(ev event.Event) map[string]any {
	var email ParsedEmail
	_ = json.Unmarshal(ev.Payload, &email)
	res := map[string]any{
		"uuid": ev.UUID, "time": mcptool.Time(ev.Timestamp), "project": ev.Project,
		"from": email.From, "to": email.To, "subject": email.Subject,
	}
	if email.Rejected != nil {
		res["rejected"] = email.Rejected
	}
	if email.Attempt {
		res["attempt"] = true
	}
	return res
}

func (m *Module) mailAttachments(ctx context.Context, uuid string) ([]map[string]any, error) {
	out := []map[string]any{}
	if m.db == nil {
		return out, nil
	}
	rows, err := m.db.QueryContext(ctx, `SELECT uuid, name, size, mime FROM smtp_attachments WHERE event_uuid = ? ORDER BY name`, uuid)
	if err != nil {
		return nil, fmt.Errorf("failed to list attachments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, mime string
		var size int
		if err := rows.Scan(&id, &name, &size, &mime); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"uuid": id, "name": name, "size": size, "mime": mime})
	}
	return out, rows.Err()
}
