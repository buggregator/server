package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	_ "modernc.org/sqlite"
)

// SQLiteStore implements event.Store using SQLite.
type SQLiteStore struct {
	db       *sql.DB
	onDelete []func(uuids []string)
	onChange []changeHook
	facets   FacetFunc
	search   SearchFunc
	tracked  bool // TrackChanges was called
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
// UUIDs to the OnDelete hooks and to the caller. own names the events when
// they are deleted on their own, not by a clear: their OnChange hooks run.
func (s *SQLiteStore) deleteReturning(ctx context.Context, own []string, query string, args ...any) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	hooked, err := s.hookedEvents(ctx, tx, own)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, query+" RETURNING uuid", args...)
	if err != nil {
		return nil, err
	}
	uuids, err := scanStrings(rows)
	if err != nil {
		return nil, err
	}
	for i := range hooked {
		// A pinned event may have stayed.
		if ev := &hooked[i]; slices.Contains(uuids, ev.UUID) {
			if err := s.runHooks(ctx, tx, ev.Type, ev, nil); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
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

// hookedEvents reads those of uuids whose type has an OnChange hook.
func (s *SQLiteStore) hookedEvents(ctx context.Context, tx *sql.Tx, uuids []string) ([]event.Event, error) {
	if len(uuids) == 0 || len(s.onChange) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(uuids))
	for _, u := range uuids {
		args = append(args, u)
	}
	query := `SELECT uuid, type, payload, timestamp, project, is_pinned, replace_key FROM events WHERE uuid IN (` + placeholders(len(uuids)) + `)`
	var types []string
	for _, h := range s.onChange {
		types = append(types, h.types...)
	}
	for _, t := range types {
		args = append(args, t)
	}
	rows, err := tx.QueryContext(ctx, query+` AND +type IN (`+placeholders(len(types))+`)`, args...)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows)
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanEvents(rows *sql.Rows) ([]event.Event, error) {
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
	if len(facets) == 0 && text == "" && !s.tracked && !s.hasHook(ev.Type) {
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
	if err := s.writeChange(ctx, tx, ev.UUID); err != nil {
		return err
	}
	if err := s.runHooks(ctx, tx, ev.Type, nil, &ev); err != nil {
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

// sinceQuery is FindOptions.Since as a subquery of uuids; few: read them by uuid.
type sinceQuery struct {
	uuids string
	args  []any
	few   bool
}

// findAllQuery builds the query of FindAll. With PinnedFirst its order is the
// one of the events_idx_feed* indexes (migration 000058).
func findAllQuery(opts event.FindOptions, since, upTo sinceQuery, by findPlan) (string, []any) {
	return eventsQuery(`uuid, type, payload, timestamp, project, is_pinned, replace_key`, opts, since, upTo, by, nil)
}

// eventsQuery is findAllQuery for any columns; with after, for the events that
// come after that one in the order, of its pin only.
func eventsQuery(columns string, opts event.FindOptions, since, upTo sinceQuery, by findPlan, after *scanPlace) (string, []any) {
	query := `SELECT ` + columns + ` FROM events`
	if by == byTime && opts.PinnedFirst {
		query += ` INDEXED BY events_idx_feed`
	} else if by == byTime {
		query += ` INDEXED BY events_idx_time`
	}
	conditions, args := eventConditions(opts, "", "")
	if since.uuids != "" {
		if since.few {
			query += ` INDEXED BY sqlite_autoindex_events_1`
		}
		conditions = append(conditions, "uuid IN ("+since.uuids+")")
		args = append(args, since.args...)
	}
	if upTo.uuids != "" {
		conditions = append(conditions, "uuid NOT IN ("+upTo.uuids+")")
		args = append(args, upTo.args...)
	}
	if after != nil {
		const ts = "CAST(timestamp AS REAL)"
		conditions = append(conditions, ts+" <= ?", "("+ts+" < ? OR rowid < ?)")
		args = append(args, after.ts, after.ts, after.rowid)
		if opts.PinnedFirst {
			conditions = append(conditions, "is_pinned = ?")
			args = append(args, after.pinned)
		}
	} else if opts.PinnedFirst {
		// Always true: it lets the index seek the time window among the pinned
		// and among the rest, instead of reading every entry.
		conditions = append(conditions, "is_pinned IN (0, 1)")
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	order := "CAST(timestamp AS REAL) DESC"
	if by == bySort {
		order = "+" + order // keeps the indexes of the time out
	}
	if after != nil || columns == scanColumns {
		order += ", rowid DESC" // as an index has them
	}
	if opts.PinnedFirst {
		order = "is_pinned DESC, " + order
	}
	query += " ORDER BY " + order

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
	return findAll(ctx, s.db, opts)
}

func findAll(ctx context.Context, q Querier, opts event.FindOptions) ([]event.Event, error) {
	rows, err := findRows(ctx, q, opts)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows)
}

// scanPlace is an event in the order of a scan: by the pin, the time and the row.
type scanPlace struct {
	uuid   string
	pinned int // 0 in the part after the pinned, even when it got pinned meanwhile
	ts     float64
	rowid  int64
}

const scanColumns = `uuid, is_pinned, CAST(timestamp AS REAL), rowid`

// scanWindow is how many events a scan along an index looks up at once.
var scanWindow = 500

// Scan implements event.Store. It reads in short queries and holds none while
// visit checks an event: the in-memory database has one connection, and the
// events that come meanwhile are waiting for it.
func (s *SQLiteStore) Scan(ctx context.Context, opts event.FindOptions, stopAt time.Time, visit func(event.Event) bool) (event.Cursor, bool, error) {
	now, err := Now(ctx, s.db)
	if err != nil {
		return now, false, err
	}
	if opts.UpTo == nil {
		opts.UpTo = &now // what changes from here on is after the cursor
	}
	by, err := planOf(ctx, s.db, opts)
	if err != nil {
		return now, false, err
	}
	// Along an index each window is found where the last one ended. What has to
	// be found first and sorted is listed at once, without its payloads.
	limit := scanWindow
	if by == bySort || opts.Since != nil || len(opts.Filters) > 0 || opts.Search != "" {
		limit = 0
	}
	opts.Limit, opts.Offset = limit, 0

	var after *scanPlace
	pinned := map[string]bool{} // listed as pinned: the rest leaves them out
	chunk := 10
	for {
		window, err := s.scanPlaces(ctx, opts, by, after)
		if err != nil {
			return now, false, err
		}
		last := limit == 0 || len(window) < limit
		switch {
		case !last:
			next := window[len(window)-1]
			after = &next
		case limit > 0 && opts.PinnedFirst && after != nil && after.pinned == 1:
			after, last = &scanPlace{ts: math.MaxFloat64}, false // the pinned are done
		}
		window = slices.DeleteFunc(window, func(p scanPlace) bool { return p.pinned == 0 && pinned[p.uuid] })
		for _, p := range window {
			if p.pinned == 1 {
				pinned[p.uuid] = true
			}
		}
		for len(window) > 0 {
			part := window[:min(chunk, len(window))]
			window = window[len(part):]
			chunk = min(chunk*2, walkChunk)
			events, err := s.readScanned(ctx, part, now)
			if err != nil {
				return now, false, err
			}
			for _, p := range part {
				ev, ok := events[p.uuid]
				if !ok {
					continue // deleted or changed meanwhile
				}
				if !visit(*ev) || (!stopAt.IsZero() && time.Now().After(stopAt)) {
					return now, false, nil
				}
			}
		}
		if last {
			return now, true, nil
		}
	}
}

// scanPlaces looks up the events of opts after a place (nil: from the first).
// After one that is not pinned, those pinned now are among them, in the order
// of the time: a pin set or taken off during a scan hides no event.
func (s *SQLiteStore) scanPlaces(ctx context.Context, opts event.FindOptions, by findPlan, after *scanPlace) ([]scanPlace, error) {
	since, upTo, err := cursorQueries(ctx, s.db, &opts)
	if err != nil {
		return nil, err
	}
	query, args := placesQuery(opts, since, upTo, by, after)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var places []scanPlace
	for rows.Next() {
		var p scanPlace
		if err := rows.Scan(&p.uuid, &p.pinned, &p.ts, &p.rowid); err != nil {
			return nil, err
		}
		if pastPinned(opts, after) {
			p.pinned = 0
		}
		places = append(places, p)
	}
	return places, rows.Err()
}

// pastPinned reports whether a scan that got to after is done with the pinned.
func pastPinned(opts event.FindOptions, after *scanPlace) bool {
	return opts.PinnedFirst && after != nil && after.pinned == 0
}

// placesQuery is the query of scanPlaces.
func placesQuery(opts event.FindOptions, since, upTo sinceQuery, by findPlan, after *scanPlace) (string, []any) {
	query, args := eventsQuery(scanColumns, opts, since, upTo, by, after)
	if !pastPinned(opts, after) {
		return query, args
	}
	// One statement: a pin set between two would hide the event from both.
	// Each half goes along the feed index, which has the pin before the time.
	place := *after
	place.pinned = 1
	q, a := eventsQuery(scanColumns, opts, since, upTo, by, &place)
	return fmt.Sprintf("SELECT * FROM (%s) UNION ALL SELECT * FROM (%s) ORDER BY 3 DESC, 4 DESC LIMIT %d", query, q, opts.Limit), append(args, a...)
}

// readScanned reads the events of places that did not change since now.
func (s *SQLiteStore) readScanned(ctx context.Context, places []scanPlace, now event.Cursor) (map[string]*event.Event, error) {
	args := make([]any, 0, len(places)+1)
	for _, p := range places {
		args = append(args, p.uuid)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT uuid, type, payload, timestamp, project, is_pinned, replace_key FROM events
		WHERE uuid IN (`+placeholders(len(places))+`)
			AND NOT EXISTS (SELECT 1 FROM event_changes c WHERE c.uuid = events.uuid AND c.seq > ?)`, append(args, now.Events.Seq)...)
	if err != nil {
		return nil, err
	}
	events, err := scanEvents(rows)
	found := make(map[string]*event.Event, len(events))
	for i := range events {
		found[events[i].UUID] = &events[i]
	}
	return found, err
}

func findRows(ctx context.Context, q Querier, opts event.FindOptions) (*sql.Rows, error) {
	since, upTo, err := cursorQueries(ctx, q, &opts)
	if err != nil {
		return nil, err
	}
	by, err := planOf(ctx, q, opts)
	if err != nil {
		return nil, err
	}
	query, args := findAllQuery(opts, since, upTo, by)
	return q.QueryContext(ctx, query, args...)
}

// cursorQueries are Since and UpTo of opts as queries; an UpTo that goes by its
// time becomes the To.
func cursorQueries(ctx context.Context, q Querier, opts *event.FindOptions) (since, upTo sinceQuery, err error) {
	if opts.Since != nil {
		now, err := Now(ctx, q)
		if err != nil {
			return since, upTo, err
		}
		since.uuids, since.args = EventsSince(*opts.Since, now, opts.Since.Events)
		var n int
		if err := q.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM (SELECT 1 FROM (%s) LIMIT %d)`, since.uuids, sinceFew+1),
			since.args...).Scan(&n); err != nil {
			return since, upTo, err
		}
		since.few = n <= sinceFew
	}
	if opts.UpTo != nil {
		now, err := Now(ctx, q)
		if err != nil {
			return since, upTo, err
		}
		if ByPlace(*opts.UpTo, now, opts.UpTo.Events) {
			upTo.uuids, upTo.args = EventsSince(*opts.UpTo, now, opts.UpTo.Events)
		} else {
			opts.To = opts.UpTo.Seconds()
		}
	}
	return since, upTo, nil
}

// findPlan is how FindAll reads the events in the order of their time.
type findPlan int

const (
	asPlanned findPlan = iota // SQLite chooses
	byTime                    // along the index of the time, past those that do not match
	bySort                    // finds what matches and sorts it
)

// findFew is up to how many events of the types and projects asked for are
// found by them and sorted. More are read along the index of the time: they are
// met soon enough, and sorting would read all of them.
var findFew = 5000

// planOf chooses the plan SQLite has no figures for: how many events the types
// and projects have.
func planOf(ctx context.Context, q Querier, opts event.FindOptions) (findPlan, error) {
	if len(opts.Types)+len(opts.Projects) == 0 && (opts.PinnedFirst || opts.Type+opts.Project == "") {
		return asPlanned, nil // an index has the order and the condition
	}
	if opts.Since != nil || len(opts.Filters) > 0 || opts.Search != "" {
		if opts.PinnedFirst {
			return asPlanned, nil
		}
		return bySort, nil
	}
	conds, args := eventConditions(event.FindOptions{Type: opts.Type, Types: opts.Types, Project: opts.Project, Projects: opts.Projects}, "", "")
	var n int
	if err := q.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM (SELECT 1 FROM events WHERE %s LIMIT %d)`,
		strings.Join(conds, " AND "), findFew+1), args...).Scan(&n); err != nil {
		return asPlanned, err
	}
	if n > findFew {
		return byTime, nil
	}
	return bySort, nil
}

func (s *SQLiteStore) Delete(ctx context.Context, uuid string) error {
	deleted, err := s.deleteReturning(ctx, []string{uuid}, `DELETE FROM events WHERE uuid = ?`, uuid)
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
	if opts.Checked != nil {
		keep += " AND NOT EXISTS (SELECT 1 FROM event_changes c WHERE c.uuid = events.uuid AND c.seq > ?)"
		keepArgs = append(keepArgs, opts.Checked.Events.Seq)
	}
	own := len(uuids) > 0 && !opts.Bulk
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
		var named []string
		if own {
			named = uuids[:n]
		}
		gone, err := s.deleteReturning(ctx, named,
			`DELETE FROM events WHERE uuid IN (`+placeholders(n)+`)`+keep, append(args, keepArgs...)...)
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
	where, args := deleteConditions(opts)
	rows, err := s.db.QueryContext(ctx, `SELECT uuid, CAST(timestamp AS REAL) FROM events`+where+` ORDER BY CAST(timestamp AS REAL)`, args...)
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

// CountPinned implements event.Store.
func (s *SQLiteStore) CountPinned(ctx context.Context, opts event.DeleteOptions) (int, error) {
	opts.KeepPinned = false
	if len(opts.UUIDs) > 0 {
		opts.Type, opts.Project = "", ""
	}
	where, args := deleteConditions(opts)
	if where == "" {
		where = " WHERE is_pinned = 1"
	} else {
		where += " AND is_pinned = 1"
	}
	if len(opts.UUIDs) == 0 {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`+where, args...).Scan(&n)
		return n, err
	}
	total := 0
	for uuids := range slices.Chunk(opts.UUIDs, 1000) {
		of := slices.Clone(args)
		for _, u := range uuids {
			of = append(of, u)
		}
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`+where+` AND uuid IN (`+placeholders(len(uuids))+`)`, of...).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// deleteConditions is the WHERE of opts, but for its UUIDs.
func deleteConditions(opts event.DeleteOptions) (string, []any) {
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
	if len(conditions) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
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
	if s.facets == nil && s.search == nil && !s.tracked && len(s.onChange) == 0 {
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
	before, err := s.hookedEvents(ctx, tx, []string{uuid})
	if err != nil {
		return err
	}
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
	if err := s.writeChange(ctx, tx, uuid); err != nil {
		return err
	}
	if len(before) > 0 {
		after := before[0]
		after.Payload = json.RawMessage(payload)
		if err := s.runHooks(ctx, tx, eventType, &before[0], &after); err != nil {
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
