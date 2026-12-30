package html

import (
	"encoding/json"
	"fmt"

	"github.com/buggregator/server/v2/internal/event"
)

// format is of binary data, which only Buggregator Trap takes: no event here
// has it, but a client may ask for it.
func (p *previewMapper) FieldNames() []string { return []string{"title", "kind", "format"} }

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	var pl Payload
	if json.Unmarshal(payload, &pl) != nil {
		return "", nil
	}
	name := pl.Title
	if name == "" {
		name = plainText(pl.HTML, 200)
	}
	if name == "" {
		name = "HTML page"
	}
	return fmt.Sprintf("%s (%s)", event.TruncateText(event.Shorten(name), 480), size(pl.Size)),
		map[string]any{"title": pl.Title, "kind": "page"}
}

func size(n int) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	var pl Payload
	if json.Unmarshal(payload, &pl) != nil {
		return ""
	}
	var t event.TextLines
	t.Line("Title", pl.Title)
	t.Line("Size", fmt.Sprintf("%d bytes", pl.Size))
	t.Section("", pl.HTML)
	return t.String()
}
