package sms

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type listInput struct {
	To      string `json:"to,omitempty" jsonschema:"Recipient number contains this text"`
	Gateway string `json:"gateway,omitempty" jsonschema:"Gateway name (twilio, vonage, plivo...), any case"`
	Since   string `json:"since,omitempty" jsonschema:"Only messages received at or after this moment: the cursor of an earlier sms_list, RFC 3339 or unix seconds"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Messages to return, newest first (default 20, max 100)"`
}

// RegisterMCPTools adds sms_list.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "sms_list",
		Description: "SMS messages the app sent to Buggregator instead of a real gateway, newest first, with the whole text (one-time codes too). " +
			"warnings lists fields the gateway would have refused. cursor is the server's time now: pass it as since to see only later messages.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in listInput) (*sdkmcp.CallToolResult, any, error) {
		opts := event.FindOptions{Type: "sms", Project: in.Project}
		if in.Since != "" {
			since, ok := mcptool.ParseTime(in.Since)
			if !ok {
				return nil, nil, fmt.Errorf("since: not a time: %q (use RFC 3339 or unix seconds)", in.Since)
			}
			opts.From = since
		}
		cursor := mcptool.Now()
		list := []map[string]any{}
		_, complete, err := mcptool.Find(ctx, m.store, opts, mcptool.Limit(in.Limit, 20, 100), func(ev event.Event) bool {
			var msg SmsMessage
			if json.Unmarshal(ev.Payload, &msg) != nil || !strings.Contains(msg.To, in.To) ||
				(in.Gateway != "" && !strings.EqualFold(msg.Gateway, in.Gateway)) {
				return false
			}
			item := map[string]any{
				"uuid": ev.UUID, "time": mcptool.Time(ev.Timestamp), "project": ev.Project,
				"from": msg.From, "to": msg.To, "message": msg.Message, "gateway": msg.Gateway,
			}
			if len(msg.Warnings) > 0 {
				item["warnings"] = msg.Warnings
			}
			list = append(list, item)
			return true
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list messages: %w", err)
		}
		res := map[string]any{"messages": list, "cursor": cursor}
		if !complete {
			res["incomplete"] = "only the newest messages were searched; narrow with since or project"
		}
		return mcptool.JSON(res), nil, nil
	})
}
