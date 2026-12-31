package ray

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type listInput struct {
	Color   string `json:"color,omitempty" jsonschema:"Only dumps marked with this color (red, green, blue, orange, purple, gray)"`
	Label   string `json:"label,omitempty" jsonschema:"Only dumps whose label contains this text, any case"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Dumps to return, newest first (default 20, max 100)"`
}

const (
	maxContent  = 1000 // bytes of one payload's content
	maxPayloads = 10   // payloads shown per dump
)

// RegisterMCPTools adds ray_list.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "ray_list",
		Description: "ray() dumps, newest first: label, color, the code place (file:line) and what was dumped as plain text, long values cut. " +
			"Call event_get with a uuid for the full payload.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in listInput) (*sdkmcp.CallToolResult, any, error) {
		list := []map[string]any{}
		_, complete, err := mcptool.Find(ctx, m.store, event.FindOptions{Type: "ray", Project: in.Project},
			mcptool.Limit(in.Limit, 20, 100), func(ev event.Event) bool {
				d := readDump(ev.Payload)
				if (in.Color != "" && !strings.EqualFold(d.color, in.Color)) ||
					!strings.Contains(strings.ToLower(d.label), strings.ToLower(in.Label)) {
					return false
				}
				item := map[string]any{
					"uuid": ev.UUID, "time": mcptool.Time(ev.Timestamp), "project": ev.Project, "payloads": d.payloads,
				}
				for k, v := range map[string]string{"label": d.label, "color": d.color, "origin": d.origin} {
					if v != "" {
						item[k] = v
					}
				}
				if d.more > 0 {
					item["more_payloads"] = d.more
				}
				list = append(list, item)
				return true
			})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list ray dumps: %w", err)
		}
		res := map[string]any{"dumps": list}
		if !complete {
			res["incomplete"] = "only the newest dumps were searched; narrow with project"
		}
		return mcptool.JSON(res), nil, nil
	})
}

// dump is a Ray event read for an agent: color and label come as payloads
// of their own (follow-ups of the first one).
type dump struct {
	label, color, origin string
	payloads             []map[string]string
	more                 int
}

func readDump(payload json.RawMessage) dump {
	var data struct {
		Payloads []struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
			Origin  json.RawMessage `json:"origin"`
		} `json:"payloads"`
	}
	d := dump{payloads: []map[string]string{}}
	if json.Unmarshal(payload, &data) != nil {
		return d
	}
	for _, p := range data.Payloads {
		// Read apart: an odd origin (PHP's []) must not lose the payloads.
		var origin struct {
			File string `json:"file"`
			Line int    `json:"line_number"`
		}
		if d.origin == "" && json.Unmarshal(p.Origin, &origin) == nil && origin.File != "" {
			d.origin = fmt.Sprintf("%s:%d", origin.File, origin.Line)
		}
		content := event.Object(p.Content)
		if s := event.ScalarString(content["label"]); s != "" {
			d.label = s
		}
		switch p.Type {
		case "color":
			d.color = event.ScalarString(content["color"])
			continue
		case "label", "size":
			continue
		}
		if len(d.payloads) == maxPayloads {
			d.more++
			continue
		}
		d.payloads = append(d.payloads, map[string]string{"type": p.Type, "content": contentText(p.Content)})
	}
	return d
}

// contentText is a payload's content as one plain line: the dumped values
// alone when there are any, else the content's JSON.
func contentText(raw json.RawMessage) string {
	var content struct {
		Values []any `json:"values"`
	}
	var v any
	if json.Unmarshal(raw, &content) == nil && len(content.Values) > 0 {
		v = content.Values
		if len(content.Values) == 1 {
			v = content.Values[0]
		}
	} else if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return mcptool.Line(mcptool.PlainText(s, ""), maxContent)
	}
	return mcptool.Line(jsonText(plain(v)), maxContent)
}

// plain strips the HTML of every string in v.
func plain(v any) any {
	switch x := v.(type) {
	case string:
		return mcptool.PlainText(x, "")
	case []any:
		for i := range x {
			x[i] = plain(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = plain(x[k])
		}
	}
	return v
}

func jsonText(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return b.String()
}
