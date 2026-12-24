package sentry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/buggregator/server/v2/internal/event"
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
			(id, trace_id, span_id, level, severity_number, body, attributes, log_ts, project_id, source, service_name, stored_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return fmt.Errorf("prepare sentry_logs: %w", err)
	}
	defer stmt.Close()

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
		)
		if err != nil {
			return fmt.Errorf("insert sentry_logs: %w", err)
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
