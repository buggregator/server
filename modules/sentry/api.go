package sentry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
)

// registerAPI adds the /api/sentry routes; protect is the API auth middleware.
func registerAPI(mux *http.ServeMux, db *sql.DB, protect func(http.Handler) http.Handler) {
	route := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, protect(h)) }
	route("GET /api/sentry/exceptions", handleExceptionsList(db))
	route("GET /api/sentry/exceptions/{id}", handleExceptionDetail(db))
	route("GET /api/sentry/traces", handleTracesList(db))
	route("GET /api/sentry/traces/known", handleTracesKnown(db))
	route("GET /api/sentry/traces/{traceId}", handleTraceDetail(db))
	// Neutral addresses: traces and logs are not Sentry-only (OTel, Monolog).
	route("GET /api/traces", handleTracesList(db))
	route("GET /api/traces/known", handleTracesKnown(db))
	route("GET /api/traces/{traceId}", handleTraceDetail(db))
	route("GET /api/traces/{traceId}/related", handleTraceRelated(db))
	route("GET /api/logs", handleLogStream(db))
	route("GET /api/logs/facets", handleLogFacets(db))
	route("GET /api/logs/histogram", handleLogHistogram(db))
	route("GET /api/sentry/logs", handleLogsList(db))
	route("GET /api/sentry/metrics", handleMetricsList(db))
	route("GET /api/sentry/metrics/names", handleMetricNames(db))
	route("GET /api/sentry/metrics/series", handleMetricSeries(db))
	route("GET /api/sentry/feedback", handleFeedbackList(db))
	route("GET /api/sentry/service-map", handleServiceMap(db))
	route("GET /api/sentry/service-map/edge", handleServiceMapEdge(db))
	route("GET /api/sentry/traces/{traceId}/sequence", handleTraceSequence(db))
	route("GET /api/sentry/counts", handleCounts(db))
	route("GET /api/sentry/queues/jobs", handleQueueJobs(db))
	route("GET /api/sentry/queues/jobs/{id}", handleQueueJob(db))
	route("GET /api/sentry/queues/summary", handleQueueSummary(db))
	route("DELETE /api/sentry/all", handleClearAll(db))
}

// handleClearAll deletes Sentry structured data.
//
//	DELETE /api/sentry/all                      every project, everything (as before)
//	DELETE /api/sentry/all?project=shop         only the project "shop"
//	DELETE /api/sentry/all?keep_pinned=1        keep errors whose event is pinned
//	DELETE /api/sentry/all?until=1767323045.5   keep what came after that moment (unix seconds)
//
// The parameters combine.
func handleClearAll(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		keepPinned, _ := strconv.ParseBool(q.Get("keep_pinned"))
		var until event.Until
		if q.Has("until") {
			var err error
			if until, err = event.ParseUntil(strings.TrimSpace(q.Get("until"))); err != nil {
				apiError(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if err := clearSentry(db, strings.TrimSpace(q.Get("project")), keepPinned, until); err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		apiJSON(w, map[string]any{"status": true})
	}
}

// clearSentry deletes the Sentry rows of one project (every project when
// project is empty), keeping errors whose event is pinned when keepPinned is
// set, and rows stored after until when it is given. Foreign keys are not enforced, so child rows are deleted explicitly.
func clearSentry(db *sql.DB, project string, keepPinned bool, until event.Until) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if project == "" && !keepPinned && until == 0 {
		for _, t := range []string{
			"sentry_breadcrumbs", "sentry_exceptions", "sentry_error_events",
			"sentry_spans", "sentry_queue_jobs", "sentry_transactions", "sentry_traces",
			"sentry_logs", "sentry_metrics", "sentry_feedback", "cron_checkins",
		} {
			if _, err := tx.Exec("DELETE FROM " + t); err != nil {
				return err
			}
		}
		// Monitors stay with their settings: a ping monitor's schedule was
		// set by hand. They lose the runs, so they lose the last status too.
		if _, err := tx.Exec(`UPDATE cron_monitors SET last_status = '', last_checkin_at = NULL`); err != nil {
			return err
		}
		return tx.Commit()
	}

	// where joins the project and conds into " WHERE …", or "".
	var args []any
	if project != "" {
		args = []any{project}
	}
	where := func(conds ...string) string {
		if project != "" {
			conds = append([]string{"project_id = ?"}, conds...)
		}
		conds = slices.DeleteFunc(conds, func(c string) bool { return c == "" })
		if len(conds) == 0 {
			return ""
		}
		return " WHERE " + strings.Join(conds, " AND ")
	}
	errPinned, fbPinned := "", ""
	if keepPinned {
		errPinned = "event_id NOT IN (SELECT uuid FROM events WHERE is_pinned = 1)"
		// Feedback on a pinned error is kept with it.
		fbPinned = "(event_id = '' OR event_id NOT IN (SELECT uuid FROM events WHERE is_pinned = 1))"
	}
	errWhere := where(errPinned, errorUntil(until))
	spanWhere := where(storedUntil(until, "start_ts"))
	rowWhere := where(storedUntil(until, "received_at"))
	fbWhere := where(fbPinned, storedUntil(until, "received_at"))
	runWhere := `monitor_id IN (SELECT id FROM cron_monitors` + where() + `)`
	if until > 0 {
		runWhere += " AND " + storedUntil(until, "COALESCE(finished_at, started_at)")
	}

	// Traces are shared by trace_id across projects: remember the ones this
	// clear touches, then recount or drop them once their spans are gone.
	stmts := []string{
		`CREATE TEMP TABLE IF NOT EXISTS sentry_clear_traces (trace_id TEXT PRIMARY KEY)`,
		`DELETE FROM sentry_clear_traces`,
		`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_spans` + spanWhere,
		`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_transactions` + spanWhere,
		`DELETE FROM sentry_breadcrumbs WHERE error_event_id IN (SELECT id FROM sentry_error_events` + errWhere + `)`,
		`DELETE FROM sentry_exceptions WHERE error_event_id IN (SELECT id FROM sentry_error_events` + errWhere + `)`,
		`DELETE FROM sentry_error_events` + errWhere,
		`DELETE FROM sentry_spans` + spanWhere,
		`DELETE FROM sentry_transactions` + spanWhere,
		`DELETE FROM sentry_queue_jobs WHERE transaction_id NOT IN (SELECT id FROM sentry_transactions)`,
		`DELETE FROM sentry_logs` + rowWhere,
		`DELETE FROM sentry_metrics` + rowWhere,
		`DELETE FROM sentry_feedback` + fbWhere,
		`DELETE FROM cron_checkins WHERE ` + runWhere,
		// A monitor shows its newest run left; with none left, no status.
		`UPDATE cron_monitors SET
			last_status = COALESCE((SELECT status FROM cron_checkins c WHERE c.monitor_id = cron_monitors.id ORDER BY started_at DESC, id DESC LIMIT 1), ''),
			last_checkin_at = CASE WHEN EXISTS (SELECT 1 FROM cron_checkins c WHERE c.monitor_id = cron_monitors.id) THEN last_checkin_at END` + where(),
	}
	stmts = append(stmts, tidyTracesStmts...)
	for _, st := range stmts {
		var a []any
		if strings.Contains(st, "?") {
			a = args
		}
		if _, err := tx.Exec(st, a...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// storedUntil is the condition for rows stored at until or before; "" without
// a bound. Rows from before the stored_at column go by the end of the second
// in column (its text time), so none is taken too early.
func storedUntil(until event.Until, column string) string {
	if until == 0 {
		return ""
	}
	return fmt.Sprintf(`COALESCE(stored_at, CAST(strftime('%%s', %s) AS INTEGER) * 1000000 + 999999, 0) <= %d`, column, until)
}

// errorUntil is storedUntil for errors: an error goes with its event card, by
// the card's time; one without a card by the second it was received in.
func errorUntil(until event.Until) string {
	if until == 0 {
		return ""
	}
	return fmt.Sprintf(`COALESCE((SELECT CAST(timestamp AS REAL) FROM events WHERE uuid = event_id),
		CAST(strftime('%%s', received_at) AS INTEGER) + 0.999999) <= CAST('%s' AS REAL)`, until)
}

// tidyTracesStmts drop the traces listed in the temp table
// sentry_clear_traces that have no spans or transactions left, and recount
// the others. Run them after deleting spans or transactions.
var tidyTracesStmts = []string{
	`DELETE FROM sentry_traces WHERE trace_id IN (SELECT trace_id FROM sentry_clear_traces)
			AND NOT EXISTS (SELECT 1 FROM sentry_spans s WHERE s.trace_id = sentry_traces.trace_id)
			AND NOT EXISTS (SELECT 1 FROM sentry_transactions t WHERE t.trace_id = sentry_traces.trace_id)`,
	`UPDATE sentry_traces SET
			span_count = (SELECT COUNT(*) FROM sentry_spans s WHERE s.trace_id = sentry_traces.trace_id),
			error_count = (SELECT COUNT(*) FROM sentry_spans s WHERE s.trace_id = sentry_traces.trace_id
				AND s.transaction_id IS NOT NULL AND s.is_error = 1)
			WHERE trace_id IN (SELECT trace_id FROM sentry_clear_traces)`,
	`DELETE FROM sentry_clear_traces`,
}

// timeWindow reads the period bounds from the query parameters.
//
//	from, to — unix seconds or RFC3339 ("2026-09-01T10:00:00Z", "2026-09-01");
//	window   — a window relative to now: "24h", "15m", "7d".
//
// A zero result means "unbounded". None of the sentry endpoints could be
// narrowed by time before, so on a stream of tens of thousands of events a day
// the only way to reach a particular hour was to page through the whole list.
func timeWindow(r *http.Request) (from, to time.Time) {
	q := r.URL.Query()
	from = parseWhen(q.Get("from"))
	to = parseWhen(q.Get("to"))

	if from.IsZero() && to.IsZero() {
		if w := strings.TrimSpace(q.Get("window")); w != "" && w != "all" && w != "0" {
			if d, err := httpserver.ParseWindow(w); err == nil && d > 0 {
				from = time.Now().UTC().Add(-d)
			}
		}
	}
	return from, to
}

// parseWhen reads a single bound: unix seconds or one of the ISO forms.
func parseWhen(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
		return time.Unix(int64(f), 0).UTC()
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// appendTimeConditions adds the period bounds to a WHERE clause.
//
// The stored format differs per column, hence the iso flag:
//   - received_at, first_seen, last_seen — 'YYYY-MM-DD HH:MM:SS' (datetime('now'));
//   - start_ts, end_ts of transactions and spans — ISO with T and Z.
//
// The comparison is done on strings: for both formats lexicographic order
// matches chronological order, and the indexes on these columns are textual.
func appendTimeConditions(conditions []string, args []any, r *http.Request, column string, iso bool) ([]string, []any) {
	from, to := timeWindow(r)
	layout := "2006-01-02 15:04:05"
	if iso {
		layout = "2006-01-02T15:04:05"
	}
	if !from.IsZero() {
		conditions = append(conditions, column+" >= ?")
		args = append(args, from.UTC().Format(layout))
	}
	if !to.IsZero() {
		conditions = append(conditions, column+" <= ?")
		args = append(args, to.UTC().Format(layout))
	}
	return conditions, args
}

// appendProject narrows a query to ?project when it is given; without it every
// project is read, as before.
func appendProject(conditions []string, args []any, r *http.Request, column string) ([]string, []any) {
	if v := strings.TrimSpace(r.URL.Query().Get("project")); v != "" {
		conditions = append(conditions, column+" = ?")
		args = append(args, v)
	}
	return conditions, args
}

// sourceParam reads ?source: "", "sentry" or "otel"; ok is false for any
// other value.
func sourceParam(r *http.Request) (string, bool) {
	switch v := strings.TrimSpace(r.URL.Query().Get("source")); v {
	case "", sourceSentry, sourceOTel:
		return v, true
	}
	return "", false
}

// projectClause is traceProjectClause for the request's ?project.
func projectClause(r *http.Request, column string) (string, []any) {
	return traceProjectClause(strings.TrimSpace(r.URL.Query().Get("project")), column)
}

// traceProjectClause is " AND +<column> = ?" with its argument, or nothing
// without a project. It is for queries that find their rows by trace (or by
// job) and only then check the project. The unary + keeps the project index
// out: it and the trace index are both one equality to SQLite, and it picked
// the project's, so each look-up of one trace read every row of the project.
// A query that reads a whole project uses appendProject.
func traceProjectClause(project, column string) (string, []any) {
	if project == "" {
		return "", nil
	}
	return " AND +" + column + " = ?", []any{project}
}

// tsUTC wraps a time column so the value leaves the API as an ISO string with
// an explicit zone: 2026-09-04T05:33:12Z.
//
// received_at, first_seen and last_seen are written with datetime('now'), which
// is UTC but carries **no zone marker**: "2026-09-04 05:33:12". A browser reads
// such a string as local time, so "last seen" in the UI was off by the viewer's
// UTC offset — in UTC+3 a fresh error showed up as "3 hours ago". Sorting and
// filtering still use the raw column; only the representation changes.
func tsUTC(column string) string {
	// COALESCE covers a value strftime cannot parse (empty string, garbage):
	// the original value goes out instead of NULL.
	return "COALESCE(strftime('%Y-%m-%dT%H:%M:%SZ', " + column + "), " + column + ")"
}

// whereOf builds a WHERE clause from conditions (empty string when there are none).
func whereOf(conditions []string) string {
	if len(conditions) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(conditions, " AND ")
}

// pagination extracts page/limit from query params with defaults.
func pagination(r *http.Request, defaultLimit int) (limit, offset int) {
	limit = defaultLimit
	page := 1

	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	if v := r.URL.Query().Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
	}

	offset = (page - 1) * limit
	return
}

func apiJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"message": msg, "code": code})
}

// listResponse wraps data with pagination metadata.
func listResponse(data any, total, page, limit int) map[string]any {
	return map[string]any{
		"data": data,
		"meta": map[string]any{
			"total": total,
			"page":  page,
			"limit": limit,
		},
	}
}

// currentPage derives page number from offset and limit.
func currentPage(offset, limit int) int {
	if limit == 0 {
		return 1
	}
	return (offset / limit) + 1
}

// scanNullString returns empty string for NULL columns.
func scanNullString(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

// scanNullBool returns nil for NULL, pointer to bool otherwise.
func scanNullBool(nb sql.NullBool) *bool {
	if nb.Valid {
		return &nb.Bool
	}
	return nil
}

// scanNullInt returns nil for NULL, pointer to int otherwise.
func scanNullInt(ni sql.NullInt64) *int {
	if ni.Valid {
		v := int(ni.Int64)
		return &v
	}
	return nil
}

// scanCount reads the one row of a count or other aggregate into dest. A
// failure is logged and leaves dest as it was: a missing total must not hide
// the list it belongs to.
func scanCount(row *sql.Row, dest ...any) {
	if err := row.Scan(dest...); err != nil {
		slog.Error("sentry: count failed", "err", err)
	}
}
