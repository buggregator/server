package sentry

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"time"
)

// The Sentry tables hold rows the events table does not: the structured copy
// of an error (deleted here with its event card), and logs, metrics,
// transactions and spans, which have no card at all (aged out by retention).

// deleteBatch bounds the UUIDs of one statement (SQL parameters).
const deleteBatch = 500

// OnEventsDeleted removes the structured copy of deleted error events.
func (m *Module) OnEventsDeleted(uuids []string) {
	if m.db == nil || len(uuids) == 0 {
		return
	}
	if err := deleteErrorEvents(context.Background(), m.db, uuids); err != nil {
		slog.Warn("sentry: failed to delete rows of deleted events", "err", err)
	}
}

func deleteErrorEvents(ctx context.Context, db *sql.DB, uuids []string) error {
	for start := 0; start < len(uuids); start += deleteBatch {
		chunk := uuids[start:min(start+deleteBatch, len(uuids))]
		if err := inTx(ctx, db, func(tx *sql.Tx) error { return deleteErrorRows(ctx, tx, chunk...) }); err != nil {
			return err
		}
	}
	return nil
}

// deleteErrorRows deletes the errors stored under these event ids.
func deleteErrorRows(ctx context.Context, tx *sql.Tx, eventIDs ...string) error {
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(eventIDs)), ",") + ")"
	args := make([]any, len(eventIDs))
	for i, u := range eventIDs {
		args[i] = u
	}
	ids := `(SELECT id FROM sentry_error_events WHERE event_id IN ` + in + `)`
	for _, st := range []string{
		`DELETE FROM sentry_breadcrumbs WHERE error_event_id IN ` + ids,
		`DELETE FROM sentry_exceptions WHERE error_event_id IN ` + ids,
		`DELETE FROM sentry_error_events WHERE event_id IN ` + in,
	} {
		if _, err := tx.ExecContext(ctx, st, args...); err != nil {
			return err
		}
	}
	return nil
}

// PruneBefore deletes Sentry rows older than cutoff that no event card keeps:
// logs and metrics by received_at, transactions and spans by start_ts (or,
// without one, by their trace's last_seen), and
// structured errors whose card is already gone. Errors of a kept (pinned)
// card stay. It implements module.AgePruner for retention.
func (m *Module) PruneBefore(ctx context.Context, cutoff time.Time) (int, error) {
	if m.db == nil {
		return 0, nil
	}
	return pruneBefore(ctx, m.db, cutoff)
}

// OldestShare returns the time of the last row of the oldest share (0..1) of
// the rows PruneBefore deletes, table by table: the earliest of them, zero when
// there are none. Rows a card may keep (errors, feedback) are left out, so
// PruneBefore just after the returned time always deletes something.
func (m *Module) OldestShare(ctx context.Context, share float64) (time.Time, error) {
	var oldest time.Time
	if m.db == nil {
		return oldest, nil
	}
	for _, src := range []struct{ col, from string }{
		{"received_at", "sentry_logs"},
		{"received_at", "sentry_metrics"},
		{"start_ts", "sentry_transactions WHERE start_ts IS NOT NULL"},
		{"start_ts", "sentry_spans WHERE start_ts IS NOT NULL"},
		{"started_at", "cron_checkins"},
		{"last_seen", `sentry_traces WHERE trace_id IN (SELECT trace_id FROM sentry_spans WHERE start_ts IS NULL
			UNION SELECT trace_id FROM sentry_transactions WHERE start_ts IS NULL)`},
	} {
		var n int
		if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+src.from).Scan(&n); err != nil {
			return oldest, err
		}
		if n == 0 {
			continue
		}
		var unix sql.NullInt64
		err := m.db.QueryRowContext(ctx, `SELECT CAST(strftime('%s', `+src.col+`) AS INTEGER) FROM `+src.from+
			` ORDER BY `+src.col+` LIMIT 1 OFFSET ?`, int(float64(n-1)*share)).Scan(&unix)
		if err == sql.ErrNoRows || (err == nil && !unix.Valid) {
			continue
		}
		if err != nil {
			return oldest, err
		}
		if t := time.Unix(unix.Int64, 0); oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}
	return oldest, nil
}

func pruneBefore(ctx context.Context, db *sql.DB, cutoff time.Time) (int, error) {
	// received_at is datetime('now'); start_ts is ISO with T and Z. Each bound
	// is in its column's format so the text comparison is by time.
	dt := cutoff.UTC().Format("2006-01-02 15:04:05")
	iso := cutoff.UTC().Format("2006-01-02T15:04:05")
	orphan := `received_at < ? AND event_id NOT IN (SELECT uuid FROM events)`
	// A span or transaction sent without a start time ages with its trace's
	// last write.
	noStart := `start_ts IS NULL AND trace_id IN (SELECT trace_id FROM sentry_traces WHERE last_seen < ?)`

	deleted := 0
	err := inTx(ctx, db, func(tx *sql.Tx) error {
		stmts := []struct {
			sql   string
			arg   string
			count bool
		}{
			{`CREATE TEMP TABLE IF NOT EXISTS sentry_clear_traces (trace_id TEXT PRIMARY KEY)`, "", false},
			{`DELETE FROM sentry_clear_traces`, "", false},
			{`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_spans WHERE start_ts < ?`, iso, false},
			{`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_transactions WHERE start_ts < ?`, iso, false},
			{`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_spans WHERE ` + noStart, dt, false},
			{`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_transactions WHERE ` + noStart, dt, false},
			{`DELETE FROM sentry_spans WHERE transaction_id IN (SELECT id FROM sentry_transactions WHERE ` + noStart + `)`, dt, true},
			{`DELETE FROM sentry_spans WHERE ` + noStart, dt, true},
			{`DELETE FROM sentry_transactions WHERE ` + noStart, dt, true},
			{`DELETE FROM sentry_spans WHERE transaction_id IN (SELECT id FROM sentry_transactions WHERE start_ts < ?)`, iso, true},
			{`DELETE FROM sentry_spans WHERE start_ts < ?`, iso, true},
			{`DELETE FROM sentry_transactions WHERE start_ts < ?`, iso, true},
			{`DELETE FROM sentry_queue_jobs WHERE transaction_id NOT IN (SELECT id FROM sentry_transactions)`, "", false},
			{`DELETE FROM sentry_logs WHERE received_at < ?`, dt, true},
			{`DELETE FROM sentry_metrics WHERE received_at < ?`, dt, true},
			// Feedback on an error stays while that error's card exists (a pinned
			// card is never pruned).
			{`DELETE FROM cron_checkins WHERE started_at < ?`, iso, true},
			{`DELETE FROM sentry_feedback WHERE received_at < ? AND (event_id = '' OR event_id NOT IN (SELECT uuid FROM events))`, dt, true},
			{`DELETE FROM sentry_breadcrumbs WHERE error_event_id IN (SELECT id FROM sentry_error_events WHERE ` + orphan + `)`, dt, false},
			{`DELETE FROM sentry_exceptions WHERE error_event_id IN (SELECT id FROM sentry_error_events WHERE ` + orphan + `)`, dt, false},
			{`DELETE FROM sentry_error_events WHERE ` + orphan, dt, true},
		}
		for _, st := range stmts {
			var args []any
			if st.arg != "" {
				args = []any{st.arg}
			}
			res, err := tx.ExecContext(ctx, st.sql, args...)
			if err != nil {
				return err
			}
			if st.count {
				n, _ := res.RowsAffected()
				deleted += int(n)
			}
		}
		for _, st := range tidyTracesStmts {
			if _, err := tx.ExecContext(ctx, st); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func inTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
