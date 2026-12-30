package event

import (
	"context"
	"encoding/json"
	"time"
)

// FindOptions configures event listing queries.
type FindOptions struct {
	Type    string
	Project string
	Limit   int
	Offset  int

	// Types and Projects select events of any of these; empty: no bound.
	Types    []string
	Projects []string

	// From and To bound the selection by event time (unix seconds with a
	// fraction, same as Event.Timestamp). Zero means "no bound".
	From float64
	To   float64

	// PinnedFirst puts pinned events before the rest, so a limit never
	// pushes a pinned event out of the list.
	PinnedFirst bool

	// Filters select events by their facets (machine, environment, tags…).
	Filters []FacetFilter

	// Since selects events stored or changed after a cursor.
	Since *Cursor

	// UpTo leaves out events stored or changed after a cursor.
	UpTo *Cursor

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
	// Checked leaves events changed after it in place: the caller chose UUIDs
	// by what they were then. nil means "no bound".
	Checked *Cursor
	// Bulk: UUIDs are what a clear found, not events deleted each on its own.
	Bulk bool
}

// Page is a list of events with the cursor of the moment it was read.
type Page struct {
	Events []Event
	Cursor Cursor
	// HasMore: more events match than the limit let in.
	HasMore bool
}

// VisitFunc takes an event of Store.Walk; ev is nil when it does not pass the
// options or is gone. It returns false to refuse it: the walk stops before it.
type VisitFunc func(uuid string, ev *Event) bool

// MatchFunc is a condition on an event that the store does not know. An error
// ends the request.
type MatchFunc func(Event) (bool, error)

// Store persists and retrieves events.
type Store interface {
	Store(ctx context.Context, ev Event) error
	FindByUUID(ctx context.Context, uuid string) (*Event, error)
	FindAll(ctx context.Context, opts FindOptions) ([]Event, error)
	// List is FindAll with the cursor of that moment.
	List(ctx context.Context, opts FindOptions) (Page, error)
	// Walk goes through the events stored or changed after opts.Since (all
	// without it) in the order of their changes, the oldest change first, and
	// calls visit for each. It ends when none is left (end), when visit
	// refuses an event, or past stopAt (zero: never), and returns the cursor to
	// go on from: after the last event visited, also on an error, or of now at
	// the end. The page, order and UpTo of opts are not read.
	Walk(ctx context.Context, opts FindOptions, stopAt time.Time, visit VisitFunc) (at Cursor, end bool, err error)
	// Scan calls visit for the events of opts in the order of List, until it
	// refuses one or past stopAt (zero: never). It returns the cursor of the
	// moment it began and whether none was left out: an event stored or changed
	// after it is not visited. No query is open while visit runs, so events are
	// stored meanwhile. The page of opts is not read.
	Scan(ctx context.Context, opts FindOptions, stopAt time.Time, visit func(Event) bool) (now Cursor, end bool, err error)
	// Cursor is the cursor of now.
	Cursor(ctx context.Context) (Cursor, error)
	// Delete removes one event; ErrNotFound when there is none.
	Delete(ctx context.Context, uuid string) error
	// DeleteAll returns the uuids of the events it removed, also with an
	// error: it works in batches, and those done stay done.
	DeleteAll(ctx context.Context, opts DeleteOptions) ([]string, error)
	// CountPinned counts the pinned events of opts: those KeepPinned keeps.
	CountPinned(ctx context.Context, opts DeleteOptions) (int, error)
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
