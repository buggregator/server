package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

// SearchFunc returns the text full-text search finds an event by, "" for none.
type SearchFunc func(eventType string, payload json.RawMessage) string

// minTrigramTerm is the shortest word the trigram index can match; shorter
// words are matched with LIKE over the indexed text.
const minTrigramTerm = 3

// SetSearchFunc makes Store and UpdatePayload index the text fn returns for
// GET /api/events?q=. Set it at startup; nil indexes nothing.
func (s *SQLiteStore) SetSearchFunc(fn SearchFunc) {
	s.search = fn
}

// InitSearch creates the trigger that removes an event's search rows with
// the event (see InitFacets).
func InitSearch(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS events_delete_search
AFTER DELETE ON events
BEGIN
    DELETE FROM event_search WHERE rowid = (SELECT id FROM event_search_ids WHERE uuid = old.uuid);
    DELETE FROM event_search_ids WHERE uuid = old.uuid;
END`)
	return err
}

// writeSearch replaces the indexed text of one event inside tx.
func writeSearch(ctx context.Context, tx *sql.Tx, uuid, text string) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM event_search_ids WHERE uuid = ?`, uuid).Scan(&id)
	switch {
	case err == sql.ErrNoRows:
		if strings.TrimSpace(text) == "" {
			return nil
		}
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO event_search_ids (uuid) VALUES (?) RETURNING id`, uuid).Scan(&id); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_search WHERE rowid = ?`, id); err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM event_search_ids WHERE id = ?`, id)
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO event_search (rowid, body) VALUES (?, ?)`, id, text)
	return err
}

// searchCondition turns a search into a WHERE condition on col (the events
// uuid column): every word must occur in the event's indexed text.
func searchCondition(col, search string) (string, []any, bool) {
	var phrases []string
	var likes []string
	var args []any
	for _, w := range strings.Fields(search) {
		if utf8.RuneCountInString(w) >= minTrigramTerm {
			phrases = append(phrases, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
		} else {
			likes = append(likes, `body LIKE ? ESCAPE '\'`)
			args = append(args, "%"+likeEscape(w)+"%")
		}
	}
	if len(phrases) == 0 && len(likes) == 0 {
		return "", nil, false
	}
	var conds []string
	if len(phrases) > 0 {
		conds = append(conds, "event_search MATCH ?")
		args = append([]any{strings.Join(phrases, " AND ")}, args...)
	}
	conds = append(conds, likes...)
	return col + ` IN (SELECT i.uuid FROM event_search_ids i WHERE i.id IN (SELECT rowid FROM event_search WHERE ` +
		strings.Join(conds, " AND ") + `))`, args, true
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// One step of CompactSearch merges at most this many pages and is followed by
// a pause, so ingestion and the UI wait for the database only shortly. That
// matters most in memory, where everything shares one connection.
const (
	searchMergePages = 500
	searchMergePause = 5 * time.Millisecond
)

// CompactSearch drops what deleted events left in the full-text index: FTS5
// only marks their entries as deleted, and the space comes back when the
// index is merged. An index that is already merged costs nothing.
func CompactSearch(ctx context.Context, db *sql.DB) error {
	// A negative count starts merging the whole index into one segment, a
	// positive one goes on.
	for pages := -searchMergePages; ; pages = searchMergePages {
		more, err := mergeSearch(ctx, db, pages)
		if err != nil || !more {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(searchMergePause):
		}
	}
}

// mergeSearch runs one merge step and reports whether there is more to do:
// fewer than two changes mean there is not. It gives its connection back.
func mergeSearch(ctx context.Context, db *sql.DB, pages int) (more bool, err error) {
	conn, err := db.Conn(ctx) // total_changes() counts per connection
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var before, after int64
	if err := conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO event_search (event_search, rank) VALUES ('merge', ?)`, pages); err != nil {
		return false, err
	}
	err = conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after)
	return after-before >= 2, err
}
