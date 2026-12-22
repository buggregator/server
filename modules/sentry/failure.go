package sentry

import (
	"encoding/json"
	"strings"
)

// Failure: any level but debug, info, log and warning. No level means error
// and critical means fatal, as Sentry itself reads them; an unknown level
// counts too, rather than pass as clean. The line is the exception thrown last ("Type: message"),
// else the event's message.
func (p *previewMapper) Failure(payload json.RawMessage) (string, bool) {
	var data map[string]any
	if json.Unmarshal(payload, &data) != nil {
		return "", false
	}
	level, _ := data["level"].(string)
	switch strings.ToLower(level) {
	case "debug", "info", "log", "warning":
		return "", false
	}
	if exc, ok := data["exception"].(map[string]any); ok {
		if values, ok := exc["values"].([]any); ok && len(values) > 0 {
			if e, ok := values[len(values)-1].(map[string]any); ok {
				typ, _ := e["type"].(string)
				value, _ := e["value"].(string)
				if msg := strings.Trim(typ+": "+value, ": "); msg != "" {
					return msg, true
				}
			}
		}
	}
	return messageText(previewMessage(data)), true
}
