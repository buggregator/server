package http

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/ws"
)

const defaultProject = "default"

// EventService handles the store -> preview -> broadcast -> notify pipeline.
type EventService struct {
	store    event.Store
	hub      *ws.Hub
	registry *module.Registry
	metrics  *metrics.Collector
	db       *sql.DB // optional; used to auto-register new project keys
	waits    subscribers
}

func NewEventService(store event.Store, hub *ws.Hub, registry *module.Registry, m *metrics.Collector, db *sql.DB) *EventService {
	return &EventService{store: store, hub: hub, registry: registry, metrics: m, db: db}
}

// HandleIncoming stores an event, broadcasts preview, and notifies modules.
func (s *EventService) HandleIncoming(ctx context.Context, inc *event.Incoming) error {
	// Follow-ups wait for each other. One whose client gave up meanwhile was
	// received in full and is not sent again: it is kept.
	if inc.Merge != nil {
		ctx = context.WithoutCancel(ctx)
	}

	// Assign default project if not set.
	if inc.Project == "" {
		inc.Project = defaultProject
	}

	// Auto-register the project so the frontend can see and switch to it.
	// Sentry events arrive with a project key derived from the DSN path
	// (e.g. /api/123/envelope/ → "123"), which won't exist in the projects
	// table seeded only with "default". Without this row, the frontend filters
	// the event out of the events list and the sidebar dot stays unlit.
	if s.db != nil && inc.Project != defaultProject {
		if _, err := s.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO projects (key, name) VALUES (?, ?)`,
			inc.Project, inc.Project,
		); err != nil {
			slog.Warn("failed to register project", "key", inc.Project, "err", err)
		}
	}

	// A follow-up of a stored event is merged into it. The lock covers the
	// first insert too, so a follow-up racing its first payload still merges.
	if inc.ReplaceKey != "" {
		inc.ReplaceKey = event.NormalizeReplaceKey(inc.ReplaceKey)
	} else {
		inc.ReplaceKey = event.PayloadReplaceKey(inc.Payload)
	}

	// Merges and replaces read a stored event and write it back: one at a
	// time, so two follow-ups or two events with one key do not race. The
	// lock is held through store, broadcast and NotifyEventStored (webhooks
	// included): fine at a debugging tool's event rates.
	if (inc.Merge != nil && inc.UUID != "") || inc.ReplaceKey != "" {
		mergeMu.Lock()
		defer mergeMu.Unlock()
	}

	if inc.Merge != nil && inc.UUID != "" {
		stored, err := s.store.FindByUUID(ctx, inc.UUID)
		if err != nil {
			return err
		}
		// A follow-up to an event that replaced another one by key: that
		// event lives on under the uuid it replaced.
		if kept, ok := replacedUUIDs.get(inc.UUID); stored == nil && ok {
			if stored, err = s.store.FindByUUID(ctx, kept); err != nil {
				return err
			}
		}
		// Same project too: another project's event is never changed.
		if stored != nil && stored.Type == inc.Type && stored.Project == inc.Project {
			err := s.merge(ctx, stored, inc)
			switch {
			case errors.Is(err, event.ErrMergeLimit):
				slog.Warn("event follow-up dropped", "uuid", stored.UUID, "type", stored.Type, "reason", err)
				return nil
			case !errors.Is(err, event.ErrNotFound):
				return err
			}
			// Deleted after FindByUUID: the follow-up is stored as a new event.
		}
	}

	if inc.ReplaceKey != "" {
		done, err := s.replace(ctx, inc)
		if done || err != nil {
			return err
		}
	}

	ev := event.NewEvent(inc)

	start := time.Now()
	if err := s.store.Store(ctx, ev); err != nil {
		if s.metrics != nil {
			s.metrics.EventsIngestionErrors.WithLabelValues(ev.Type, "store_failed").Inc()
		}
		return err
	}
	duration := time.Since(start).Seconds()

	if s.metrics != nil {
		s.metrics.EventsReceivedTotal.WithLabelValues(ev.Type, ev.Project).Inc()
		s.metrics.EventsIngestionDuration.WithLabelValues(ev.Type).Observe(duration)
		s.metrics.EventsPayloadBytes.WithLabelValues(ev.Type).Observe(float64(len(ev.Payload)))
	}

	slog.Info("event stored", "uuid", ev.UUID, "type", ev.Type, "project", ev.Project)
	s.waits.publish(ev)

	// Build preview and broadcast to project-specific channel.
	preview := s.registry.Previews().BuildPreview(ev)
	s.hub.Broadcast("events.project."+ev.Project, "event.received", preview)

	// Notify modules (e.g., webhooks).
	s.registry.NotifyEventStored(ev)

	return nil
}

// mergeMu serializes merges and replaces.
var mergeMu sync.Mutex

// replace updates the stored event of inc's project, type and replace key
// in place: it keeps its uuid and pin and gets inc's payload and time. done
// is false when there is no such event (inc is then stored as a new one).
// inc.UUID becomes the kept uuid, so the client's answer names it.
func (s *EventService) replace(ctx context.Context, inc *event.Incoming) (done bool, err error) {
	old, err := s.store.FindByReplaceKey(ctx, inc.Project, inc.Type, inc.ReplaceKey)
	if err != nil || old == nil {
		return false, err
	}
	ev := event.NewEvent(inc)
	start := time.Now()
	if err := s.store.Replace(ctx, old.UUID, ev); err != nil {
		if errors.Is(err, event.ErrNotFound) {
			return false, nil
		}
		if s.metrics != nil {
			s.metrics.EventsIngestionErrors.WithLabelValues(ev.Type, "store_failed").Inc()
		}
		return false, err
	}
	if s.metrics != nil {
		s.metrics.EventsReceivedTotal.WithLabelValues(ev.Type, ev.Project).Inc()
		s.metrics.EventsIngestionDuration.WithLabelValues(ev.Type).Observe(time.Since(start).Seconds())
		s.metrics.EventsPayloadBytes.WithLabelValues(ev.Type).Observe(float64(len(ev.Payload)))
	}

	replaced := *old
	replaced.Payload = ev.Payload
	replaced.Timestamp = ev.Timestamp
	replaced.ReplaceKey = ev.ReplaceKey
	if ev.UUID != old.UUID {
		replacedUUIDs.put(ev.UUID, old.UUID)
	}
	inc.UUID = old.UUID

	slog.Info("event replaced", "uuid", old.UUID, "type", old.Type, "project", old.Project, "replace_key", ev.ReplaceKey)
	s.waits.publish(replaced)

	s.registry.NotifyEventReplaced(*old, replaced)
	preview := s.registry.Previews().BuildPreview(replaced)
	s.hub.Broadcast("events.project."+replaced.Project, "event.received", preview)
	s.registry.NotifyEventStored(replaced)
	return true, nil
}

// replacedUUIDs maps the uuid an event came with to the uuid of the event it
// replaced by key, for follow-ups (Ray) and requests that name the first one.
// Bounded: the oldest entries go first.
var replacedUUIDs = &uuidAliases{max: 4096, m: map[string]string{}}

type uuidAliases struct {
	mu    sync.Mutex
	max   int
	m     map[string]string
	order []string
}

func (a *uuidAliases) get(uuid string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	kept, ok := a.m[uuid]
	return kept, ok
}

func (a *uuidAliases) put(uuid, kept string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.m[uuid]; !ok {
		a.order = append(a.order, uuid)
	}
	a.m[uuid] = kept
	for len(a.order) > a.max {
		delete(a.m, a.order[0])
		a.order = a.order[1:]
	}
}

// merge folds inc into the stored event and re-broadcasts it; the UI replaces
// the event with the same uuid. Modules are not notified again.
func (s *EventService) merge(ctx context.Context, stored *event.Event, inc *event.Incoming) error {
	payload, err := inc.Merge(stored.Payload)
	if err != nil {
		return err
	}
	if err := s.store.UpdatePayload(ctx, stored.UUID, payload); err != nil {
		return err
	}
	stored.Payload = payload
	slog.Info("event merged", "uuid", stored.UUID, "type", stored.Type, "project", stored.Project)
	s.waits.publish(*stored)
	preview := s.registry.Previews().BuildPreview(*stored)
	s.hub.Broadcast("events.project."+stored.Project, "event.received", preview)
	return nil
}

// Find returns the event a request names, nil when there is none: by its uuid,
// or by the uuid of an event that replaced it by key.
func (s *EventService) Find(ctx context.Context, uuid string) (*event.Event, error) {
	ev, err := s.store.FindByUUID(ctx, uuid)
	if ev != nil || err != nil {
		return ev, err
	}
	if kept, ok := replacedUUIDs.get(uuid); ok {
		return s.store.FindByUUID(ctx, kept)
	}
	return nil, nil
}

// Delete removes one event, named as for Find, and tells the open pages. An
// unknown uuid is event.ErrNotFound and is not broadcast.
func (s *EventService) Delete(ctx context.Context, uuid string) error {
	// Read first only for its own uuid and the project to announce it in: the
	// store decides whether there was an event, so of two deletes at once one is
	// told so.
	ev, _ := s.Find(ctx, uuid)
	if ev != nil {
		uuid = ev.UUID
	}
	if err := s.store.Delete(ctx, uuid); err != nil {
		return err
	}
	project := ""
	if ev != nil {
		project = ev.Project
	}
	s.BroadcastDeleted(uuid, project)
	return nil
}

// BroadcastDeleted broadcasts event deletion.
func (s *EventService) BroadcastDeleted(uuid, project string) {
	if project == "" {
		project = defaultProject
	}
	data := map[string]string{"uuid": uuid, "project": project}
	s.hub.Broadcast("events.project."+project, "event.deleted", data)
}

// BroadcastCleared broadcasts events cleared. A clear without a project
// deletes every project's events, so it is announced on every project channel.
// Only a clear with a time bound has data: the bound, and what else narrowed
// the clear, so a page knows which of its events went. A clear by uuids names
// those of deleted: a pinned or a newer event it asked for may have stayed.
func (s *EventService) BroadcastCleared(opts event.DeleteOptions, deleted []string) {
	var data any
	if opts.Until > 0 {
		d := map[string]any{"until": opts.Until.Seconds()}
		if len(opts.UUIDs) > 0 {
			d["uuids"] = append([]string{}, deleted...) // [] and not null: none of them went
		} else if opts.Type != "" {
			d["type"] = opts.Type
		}
		if opts.KeepPinned {
			d["keep_pinned"] = true
		}
		data = d
	}
	if opts.Project != "" {
		s.hub.Broadcast("events.project."+opts.Project, "events.cleared", data)
		return
	}
	seen := map[string]bool{}
	for _, key := range append([]string{defaultProject}, s.hub.ProjectKeys()...) {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		s.hub.Broadcast("events.project."+key, "events.cleared", data)
	}
}
