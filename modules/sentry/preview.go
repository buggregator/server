package sentry

import (
	"encoding/json"
	"fmt"
)

type previewMapper struct{}

func (p *previewMapper) ToPreview(payload json.RawMessage) (json.RawMessage, error) {
	var data map[string]any
	if err := json.Unmarshal(payload, &data); err != nil {
		return payload, nil
	}

	// Match PHP Sentry EventTypeMapper::toPreview exactly.
	preview := map[string]any{
		"message":     previewMessage(data),
		"exception":   limitExceptionFrames(data["exception"], 3),
		"level":       data["level"],
		"platform":    data["platform"],
		"environment": data["environment"],
		"server_name": data["server_name"],
		"event_id":    data["event_id"],
	}
	// trace_id: the propagation id, on almost every error even with tracing
	// off, so no sign the trace was stored. The feed links to it only after
	// GET /api/sentry/traces/known confirms it.
	if ctx, ok := data["contexts"].(map[string]any); ok {
		if tr, ok := ctx["trace"].(map[string]any); ok {
			if id, ok := tr["trace_id"].(string); ok && id != "" {
				preview["trace_id"] = id
			}
		}
	}

	b, _ := json.Marshal(preview)
	return b, nil
}

func (p *previewMapper) ToSearchableText(payload json.RawMessage) string {
	var data map[string]any
	if json.Unmarshal(payload, &data) != nil {
		return ""
	}

	text := ""
	if m := messageText(previewMessage(data)); m != "" {
		text += m + " "
	}
	for _, key := range []string{"level", "environment", "server_name", "platform"} {
		if v, ok := data[key].(string); ok && v != "" {
			text += v + " "
		}
	}

	if exc, ok := data["exception"].(map[string]any); ok {
		if values, ok := exc["values"].([]any); ok {
			for _, v := range values {
				if e, ok := v.(map[string]any); ok {
					text += fmt.Sprintf("%v %v ", e["type"], e["value"])
				}
			}
		}
	}
	return text
}

// previewMessage is the event's message, else its logentry text (formatted,
// then the template): older SDKs and Python's logging integration send only
// logentry, and the feed card and desktop notification would show no text.
func previewMessage(data map[string]any) any {
	if m, ok := data["message"]; ok && m != nil && m != "" {
		return m
	}
	if le, ok := data["logentry"].(map[string]any); ok {
		for _, k := range []string{"formatted", "message"} {
			if v, ok := le[k].(string); ok && v != "" {
				return v
			}
		}
	}
	return data["message"]
}

// messageText is the text of a message: a string, or the object form
// {formatted, message, params} sentry-php sends when there are params.
func messageText(m any) string {
	switch v := m.(type) {
	case string:
		return v
	case map[string]any:
		for _, k := range []string{"formatted", "message"} {
			if s, ok := v[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func limitExceptionFrames(exc any, max int) any {
	excMap, ok := exc.(map[string]any)
	if !ok {
		return exc
	}

	values, ok := excMap["values"].([]any)
	if !ok {
		return exc
	}

	for i, v := range values {
		e, ok := v.(map[string]any)
		if !ok {
			continue
		}
		st, ok := e["stacktrace"].(map[string]any)
		if !ok {
			continue
		}
		frames, ok := st["frames"].([]any)
		if !ok {
			continue
		}
		if len(frames) > max {
			st["frames"] = frames[len(frames)-max:]
		}
		e["stacktrace"] = st
		values[i] = e
	}
	excMap["values"] = values
	return excMap
}
