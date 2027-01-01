package module

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/storage"
)

// Module is the interface every event module must implement.
// Embed BaseModule to get no-op defaults for optional methods.
type Module interface {
	// Name returns a human-readable module name (e.g., "Sentry").
	Name() string

	// Type returns the event type string stored in the events table.
	Type() string

	// RegisterRoutes adds module-specific API routes to the router.
	RegisterRoutes(mux *http.ServeMux, store event.Store)

	// HTTPHandler returns a handler that inspects an incoming request
	// and either claims it or returns nil. Return nil if this module
	// has no HTTP ingestion (e.g., TCP-only modules).
	HTTPHandler() HTTPIngestionHandler

	// TCPServers returns TCP server configurations this module needs.
	TCPServers() []tcp.ServerConfig

	// PreviewMapper returns the mapper for converting payloads to previews.
	PreviewMapper() event.PreviewMapper

	// RegisterMigrations registers module-specific SQL migration files.
	RegisterMigrations(migrator *storage.Migrator) error

	// OnInit is called once at startup after migrations are applied.
	OnInit(db *sql.DB) error

	// OnEventStored is called after any event is persisted.
	OnEventStored(ev event.Event)
}

// HTTPIngestionHandler decides if an HTTP request belongs to a module.
type HTTPIngestionHandler interface {
	// Priority determines ordering. Lower runs first. HttpDumps = 9999.
	Priority() int

	// Match returns true if this module should handle the request.
	Match(r *http.Request) bool

	// Handle processes the request and returns the event to store.
	Handle(r *http.Request) (*event.Incoming, error)
}

// ProtectedRoutesRegistrar is an optional Module add-on for API routes that
// must sit behind the API's auth middleware. It is called after the
// middleware is built, unlike RegisterRoutes.
type ProtectedRoutesRegistrar interface {
	RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler)
}

// EventDeleteListener is an optional Module add-on for modules that keep
// data outside the events table (files, side tables). It is called after
// events were removed by a single delete, a clear-all or a batch delete.
type EventDeleteListener interface {
	OnEventsDeleted(uuids []string)
}

// EventReplaceListener is an optional Module add-on for modules that keep
// data outside the events table keyed by something in the payload. It is
// called after a replace key updated stored event old in place with the
// payload of replacement (replacement.UUID is old.UUID).
type EventReplaceListener interface {
	OnEventReplaced(old, replacement event.Event)
}

// ContextUser is an optional Module add-on for modules that hold a request open
// as long as its client does (a stream). The server stops only when every
// request has ended: ctx is done when it is about to, and they must end theirs.
type ContextUser interface {
	UntilContext(ctx context.Context)
}

// AgePruner is an optional Module add-on for modules that keep rows with no
// event card (Sentry logs, metrics, traces). Retention with max_age or
// max_size_mb calls PruneBefore to delete those rows older than cutoff; it
// returns how many it deleted. OldestShare returns the time of the last row of
// the oldest share (0..1) of those rows, zero when there are none.
type AgePruner interface {
	PruneBefore(ctx context.Context, cutoff time.Time) (int, error)
	OldestShare(ctx context.Context, share float64) (time.Time, error)
}

// EventTyper is an optional Module add-on for a module whose events have another
// type than the module: its PreviewMapper is for that one.
type EventTyper interface {
	EventType() string
}

// BaseModule provides no-op defaults for optional Module methods.
type BaseModule struct{}

func (b BaseModule) RegisterRoutes(_ *http.ServeMux, _ event.Store) {}
func (b BaseModule) HTTPHandler() HTTPIngestionHandler              { return nil }
func (b BaseModule) TCPServers() []tcp.ServerConfig                 { return nil }
func (b BaseModule) PreviewMapper() event.PreviewMapper             { return nil }
func (b BaseModule) RegisterMigrations(_ *storage.Migrator) error   { return nil }
func (b BaseModule) OnInit(_ *sql.DB) error                         { return nil }
func (b BaseModule) OnEventStored(_ event.Event)                    {}
