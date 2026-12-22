package module

import (
	"context"

	"github.com/buggregator/server/v2/internal/event"
)

// EventStorer stores an event and broadcasts it: the HTTP EventService.
type EventStorer interface {
	HandleIncoming(ctx context.Context, inc *event.Incoming) error
}

// EventServiceAware is implemented by a module that stores events itself,
// outside the HTTP ingestion pipeline (TCP servers, the mock server). It is
// optional: WireEventService hands every module that implements it the app's
// one event service at startup.
type EventServiceAware interface {
	SetEventService(es EventStorer)
}

// WireEventService gives the event service to every registered module that
// implements EventServiceAware. Call it before Init: TCPServers returns
// nothing for a module without the service.
func (r *Registry) WireEventService(es EventStorer) {
	for _, m := range r.modules {
		if am, ok := m.(EventServiceAware); ok {
			am.SetEventService(es)
		}
	}
}
