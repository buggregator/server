package sentry

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// touchTrace gives a trace the next number of the order of changes: it got a
// span, a transaction or a change of its errors. A trace that is not stored
// (an error came, its transaction did not yet) has nothing to number.
func touchTrace(tx *sql.Tx, traceID string) error {
	if traceID == "" {
		return nil
	}
	seq, err := storage.NextChange(context.Background(), tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE sentry_traces SET seq = ?, changed_at = ? WHERE trace_id = ?`, seq, time.Now().UnixMicro(), traceID)
	return err
}

// When a row was stored, in unix microseconds. Rows from before the exact
// columns go by the end of their second, so that since loses none.
const (
	traceStoredSQL = `COALESCE(changed_at, CAST(strftime('%s', last_seen) AS INTEGER) * 1000000 + 999999)`
	logStoredSQL   = `COALESCE(stored_at, CAST(strftime('%s', received_at) AS INTEGER) * 1000000 + 999999)`
)

// sinceSQL is the condition for the rows after place of the cursor c. now is
// the cursor of the state read, stored one of the expressions above.
func sinceSQL(c, now event.Cursor, place event.Place, stored, id string) (string, []any) {
	switch {
	case !storage.ByPlace(c, now, place):
		return stored + ` >= ?`, []any{c.At}
	case place.IsOld():
		return `(seq IS NOT NULL OR (` + stored + `, ` + id + `) > (?, ?))`, []any{place.OldTime, place.OldID}
	}
	return `seq > ?`, []any{place.Seq}
}

// EventChanged keeps the traces in step with the events that carry their
// errors, in the transaction of the change: a Monolog error comes, goes or is
// replaced; a Sentry error is deleted on its own (how one is stored or
// replaced, store_error.go sees to). It implements storage.ChangeFunc.
func (m *Module) EventChanged(ctx context.Context, tx *sql.Tx, old, new *event.Event) error {
	if old != nil && old.Type == "sentry" {
		if new != nil {
			return nil
		}
		traces, err := errorTraces(ctx, tx, old.UUID)
		if err != nil {
			return err
		}
		if err := deleteErrorRows(ctx, tx, old.UUID); err != nil {
			return err
		}
		for _, id := range traces {
			if err := touchTrace(tx, id); err != nil {
				return err
			}
		}
		return nil
	}
	before, after := monologErrorTrace(old), monologErrorTrace(new)
	if before == after {
		// The same trace still has its error; a new record brings one more.
		if old != nil || new == nil {
			return nil
		}
		return touchTrace(tx, after)
	}
	if err := touchTrace(tx, before); err != nil {
		return err
	}
	return touchTrace(tx, after)
}

// monologErrorTrace is the trace a Monolog record is an error of, "" for none.
// The levels are those /api/logs shows as error and fatal.
func monologErrorTrace(ev *event.Event) string {
	if ev == nil || ev.Type != "monolog" {
		return ""
	}
	var rec struct {
		LevelName any             `json:"level_name"`
		Context   json.RawMessage `json:"context"`
		Extra     json.RawMessage `json:"extra"`
	}
	if json.Unmarshal(ev.Payload, &rec) != nil {
		return ""
	}
	level, _ := rec.LevelName.(string)
	switch strings.ToLower(level) {
	case "error", "critical", "alert", "emergency", "fatal":
	default:
		return ""
	}
	for _, raw := range []json.RawMessage{rec.Extra, rec.Context} {
		// PHP writes an empty context as [].
		var data struct {
			TraceID any `json:"trace_id"`
		}
		if json.Unmarshal(raw, &data) == nil {
			if id, _ := data.TraceID.(string); id != "" {
				return id
			}
		}
	}
	return ""
}

// errorTraces are the traces of the errors stored under eventID.
func errorTraces(ctx context.Context, tx *sql.Tx, eventID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT trace_id FROM sentry_error_events WHERE event_id = ? AND trace_id IS NOT NULL`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
