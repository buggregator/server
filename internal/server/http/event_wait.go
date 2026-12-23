package http

import (
	"context"
	"sort"
	"sync"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/waitapi"
)

var _ waitapi.Waiter = (*EventService)(nil)

// waitPage is how many stored events WaitEvents reads at once.
const waitPage = 100

// subscribers hands every stored event to the open waits.
type subscribers struct {
	mu   sync.Mutex
	subs map[*subscription]struct{}
}

// subscription collects the events of one wait. It keeps them all, so a
// burst during a slow match is not lost; it lives as long as one request.
type subscription struct {
	eventType, project string // "" = any

	signal chan struct{} // buffered, 1: there are events to take
	mu     sync.Mutex
	events []event.Event
}

func (s *subscribers) add(eventType, project string) *subscription {
	sub := &subscription{eventType: eventType, project: project, signal: make(chan struct{}, 1)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subs == nil {
		s.subs = map[*subscription]struct{}{}
	}
	s.subs[sub] = struct{}{}
	return sub
}

func (s *subscribers) remove(sub *subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, sub)
}

// publish never blocks ingestion: matching runs in the waiting request.
func (s *subscribers) publish(ev event.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if (sub.eventType != "" && sub.eventType != ev.Type) || (sub.project != "" && sub.project != ev.Project) {
			continue
		}
		sub.mu.Lock()
		sub.events = append(sub.events, ev)
		sub.mu.Unlock()
		select {
		case sub.signal <- struct{}{}:
		default:
		}
	}
}

func (s *subscription) take() []event.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	events := s.events
	s.events = nil
	return events
}

// WaitEvents implements waitapi.Waiter.
func (s *EventService) WaitEvents(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) ([]event.Event, error) {
	// Subscribe before reading the store: an event stored in between comes
	// both ways (found is keyed by uuid), never none.
	sub := s.waits.add(opts.Type, opts.Project)
	defer s.waits.remove(sub)

	found := map[string]event.Event{}
	add := func(ev event.Event) (done bool) {
		if match == nil || match(ev) {
			found[ev.UUID] = ev
		}
		return len(found) >= count
	}

	opts.PinnedFirst = false
	opts.Limit = waitPage
	for opts.Offset = 0; ; opts.Offset += waitPage {
		page, err := s.store.FindAll(ctx, opts)
		if err != nil {
			return oldestFirst(found), err
		}
		for _, ev := range page {
			if add(ev) {
				return oldestFirst(found), nil
			}
		}
		if len(page) < waitPage {
			break
		}
	}

	for {
		select {
		case <-ctx.Done():
			return oldestFirst(found), ctx.Err()
		case <-sub.signal:
			for _, ev := range sub.take() {
				if ev.Timestamp < opts.From ||
					!event.MatchFacets(opts.Filters, s.registry.Previews().Facets(ev.Type, ev.Payload)) {
					continue
				}
				if add(ev) {
					return oldestFirst(found), nil
				}
			}
		}
	}
}

func oldestFirst(found map[string]event.Event) []event.Event {
	events := make([]event.Event, 0, len(found))
	for _, ev := range found {
		events = append(events, ev)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Timestamp < events[j].Timestamp })
	return events
}
