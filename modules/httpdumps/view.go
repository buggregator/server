package httpdumps

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string {
	return []string{"method", "path", "host", event.FieldTrace}
}

// requestPath is the path as stored, which is decoded and without the query.
func requestPath(uri any) string {
	s, _ := uri.(string)
	return "/" + strings.TrimPrefix(s, "/")
}

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	data := event.Object(payload)
	req, _ := data["request"].(map[string]any)
	if req == nil {
		return "", map[string]any{"host": event.Plain(data["host"])}
	}
	method, path := event.Plain(req["method"]), requestPath(req["uri"])
	return strings.TrimSpace(method + " " + path),
		map[string]any{"method": method, "path": path, "host": event.Plain(data["host"])}
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	data := event.Object(payload)
	req, _ := data["request"].(map[string]any)
	if req == nil {
		return ""
	}
	var t event.TextLines
	t.Line("Request", strings.TrimSpace(event.Plain(req["method"])+" "+requestPath(req["uri"])))
	t.Line("Host", event.Plain(data["host"]))
	t.Line("URL", event.ScalarString(data["url"]))
	t.Line("Error", event.ScalarString(data["error"]))
	t.Section("Headers", headerLines(req["headers"]))
	t.Section("Query", req["query"])
	t.Section("Form", req["post"])
	t.Section("Cookies", req["cookies"])
	t.Section("Files", req["files"])
	t.Section("Body", req["body"])
	// A call the HTTP proxy or the mock server made has an answer too.
	if res, ok := data["response"].(map[string]any); ok {
		t.Section("Response headers", headerLines(res["headers"]))
		t.Section("Response body", res["body"])
		for _, k := range []string{"headers", "body"} {
			delete(res, k)
		}
		t.Section("Response", res)
	}
	return t.String()
}

func headerLines(v any) string {
	headers, _ := v.(map[string]any)
	var lines []string
	for name, value := range headers {
		values, ok := value.([]any)
		if !ok {
			values = []any{value}
		}
		for _, v := range values {
			lines = append(lines, name+": "+event.ScalarString(v))
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
