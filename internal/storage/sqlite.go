package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	_ "modernc.org/sqlite"
)

// SQLiteStore implements event.Store using SQLite.
type SQLiteStore struct {
	db       *sql.DB
	onDelete []func(uuids []string)
	facets   FacetFunc
	search   SearchFunc
}

// Open creates a new SQLite database connection with a single connection.
func Open(dsn string) (*sql.DB, error) {
	return OpenPooled(dsn, 1)
}

// OpenPooled opens the database with a pool of maxOpen connections.
//
// A single connection is only required for writing: in WAL mode readers block
// neither the writer nor each other, while one shared connection turns every
// heavy SELECT into a queue for ingestion — the UI and the incoming events wait
// for each other.
//
// There is one correctness requirement: WAL still allows a single writer, so
// with maxOpen > 1 the DSN needs busy_timeout, otherwise a second write fails
// with SQLITE_BUSY instead of waiting. Both that and _txlock=immediate are
// added when absent.
func OpenPooled(dsn string, maxOpen int) (*sql.DB, error) {
	dsn = ownMemoryDSN(dsn)
	if maxOpen < 1 {
		maxOpen = 1
	}
	// An in-memory database lives in a cache shared by all connections, and
	// shared-cache mode uses table locks that busy_timeout does not cover: a
	// pool fails with "database table is locked" (SQLITE_LOCKED_SHAREDCACHE)
	// under concurrent writes. Keep it on one connection.
	if maxOpen > 1 && isInMemoryDSN(dsn) {
		slog.Info("storage: in-memory database, connection pool reduced to 1")
		maxOpen = 1
	}
	if maxOpen > 1 {
		add := func(param, msg string) {
			sep := "?"
			if strings.Contains(dsn, "?") {
				sep = "&"
			}
			if !strings.HasPrefix(dsn, "file:") {
				dsn = "file:" + dsn
			}
			dsn += sep + param
			slog.Info(msg)
		}

		if !strings.Contains(dsn, "busy_timeout") {
			add("_pragma=busy_timeout(10000)",
				"storage: busy_timeout missing from the DSN, added — a connection pool would otherwise get SQLITE_BUSY")
		}

		// BEGIN IMMEDIATE instead of BEGIN DEFERRED for every transaction.
		//
		// Without it busy_timeout does not help writes: a deferred transaction
		// starts as a reader and tries to upgrade the lock on its first write —
		// and if a writer already holds it, SQLite returns SQLITE_BUSY at once
		// without waiting out the timeout (waiting would deadlock two readers
		// that both want to write). Verified on a live stream: a pool of four
		// connections started logging "upsert sentry_traces: database is locked
		// (5)". Every transaction in the code base is a writing one, so taking
		// the write lock upfront costs nothing.
		if !strings.Contains(dsn, "_txlock") {
			add("_txlock=immediate",
				"storage: _txlock missing from the DSN, added immediate — a pooled write would otherwise get SQLITE_BUSY without waiting")
		}
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if isInMemoryDSN(dsn) {
		if db, err = keepInMemory(db, dsn); err != nil {
			return nil, err
		}
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxOpen)
	return db, nil
}

// isInMemoryDSN reports whether dsn names an in-memory database:
// ":memory:", "file::memory:…" or a URI with mode=memory.
func isInMemoryDSN(dsn string) bool {
	return strings.Contains(dsn, ":memory:") || strings.Contains(dsn, "mode=memory")
}

func NewSQLiteStore(db *sql.DB) *SQLiteStore {
	return &SQLiteStore{db: db}
}

// OnDelete registers fn to run after Delete or DeleteAll removed events.
// fn gets the UUIDs of the removed rows, so files kept outside SQLite
// (attachments, trace files) can be removed with them. Register hooks at
// startup, before the store is used.
func (s *SQLiteStore) OnDelete(fn func(uuids []string)) {
	s.onDelete = append(s.onDelete, fn)
}

// deleteReturning runs a DELETE ... RETURNING uuid and passes the removed
// UUIDs to the OnDelete hooks and to the caller.
func (s *SQLiteStore) deleteReturning(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query+" RETURNING uuid", args...)
	if err != nil {
		return nil, err
	}
	var uuids []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return nil, err
		}
		uuids = append(uuids, u)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(uuids) == 0 {
		return uuids, nil
	}
	for _, fn := range s.onDelete {
		fn(uuids)
	}
	return uuids, nil
}

func (s *SQLiteStore) Store(ctx context.Context, ev event.Event) error {
	payload, _ := json.Marshal(json.RawMessage(ev.Payload))
	const insert = `INSERT INTO events (uuid, type, payload, timestamp, project, is_pinned, replace_key) VALUES (?, ?, ?, ?, ?, ?, ?)`
	args := []any{ev.UUID, ev.Type, string(payload), fmt.Sprintf("%.6f", ev.Timestamp), ev.Project, boolToInt(ev.IsPinned), nullString(ev.ReplaceKey)}

	var facets []event.Facet
	if s.facets != nil {
		facets = s.facets(ev.Type, ev.Payload)
	}
	var text string
	if s.search != nil {
		text = s.search(ev.Type, ev.Payload)
	}
	if len(facets) == 0 && text == "" {
		_, err := s.db.ExecContext(ctx, insert, args...)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := tx.ExecContext(ctx, insert, args...); err != nil {
		return err
	}
	if err := writeFacets(ctx, tx, ev.UUID, facets); err != nil {
		return err
	}
	if err := writeSearch(ctx, tx, ev.UUID, text); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) FindByUUID(ctx context.Context, uuid string) (*event.Event, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT uuid, type, payload, timestamp, project, is_pinned, replace_key FROM events WHERE uuid = ?`, uuid,
	)
	return scanEvent(row)
}

// findAllQuery builds the query of FindAll. With PinnedFirst its order is the
// one of the events_idx_feed* indexes (migration 000058).
func findAllQuery(opts event.FindOptions) (string, []any) {
	query := `SELECT uuid, type, payload, timestamp, project, is_pinned, replace_key FROM events`
	conditions, args := eventConditions(opts, "", "")
	if opts.PinnedFirst {
		// Always true: it lets the index seek the time window among the pinned
		// and among the rest, instead of reading every entry.
		conditions = append(conditions, "is_pinned IN (0, 1)")
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	if opts.PinnedFirst {
		query += " ORDER BY is_pinned DESC, CAST(timestamp AS REAL) DESC"
	} else {
		query += " ORDER BY timestamp DESC"
	}

	if opts.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", opts.Limit)
	} else if opts.Offset > 0 {
		query += " LIMIT -1" // SQLite needs a LIMIT before OFFSET; -1 = no limit
	}
	if opts.Offset > 0 {
		query += fmt.Sprintf(" OFFSET %d", opts.Offset)
	}
	return query, args
}

func (s *SQLiteStore) FindAll(ctx context.Context, opts event.FindOptions) ([]event.Event, error) {
	query, args := findAllQuery(opts)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []event.Event
	for rows.Next() {
		ev, err := scanEventRows(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, *ev)
	}
	return events, rows.Err()
}

func (s *SQLiteStore) Delete(ctx context.Context, uuid string) error {
	deleted, err := s.deleteReturning(ctx, `DELETE FROM events WHERE uuid = ?`, uuid)
	if err != nil {
		return err
	}
	if len(deleted) == 0 {
		return event.ErrNotFound
	}
	return nil
}

// DeleteAll deletes in batches (see InBatches), so new events are stored while
// it runs. It deletes what was there when it was called: an event stored or
// replaced by key later stays, and so does one pinned before its batch. The
// OnDelete hooks run after each batch. On an error the uuids already removed
// are returned with it; calling it again goes on.
func (s *SQLiteStore) DeleteAll(ctx context.Context, opts event.DeleteOptions) ([]string, error) {
	uuids := opts.UUIDs
	// The unary + keeps the indexes of these columns out: a batch is found by
	// its uuids.
	keep := ""
	var keepArgs []any
	if opts.KeepPinned {
		keep = " AND +is_pinned = 0"
	}
	if opts.Until > 0 {
		keep += " AND +" + untilCondition
		keepArgs = append(keepArgs, opts.Until.String())
	}
	if len(uuids) == 0 {
		var newest float64
		var err error
		if uuids, newest, err = s.eventsToDelete(ctx, opts); err != nil {
			return nil, err
		}
		// Replace gives a stored event a new time: it is a new event then.
		keep += " AND +CAST(timestamp AS REAL) <= ?"
		keepArgs = append(keepArgs, newest)
	}
	if len(uuids) == 0 {
		return nil, nil
	}

	var deleted []string
	err := InBatches(ctx, func(size int) (bool, error) {
		n := min(size, len(uuids))
		args := make([]any, 0, n+len(keepArgs))
		for _, u := range uuids[:n] {
			args = append(args, u)
		}
		gone, err := s.deleteReturning(ctx,
			`DELETE FROM events WHERE uuid IN (`+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`+keep, append(args, keepArgs...)...)
		if err != nil {
			return false, err
		}
		deleted = append(deleted, gone...)
		uuids = uuids[n:]
		return len(uuids) > 0, nil
	})
	return deleted, err
}

// untilCondition compares "%.6f" texts cast by SQLite on both sides, so an
// event exactly at the bound compares equal.
const untilCondition = "CAST(timestamp AS REAL) <= CAST(? AS REAL)"

// eventsToDelete lists the events opts (without UUIDs) selects now, oldest
// first, and the time of the newest of them.
func (s *SQLiteStore) eventsToDelete(ctx context.Context, opts event.DeleteOptions) (uuids []string, newest float64, err error) {
	var args []any
	var conditions []string
	if opts.Type != "" {
		conditions = append(conditions, "type = ?")
		args = append(args, opts.Type)
	}
	if opts.Project != "" {
		conditions = append(conditions, "project = ?")
		args = append(args, opts.Project)
	}
	if opts.KeepPinned {
		conditions = append(conditions, "is_pinned = 0")
	}
	if opts.Until > 0 {
		conditions = append(conditions, untilCondition)
		args = append(args, opts.Until.String())
	}
	query := `SELECT uuid, CAST(timestamp AS REAL) FROM events`
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY CAST(timestamp AS REAL)`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var u string
		if err := rows.Scan(&u, &newest); err != nil {
			return nil, 0, err
		}
		uuids = append(uuids, u)
	}
	return uuids, newest, rows.Err()
}

func (s *SQLiteStore) UpdatePayload(ctx context.Context, uuid string, payload json.RawMessage) error {
	return s.update(ctx, uuid, `UPDATE events SET payload = ? WHERE uuid = ?`, string(payload), uuid)
}

func (s *SQLiteStore) FindByReplaceKey(ctx context.Context, project, eventType, key string) (*event.Event, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT uuid, type, payload, timestamp, project, is_pinned, replace_key FROM events
		WHERE project = ? AND type = ? AND replace_key = ? LIMIT 1`, project, eventType, key)
	return scanEvent(row)
}

func (s *SQLiteStore) Replace(ctx context.Context, uuid string, ev event.Event) error {
	payload, _ := json.Marshal(json.RawMessage(ev.Payload))
	return s.update(ctx, uuid,
		`UPDATE events SET payload = ?, timestamp = ?, replace_key = ? WHERE uuid = ?`,
		string(payload), fmt.Sprintf("%.6f", ev.Timestamp), nullString(ev.ReplaceKey), uuid)
}

// update runs an UPDATE of one event (its last argument is the uuid) and
// rewrites the event's facets and search text from the new payload.
func (s *SQLiteStore) update(ctx context.Context, uuid, query string, args ...any) error {
	if s.facets == nil && s.search == nil {
		res, err := s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return event.ErrNotFound
		}
		return nil
	}

	// The new payload may carry new facets (a Ray follow-up with origin).
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var eventType, payload string
	err = tx.QueryRowContext(ctx, query+` RETURNING type, payload`, args...).Scan(&eventType, &payload)
	if err == sql.ErrNoRows {
		return event.ErrNotFound
	}
	if err != nil {
		return err
	}
	if s.facets != nil {
		if err := writeFacets(ctx, tx, uuid, s.facets(eventType, json.RawMessage(payload))); err != nil {
			return err
		}
	}
	if s.search != nil {
		if err := writeSearch(ctx, tx, uuid, s.search(eventType, json.RawMessage(payload))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) Pin(ctx context.Context, uuid string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE events SET is_pinned = 1 WHERE uuid = ?`, uuid)
	return err
}

func (s *SQLiteStore) Unpin(ctx context.Context, uuid string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE events SET is_pinned = 0 WHERE uuid = ?`, uuid)
	return err
}

type scannable interface {
	Scan(dest ...any) error
}

func scanEvent(row scannable) (*event.Event, error) {
	var ev event.Event
	var payload string
	var ts string
	var pinned int
	var replaceKey sql.NullString

	if err := row.Scan(&ev.UUID, &ev.Type, &payload, &ts, &ev.Project, &pinned, &replaceKey); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	ev.Payload = json.RawMessage(payload)
	_, _ = fmt.Sscanf(ts, "%f", &ev.Timestamp)
	ev.IsPinned = pinned != 0
	ev.ReplaceKey = replaceKey.String
	return &ev, nil
}

func scanEventRows(rows *sql.Rows) (*event.Event, error) {
	var ev event.Event
	var payload string
	var ts string
	var pinned int
	var replaceKey sql.NullString

	if err := rows.Scan(&ev.UUID, &ev.Type, &payload, &ts, &ev.Project, &pinned, &replaceKey); err != nil {
		return nil, err
	}

	ev.Payload = json.RawMessage(payload)
	_, _ = fmt.Sscanf(ts, "%f", &ev.Timestamp)
	ev.IsPinned = pinned != 0
	ev.ReplaceKey = replaceKey.String
	return &ev, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullString stores an empty string as NULL.
func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}
