package sms

import (
	"encoding/json"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string { return []string{"from", "to"} }

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	var msg SmsMessage
	if json.Unmarshal(payload, &msg) != nil {
		return "", nil
	}
	summary := event.Plain(msg.Message)
	if msg.From != "" {
		summary += " from " + msg.From
	}
	if msg.To != "" {
		summary += " to " + msg.To
	}
	return strings.TrimSpace(summary), map[string]any{"from": msg.From, "to": msg.To}
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	var msg SmsMessage
	if json.Unmarshal(payload, &msg) != nil {
		return ""
	}
	var t event.TextLines
	t.Line("From", msg.From)
	t.Line("To", msg.To)
	t.Line("Gateway", msg.Gateway)
	t.Line("Warnings", strings.Join(msg.Warnings, "; "))
	t.Section("Message", msg.Message)
	return t.String()
}
