package event

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// Event represents a stored debugging event.
type Event struct {
	UUID      string          `json:"uuid"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp float64         `json:"timestamp"`
	Project   string          `json:"project,omitempty"`
	IsPinned  bool            `json:"is_pinned"`
	// ReplaceKey: an event of the same project and type with this key
	// replaces the stored one in place instead of adding a new entry.
	ReplaceKey string `json:"replace_key,omitempty"`
}

// Incoming is what an ingestion handler produces before storage.
type Incoming struct {
	UUID    string
	Type    string
	Payload json.RawMessage
	Project string

	// ReplaceKey, when set, makes this event replace the stored event of the
	// same project, type and key: that event keeps its uuid and pin and gets
	// this payload and time. The module sets it from its own field (Monolog
	// context, Sentry tag, mail header); the HTTP pipeline falls back to the
	// X-Buggregator-Replace-Key header, and EventService to a top-level
	// "replace_key" in the payload.
	ReplaceKey string

	// Merge, when set, folds this payload into a stored event with the same
	// UUID and type instead of storing a new one (Ray sends follow-ups such
	// as trace or color under the uuid of the first payload). It gets the
	// stored payload and returns the merged one.
	Merge func(stored json.RawMessage) (json.RawMessage, error)

	// Respond, when set, writes the HTTP answer after the event is stored,
	// instead of the default acknowledgement (a provider API the client
	// expects to answer in its own shape, e.g. Twilio's 201 with a sid).
	Respond func(w http.ResponseWriter)

	// NoEvent: the handler already stored what it needed (e.g. OTLP spans
	// and logs in their own tables) and wants no events row; the pipeline
	// only answers, with Respond when set.
	NoEvent bool

	// More holds the further events of the same request, for a provider API
	// that takes several messages in one call (SMS batches). The HTTP pipeline
	// stores them after this one.
	More []*Incoming
}

// ErrNotFound: the event is not stored (e.g. deleted meanwhile).
var ErrNotFound = errors.New("event not found")

// ErrMergeLimit: a Merge refuses a follow-up because the stored event is
// full; the follow-up is dropped.
var ErrMergeLimit = errors.New("event is full")

// Preview is the compact representation sent to the UI list and WebSocket.
type Preview struct {
	UUID           string          `json:"uuid"`
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	Timestamp      float64         `json:"timestamp"`
	Project        string          `json:"project,omitempty"`
	SearchableText string          `json:"searchable_text"`
	IsPinned       bool            `json:"is_pinned"`
	// IsSticky: the sender asked the UI to keep the event on top
	// (top-level "is_sticky": true in the payload). Set for every type,
	// since a module's preview payload drops fields it does not know.
	IsSticky bool `json:"is_sticky,omitempty"`
	// ReplaceKey: the event is updated in place by later events with the
	// same key (a live tile).
	ReplaceKey string `json:"replace_key,omitempty"`
	// Facets are the event's filterable values ({"host": ["web-1"]}), so
	// the UI can filter live events the same way the API does.
	Facets map[string][]string `json:"facets,omitempty"`
}

// NewEvent creates an Event from an Incoming with a generated timestamp.
func NewEvent(inc *Incoming) Event {
	uuid := inc.UUID
	if uuid == "" {
		uuid = GenerateUUID()
	}
	return Event{
		UUID:       uuid,
		Type:       inc.Type,
		Payload:    inc.Payload,
		Timestamp:  float64(time.Now().UnixMicro()) / 1_000_000,
		Project:    inc.Project,
		ReplaceKey: inc.ReplaceKey,
	}
}
