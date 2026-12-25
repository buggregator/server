package smtp

import (
	"bufio"
	"encoding/json"
	"net/textproto"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

// Headers are read from the first 8 KB of the raw source, from more only when
// they are longer.
const (
	mailHeadLen = 8 << 10
	mailHeadMax = 256 << 10
)

// Facets: the trace id of the request that sent the mail, from its
// sentry-trace, traceparent or X-Trace-Id header (the app adds one; mailers
// send none by default). It puts the mail on that request's timeline.
func (p *previewMapper) Facets(payload json.RawMessage) []event.Facet {
	f, err := payloadFields(payload)
	if err != nil {
		return nil
	}
	head, whole := stringStart(f["raw"], mailHeadLen)
	if !whole && !strings.Contains(head, "\r\n\r\n") && !strings.Contains(head, "\n\n") {
		head, _ = stringStart(f["raw"], mailHeadMax)
	}
	if head == "" {
		return nil
	}
	hdr, _ := textproto.NewReader(bufio.NewReader(strings.NewReader(head))).ReadMIMEHeader()
	var s event.FacetSet
	s.Add(event.FacetTrace, event.TraceIDFromHeaders(hdr.Get))
	return s.List()
}
