package sentry

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// rootOrder sorts a trace's transactions (alias r) root first: the one with
// no parent span, then the earliest. Without its Z the text of a time sorts as
// the time: "…:40.15Z" is before "…:40Z". idx_sentry_txn_trace_root has the
// same expressions.
const rootOrder = `(r.parent_span_id IS NOT NULL), rtrim(r.start_ts, 'Z'), r.id`

// hasRoot: the trace's root, the transaction with no parent span, has come. A
// request still running has sent only what ended before it. row is what
// rootOrder put first, so without a project it is the root if there is one;
// with a project the root may be in another one.
func hasRoot(db *sql.DB, traceID string, rowParent sql.NullString, project string) bool {
	if !rowParent.Valid || project == "" {
		return !rowParent.Valid
	}
	var found bool
	_ = db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sentry_transactions r
		WHERE r.trace_id = ? AND (r.parent_span_id IS NOT NULL) = 0)`, traceID).Scan(&found)
	return found
}

// tracesByIDsMax caps ?ids of the traces list.
const tracesByIDsMax = 100

func handleTracesList(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, code, err := tracesList(db, r)
		if err != nil {
			apiError(w, err.Error(), code)
			return
		}
		apiJSON(w, res)
	}
}

// tracesList is GET /api/sentry/traces, shared with the MCP tool.
func tracesList(db *sql.DB, r *http.Request) (map[string]any, int, error) {
	return listTraces(db, r, 0)
}

// traceFilter reads the filters of the list of traces that can be wrong. A wait
// asks it before it begins: a short one could be over before the first look.
func traceFilter(r *http.Request) (source string, minDuration *int, hasErrors bool, err error) {
	source, ok := sourceParam(r)
	if !ok {
		return "", nil, false, errors.New("source must be sentry or otel")
	}
	q := r.URL.Query()
	if v := q.Get("min_duration"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return "", nil, false, errors.New("min_duration must be milliseconds, a whole number")
		}
		minDuration = &n
	}
	switch q.Get("has_errors") {
	case "", "0", "false":
	case "1", "true":
		hasErrors = true
	default:
		return "", nil, false, errors.New("has_errors must be 1 or 0")
	}
	return source, minDuration, hasErrors, nil
}

// listTraces is tracesList; with newest > 0 it lists that many traces changed
// last, the last change first, instead of a page, and counts no total.
func listTraces(db *sql.DB, r *http.Request, newest int) (map[string]any, int, error) {
	// ?ids: only these traces, by default all of them on one page. An id that
	// is not stored has no row; no ids at all give an empty list.
	ids, byID := idsParam(r), r.URL.Query().Has("ids")
	if len(ids) > tracesByIDsMax {
		return nil, http.StatusBadRequest, fmt.Errorf("at most %d ids", tracesByIDsMax)
	}
	defaultLimit := 50
	if byID {
		defaultLimit = tracesByIDsMax
	}
	limit, offset := pagination(r, defaultLimit)
	// The cursor and the rows are of one state: a trace that changes from here
	// on is after the cursor.
	tx, err := db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	defer tx.Rollback() //nolint:errcheck // nothing to commit
	now, err := storage.Now(r.Context(), tx)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	since, err := event.SinceParam(r.URL.Query(), now)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if byID && len(ids) == 0 {
		return withCursor(listResponse([]map[string]any{}, 0, currentPage(offset, limit), limit), now), http.StatusOK, nil
	}
	source, minDuration, hasErrors, err := traceFilter(r)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}

	// One row per trace: its root transaction, the one with no parent span
	// (Sentry: contexts.trace.parent_span_id, a segment: parent_span_id),
	// else the earliest. A trace through three services is one row.
	rootClause, rootArgs := projectClause(r, "r.project_id")
	conditions := []string{`t.id = (SELECT r.id FROM sentry_transactions r
		WHERE r.trace_id = t.trace_id` + rootClause + `
		ORDER BY ` + rootOrder + `
		LIMIT 1)`}
	args := append([]any{}, rootArgs...)

	// Filters apply to the root row, so the period uses idx_sentry_txn_start.
	conditions, args = appendTimeConditions(conditions, args, r, "t.start_ts", true)
	if byID {
		conditions = append(conditions, "t.trace_id IN (?"+strings.Repeat(", ?", len(ids)-1)+")")
		for _, id := range ids {
			args = append(args, id)
		}
		// Found by trace, so the project's index stays out: traceProjectClause.
		if project := strings.TrimSpace(r.URL.Query().Get("project")); project != "" {
			conditions = append(conditions, "+t.project_id = ?")
			args = append(args, project)
		}
	} else {
		conditions, args = appendProject(conditions, args, r, "t.project_id")
	}
	if v := r.URL.Query().Get("environment"); v != "" {
		conditions = append(conditions, "t.environment = ?")
		args = append(args, v)
	}
	if v := r.URL.Query().Get("release"); v != "" {
		conditions = append(conditions, "t.release = ?")
		args = append(args, v)
	}
	// ?name: the root transaction's name contains it, any case.
	if v := strings.TrimSpace(r.URL.Query().Get("name")); v != "" {
		conditions = append(conditions, "instr(lower(t.transaction_name), lower(?)) > 0")
		args = append(args, v)
	}
	// ?min_duration: the root transaction took at least this many ms.
	if minDuration != nil {
		conditions = append(conditions, "t.duration_ms >= ?")
		args = append(args, *minDuration)
	}
	// A trace matches a source when any of its transactions or spans
	// came from it: a mixed Sentry + OTel trace matches both.
	if source != "" {
		conditions = append(conditions, `(EXISTS (SELECT 1 FROM sentry_transactions t2 WHERE t2.trace_id = t.trace_id AND t2.source = ?)
			OR EXISTS (SELECT 1 FROM sentry_spans s WHERE s.trace_id = t.trace_id AND s.source = ?))`)
		args = append(args, source, source)
	}
	// A trace matches a service when any of its transactions or spans
	// came from it: ?service=payments-worker finds the traces it took
	// part in, also when it was not the root. Both look-ups go by
	// trace_id (idx_sentry_txn_trace, idx_sentry_spans_trace).
	if service := strings.TrimSpace(r.URL.Query().Get("service")); service != "" {
		conditions = append(conditions, `(EXISTS (SELECT 1 FROM sentry_transactions t3 WHERE t3.trace_id = t.trace_id AND t3.service_name = ?)
			OR EXISTS (SELECT 1 FROM sentry_spans s3 WHERE s3.trace_id = t.trace_id AND s3.service_name = ?))`)
		args = append(args, service, service)
	}
	// ?has_errors=1: only traces with a failed span, an exception or an
	// error log (the summary's error_count > 0).
	if hasErrors {
		cond, condArgs := hasErrorsCondition(strings.TrimSpace(r.URL.Query().Get("project")))
		conditions = append(conditions, cond)
		args = append(args, condArgs...)
	}
	// ?since: the trace got a span, a transaction or a change of its errors
	// after the cursor.
	if since != nil {
		cond, condArgs := sinceSQL(*since, now, since.Traces, traceStoredSQL, "trace_id")
		conditions = append(conditions, "t.trace_id IN (SELECT trace_id FROM sentry_traces WHERE "+cond+")")
		args = append(args, condArgs...)
	}
	// ?sort: recent (newest first, default) or duration (the root
	// transaction's, longest first — what min_duration filters on).
	order := "t.start_ts DESC"
	switch r.URL.Query().Get("sort") {
	case "", "recent":
	case "duration":
		order = "t.duration_ms DESC, t.start_ts DESC"
	default:
		return nil, http.StatusBadRequest, errors.New("sort must be recent or duration")
	}
	if newest > 0 {
		order, limit, offset = "tr.seq DESC, "+traceStoredSQL+" DESC, tr.trace_id DESC", newest, 0
	}
	where := " WHERE " + strings.Join(conditions, " AND ")

	// total: distinct traces under the same filters, without the root
	// pick (a scalar subquery per row would cost a full scan). It is what
	// /api/sentry/counts reports, and equals the rows listed unless a
	// trace's root and another of its transactions sit on either side of
	// a period edge.
	var total int
	countWhere := ""
	if len(conditions) > 1 {
		countWhere = " WHERE " + strings.Join(conditions[1:], " AND ")
	}
	if newest == 0 {
		scanCount(tx.QueryRow(`SELECT COUNT(DISTINCT t.trace_id) FROM sentry_transactions t`+countWhere, args[len(rootArgs):]...), &total)
	}

	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := tx.Query(
		`SELECT t.trace_id, t.id, t.transaction_name, t.op, t.status, t.duration_ms, t.start_ts, t.parent_span_id
		FROM sentry_transactions t
		JOIN sentry_traces tr ON tr.trace_id = t.trace_id`+where+`
		ORDER BY `+order+`
		LIMIT ? OFFSET ?`, queryArgs...,
	)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	// Collect rows first to release the DB connection (SQLite single-writer).
	type traceRow struct {
		traceID, txnID, txnName string
		op, status              sql.NullString
		durationMS              sql.NullInt64
		startTS, parent         sql.NullString
	}
	var traceRows []traceRow
	for rows.Next() {
		var tr traceRow
		if err := rows.Scan(&tr.traceID, &tr.txnID, &tr.txnName, &tr.op, &tr.status, &tr.durationMS, &tr.startTS, &tr.parent); err != nil {
			rows.Close()
			return nil, http.StatusInternalServerError, err
		}
		traceRows = append(traceRows, tr)
	}
	rows.Close()
	_ = tx.Rollback()

	// Now build response with preview spans (connection is free).
	pc, pa := projectClause(r, "project_id")
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	var data []map[string]any
	for _, tr := range traceRows {
		// The row spans the whole trace (other services' async work too),
		// as its preview does; received_at stays the root's start.
		ext := loadTraceExtent(db, tr.traceID, pc, pa)
		base, duration := tr.startTS, tr.durationMS
		if ext.start.Valid {
			base, duration = ext.start, ext.durationMS
		}
		previewSpans := loadPreviewSpans(db, tr.traceID, base, 3, pc, pa)
		sources, services := traceSourcesServices(db, tr.traceID, pc, pa)

		row := map[string]any{
			"trace_id":         tr.traceID,
			"transaction_id":   tr.txnID,
			"transaction_name": tr.txnName,
			"op":               scanNullString(tr.op),
			"root_status":      scanNullString(tr.status),
			"has_root":         hasRoot(db, tr.traceID, tr.parent, project),
			"duration_ms":      scanNullInt(duration),
			"received_at":      scanNullString(tr.startTS),
			"preview_spans":    previewSpans,
			"sources":          sources,
			"services":         services,
		}
		// span_count, error_count and its parts, status: see trace_summary.go.
		for k, v := range countTrace(db, tr.traceID, pc, pa).fields(tr.status.String) {
			row[k] = v
		}
		data = append(data, row)
	}

	if data == nil {
		data = []map[string]any{}
	}

	return withCursor(listResponse(data, total, currentPage(offset, limit), limit), now), http.StatusOK, nil
}

// traceExtent is a trace's span in time, over the transactions and spans
// of the selected project (all when none).
type traceExtent struct {
	start      sql.NullString // the earliest start, RFC3339 with µs
	durationMS sql.NullInt64  // earliest start → latest end
}

// loadTraceExtent reads a trace's earliest start and latest end over its
// transactions and spans, so every span of the trace sits within
// [start, start+duration], up to the rounding to ms. A span without an end
// ends after its duration.
func loadTraceExtent(db *sql.DB, traceID, projectClause string, projectArgs []any) traceExtent {
	var ext traceExtent
	start, end := unixMicroSQL("start_ts"), unixMicroSQL("end_ts")
	var from, to sql.NullInt64
	// julianday is several times faster than the exact time but keeps only
	// milliseconds: it finds the rows at both ends, they are read exactly.
	const row = `SELECT start_ts, end_ts, duration_ms, julianday(start_ts) AS s,
		COALESCE(julianday(end_ts), julianday(start_ts) + COALESCE(duration_ms, 0) / 86400000.0) AS e`
	const twoMS = `2 / 86400000.0`
	args := append(append(append([]any{traceID}, projectArgs...), traceID), projectArgs...)
	scanCount(db.QueryRow(`WITH b AS MATERIALIZED (
			`+row+` FROM sentry_transactions WHERE trace_id = ?`+projectClause+`
			UNION ALL `+row+` FROM sentry_spans WHERE trace_id = ?`+projectClause+`),
		x AS MATERIALIZED (SELECT MIN(s) AS lo, MAX(e) AS hi FROM b WHERE s IS NOT NULL)
		SELECT MIN(`+start+`), MAX(COALESCE(`+end+`, `+start+` + COALESCE(duration_ms, 0) * 1000))
		FROM b, x WHERE s IS NOT NULL AND (s <= lo + `+twoMS+` OR e >= hi - `+twoMS+`)`, args...), &from, &to)
	if from.Valid {
		first, last := time.UnixMicro(from.Int64), time.UnixMicro(to.Int64)
		ext.start = sql.NullString{String: formatTS(first), Valid: true}
		ext.durationMS = sql.NullInt64{Int64: max(RoundMS(last.Sub(first)), 0), Valid: true}
	}
	return ext
}

// unixMicroSQL is a stored time as epoch microseconds. julianday keeps only
// milliseconds, so a difference of two moved by 1 ms with the start. The
// seconds are read without their fraction, which strftime would round up.
func unixMicroSQL(column string) string {
	return fmt.Sprintf(`(CAST(strftime('%%s', substr(%[1]s, 1, 19) || ltrim(substr(%[1]s, 20), '.0123456789')) AS INTEGER) * 1000000
		+ CAST(round(CAST('0' || substr(%[1]s, 20) AS REAL) * 1000000) AS INTEGER))`, column)
}

func handleTraceDetail(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, code, err := traceDetail(db, r, r.PathValue("traceId"))
		if err != nil {
			apiError(w, err.Error(), code)
			return
		}
		apiJSON(w, res)
	}
}

// traceDetail is GET /api/sentry/traces/{traceId}, shared with the MCP tool.
func traceDetail(db *sql.DB, r *http.Request, traceID string) (map[string]any, int, error) {
	// ?project: only that project's part of the trace (a distributed trace
	// can hold spans of several projects).
	pc, pa := projectClause(r, "project_id")
	targs := append([]any{traceID}, pa...)

	// Load transaction.
	var (
		txnID, txnName string
		op, status     sql.NullString
		startTS, endTS sql.NullString
		durationMS     sql.NullInt64
		txnSource      string
		txnService     sql.NullString
		txnParent      sql.NullString
	)
	err := db.QueryRow(
		`SELECT id, transaction_name, op, status, start_ts, end_ts, duration_ms, source, service_name, parent_span_id
		FROM sentry_transactions r WHERE trace_id = ?`+pc+` ORDER BY `+rootOrder+` LIMIT 1`, targs...,
	).Scan(&txnID, &txnName, &op, &status, &startTS, &endTS, &durationMS, &txnSource, &txnService, &txnParent)
	if err == sql.ErrNoRows {
		return nil, http.StatusNotFound, errors.New("trace not found")
	}
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	// The transaction's profile, only while its profiler event is there; a
	// failed lookup leaves it out, never the trace.
	var profileUUID sql.NullString
	_ = db.QueryRow(`SELECT e.uuid FROM sentry_transactions t JOIN events e ON e.uuid = t.profile_uuid WHERE t.id = ?`, txnID).Scan(&profileUUID)

	// Load all spans.
	spans, rootSpanID := loadAllSpans(db, traceID, txnID, startTS, pc, pa)
	sources, _ := traceSourcesServices(db, traceID, pc, pa)

	// Load related errors.
	relatedErrors := loadRelatedErrors(db, traceID, pc, pa)

	// Count related logs from every source (Monolog, Sentry, OTel), as
	// /api/traces/{id}/related lists them.
	relatedLogCount := traceLogCount(db, traceID, strings.TrimSpace(r.URL.Query().Get("project")))

	result := map[string]any{
		"trace_id": traceID,
		"has_root": hasRoot(db, traceID, txnParent, strings.TrimSpace(r.URL.Query().Get("project"))),
		"transaction": map[string]any{
			"id":               txnID,
			"transaction_name": txnName,
			"op":               scanNullString(op),
			"status":           scanNullString(status),
			"start_ts":         scanNullString(startTS),
			"end_ts":           scanNullString(endTS),
			"duration_ms":      scanNullInt(durationMS),
			"sources":          sources,
			"span_id":          nullIfEmpty(rootSpanID),
			"source":           txnSource,
			"service_name":     scanNullString(txnService),
			"profile_uuid":     nullIfEmpty(profileUUID.String),
		},
		"summary":           countTrace(db, traceID, pc, pa).fields(status.String),
		"spans":             spans,
		"related_errors":    relatedErrors,
		"related_log_count": relatedLogCount,
		"n_plus_one":        loadNPlusOne(db, traceID, pc, pa),
	}

	return result, http.StatusOK, nil
}

// loadAllSpans returns the trace's spans and the span id of the root
// transaction rootTxnID (shown as the header, not listed as a span).
func loadAllSpans(db *sql.DB, traceID, rootTxnID string, txnStartTS sql.NullString, projectClause string, projectArgs []any) ([]map[string]any, string) {
	rows, err := db.Query(
		`SELECT span_id, parent_span_id, op, description, status, start_ts, duration_ms,
			peer_type, peer_address, is_error, source, service_name, attributes
		FROM sentry_spans WHERE trace_id = ?`+projectClause+` ORDER BY start_ts`, append([]any{traceID}, projectArgs...)...,
	)
	if err != nil {
		return []map[string]any{}, ""
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var (
			spanID                        string
			parentSpanID, op, description sql.NullString
			status                        sql.NullString
			sStartTS                      sql.NullString
			durationMS                    sql.NullInt64
			peerType, peerAddress         sql.NullString
			isError                       int
			spanSrc                       string
			serviceName, attrsStr         sql.NullString
		)
		if err := rows.Scan(&spanID, &parentSpanID, &op, &description, &status, &sStartTS, &durationMS, &peerType, &peerAddress, &isError, &spanSrc, &serviceName, &attrsStr); err != nil {
			continue
		}
		var attrs any
		if attrsStr.Valid {
			_ = json.Unmarshal([]byte(attrsStr.String), &attrs)
		}

		startOffsetMS := computeOffsetMS(txnStartTS, sStartTS)

		result = append(result, map[string]any{
			"span_id":         spanID,
			"parent_span_id":  scanNullString(parentSpanID),
			"op":              scanNullString(op),
			"description":     scanNullString(description),
			"status":          scanNullString(status),
			"start_offset_ms": startOffsetMS,
			"duration_ms":     scanNullInt(durationMS),
			"peer_type":       scanNullString(peerType),
			"peer_address":    scanNullString(peerAddress),
			"is_error":        isError != 0,
			"source":          spanSrc,
			"service_name":    scanNullString(serviceName),
			"attributes":      attrs,
		})
	}

	// Every other transaction is the span where a request entered another
	// service: list it too, so the spans form one tree under the root
	// (the header). A span row with the same id wins.
	seen := make(map[string]bool, len(result))
	for _, s := range result {
		seen[s["span_id"].(string)] = true
	}
	rootSpanID := ""
	for _, s := range loadTransactionSpans(db, traceID, txnStartTS, projectClause, projectArgs) {
		if s["transaction_id"] == rootTxnID {
			rootSpanID = s["span_id"].(string)
			continue
		}
		if !seen[s["span_id"].(string)] {
			result = append(result, s)
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		return result[i]["start_offset_ms"].(int) < result[j]["start_offset_ms"].(int)
	})

	if result == nil {
		result = []map[string]any{}
	}
	return result, rootSpanID
}

// loadTransactionSpans returns a trace's transactions as span entries, in
// the shape loadAllSpans uses, marked is_transaction.
func loadTransactionSpans(db *sql.DB, traceID string, txnStartTS sql.NullString, projectClause string, projectArgs []any) []map[string]any {
	rows, err := db.Query(
		`SELECT id, transaction_name, op, status, start_ts, duration_ms, source, service_name, payload
		FROM sentry_transactions WHERE trace_id = ?`+projectClause, append([]any{traceID}, projectArgs...)...,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var (
			id, name, src, payload string
			op, status, startTS    sql.NullString
			serviceName            sql.NullString
			durationMS             sql.NullInt64
		)
		if err := rows.Scan(&id, &name, &op, &status, &startTS, &durationMS, &src, &serviceName, &payload); err != nil {
			continue
		}
		// A segment's payload is the span (span_id, parent_span_id; OTel
		// attributes, or Sentry data); a Sentry transaction keeps them in
		// contexts.trace.
		var p struct {
			SpanID       string         `json:"span_id"`
			ParentSpanID string         `json:"parent_span_id"`
			Attributes   map[string]any `json:"attributes"`
			Data         map[string]any `json:"data"`
			Contexts     struct {
				Trace struct {
					SpanID       string         `json:"span_id"`
					ParentSpanID string         `json:"parent_span_id"`
					Data         map[string]any `json:"data"`
				} `json:"trace"`
			} `json:"contexts"`
		}
		_ = json.Unmarshal([]byte(payload), &p)
		spanID := firstNonEmpty(p.SpanID, p.Contexts.Trace.SpanID)
		if spanID == "" {
			continue
		}
		var attrs any
		switch {
		case p.Attributes != nil:
			attrs = p.Attributes
		case p.Data != nil:
			attrs = p.Data
		case p.Contexts.Trace.Data != nil:
			attrs = p.Contexts.Trace.Data
		}
		result = append(result, map[string]any{
			"span_id":         spanID,
			"parent_span_id":  nullIfEmpty(firstNonEmpty(p.ParentSpanID, p.Contexts.Trace.ParentSpanID)),
			"op":              scanNullString(op),
			"description":     name,
			"status":          scanNullString(status),
			"start_offset_ms": computeOffsetMS(txnStartTS, startTS),
			"duration_ms":     scanNullInt(durationMS),
			"peer_type":       nil,
			"peer_address":    nil,
			"is_error":        isErrorStatus(status.String),
			"source":          src,
			"service_name":    scanNullString(serviceName),
			"attributes":      attrs,
			"is_transaction":  true,
			"transaction_id":  id,
		})
	}
	return result
}

// traceSourcesServices lists where a trace's data came from ("sentry",
// "otel"; Sentry first) and its services in order of their first span.
func traceSourcesServices(db *sql.DB, traceID string, projectClause string, projectArgs []any) ([]string, []string) {
	args := append(append(append([]any{traceID}, projectArgs...), traceID), projectArgs...)

	sources := []string{}
	if rows, err := db.Query(
		`SELECT DISTINCT source FROM (
			SELECT source FROM sentry_transactions WHERE trace_id = ?`+projectClause+`
			UNION ALL
			SELECT source FROM sentry_spans WHERE trace_id = ?`+projectClause+`)`, args...,
	); err == nil {
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				sources = append(sources, s)
			}
		}
		rows.Close()
	}
	sort.Slice(sources, func(i, j int) bool {
		if (sources[i] == sourceSentry) != (sources[j] == sourceSentry) {
			return sources[i] == sourceSentry
		}
		return sources[i] < sources[j]
	})

	services := []string{}
	if rows, err := db.Query(
		`SELECT service_name FROM (
			SELECT service_name, start_ts FROM sentry_transactions WHERE trace_id = ? AND service_name IS NOT NULL`+projectClause+`
			UNION ALL
			SELECT service_name, start_ts FROM sentry_spans WHERE trace_id = ? AND service_name IS NOT NULL`+projectClause+`)
		GROUP BY service_name ORDER BY MIN(rtrim(start_ts, 'Z')), service_name`, args...,
	); err == nil {
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				services = append(services, s)
			}
		}
		rows.Close()
	}
	return sources, services
}

func loadRelatedErrors(db *sql.DB, traceID string, projectClause string, projectArgs []any) []map[string]any {
	// Use a single query to avoid nested connection issues with SQLite.
	rows, err := db.Query(
		`SELECT e.event_id, e.span_id, se.exception_type, se.exception_value, se.stacktrace, `+tsUTC("e.received_at")+`, `+eventMessageSQL("e")+`, e.event_ts
		FROM sentry_error_events e
		LEFT JOIN sentry_exceptions se ON se.error_event_id = e.id AND se.position = 0
		WHERE e.trace_id = ?`+strings.Replace(projectClause, "project_id", "e.project_id", 1)+` ORDER BY e.received_at DESC`, append([]any{traceID}, projectArgs...)...,
	)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var (
			id                                  string
			spanID, excType, excValue, stackStr sql.NullString
			receivedAt                          string
			message, eventTS                    sql.NullString
		)
		if err := rows.Scan(&id, &spanID, &excType, &excValue, &stackStr, &receivedAt, &message, &eventTS); err != nil {
			continue
		}
		result = append(result, map[string]any{
			"id":              id,
			"span_id":         scanNullString(spanID),
			"exception_type":  scanNullString(excType),
			"exception_value": scanNullString(excValue),
			"frame":           topAppFrame(stackStr.String),
			"received_at":     receivedAt,
			"message":         scanNullString(message),
			// When the error happened, from the event's own timestamp
			// (sub-second); received_at is whole seconds and can sit
			// before the request start on the trace timeline.
			"event_ts": eventTimeOr(eventTS.String, receivedAt),
		})
	}

	if result == nil {
		result = []map[string]any{}
	}
	return result
}

// topAppFrame returns the frame an exception was thrown in within the
// application's own code: the last in_app frame of a Sentry stacktrace
// (frames go oldest call first), else the last frame. nil without frames.
func topAppFrame(stacktraceJSON string) map[string]any {
	if stacktraceJSON == "" {
		return nil
	}
	var st struct {
		Frames []struct {
			Filename string `json:"filename"`
			AbsPath  string `json:"abs_path"`
			Lineno   int    `json:"lineno"`
			Function string `json:"function"`
			InApp    *bool  `json:"in_app"`
		} `json:"frames"`
	}
	if json.Unmarshal([]byte(stacktraceJSON), &st) != nil || len(st.Frames) == 0 {
		return nil
	}
	pick := len(st.Frames) - 1
	for i := len(st.Frames) - 1; i >= 0; i-- {
		if f := st.Frames[i]; f.InApp != nil && *f.InApp {
			pick = i
			break
		}
	}
	f := st.Frames[pick]
	file := f.Filename
	if file == "" {
		file = f.AbsPath
	}
	if file == "" {
		return nil
	}
	var line any
	if f.Lineno > 0 {
		line = f.Lineno
	}
	return map[string]any{
		"file":     file,
		"line":     line,
		"function": nullIfEmpty(f.Function),
	}
}

// parseRFC3339 tries multiple time formats for stored timestamps.
func parseRFC3339(s string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time: %s", s)
}

// eventTimeOr is a stored event_ts as ISO UTC in milliseconds (an epoch
// float stores as …20.204999923Z), or fallback when it is missing or
// unreadable.
func eventTimeOr(eventTS, fallback string) string {
	if t, err := time.Parse(time.RFC3339Nano, eventTS); err == nil {
		return t.UTC().Round(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	}
	return fallback
}
