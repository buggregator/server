package sentry

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string {
	return []string{"level", "exception", "environment", "release", "transaction", "server_name", "status", event.FieldTrace}
}

// valuesOf reads a list Sentry sends as {"values": […]} or as the list itself.
func valuesOf(v any) []map[string]any {
	if m, ok := v.(map[string]any); ok {
		v = m["values"]
		if v == nil {
			return []map[string]any{m} // one exception, not wrapped
		}
	}
	list, _ := v.([]any)
	var out []map[string]any
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func child(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		m, _ = m[k].(map[string]any)
	}
	return m
}

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	data := event.Object(payload)
	if data == nil {
		return "", nil
	}
	exceptions := valuesOf(data["exception"])
	var types []string
	for _, e := range exceptions {
		types = append(types, event.Plain(e["type"]))
	}
	summary := event.Plain(messageText(previewMessage(data)))
	if n := len(exceptions); n > 0 { // the last one is the thrown one
		e := exceptions[n-1]
		summary = event.Labeled(event.Plain(e["type"]), event.Plain(e["value"]))
	}
	if summary == "" {
		summary = event.Labeled(event.Plain(data["type"]), event.Plain(data["transaction"]))
	}
	fields := map[string]any{"exception": types}
	for _, k := range []string{"level", "environment", "release", "transaction", "server_name"} {
		fields[k] = event.Plain(data[k])
	}
	if status, ok := child(data, "contexts", "response")["status_code"].(float64); ok {
		fields["status"] = status
	}
	return summary, fields
}

const (
	textFrames      = 30 // of one exception
	textCodeFrames  = 3  // with their source lines
	textBreadcrumbs = 30 // the last ones
)

// Text implements event.Viewer: the metadata, the chain of exceptions with
// their stack traces, the request and what the SDK added.
func (p *previewMapper) Text(payload json.RawMessage) string {
	data := event.Object(payload)
	if data == nil {
		return ""
	}
	var t event.TextLines
	t.Line("Event ID", event.Plain(data["event_id"]))
	t.Line("Type", event.Plain(data["type"]))
	t.Line("Level", event.Plain(data["level"]))
	t.Line("Message", strings.ReplaceAll(messageText(previewMessage(data)), "\n", "\n  "))
	for _, l := range [][2]string{{"Transaction", "transaction"}, {"Environment", "environment"}, {"Release", "release"},
		{"Server", "server_name"}, {"Platform", "platform"}, {"Logger", "logger"}} {
		t.Line(l[0], event.Plain(data[l[1]]))
	}
	sdk := child(data, "sdk")
	t.Line("SDK", strings.TrimSpace(event.Plain(sdk["name"])+" "+event.Plain(sdk["version"])))

	exceptions := valuesOf(data["exception"])
	slices.Reverse(exceptions)
	for i, e := range exceptions {
		title := event.Labeled(event.Plain(e["type"]), strings.TrimSpace(event.ScalarString(e["value"])))
		name := "Exception"
		if i > 0 {
			name = "Caused by"
		}
		t.Section(name, title+"\n"+stackText(child(e, "stacktrace")["frames"]))
	}
	if len(exceptions) == 0 {
		frames := child(data, "stacktrace")["frames"]
		for _, thread := range valuesOf(data["threads"]) {
			if frames == nil {
				frames = child(thread, "stacktrace")["frames"]
			}
		}
		t.Section("Stack trace", stackText(frames))
	}
	for _, s := range [][2]string{{"Request", "request"}, {"User", "user"}, {"Tags", "tags"}, {"Contexts", "contexts"}, {"Extra", "extra"}} {
		t.Section(s[0], data[s[1]])
	}
	if data["breadcrumbs"] != nil {
		t.Section("Breadcrumbs", breadcrumbsText(valuesOf(data["breadcrumbs"])))
	}
	return t.String()
}

// stackText is a stack trace, the innermost frame first, with the source of
// the first frames of the application.
func stackText(v any) string {
	frames, _ := v.([]any)
	var b strings.Builder
	code := 0
	for i := len(frames) - 1; i >= 0; i-- {
		n := len(frames) - 1 - i
		if n == textFrames {
			fmt.Fprintf(&b, "  … %d more frames …\n", i+1)
			break
		}
		f, _ := frames[i].(map[string]any)
		file := event.Plain(f["filename"])
		for _, k := range []string{"abs_path", "module"} {
			if file == "" {
				file = event.Plain(f[k])
			}
		}
		fmt.Fprintf(&b, "  #%d %s", n, file)
		if line := event.Plain(f["lineno"]); line != "" {
			b.WriteString(":" + line)
		}
		if fn := event.Plain(f["function"]); fn != "" {
			b.WriteString(" in " + fn)
		}
		b.WriteByte('\n')
		line, ok := f["context_line"].(string)
		if inApp, sent := f["in_app"].(bool); !ok || (sent && !inApp) || code == textCodeFrames {
			continue
		}
		code++
		pre, _ := f["pre_context"].([]any)
		post, _ := f["post_context"].([]any)
		for _, l := range pre[max(0, len(pre)-3):] {
			fmt.Fprintf(&b, "       | %s\n", event.ScalarString(l))
		}
		fmt.Fprintf(&b, "     > | %s\n", line)
		for _, l := range post[:min(3, len(post))] {
			fmt.Fprintf(&b, "       | %s\n", event.ScalarString(l))
		}
	}
	return b.String()
}

func breadcrumbsText(crumbs []map[string]any) string {
	var b strings.Builder
	if n := len(crumbs) - textBreadcrumbs; n > 0 {
		fmt.Fprintf(&b, "  … %d earlier …\n", n)
		crumbs = crumbs[n:]
	}
	for _, c := range crumbs {
		at := event.Plain(c["timestamp"])
		if f, ok := c["timestamp"].(float64); ok {
			at = time.UnixMilli(int64(f * 1000)).UTC().Format("15:04:05.000")
		}
		parts := []string{at, event.Plain(c["level"]), event.Labeled(event.Plain(c["category"]), event.Plain(c["message"]))}
		if data, ok := c["data"].(map[string]any); ok && len(data) > 0 {
			parts = append(parts, event.JSONText(data))
		}
		b.WriteString("  " + strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " ") + "\n")
	}
	return b.String()
}
