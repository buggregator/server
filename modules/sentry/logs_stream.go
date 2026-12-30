package sentry

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// GET /api/logs is one stream of every log the server holds: Monolog
// records (generic events of type monolog), Sentry logs and OpenTelemetry
// logs (sentry_logs), newest first. Levels are one vocabulary — trace,
// debug, info, warn, error, fatal — with Monolog's own name kept in
// level_name. Live: a new Monolog record arrives as event.received, a new
// Sentry or OTel log as sentry.stored with kinds ["log"]; the client
// refetches.

const sourceMonolog = "monolog"

// Monolog's level names mapped onto the shared vocabulary.
const monologLevelSQL = `CASE lower(COALESCE(json_extract(payload, '$.level_name'), ''))
			WHEN 'warning' THEN 'warn'
			WHEN 'notice' THEN 'info'
			WHEN 'critical' THEN 'fatal'
			WHEN 'alert' THEN 'fatal'
			WHEN 'emergency' THEN 'fatal'
			WHEN '' THEN 'info'
			ELSE lower(json_extract(payload, '$.level_name')) END`

// monologBranchSQL and sentryBranchSQL are the two halves of the stream;
// ts is Unix seconds. Each ends in a WHERE clause the caller may extend.
const monologBranchSQL = `SELECT 'monolog' AS source, uuid AS id,
		` + monologLevelSQL + ` AS level,
		json_extract(payload, '$.level_name') AS level_name,
		CAST(json_extract(payload, '$.message') AS TEXT) AS body,
		json_extract(payload, '$.channel') AS channel,
		NULL AS service_name,
		COALESCE(NULLIF(json_extract(payload, '$.extra.trace_id'), ''), NULLIF(json_extract(payload, '$.context.trace_id'), '')) AS trace_id,
		NULL AS span_id,
		CAST(timestamp AS REAL) AS ts,
		project,
		json_object('context', json(COALESCE(json_extract(payload, '$.context'), 'null')),
			'extra', json(COALESCE(json_extract(payload, '$.extra'), 'null'))) AS attributes
	FROM events WHERE type = 'monolog' AND json_valid(payload)`

// ts is rounded to milliseconds: julianday's float puts 1002.0 at 1001.999….
const sentryBranchSQL = `SELECT source, id, level, level AS level_name, body, NULL AS channel, service_name, trace_id, span_id,
		round((julianday(log_ts) - 2440587.5) * 86400000.0) / 1000.0 AS ts, project_id AS project, attributes
	FROM sentry_logs WHERE 1`

var (
	logSources = map[string]bool{sourceMonolog: true, sourceSentry: true, sourceOTel: true}
	logLevels  = map[string]bool{"trace": true, "debug": true, "info": true, "warn": true, "error": true, "fatal": true}
)

// logFilter is a request's filters over the stream: source (monolog,
// sentry, otel; comma list), level (comma list, the shared vocabulary),
// channel, service, trace_id, span_id, search (body contains, any case),
// project (repeated: any of them), from/to/window.
type logFilter struct {
	sources, levels                           []string
	projects                                  []string // any of them
	channel, service, traceID, spanID, search string
	from, to                                  time.Time

	match *eventmatch.Text // a pattern over what search reads, checked in Go

	since *event.Cursor // added after it (a Monolog record: or replaced)
	now   event.Cursor  // of the state read, for since
	ids   []any         // only these lines
}

func parseLogFilter(r *http.Request) (logFilter, error) {
	var f logFilter
	q, err := waitapi.Query(r)
	if err != nil {
		return f, err
	}
	list := func(param string, allowed map[string]bool) ([]string, error) {
		var vals []string
		for _, v := range strings.Split(q.Get(param), ",") {
			if v = strings.ToLower(strings.TrimSpace(v)); v == "" {
				continue
			}
			if !allowed[v] {
				return nil, errors.New(param + ": unknown value " + v)
			}
			vals = append(vals, v)
		}
		return vals, nil
	}
	if f.sources, err = list("source", logSources); err != nil {
		return f, err
	}
	if f.levels, err = list("level", logLevels); err != nil {
		return f, err
	}
	f.channel = strings.TrimSpace(q.Get("channel"))
	f.service = strings.TrimSpace(q.Get("service"))
	f.traceID = strings.TrimSpace(q.Get("trace_id"))
	f.spanID = strings.TrimSpace(q.Get("span_id"))
	f.search = strings.TrimSpace(q.Get("search"))
	for _, v := range q["project"] {
		if v = strings.TrimSpace(v); v != "" {
			f.projects = append(f.projects, v)
		}
	}
	f.from, f.to = timeWindow(r)
	return f, nil
}

// relation is the stream under the filter as "FROM (…) WHERE …" with its
// arguments; skip names one facet (source, level, channel, service) whose
// filter is left out. Project, period and source narrow each branch before
// its JSON is read; the outer WHERE keeps the exact bounds.
func (f logFilter) relation(skip string) (string, []any) {
	sources := f.sources
	if skip == "source" {
		sources = nil
	}
	wants := func(s ...string) bool {
		if len(sources) == 0 {
			return true
		}
		for _, v := range sources {
			if slices.Contains(s, v) {
				return true
			}
		}
		return false
	}

	var branches []string
	var args []any
	only := func(branch, id string) string {
		if len(f.ids) == 0 {
			return branch
		}
		args = append(args, f.ids...)
		return branch + " AND " + id + " IN (?" + strings.Repeat(", ?", len(f.ids)-1) + ")"
	}
	// Monolog records carry no span, so a span filter skips their branch.
	inProjects := func(column string) string {
		if len(f.projects) == 0 {
			return ""
		}
		for _, p := range f.projects {
			args = append(args, p)
		}
		if len(f.projects) == 1 {
			return " AND " + column + " = ?"
		}
		return " AND " + column + " IN (?" + strings.Repeat(", ?", len(f.projects)-1) + ")"
	}
	few := f.since != nil || len(f.ids) > 0
	if wants(sourceMonolog) && f.spanID == "" {
		b, project := monologBranchSQL, "project"
		if few {
			// By uuid: the indexes of the type and the project would read all
			// their records.
			b, project = strings.Replace(b, "WHERE type =", "WHERE +type =", 1), "+project"
		}
		b += inProjects(project)
		if !f.from.IsZero() {
			b += " AND CAST(timestamp AS REAL) >= ?"
			args = append(args, unixSeconds(f.from))
		}
		if !f.to.IsZero() {
			b += " AND CAST(timestamp AS REAL) <= ?"
			args = append(args, unixSeconds(f.to))
		}
		if f.since != nil {
			cond, condArgs := storage.EventsSince(*f.since, f.now, f.since.Logs)
			b += " AND uuid IN (" + cond + ")"
			args = append(args, condArgs...)
		}
		b = only(b, "uuid")
		branches = append(branches, b)
	}
	if wants(sourceSentry, sourceOTel) {
		project := "project_id"
		if f.traceID != "" || few {
			project = "+project_id" // by the trace or the number: see traceProjectClause
		}
		b := sentryBranchSQL + inProjects(project)
		// log_ts is ISO text under idx_sentry_logs_ts; the bounds are
		// widened to whole seconds here and made exact outside.
		if !f.from.IsZero() {
			b += " AND log_ts >= ?"
			args = append(args, f.from.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05"))
		}
		if !f.to.IsZero() {
			b += " AND log_ts < ?"
			args = append(args, f.to.UTC().Truncate(time.Second).Add(time.Second).Format("2006-01-02T15:04:05"))
		}
		if f.since != nil {
			cond, condArgs := sinceSQL(*f.since, f.now, f.since.Logs, logStoredSQL, "id")
			b += " AND " + cond
			args = append(args, condArgs...)
		}
		b = only(b, "id")
		branches = append(branches, b)
	}
	if len(branches) == 0 {
		return "FROM (" + sentryBranchSQL + ") WHERE 0", nil
	}

	conds := []string{"1"} // always a WHERE, so callers can add " AND …"
	in := func(column string, vals []string) {
		if len(vals) == 0 {
			return
		}
		conds = append(conds, column+" IN (?"+strings.Repeat(", ?", len(vals)-1)+")")
		for _, v := range vals {
			args = append(args, v)
		}
	}
	eq := func(column, v string) {
		if v != "" {
			conds = append(conds, column+" = ?")
			args = append(args, v)
		}
	}
	in("source", sources)
	if skip != "level" {
		in("level", f.levels)
	}
	if skip != "channel" {
		eq("channel", f.channel)
	}
	if skip != "service" {
		eq("service_name", f.service)
	}
	eq("trace_id", f.traceID)
	eq("span_id", f.spanID)
	// Every word (or "quoted phrase") must occur in the message or in a
	// value of the attributes (Monolog context/extra, Sentry/OTel
	// attributes). Values are read unescaped through json_tree; keys and
	// the "type" of a Sentry {value, type} pair are not searched.
	for _, term := range event.SearchTerms(f.search) {
		conds = append(conds, `(instr(lower(COALESCE(body, '')), lower(?)) > 0 OR EXISTS (
			SELECT 1 FROM json_tree(CASE WHEN json_valid(attributes) THEN attributes END) a
			WHERE a.type IN ('text', 'integer', 'real')
				AND NOT (a.key = 'type' AND json_type(attributes, a.path || '.value') IS NOT NULL)
				AND instr(lower(a.atom), lower(?)) > 0))`)
		args = append(args, term, term)
	}
	if !f.from.IsZero() {
		conds = append(conds, "ts >= ?")
		args = append(args, unixSeconds(f.from))
	}
	if !f.to.IsZero() {
		conds = append(conds, "ts <= ?")
		args = append(args, unixSeconds(f.to))
	}
	return "FROM (" + strings.Join(branches, " UNION ALL ") + ") WHERE " + strings.Join(conds, " AND "), args
}

// traceLogCount counts a trace's logs from every source; project narrows
// it when given.
func traceLogCount(db *sql.DB, traceID, project string) int {
	f := logFilter{traceID: traceID}
	if project != "" {
		f.projects = []string{project}
	}
	rel, args := f.relation("")
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) `+rel, args...).Scan(&n)
	return n
}

func unixSeconds(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

func handleLogStream(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, code, err := logStream(db, r, 100)
		if err != nil {
			waitapi.Fail(w, err, code)
			return
		}
		apiJSON(w, res)
	}
}

// logColumns are what scanLog reads of a relation.
const logColumns = `source, id, level, level_name, body, channel, service_name, trace_id, span_id,
			strftime('%Y-%m-%dT%H:%M:%fZ', ts, 'unixepoch'), ts, project, attributes`

func scanLog(rows *sql.Rows) (map[string]any, error) {
	var (
		source, id                                      string
		level, levelName, body, channel, service, trace sql.NullString
		span, ts, project, attrs                        sql.NullString
		at                                              sql.NullFloat64
	)
	if err := rows.Scan(&source, &id, &level, &levelName, &body, &channel, &service, &trace, &span, &ts, &at, &project, &attrs); err != nil {
		return nil, err
	}
	var a any
	if attrs.Valid {
		_ = json.Unmarshal([]byte(attrs.String), &a)
	}
	// When the line was made, in unix seconds; null for none, one before 1970
	// or past the year 9999.
	var made any
	if at.Valid && at.Float64 >= 0 && at.Float64 < 253402300800 {
		made = at.Float64
	}
	return map[string]any{
		"source":       source,
		"id":           id,
		"level":        scanNullString(level),
		"level_name":   scanNullString(levelName),
		"body":         scanNullString(body),
		"channel":      scanNullString(channel),
		"service_name": scanNullString(service),
		"trace_id":     scanNullString(trace),
		"span_id":      scanNullString(span),
		"timestamp":    scanNullString(ts),
		"time":         made,
		"project":      scanNullString(project),
		"attributes":   a,
	}, nil
}

// logStream reads the stream with the request's filters (see logFilter), after
// ?since, and page/limit; with ?order=oldest in the order the lines were added.
func logStream(db *sql.DB, r *http.Request, defaultLimit int) (map[string]any, int, error) {
	f, err := parseLogFilter(r)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if f.match, err = matchParam(r.URL.Query()); err != nil {
		return nil, http.StatusBadRequest, err
	}
	oldest, err := waitapi.OldestFirst(r.URL.Query())
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	limit, offset := pagination(r, defaultLimit)
	// The cursor and the lines are of one state.
	tx, err := db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	defer tx.Rollback() //nolint:errcheck // nothing to commit
	if f.now, err = storage.Now(r.Context(), tx); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if f.since, err = event.SinceParam(r.URL.Query(), f.now); err != nil {
		return nil, http.StatusBadRequest, err
	}
	total, data := 0, []map[string]any{}
	incomplete := false
	if f.match == nil {
		rel, args := f.relation("")
		if err = tx.QueryRow(`SELECT COUNT(*) `+rel, args...).Scan(&total); err == nil && !oldest {
			data, err = newestLogs(r.Context(), tx, f, limit, offset)
		}
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
	}
	var ids []string
	if f.match != nil {
		if ids, err = logIDs(r.Context(), tx, f); err != nil {
			return nil, http.StatusInternalServerError, err
		}
	}
	_ = tx.Rollback() // see scanLogs
	stopAt := time.Now().Add(eventmatch.ListTime)
	if oldest {
		if f.match == nil {
			stopAt = time.Time{}
		}
		at, end, err := walkLogs(r.Context(), db, f, stopAt, func(_ string, line map[string]any) bool {
			if line == nil {
				return true
			}
			if len(data) == limit {
				return false
			}
			data = append(data, line)
			return true
		})
		if err != nil {
			return nil, logErrorCode(err), err
		}
		meta := map[string]any{"limit": limit, "cursor": at.String(), "has_more": !end}
		if f.match != nil {
			// The lines come first; the count has what they left of the time.
			if least := time.Now().Add(time.Second); stopAt.Before(least) {
				stopAt = least
			}
			end, err := scanLogs(r.Context(), db, f, ids, stopAt, func(map[string]any) bool { total++; return true })
			if err != nil {
				return nil, logErrorCode(err), err
			}
			if !end {
				meta["incomplete"] = true
			}
		}
		meta["total"] = total
		return map[string]any{"data": data, "meta": meta}, http.StatusOK, nil
	}
	if f.match != nil {
		// The count takes every line anyway: the page is cut out of them.
		end, err := scanLogs(r.Context(), db, f, ids, stopAt, func(line map[string]any) bool {
			if total++; total > offset && len(data) < limit {
				data = append(data, line)
			}
			return true
		})
		if err != nil {
			return nil, logErrorCode(err), err
		}
		incomplete = !end
	}
	res := withCursor(listResponse(data, total, currentPage(offset, limit), limit), f.now)
	meta := res["meta"].(map[string]any)
	meta["has_more"] = incomplete || offset+len(data) < total
	if incomplete {
		meta["incomplete"] = true
	}
	return res, http.StatusOK, nil
}

// matchParam reads ?match=, which ?search= excludes.
func matchParam(q url.Values) (*eventmatch.Text, error) {
	if !q.Has("match") {
		return nil, nil
	}
	if strings.TrimSpace(q.Get("search")) == "" {
		q.Del("search") // the lists read an empty one as absent
	}
	return eventmatch.ParseText(q)
}

// logErrorCode: a pattern that takes too long is a bad request.
func logErrorCode(err error) int {
	var limit *eventmatch.LimitError
	if errors.As(err, &limit) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// matchesLine reports whether the pattern of f matches the message of a line
// or a string or number among the values of its attributes, as search reads
// them.
func (f logFilter) matchesLine(line map[string]any) (bool, error) {
	if f.match == nil {
		return true, nil
	}
	body, _ := line["body"].(string)
	texts := []func() string{func() string { return body }}
	var add func(v any)
	add = func(v any) {
		switch v := v.(type) {
		case string:
			texts = append(texts, func() string { return v })
		case float64:
			texts = append(texts, func() string { return event.ScalarString(v) })
		case []any:
			for _, item := range v {
				add(item)
			}
		case map[string]any:
			_, typed := v["value"]
			for k, item := range v {
				if k != "type" || !typed { // a Sentry {value, type} pair
					add(item)
				}
			}
		}
	}
	add(line["attributes"])
	return f.match.Matches(texts...)
}

// newestLogs reads a page of the lines of f, the newest first.
func newestLogs(ctx context.Context, q storage.Querier, f logFilter, limit, offset int) ([]map[string]any, error) {
	data := []map[string]any{}
	if f.match != nil {
		ids, err := logIDs(ctx, q, f)
		if err != nil {
			return nil, err
		}
		_, err = scanLogs(ctx, q, f, ids, time.Time{}, func(line map[string]any) bool {
			data = append(data, line)
			return len(data) < offset+limit
		})
		return data[min(offset, len(data)):], err
	}
	rel, args := f.relation("")
	rows, err := q.QueryContext(ctx, `SELECT `+logColumns+` `+rel+` ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	lines, err := scanLines(rows)
	return append(data, lines...), err
}

// logIDs lists the lines of f by id, the newest first, without the pattern.
func logIDs(ctx context.Context, q storage.Querier, f logFilter) ([]string, error) {
	rel, args := f.relation("")
	rows, err := q.QueryContext(ctx, `SELECT id `+rel+` ORDER BY ts DESC, id DESC`, args...)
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

// logChunk is how many lines are read at once to check the pattern on them.
const logChunk = 50

// scanLogs visits those lines of ids that match the pattern of f, until visit
// refuses one or past stopAt; end tells that none was left out. It holds no
// query while it checks: the in-memory database has one connection, and the
// events that come meanwhile are waiting for it.
func scanLogs(ctx context.Context, q storage.Querier, f logFilter, ids []string, stopAt time.Time, visit func(line map[string]any) bool) (end bool, err error) {
	for part := range slices.Chunk(ids, logChunk) {
		lines, err := logsByID(ctx, q, f, part)
		if err != nil {
			return false, err
		}
		for _, id := range part {
			if line := lines[id]; line != nil {
				ok, err := f.matchesLine(line)
				if err != nil {
					return false, err
				}
				if ok && !visit(line) {
					return false, nil
				}
			}
			if !stopAt.IsZero() && time.Now().After(stopAt) {
				return false, nil
			}
		}
	}
	return true, nil
}

// logsByID reads those lines of ids that pass f, by id; not its pattern.
func logsByID(ctx context.Context, q storage.Querier, f logFilter, ids []string) (map[string]map[string]any, error) {
	f.ids = nil
	for _, id := range ids {
		f.ids = append(f.ids, id)
	}
	f.since = nil // the ids are of it
	rel, args := f.relation("")
	rows, err := q.QueryContext(ctx, `SELECT `+logColumns+` `+rel, args...)
	if err != nil {
		return nil, err
	}
	lines, err := scanLines(rows)
	found := make(map[string]map[string]any, len(lines))
	for _, line := range lines {
		found[line["id"].(string)] = line
	}
	return found, err
}

func scanLines(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var lines []map[string]any
	for rows.Next() {
		line, err := scanLog(rows)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, rows.Err()
}

// walkLogs visits the lines added after f.since, in the order the server added
// them; a Monolog record updated in place comes at its last change. See
// storage.Walker.
func walkLogs(ctx context.Context, db *sql.DB, f logFilter, stopAt time.Time, visit func(id string, line map[string]any) bool) (event.Cursor, bool, error) {
	since := f.since
	now, err := storage.Now(ctx, db)
	if err != nil {
		if since != nil {
			now = *since // nothing was read: go on from there
		}
		return now, false, err
	}
	f.since = nil // the walk goes by it
	limit := " LIMIT " + strconv.Itoa(storage.WalkWindow)
	w := storage.Walker[map[string]any]{
		Place: func(c *event.Cursor) *event.Place { return &c.Logs },
		Next: func(ctx context.Context, place event.Place, minAt, upTo int64) ([]storage.Change, error) {
			var all []storage.Change
			add := func(query string, args ...any) error {
				rows, err := db.QueryContext(ctx, query, args...)
				if err != nil {
					return err
				}
				changes, err := storage.ScanChanges(rows, place.IsOld())
				all = append(all, changes...)
				return err
			}
			var err error
			if place.IsOld() {
				if err = add(storage.OldEventsSQL("0", "x.type = 'monolog'"), storage.OldEventsArgs(place)...); err == nil {
					err = add(`SELECT 0, `+logStoredSQL+`, id, 0 FROM sentry_logs
						WHERE seq IS NULL AND (`+logStoredSQL+`, id) > (?, ?) ORDER BY `+logStoredSQL+`, id`+limit, place.OldTime, place.OldID)
				}
			} else {
				if err = add(`SELECT c.seq, c.at, c.uuid, 0 FROM event_changes c CROSS JOIN events e ON e.uuid = c.uuid
						WHERE c.seq > ? AND c.seq <= ? AND c.at >= ? AND +e.type = 'monolog' ORDER BY c.seq`+limit, place.Seq, upTo, minAt); err == nil {
					err = add(`SELECT seq, stored_at, id, 0 FROM sentry_logs
						WHERE seq > ? AND seq <= ? AND stored_at >= ? ORDER BY seq`+limit, place.Seq, upTo, minAt)
				}
			}
			slices.SortFunc(all, func(a, b storage.Change) int {
				return cmp.Or(cmp.Compare(a.Place.Seq, b.Place.Seq), cmp.Compare(a.Place.OldTime, b.Place.OldTime), cmp.Compare(a.ID, b.ID))
			})
			return all[:min(len(all), storage.WalkWindow)], err
		},
		Read: func(ctx context.Context, changes []storage.Change) (map[string]map[string]any, error) {
			ids := make([]string, len(changes))
			for i, c := range changes {
				ids[i] = c.ID
			}
			lines, err := logsByID(ctx, db, f, ids)
			if err != nil {
				return nil, err
			}
			for id, line := range lines {
				ok, err := f.matchesLine(line)
				if err != nil {
					return nil, err
				}
				if !ok {
					delete(lines, id)
				}
			}
			return lines, nil
		},
	}
	return w.Walk(ctx, now, since, stopAt, visit)
}

// handleTraceRelated is GET /api/traces/{traceId}/related: the trace's
// exceptions and its logs from every source (newest first, at most 200;
// logs_total counts all), in one call. ?project narrows it.
func handleTraceRelated(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		traceID := r.PathValue("traceId")
		pc, pa := projectClause(r, "project_id")
		q := r.URL.Query()
		q.Set("trace_id", traceID)
		q.Del("page")
		q.Set("limit", "200")
		for _, k := range []string{"source", "level", "channel", "service", "search", "match", "from", "to", "window"} {
			q.Del(k)
		}
		lr := r.Clone(r.Context())
		lr.URL.RawQuery = q.Encode()
		logs, code, err := logStream(db, lr, 200)
		if err != nil {
			apiError(w, err.Error(), code)
			return
		}
		apiJSON(w, map[string]any{
			"trace_id":   traceID,
			"exceptions": loadRelatedErrors(db, traceID, pc, pa),
			"logs":       logs["data"],
			"logs_total": logs["meta"].(map[string]any)["total"],
		})
	}
}

// LogsQuery is the MCP logs_list input: the /api/logs filters.
type LogsQuery struct {
	Source, Level, Channel, Service, TraceID, SpanID, Search, Project, Window string
	Limit                                                                     int
}

// LogsForAgent is the unified log stream (Monolog, Sentry, OTel) for the MCP
// logs_list tool: newest first, at most Limit rows (default 50, max 200),
// with the total that matched.
func LogsForAgent(db *sql.DB, in LogsQuery) (map[string]any, error) {
	q := url.Values{}
	for k, v := range map[string]string{
		"source": in.Source, "level": in.Level, "channel": in.Channel, "service": in.Service,
		"trace_id": in.TraceID, "span_id": in.SpanID, "search": in.Search, "project": in.Project, "window": in.Window,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	q.Set("limit", strconv.Itoa(min(limit, 200)))
	r, err := http.NewRequest(http.MethodGet, "/api/logs?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	res, _, err := logStream(db, r, 50)
	if err != nil {
		return nil, err
	}
	return map[string]any{"total": res["meta"].(map[string]any)["total"], "data": res["data"]}, nil
}
