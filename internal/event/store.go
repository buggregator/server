package event

import (
	"context"
	"encoding/json"
)

// FindOptions configures event listing queries.
type FindOptions struct {
	Type    string
	Project string
	Limit   int
	Offset  int

	// From and To bound the selection by event time (unix seconds with a
	// fraction, same as Event.Timestamp). Zero means "no bound".
	From float64
	To   float64

	// PinnedFirst puts pinned events before the rest, so a limit never
	// pushes a pinned event out of the list.
	PinnedFirst bool

	// Filters select events by their facets (machine, environment, tags…).
	Filters []FacetFilter

	// Search selects events whose indexed text (SearchTextExtractor)
	// contains every word of it, case-insensitive. Empty: no search.
	Search string
}

// DeleteOptions configures batch deletion.
type DeleteOptions struct {
	Type    string
	Project string
	UUIDs   []string
	// KeepPinned leaves pinned events in place.
	KeepPinned bool
	// Until leaves events newer than it in place; zero means "no bound".
	// It applies to UUIDs too.
	Until Until
}

// Store persists and retrieves events.
type Store interface {
	Store(ctx context.Context, ev Event) error
	FindByUUID(ctx context.Context, uuid string) (*Event, error)
	FindAll(ctx context.Context, opts FindOptions) ([]Event, error)
	// Delete removes one event; ErrNotFound when there is none.
	Delete(ctx context.Context, uuid string) error
	// DeleteAll returns the uuids of the events it removed, also with an
	// error: it works in batches, and those done stay done.
	DeleteAll(ctx context.Context, opts DeleteOptions) ([]string, error)
	// UpdatePayload replaces the payload of a stored event; ErrNotFound when
	// there is none.
	UpdatePayload(ctx context.Context, uuid string, payload json.RawMessage) error
	// FindByReplaceKey returns the stored event of project and type with
	// this replace key; nil when there is none.
	FindByReplaceKey(ctx context.Context, project, eventType, key string) (*Event, error)
	// Replace gives the stored event uuid the payload, timestamp and replace
	// key of ev, keeping its uuid and pin; ErrNotFound when there is none.
	Replace(ctx context.Context, uuid string, ev Event) error
	Pin(ctx context.Context, uuid string) error
	Unpin(ctx context.Context, uuid string) error
}
