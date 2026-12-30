package metrics

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// InstrumentedStore wraps event.Store with Prometheus metrics.
type InstrumentedStore struct {
	inner     event.Store
	collector *Collector
}

// NewInstrumentedStore wraps a store with metrics instrumentation.
// It also seeds the events_stored_total gauge from the database.
func NewInstrumentedStore(inner event.Store, collector *Collector, db *sql.DB) *InstrumentedStore {
	s := &InstrumentedStore{inner: inner, collector: collector}
	s.seedGauge(db)
	return s
}

// seedGauge initializes the events_stored_total gauge from current DB state.
func (s *InstrumentedStore) seedGauge(db *sql.DB) {
	rows, err := db.Query(`SELECT type, COUNT(*) FROM events GROUP BY type`)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var eventType string
		var count float64
		if rows.Scan(&eventType, &count) == nil {
			s.collector.EventsStoredTotal.WithLabelValues(eventType).Set(count)
		}
	}
}

func (s *InstrumentedStore) Store(ctx context.Context, ev event.Event) error {
	start := time.Now()
	err := s.inner.Store(ctx, ev)
	s.collector.StorageQueryDuration.WithLabelValues("store").Observe(time.Since(start).Seconds())
	if err == nil {
		s.collector.EventsStoredTotal.WithLabelValues(ev.Type).Inc()
	}
	return err
}

func (s *InstrumentedStore) FindByUUID(ctx context.Context, uuid string) (*event.Event, error) {
	start := time.Now()
	ev, err := s.inner.FindByUUID(ctx, uuid)
	s.collector.StorageQueryDuration.WithLabelValues("find_by_uuid").Observe(time.Since(start).Seconds())
	return ev, err
}

func (s *InstrumentedStore) FindAll(ctx context.Context, opts event.FindOptions) ([]event.Event, error) {
	start := time.Now()
	events, err := s.inner.FindAll(ctx, opts)
	s.collector.StorageQueryDuration.WithLabelValues("find_all").Observe(time.Since(start).Seconds())
	return events, err
}

func (s *InstrumentedStore) List(ctx context.Context, opts event.FindOptions) (event.Page, error) {
	start := time.Now()
	page, err := s.inner.List(ctx, opts)
	s.collector.StorageQueryDuration.WithLabelValues("list").Observe(time.Since(start).Seconds())
	return page, err
}

func (s *InstrumentedStore) Walk(ctx context.Context, opts event.FindOptions, stopAt time.Time, visit event.VisitFunc) (event.Cursor, bool, error) {
	return s.inner.Walk(ctx, opts, stopAt, visit)
}

func (s *InstrumentedStore) Scan(ctx context.Context, opts event.FindOptions, stopAt time.Time, visit func(event.Event) bool) (event.Cursor, bool, error) {
	return s.inner.Scan(ctx, opts, stopAt, visit)
}

func (s *InstrumentedStore) Cursor(ctx context.Context) (event.Cursor, error) {
	return s.inner.Cursor(ctx)
}

// FacetCounts passes through to the inner store when it counts facets
// (storage.SQLiteStore); otherwise there are none.
func (s *InstrumentedStore) FacetCounts(ctx context.Context, opts event.FindOptions, perKey int) (map[string][]event.FacetCount, error) {
	fc, ok := s.inner.(interface {
		FacetCounts(context.Context, event.FindOptions, int) (map[string][]event.FacetCount, error)
	})
	if !ok {
		return map[string][]event.FacetCount{}, nil
	}
	start := time.Now()
	counts, err := fc.FacetCounts(ctx, opts, perKey)
	s.collector.StorageQueryDuration.WithLabelValues("facet_counts").Observe(time.Since(start).Seconds())
	return counts, err
}

// Histogram passes through to the inner store when it counts events per
// time bucket (storage.SQLiteStore); otherwise there are none.
func (s *InstrumentedStore) Histogram(ctx context.Context, opts event.FindOptions, bucketSec int64) ([]storage.HistogramBucket, int64, error) {
	h, ok := s.inner.(interface {
		Histogram(context.Context, event.FindOptions, int64) ([]storage.HistogramBucket, int64, error)
	})
	if !ok {
		return []storage.HistogramBucket{}, bucketSec, nil
	}
	start := time.Now()
	data, used, err := h.Histogram(ctx, opts, bucketSec)
	s.collector.StorageQueryDuration.WithLabelValues("histogram").Observe(time.Since(start).Seconds())
	return data, used, err
}

func (s *InstrumentedStore) Delete(ctx context.Context, uuid string) error {
	// Look up the event type before deleting so we can decrement the gauge.
	ev, _ := s.inner.FindByUUID(ctx, uuid)

	start := time.Now()
	err := s.inner.Delete(ctx, uuid)
	s.collector.StorageQueryDuration.WithLabelValues("delete").Observe(time.Since(start).Seconds())
	if err == nil && ev != nil {
		s.collector.EventsStoredTotal.WithLabelValues(ev.Type).Dec()
	}
	return err
}

func (s *InstrumentedStore) DeleteAll(ctx context.Context, opts event.DeleteOptions) ([]string, error) {
	start := time.Now()
	uuids, err := s.inner.DeleteAll(ctx, opts)
	s.collector.StorageQueryDuration.WithLabelValues("delete_all").Observe(time.Since(start).Seconds())
	if err == nil {
		// Re-seed gauge after bulk delete since we don't know exactly what was removed.
		s.collector.EventsStoredTotal.Reset()
	}
	return uuids, err
}

func (s *InstrumentedStore) CountPinned(ctx context.Context, opts event.DeleteOptions) (int, error) {
	start := time.Now()
	n, err := s.inner.CountPinned(ctx, opts)
	s.collector.StorageQueryDuration.WithLabelValues("count_pinned").Observe(time.Since(start).Seconds())
	return n, err
}

func (s *InstrumentedStore) UpdatePayload(ctx context.Context, uuid string, payload json.RawMessage) error {
	start := time.Now()
	err := s.inner.UpdatePayload(ctx, uuid, payload)
	s.collector.StorageQueryDuration.WithLabelValues("update_payload").Observe(time.Since(start).Seconds())
	return err
}

func (s *InstrumentedStore) FindByReplaceKey(ctx context.Context, project, eventType, key string) (*event.Event, error) {
	start := time.Now()
	ev, err := s.inner.FindByReplaceKey(ctx, project, eventType, key)
	s.collector.StorageQueryDuration.WithLabelValues("find_by_replace_key").Observe(time.Since(start).Seconds())
	return ev, err
}

func (s *InstrumentedStore) Replace(ctx context.Context, uuid string, ev event.Event) error {
	start := time.Now()
	err := s.inner.Replace(ctx, uuid, ev)
	s.collector.StorageQueryDuration.WithLabelValues("replace").Observe(time.Since(start).Seconds())
	return err
}

func (s *InstrumentedStore) Pin(ctx context.Context, uuid string) error {
	start := time.Now()
	err := s.inner.Pin(ctx, uuid)
	s.collector.StorageQueryDuration.WithLabelValues("pin").Observe(time.Since(start).Seconds())
	return err
}

func (s *InstrumentedStore) Unpin(ctx context.Context, uuid string) error {
	start := time.Now()
	err := s.inner.Unpin(ctx, uuid)
	s.collector.StorageQueryDuration.WithLabelValues("unpin").Observe(time.Since(start).Seconds())
	return err
}
