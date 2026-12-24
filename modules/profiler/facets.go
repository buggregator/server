package profiler

import (
	"encoding/json"

	"github.com/buggregator/server/v2/internal/event"
)

// Facets: the machine (hostname), the trace (a profile a Sentry SDK sent has
// one) and tags of a profile.
func (p *previewMapper) Facets(payload json.RawMessage) []event.Facet {
	var data struct {
		Hostname string          `json:"hostname"`
		TraceID  any             `json:"trace_id"`
		Tags     json.RawMessage `json:"tags"`
	}
	if json.Unmarshal(payload, &data) != nil {
		return nil
	}
	var s event.FacetSet
	s.Add(event.FacetHost, data.Hostname)
	s.Add(event.FacetTrace, event.ScalarString(data.TraceID))
	s.AddTags(data.Tags)
	return s.List()
}
