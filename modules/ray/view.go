package ray

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string {
	return []string{"payload_type", "exception", "label", "color"}
}

// rayItems calls each with the type and the content of every payload.
func rayItems(payload json.RawMessage, each func(typ string, content any, item map[string]any)) {
	items, _ := event.Object(payload)["payloads"].([]any)
	for _, i := range items {
		if item, ok := i.(map[string]any); ok {
			each(event.Plain(item["type"]), item["content"], item)
		}
	}
}

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	var parts []string
	fields := map[string][]string{}
	add := func(field, value string) {
		if !slices.Contains(fields[field], value) {
			fields[field] = append(fields[field], value)
		}
	}
	rayItems(payload, func(typ string, content any, _ map[string]any) {
		add("payload_type", typ)
		text := event.Plain(content)
		if c, ok := content.(map[string]any); ok {
			switch typ {
			case "log":
				values, _ := c["values"].([]any)
				texts := make([]string, len(values))
				for i, v := range values {
					texts[i] = event.Plain(v)
				}
				text = strings.Join(texts, ", ")
			case "custom":
				text = event.Labeled(event.Plain(c["label"]), event.Plain(c["content"]))
			case "exception":
				add("exception", event.Plain(c["class"]))
				text = event.Labeled(event.Plain(c["class"]), event.Plain(c["message"]))
			case "label":
				add("label", event.Plain(c["label"]))
			case "color":
				add("color", event.Plain(c["color"]))
			}
		}
		parts = append(parts, event.Labeled(typ, text))
	})
	out := map[string]any{}
	for name, values := range fields {
		out[name] = values
	}
	return strings.Join(parts, "; "), out
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	var t event.TextLines
	rayItems(payload, func(typ string, content any, item map[string]any) {
		t.Section(typ, plainStrings(content))
		if origin, ok := item["origin"].(map[string]any); ok {
			if file := event.Plain(origin["file"]); file != "" {
				t.Line("  at", file+":"+event.Plain(origin["line_number"]))
			}
		}
	})
	return t.String()
}

// plainStrings is a value with the HTML of its strings (dumps) as text.
func plainStrings(v any) any {
	switch v := v.(type) {
	case string:
		return event.StripTags(v)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = plainStrings(v[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k := range v {
			out[k] = plainStrings(v[k])
		}
		return out
	}
	return v
}
