package vardumper

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string {
	return []string{"label", "value_type", "language", "file"}
}

// dumpLabel is the label Symfony writes into the HTML of a dump.
var dumpLabel = regexp.MustCompile(`<span class=sf-dump-label>[^<]*</span>`)

func dumpOf(payload json.RawMessage) (dump, source map[string]any, value any) {
	data := event.Object(payload)
	dump, _ = data["payload"].(map[string]any)
	context, _ := data["context"].(map[string]any)
	source, _ = context["source"].(map[string]any)
	value = dump["value"]
	switch s, isString := value.(string); {
	case dump["type"] == "boolean":
		// The parser casts it: "1" or an empty string.
		value = value == true || value == "1" || value == 1.0
	case isString && dump["type"] != "string":
		value = dumpLabel.ReplaceAllString(s, "")
	}
	return dump, source, value
}

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	dump, source, value := dumpOf(payload)
	if dump == nil {
		return "", nil
	}
	label := event.Plain(dump["label"])
	return event.Labeled(label, event.Plain(value)), map[string]any{
		"label":      label,
		"value_type": event.Plain(dump["type"]),
		"language":   event.Plain(dump["language"]),
		"file":       event.Plain(source["file"]),
	}
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	dump, source, value := dumpOf(payload)
	if dump == nil {
		return ""
	}
	var t event.TextLines
	t.Line("Label", event.Plain(dump["label"]))
	t.Line("Type", event.Plain(dump["type"]))
	t.Line("Language", event.Plain(dump["language"]))
	if file := event.Plain(source["file"]); file != "" {
		t.Line("Source", fmt.Sprintf("%s:%s", file, event.Plain(source["line"])))
	}
	if s, ok := value.(string); ok {
		if dump["type"] != "string" && dump["type"] != "code" {
			s = event.StripTags(s)
		}
		value = s
	}
	t.Section("Value", value)
	return t.String()
}
