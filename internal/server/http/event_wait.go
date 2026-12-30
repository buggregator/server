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

// subscribers wakes the open waits when an event is stored or changed.
type subscribers struct {
	mu   sync.Mutex
	subs map[*subscription]struct{}
}

// subscription is one wait. It only signals: the wait reads what came from the
// store, by its cursor, so nothing is lost or seen twice.
type subscription struct {
	eventType, project string        // "" = any
	signal             chan struct{} // buffered, 1: there is something to read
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

// publish never blocks ingestion: reading and matching run in the waiting
// request. Call it after the event is stored.
func (s *subscribers) publish(ev event.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if (sub.eventType != "" && sub.eventType != ev.Type) || (sub.project != "" && sub.project != ev.Project) {
			continue
		}
		select {
		case sub.signal <- struct{}{}:
		default:
		}
	}
}

// WaitEvents implements waitapi.Waiter.
func (s *EventService) WaitEvents(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) ([]event.Event, error) {
	// Subscribe before reading the store, so no event falls in between.
	sub := s.waits.add(opts.Type, opts.Project)
	defer s.waits.remove(sub)

	allFilters := opts.Filters
	var filters []event.FacetFilter // those the store did not apply

	found := map[string]event.Event{}
	// read goes through the events of opts, newest first, and leaves the moment
	// it began at as the next since. The first time count matches are enough;
	// later all changes count, as one of them may undo a match.
	first := true
	read := func() error {
		var began event.Cursor
		for opts.Offset = 0; ; opts.Offset += waitPage {
			page, err := s.store.List(ctx, opts)
			if err != nil {
				return err
			}
			if opts.Offset == 0 {
				began = page.Cursor
			}
			for _, ev := range page.Events {
				if (match == nil || match(ev)) && event.MatchFacets(filters, s.registry.Previews().Facets(ev.Type, ev.Payload)) {
					found[ev.UUID] = ev
				} else {
					delete(found, ev.UUID) // it matched before it changed
				}
				if first && len(found) >= count {
					return nil
				}
			}
			if len(page.Events) < waitPage {
				break
			}
		}
		// From here on every change is read, also of an event that no longer
		// passes the filters; Go checks them.
		first, opts.Since, filters, opts.Filters = false, &began, allFilters, nil
		return nil
	}

	opts.PinnedFirst = false
	opts.Limit = waitPage
	for {
		if err := read(); err != nil {
			return oldestFirst(found), err
		}
		if len(found) >= count {
			events := oldestFirst(found)
			return events[len(events)-count:], nil
		}
		select {
		case <-ctx.Done():
			return oldestFirst(found), ctx.Err()
		case <-sub.signal:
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
