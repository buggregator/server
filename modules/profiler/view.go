package profiler

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

func (p *previewMapper) FieldNames() []string { return []string{"name", "format", event.FieldTrace} }

type viewed struct {
	AppName    string          `json:"app_name"`
	Filename   any             `json:"filename"`
	Hostname   string          `json:"hostname"`
	Type       any             `json:"type"`
	Tags       json.RawMessage `json:"tags"`
	Peaks      Metrics         `json:"peaks"`
	TotalEdges int             `json:"total_edges"`
}

func (v viewed) name() string { return cmp.Or(v.AppName, event.Plain(v.Filename)) }

// format is what the profile was: as its sender says, else an XHProf one.
func (v viewed) format() string { return cmp.Or(event.Plain(v.Type), "xhprof") }

// View implements event.Viewer.
func (p *previewMapper) View(payload json.RawMessage) (string, map[string]any) {
	var v viewed
	if json.Unmarshal(payload, &v) != nil {
		return "", nil
	}
	wall := ""
	if v.Peaks.WallTime > 0 {
		wall = fmt.Sprintf(", wall time %.2f ms", float64(v.Peaks.WallTime)/1000)
	}
	return fmt.Sprintf("%s (%s)%s, %d edges", cmp.Or(v.name(), "profile"), v.format(), wall, v.TotalEdges),
		map[string]any{"name": v.name(), "format": v.format()}
}

const textFunctions = 50 // functions in the text of a profile

// Text implements event.Viewer.
func (p *previewMapper) Text(payload json.RawMessage) string {
	var v viewed
	var e struct {
		Edges map[string]Edge `json:"edges"`
	}
	if json.Unmarshal(payload, &v) != nil || json.Unmarshal(payload, &e) != nil {
		return ""
	}
	var t event.TextLines
	t.Line("Application", v.AppName)
	t.Line("File", event.Plain(v.Filename))
	t.Line("Host", v.Hostname)
	t.Line("Format", v.format())
	t.Section("Tags", event.Object(v.Tags))
	t.Section("Peaks", v.Peaks)

	cost := map[string]Metrics{}
	for _, edge := range e.Edges {
		c := cost[edge.Callee]
		c.WallTime, c.CPU, c.Calls = c.WallTime+edge.Cost.WallTime, c.CPU+edge.Cost.CPU, c.Calls+edge.Cost.Calls
		cost[edge.Callee] = c
	}
	names := make([]string, 0, len(cost))
	for name := range cost {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(cost[b].WallTime, cost[a].WallTime), cmp.Compare(cost[b].CPU, cost[a].CPU), cmp.Compare(a, b))
	})
	var b strings.Builder
	for i, name := range names {
		if i == textFunctions {
			fmt.Fprintf(&b, "  … %d more …\n", len(names)-i)
			break
		}
		c := cost[name]
		fmt.Fprintf(&b, "  %s: %d calls, wall %.3f ms, cpu %.3f ms\n", name, c.Calls, float64(c.WallTime)/1000, float64(c.CPU)/1000)
	}
	t.Section("Functions by inclusive wall time", b.String())
	return t.String()
}
