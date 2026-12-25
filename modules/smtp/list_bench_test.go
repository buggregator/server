package smtp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

// BenchmarkMailPreview: what one mail of GET /api/events/preview costs after
// it is read from the database: a 60 KB newsletter and a file of the size.
func BenchmarkMailPreview(b *testing.B) {
	body := "<html><head><style>" + strings.Repeat(".a{color:#fff}\n", 1000) + "</style></head><body>" +
		strings.Repeat(`<table><tr><td style="padding:0 12px" class="cell">Trail running shoes, 84.50 EUR</td></tr></table>`+"\n", 450) + "</body></html>"
	for _, size := range []int{0, 200 << 10, 2 << 20} {
		raw := "From: a@b.c\r\nSubject: hi\r\nX-Trace-Id: 0123456789abcdef0123456789abcdef\r\n\r\n" + body +
			strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2\r\n", size/68)
		payload, _ := json.Marshal(ParsedEmail{Subject: "hi", From: []EmailAddress{{Email: "a@b.c"}}, HTML: body, Raw: raw})
		previews := event.NewPreviewRegistry()
		previews.Register("smtp", &previewMapper{})
		b.Run(fmt.Sprintf("file=%dKB", size>>10), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				previews.BuildPreview(event.Event{UUID: "u", Type: "smtp", Payload: payload})
			}
		})
	}
}
