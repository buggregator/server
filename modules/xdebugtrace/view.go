package xdebugtrace

import (
	"cmp"
	"encoding/json"
	"fmt"

	"github.com/buggregator/server/v2/internal/event"
)

// FieldNames implements event.Viewer: as in Buggregator Trap, a trace has none.
func (previewMapper) FieldNames() []string { return nil }

// View implements event.Viewer.
func (previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	var p Payload
	if json.Unmarshal(payload, &p) != nil || p.Summary == nil {
		return "", nil
	}
	cut := ""
	if p.Summary.Truncated {
		cut = ", cut"
	}
	return fmt.Sprintf("%s, %.2f ms, %d calls%s", cmp.Or(p.URL, p.Name, p.Summary.Main, "Xdebug trace"),
		p.Summary.Duration*1000, p.Summary.Calls, cut), nil
}

// Text implements event.Viewer.
func (previewMapper) Text(payload json.RawMessage) string {
	var p Payload
	if json.Unmarshal(payload, &p) != nil || p.Summary == nil {
		return ""
	}
	var t event.TextLines
	t.Line("Name", p.Name)
	t.Line("URL", p.URL)
	t.Line("Script", p.Summary.Main)
	t.Line("Duration", fmt.Sprintf("%.2f ms", p.Summary.Duration*1000))
	t.Line("Peak memory", fmt.Sprintf("%d bytes", p.Summary.PeakMemory))
	t.Line("Calls", fmt.Sprintf("%d, %d of them user-defined", p.Summary.Calls, p.Summary.UserCalls))
	top := ""
	for _, f := range p.Summary.Top {
		top += fmt.Sprintf("  %s: %d calls, self %.3f ms, inclusive %.3f ms\n", f.Func, f.Count, f.Self*1000, f.Incl*1000)
	}
	t.Section("Functions by their own time", top)
	return t.String()
}
