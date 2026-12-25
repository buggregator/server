package event

import (
	"bytes"
	"encoding/json"
	"strings"
)

// PreviewMapper transforms full event payloads into preview/searchable form.
type PreviewMapper interface {
	ToPreview(payload json.RawMessage) (json.RawMessage, error)
	ToSearchableText(payload json.RawMessage) string
}

// EventPreviewMapper is implemented by a PreviewMapper whose preview needs
// more than the payload (the attachments of a mail); it replaces ToPreview.
type EventPreviewMapper interface {
	ToEventPreview(ev Event) (json.RawMessage, error)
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
		UUID:       ev.UUID,
		Type:       ev.Type,
		Payload:    ev.Payload,
		Timestamp:  ev.Timestamp,
		Project:    ev.Project,
		IsPinned:   ev.IsPinned,
		IsSticky:   payloadIsSticky(ev.Payload),
		ReplaceKey: ev.ReplaceKey,
	}

	mapper := r.Get(ev.Type)
	if mapper != nil {
		toPreview := func(ev Event) (json.RawMessage, error) { return mapper.ToPreview(ev.Payload) }
		if em, ok := mapper.(EventPreviewMapper); ok {
			toPreview = em.ToEventPreview
		}
		if preview, err := toPreview(ev); err == nil {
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

// MaxReplaceKey caps a replace key's length; a longer one is cut.
const MaxReplaceKey = 200

// NormalizeReplaceKey trims a replace key and cuts it to MaxReplaceKey.
func NormalizeReplaceKey(key string) string {
	key = strings.TrimSpace(key)
	if len(key) > MaxReplaceKey {
		key = strings.ToValidUTF8(key[:MaxReplaceKey], "")
	}
	return key
}

// PayloadReplaceKey reads a top-level string "replace_key" from a payload.
func PayloadReplaceKey(payload json.RawMessage) string {
	if !bytes.Contains(payload, []byte(`"replace_key"`)) {
		return ""
	}
	var p struct {
		ReplaceKey any `json:"replace_key"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return ""
	}
	s, _ := p.ReplaceKey.(string)
	return NormalizeReplaceKey(s)
}

// Facets returns the filterable values of a payload of eventType, or nil
// when its mapper extracts none.
func (r *PreviewRegistry) Facets(eventType string, payload json.RawMessage) []Facet {
	if fx, ok := r.Get(eventType).(FacetExtractor); ok {
		return fx.Facets(payload)
	}
	return nil
}

// FailureDetector is implemented by a PreviewMapper whose events can mean
// that the app failed (GET /api/assert/no-errors): it reports whether this
// one does, with a line that names the failure.
type FailureDetector interface {
	Failure(payload json.RawMessage) (message string, failed bool)
}

// Failure reports whether a payload of eventType is a failure of the app.
func (r *PreviewRegistry) Failure(eventType string, payload json.RawMessage) (string, bool) {
	if fd, ok := r.Get(eventType).(FailureDetector); ok {
		return fd.Failure(payload)
	}
	return "", false
}
