package sentry

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// storeLogs batch inserts Sentry native log items.
func storeLogs(db *sql.DB, logs []LogRecord, project string) error {
	project = projectKey(project)
	if len(logs) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(
		`INSERT INTO sentry_logs
			(id, trace_id, span_id, level, severity_number, body, attributes, log_ts, project_id, source, service_name, stored_at, seq)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("prepare sentry_logs: %w", err)
	}
	defer stmt.Close()

	failed := map[string]bool{} // traces that got an error log
	storedAt := time.Now().UnixMicro()
	for _, log := range logs {
		id := event.GenerateUUID()

		var attrs *string
		if log.Attributes != nil {
			b, _ := json.Marshal(log.Attributes)
			s := string(b)
			attrs = &s
		}

		var sevNum *int
		if log.SeverityNumber > 0 {
			v := log.SeverityNumber
			sevNum = &v
		}

		logTS := parseLogTimestamp(log.Timestamp.Number())

		seq, err := storage.NextChange(context.Background(), tx)
		if err != nil {
			return err
		}
		_, err = stmt.Exec(
			id,
			nullIfEmpty(log.TraceID),
			nullIfEmpty(log.SpanID),
			log.Level,
			sevNum,
			log.Body,
			attrs,
			logTS,
			project,
			spanSource(log.Source),
			nullIfEmpty(firstNonEmpty(log.ServiceName, sentryLogService(log.Attributes))),
			storedAt,
			seq,
		)
		if err != nil {
			return fmt.Errorf("insert sentry_logs: %w", err)
		}
		if log.Level == "error" || log.Level == "fatal" { // errorLogLevelsSQL
			failed[log.TraceID] = true
		}
	}

	for traceID := range failed {
		if err := touchTrace(tx, traceID); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// parseLogTimestamp handles both float epoch seconds and string ISO timestamps.
func parseLogTimestamp(ts json.Number) *string {
	if ts == "" {
		return nil
	}

	if tm, ok := epochToTime(string(ts)); ok {
		t := tm.Format(time.RFC3339Nano)
		return &t
	}

	s := string(ts)
	return &s
}

// sentryLogService names the service of a Sentry SDK log from its attributes:
// service.name, else the server name (server.address, sentry.server.address).
// Attribute values come plain or typed ({"value": …, "type": "string"}).
func sentryLogService(attrs map[string]any) string {
	for _, key := range []string{"service.name", "server.address", "sentry.server.address"} {
		v := attrs[key]
		if typed, ok := v.(map[string]any); ok {
			v = typed["value"]
		}
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}
