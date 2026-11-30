package http_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/ray"
)

// TestPreview_IsStickyReachesWS: the WS event.received frame carries the
// module preview, which drops unknown payload fields; is_sticky must still
// reach the browser for every type.
func TestPreview_IsStickyReachesWS(t *testing.T) {
	registry := module.NewRegistry()
	registry.Register(monolog.New(":0"))
	registry.Register(ray.New())

	monologRecord := `{"message":"health","context":{},"level":200,"level_name":"INFO","channel":"app","datetime":"2026-11-30T10:00:00+00:00","extra":{}`
	rayPayload := `{"uuid":"r1","payloads":[{"type":"log","content":{"values":["x"]},"origin":{"file":"a.php","line_number":1}}],"meta":{}`

	cases := []struct {
		name, typ, payload string
		want               bool
	}{
		{"monolog sticky", "monolog", monologRecord + `,"is_sticky":true}`, true},
		{"monolog plain", "monolog", monologRecord + `}`, false},
		{"ray sticky", "ray", rayPayload + `,"is_sticky":true}`, true},
		{"ray plain", "ray", rayPayload + `}`, false},
		{"custom json sticky", "custom", `{"state":"ok","is_sticky":true}`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := event.Event{UUID: "u1", Type: c.typ, Payload: json.RawMessage(c.payload)}
			b, err := json.Marshal(registry.Previews().BuildPreview(ev))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(b), `"is_sticky":true`); got != c.want {
				t.Errorf("preview %s: is_sticky %v, want %v", b, got, c.want)
			}
		})
	}
}
