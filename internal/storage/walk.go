package storage

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// WalkWindow is how many changes a Walker looks up at once.
const WalkWindow = 500

const walkChunk = 50 // items read whole at once, at most

// Change is one item in the order of changes.
type Change struct {
	Place event.Place
	At    int64 // unix microseconds
	ID    string
	Skip  bool // known not to pass the conditions
}

// Walker goes through the items of one stream (events, traces, log lines) in
// the order of their changes. It reads in short queries, not in one snapshot:
// an item that changes meanwhile is after the cursor of the end, so it comes in
// the next walk.
type Walker[T any] struct {
	// Place is the stream's place in a cursor.
	Place func(*event.Cursor) *event.Place
	// Next reads up to WalkWindow changes after place: of the items without a
	// number when place is one of them, else of the numbered ones, up to number
	// upTo and not before minAt.
	Next func(ctx context.Context, place event.Place, minAt, upTo int64) ([]Change, error)
	// Read reads the items of changes by id, without those that do not pass.
	Read func(ctx context.Context, changes []Change) (map[string]T, error)
}

// Walk visits the items changed after since (nil: all), the oldest change first;
// an item that does not pass or is gone comes as the zero T. See event.Store.Walk.
func (w Walker[T]) Walk(ctx context.Context, now event.Cursor, since *event.Cursor, stopAt time.Time, visit func(id string, item T) bool) (event.Cursor, bool, error) {
	// From the very beginning: before the first row without a number.
	at := now
	*w.Place(&at) = event.Place{OldID: "\x00"}
	if since != nil {
		at = *since
	}
	place, minAt := *w.Place(&at), int64(0)
	if !ByPlace(at, now, place) {
		// By time: whatever was stored or changed at it or later.
		place, minAt = event.Place{OldTime: at.At, OldID: "\x00"}, at.At
	}
	chunk := 10
	for {
		window, err := w.Next(ctx, place, minAt, now.Events.Seq)
		if err != nil {
			return at, false, err
		}
		last := len(window) < WalkWindow
		for len(window) > 0 {
			part := window[:min(chunk, len(window))]
			window = window[len(part):]
			chunk = min(chunk*2, walkChunk)
			items, err := w.Read(ctx, part)
			if err != nil {
				return at, false, err
			}
			for _, c := range part {
				if !visit(c.ID, items[c.ID]) {
					return at, false, nil
				}
				place = c.Place
				at = now
				at.At = c.At
				*w.Place(&at) = place
			}
			if !stopAt.IsZero() && time.Now().After(stopAt) {
				return at, false, nil
			}
		}
		switch {
		case !last:
		case place.IsOld():
			place = event.Place{} // go on with the numbered ones
		default:
			return now, true, nil
		}
	}
}

// Walk implements event.Store.
func (s *SQLiteStore) Walk(ctx context.Context, opts event.FindOptions, stopAt time.Time, visit event.VisitFunc) (event.Cursor, bool, error) {
	now, err := Now(ctx, s.db)
	if err != nil {
		if opts.Since != nil {
			now = *opts.Since // nothing was read: go on from there
		}
		return now, false, err
	}
	w := Walker[*event.Event]{
		Place: func(c *event.Cursor) *event.Place { return &c.Events },
		Next: func(ctx context.Context, place event.Place, minAt, upTo int64) ([]Change, error) {
			return s.changesAfter(ctx, opts, place, minAt, upTo)
		},
		Read: s.readChanges,
	}
	return w.Walk(ctx, now, opts.Since, stopAt, visit)
}

// OldEventsSQL are the events without a number after a place of theirs, as
// (time, uuid), in their order: with the arguments of OldEventsArgs. cond is a
// condition on x, and column one more column.
func OldEventsSQL(column, cond string) string {
	const ts = `CAST(x.timestamp AS REAL)`
	return `SELECT 0, CAST(round(` + ts + ` * 1000000) AS INTEGER), x.uuid, ` + column + `
		FROM events x INDEXED BY events_idx_time
		WHERE ` + ts + ` >= ? AND (` + ts + `, x.uuid) > (?, ?) AND ` + cond + `
			AND NOT EXISTS (SELECT 1 FROM event_changes c WHERE c.uuid = x.uuid)
		ORDER BY ` + ts + `, x.uuid LIMIT ` + strconv.Itoa(WalkWindow)
}

// OldEventsArgs are the arguments of OldEventsSQL.
func OldEventsArgs(place event.Place) []any {
	from := float64(place.OldTime) / 1e6
	return []any{from, from, place.OldID}
}

// ScanChanges reads rows of (number, time, id, skip).
func ScanChanges(rows *sql.Rows, old bool) ([]Change, error) {
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.Place.Seq, &c.At, &c.ID, &c.Skip); err != nil {
			return nil, err
		}
		if old {
			c.Place = event.Place{OldTime: c.At, OldID: c.ID}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) changesAfter(ctx context.Context, opts event.FindOptions, place event.Place, minAt, upTo int64) ([]Change, error) {
	conds, args := eventConditions(opts, "e", "")
	skip := func(uuid string) string {
		if len(conds) == 0 {
			return "0"
		}
		return `NOT EXISTS (SELECT 1 FROM events e WHERE e.uuid = ` + uuid + ` AND ` + strings.Join(conds, " AND ") + `)`
	}
	var query string
	if place.IsOld() {
		query, args = OldEventsSQL(skip("x.uuid"), "1"), append(args, OldEventsArgs(place)...)
	} else {
		query = `SELECT c.seq, c.at, c.uuid, ` + skip("c.uuid") + ` FROM event_changes c
			WHERE c.seq > ? AND c.seq <= ? AND c.at >= ? ORDER BY c.seq LIMIT ` + strconv.Itoa(WalkWindow)
		args = append(args, place.Seq, upTo, minAt)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return ScanChanges(rows, place.IsOld())
}

// readChanges reads the events of changes that pass the conditions, by uuid.
func (s *SQLiteStore) readChanges(ctx context.Context, changes []Change) (map[string]*event.Event, error) {
	var uuids []any
	for _, c := range changes {
		if !c.Skip {
			uuids = append(uuids, c.ID)
		}
	}
	found := make(map[string]*event.Event, len(uuids))
	if len(uuids) == 0 {
		return found, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT uuid, type, payload, timestamp, project, is_pinned, replace_key FROM events
		WHERE uuid IN (`+placeholders(len(uuids))+`)`, uuids...)
	if err != nil {
		return nil, err
	}
	events, err := scanEvents(rows)
	for i := range events {
		found[events[i].UUID] = &events[i]
	}
	return found, err
}
