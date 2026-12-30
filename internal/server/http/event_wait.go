package http

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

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

// Cursor implements waitapi.Waiter.
func (s *EventService) Cursor(ctx context.Context) (event.Cursor, error) { return s.store.Cursor(ctx) }

// WaitEvents implements waitapi.Waiter.
func (s *EventService) WaitEvents(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) ([]event.Event, error) {
	// Subscribe before reading the store, so no event falls in between.
	sub := s.waits.add(opts.Type, opts.Project)
	defer s.waits.remove(sub)

	found := map[string]event.Event{}
	opts.PinnedFirst = false
	opts.Limit = waitPage
	var now event.Cursor
	for opts.Offset = 0; ; opts.Offset += waitPage {
		page, err := s.store.List(ctx, opts)
		if err != nil {
			return oldestFirst(found), err
		}
		if opts.Offset == 0 {
			now = page.Cursor
		}
		for _, ev := range page.Events {
			if match == nil || match(ev) {
				found[ev.UUID] = ev
			}
			if len(found) >= count {
				return oldestFirst(found), nil
			}
		}
		if len(page.Events) < waitPage {
			break
		}
	}

	for {
		select {
		case <-ctx.Done():
			return oldestFirst(found), ctx.Err()
		case <-sub.signal:
		}
		// Every change is read, also of an event that matched before it.
		opts.Since = &now
		next, _, err := s.store.Walk(ctx, opts, time.Time{}, func(uuid string, ev *event.Event) bool {
			delete(found, uuid)
			if ev != nil && (match == nil || match(*ev)) {
				found[uuid] = *ev
			}
			return true
		})
		if err != nil {
			return oldestFirst(found), err
		}
		now = next
		if len(found) >= count {
			events := oldestFirst(found)
			return events[len(events)-count:], nil
		}
	}
}

// WaitChanges implements waitapi.Waiter.
func (s *EventService) WaitChanges(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) (event.Page, error) {
	sub := s.waits.add(opts.Type, opts.Project)
	defer s.waits.remove(sub)

	var page event.Page
	for {
		at, end, err := s.store.Walk(ctx, opts, time.Time{}, func(uuid string, ev *event.Event) bool {
			fits := ev != nil && (match == nil || match(*ev))
			i := slices.IndexFunc(page.Events, func(e event.Event) bool { return e.UUID == uuid })
			if fits && i < 0 && len(page.Events) == count {
				return false // one more is left
			}
			if i >= 0 {
				page.Events = slices.Delete(page.Events, i, i+1)
			}
			if fits {
				page.Events = append(page.Events, *ev)
			}
			return true
		})
		page.Cursor, page.HasMore = at, !end
		if len(page.Events) == count {
			return page, nil // also when the time ran out looking for more
		}
		if err != nil {
			return page, err
		}
		opts.Since = &at
		select {
		case <-ctx.Done():
			return page, ctx.Err()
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
