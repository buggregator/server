package monolog

import (
	"encoding/json"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string { return []string{"level", "channel", event.FieldTrace} }

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	rec := event.Object(payload)
	level, channel := event.Plain(rec["level_name"]), event.Plain(rec["channel"])
	return strings.TrimSpace(level + " " + event.Labeled(channel, event.Plain(rec["message"]))),
		map[string]any{"level": level, "channel": channel}
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	rec := event.Object(payload)
	if rec == nil {
		return ""
	}
	var t event.TextLines
	t.Line("Time", event.Plain(rec["datetime"]))
	t.Line("Channel", event.Plain(rec["channel"]))
	t.Line("Level", event.Plain(rec["level_name"]))
	message, _ := rec["message"].(string)
	t.Section("Message", message)
	t.Section("Context", rec["context"])
	t.Section("Extra", rec["extra"])
	return t.String()
}
