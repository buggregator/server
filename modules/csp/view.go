package csp

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string {
	return []string{"report_type", "directive", "blocked", "disposition", "page", "source_file"}
}

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	var pl Payload
	if json.Unmarshal(payload, &pl) != nil || len(pl.Reports) == 0 {
		return "", nil
	}
	r := pl.Reports[0]
	summary := r.Type
	switch {
	case r.Directive != "":
		summary = r.Directive + " blocked " + r.Blocked
	case r.Message != "":
		summary = event.Labeled(r.Type, r.Message)
	}
	if r.URL != "" {
		summary += " on " + r.URL
	}
	if n := len(pl.Reports) - 1; n > 0 {
		summary += fmt.Sprintf(" (+%d more)", n)
	}
	values := func(of func(Report) string) []string {
		var out []string
		for _, r := range pl.Reports {
			if v := of(r); !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		return out
	}
	return summary, map[string]any{
		"report_type": values(func(r Report) string { return r.Type }),
		"directive":   values(func(r Report) string { return r.Directive }),
		"blocked":     values(func(r Report) string { return r.Blocked }),
		"disposition": values(func(r Report) string { return r.Disposition }),
		"page":        values(func(r Report) string { return r.URL }),
		"source_file": values(func(r Report) string { return r.SourceFile }),
	}
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	var pl Payload
	if json.Unmarshal(payload, &pl) != nil {
		return ""
	}
	var t event.TextLines
	for _, r := range pl.Reports {
		r.Body = nil // the same, as the browser sent it
		raw, _ := json.Marshal(r)
		report := event.Object(raw)
		delete(report, "body")
		t.Section("Report", report)
	}
	return t.String()
}
