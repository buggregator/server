package event

import (
	"bytes"
	"encoding/json"
)

// PreviewMapper transforms full event payloads into preview/searchable form.
type PreviewMapper interface {
	ToPreview(payload json.RawMessage) (json.RawMessage, error)
	ToSearchableText(payload json.RawMessage) string
}

// PreviewRegistry maps event types to their PreviewMapper.
type PreviewRegistry struct {
	mappers map[string]PreviewMapper
}

func NewPreviewRegistry() *PreviewRegistry {
	return &PreviewRegistry{mappers: make(map[string]PreviewMapper)}
}

func (r *PreviewRegistry) Register(eventType string, mapper PreviewMapper) {
	r.mappers[eventType] = mapper
}

func (r *PreviewRegistry) Get(eventType string) PreviewMapper {
	return r.mappers[eventType]
}

// BuildPreview creates a Preview from an Event using the registered mapper.
func (r *PreviewRegistry) BuildPreview(ev Event) Preview {
	p := Preview{
		UUID:      ev.UUID,
		Type:      ev.Type,
		Payload:   ev.Payload,
		Timestamp: ev.Timestamp,
		Project:   ev.Project,
		IsPinned:  ev.IsPinned,
		IsSticky:  payloadIsSticky(ev.Payload),
	}

	mapper := r.Get(ev.Type)
	if mapper != nil {
		if preview, err := mapper.ToPreview(ev.Payload); err == nil {
			p.Payload = preview
		}
		p.SearchableText = mapper.ToSearchableText(ev.Payload)
	}
	p.Facets = FacetMap(r.Facets(ev.Type, ev.Payload))

	return p
}

// payloadIsSticky reports a top-level "is_sticky": true in a payload. The
// substring check skips decoding payloads that do not mention it.
func payloadIsSticky(payload json.RawMessage) bool {
	if !bytes.Contains(payload, []byte(`"is_sticky"`)) {
		return false
	}
	var p struct {
		IsSticky bool `json:"is_sticky"`
	}
	return json.Unmarshal(payload, &p) == nil && p.IsSticky
}

// Facets returns the filterable values of a payload of eventType, or nil
// when its mapper extracts none.
func (r *PreviewRegistry) Facets(eventType string, payload json.RawMessage) []Facet {
	if fx, ok := r.Get(eventType).(FacetExtractor); ok {
		return fx.Facets(payload)
	}
	return nil
}
