package sentry

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/buggregator/server/v2/internal/event"
	"time"
)

// storeMetrics batch inserts Sentry trace metric items.
func storeMetrics(db *sql.DB, metrics []MetricRecord, project string) error {
	project = projectKey(project)
	if len(metrics) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(
		`INSERT INTO sentry_metrics
			(id, trace_id, span_id, name, type, value, unit, attributes, metric_ts, project_id, source, service_name, series, start_ts, exemplars, stored_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("prepare sentry_metrics: %w", err)
	}
	defer stmt.Close()

	storedAt := time.Now().UnixMicro()
	for _, m := range metrics {
		if m.Name == "" {
			continue
		}

		var attrs *string
		if m.Attributes != nil {
			b, _ := json.Marshal(m.Attributes)
			s := string(b)
			attrs = &s
		}
		var exemplars string
		if len(m.Exemplars) > 0 {
			b, _ := json.Marshal(m.Exemplars)
			exemplars = string(b)
		}

		_, err = stmt.Exec(
			event.GenerateUUID(),
			nullIfEmpty(m.TraceID),
			nullIfEmpty(m.SpanID),
			m.Name,
			m.Type,
			m.Value,
			nullIfEmpty(m.Unit),
			attrs,
			parseLogTimestamp(m.Timestamp.Number()),
			project,
			spanSource(m.Source),
			nullIfEmpty(firstNonEmpty(m.ServiceName, sentryLogService(m.Attributes))),
			newMetricSeries(m.Attributes, m.Source).key(),
			nullIfEmpty(m.StartTS),
			nullIfEmpty(exemplars),
			storedAt,
		)
		if err != nil {
			return fmt.Errorf("insert sentry_metrics: %w", err)
		}
	}

	return tx.Commit()
}
