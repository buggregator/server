package storage

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// Querier is a database or a transaction to read from.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// NextChange takes the next number of the order of changes. Call it in the
// transaction that writes the change: SQLite has one writer, so the numbers go
// up in the order the changes become visible.
func NextChange(ctx context.Context, tx *sql.Tx) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `UPDATE change_seq SET seq = seq + 1 WHERE id = 1 RETURNING seq`).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("next change: %w", err)
	}
	return seq, nil
}

// Now is the cursor of the last change q sees.
func Now(ctx context.Context, q Querier) (event.Cursor, error) {
	var seq int64
	var store string
	if err := q.QueryRowContext(ctx, `SELECT seq, store FROM change_seq WHERE id = 1`).Scan(&seq, &store); err != nil {
		return event.Cursor{}, fmt.Errorf("read the change counter: %w", err)
	}
	return event.CursorAt(store, seq), nil
}

// ByPlace reports whether place, of the cursor c, is one of the store now was
// read from. A number the store has not reached yet is of a later state of it
// (a restored backup): the time decides then.
func ByPlace(c, now event.Cursor, place event.Place) bool {
	return c.Store == now.Store && place.Seq <= now.Events.Seq
}

// ChangeFunc runs in the transaction that stores (old is nil), changes or
// deletes (new is nil) an event. A clear by filters is no change of its own
// and does not call it.
type ChangeFunc func(ctx context.Context, tx *sql.Tx, old, new *event.Event) error

type changeHook struct {
	types []string
	fn    ChangeFunc
}

// OnChange registers fn for the events of types. Register at startup.
func (s *SQLiteStore) OnChange(fn ChangeFunc, types ...string) {
	s.onChange = append(s.onChange, changeHook{types: types, fn: fn})
}

func (s *SQLiteStore) hasHook(eventType string) bool {
	return slices.ContainsFunc(s.onChange, func(h changeHook) bool { return slices.Contains(h.types, eventType) })
}

func (s *SQLiteStore) runHooks(ctx context.Context, tx *sql.Tx, eventType string, old, new *event.Event) error {
	for _, h := range s.onChange {
		if slices.Contains(h.types, eventType) {
			if err := h.fn(ctx, tx, old, new); err != nil {
				return err
			}
		}
	}
	return nil
}

// TrackChanges makes the store number its changes, for cursors. It needs the
// core migrations; call it at startup, before the store is used.
func (s *SQLiteStore) TrackChanges(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS events_delete_changes
AFTER DELETE ON events
BEGIN
    DELETE FROM event_changes WHERE uuid = old.uuid;
END`); err != nil {
		return err
	}
	s.tracked = true
	return nil
}

// writeChange gives the event the next number.
func (s *SQLiteStore) writeChange(ctx context.Context, tx *sql.Tx, uuid string) error {
	if !s.tracked {
		return nil
	}
	seq, err := NextChange(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO event_changes (seq, uuid, at) VALUES (?, ?, ?)`, seq, uuid, time.Now().UnixMicro())
	return err
}

// EventsSince is a subquery of the uuids of the events after place, the one of
// the cursor c for the list read (events, or the log lines among them).
// Without a place to go by it takes those stored or changed at the time or
// later.
func EventsSince(c, now event.Cursor, place event.Place) (string, []any) {
	switch {
	case !ByPlace(c, now, place):
		return `SELECT uuid FROM events WHERE CAST(timestamp AS REAL) >= ? UNION SELECT uuid FROM event_changes WHERE at >= ?`,
			[]any{c.Seconds(), c.At}
	case place.IsOld():
		return `SELECT uuid FROM event_changes UNION SELECT uuid FROM events
			WHERE CAST(timestamp AS REAL) >= ? AND (CAST(timestamp AS REAL), uuid) > (?, ?)`,
			[]any{float64(place.OldTime) / 1e6, float64(place.OldTime) / 1e6, place.OldID}
	}
	return `SELECT uuid FROM event_changes WHERE seq > ?`, []any{place.Seq}
}

// sinceFew is up to how many events after a cursor are read by their uuids and
// sorted; more are read in the order of the feed, past those before the cursor.
const sinceFew = 2000

// Cursor is the cursor of now.
func (s *SQLiteStore) Cursor(ctx context.Context) (event.Cursor, error) { return Now(ctx, s.db) }

// List is FindAll with the cursor of the moment it read: a change is either in
// the page or after the cursor, never both.
func (s *SQLiteStore) List(ctx context.Context, opts event.FindOptions) (event.Page, error) {
	var page event.Page
	// Read-only: a plain BEGIN, one snapshot and no write lock.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback() //nolint:errcheck // nothing to commit
	if page.Cursor, err = Now(ctx, tx); err != nil {
		return page, err
	}
	limit := opts.Limit
	if limit > 0 {
		opts.Limit++ // whether more are left
	}
	page.Events, err = findAll(ctx, tx, opts)
	if limit > 0 && len(page.Events) > limit {
		page.Events, page.HasMore = page.Events[:limit], true
	}
	return page, err
}
