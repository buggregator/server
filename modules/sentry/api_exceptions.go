package sentry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

func handleExceptionsList(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		grouped := q.Get("grouped") == "true"

		if grouped {
			handleExceptionsGrouped(db, w, r)
		} else {
			handleExceptionsChronological(db, w, r)
		}
	}
}

func handleExceptionsGrouped(db *sql.DB, w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r, 50)
	q := r.URL.Query()

	order, lastRowid := "count DESC", ""
	switch q.Get("sort") {
	case "", "count":
	case "last_seen":
		// received_at counts whole seconds: within one the last stored first.
		order, lastRowid = "last_seen DESC, last_rowid DESC", "MAX(e.rowid) as last_rowid,"
	default:
		apiError(w, "sort must be count or last_seen", http.StatusBadRequest)
		return
	}

	query := `SELECT
		g.fingerprint,
		se.exception_type,
		se.exception_value,
		g.count,
		` + tsUTC("g.first_seen") + ` as first_seen,
		` + tsUTC("g.last_seen") + ` as last_seen,
		g.level,
		g.handled,
		sample_e.event_id as sample_event_id,
		` + eventMessageSQL("sample_e") + ` as message
	FROM (
		SELECT
			e.fingerprint,
			COUNT(*) as count,
			MIN(e.received_at) as first_seen,
			MAX(e.received_at) as last_seen,
			` + lastRowid + `
			MAX(e.level) as level,
			MIN(e.handled) as handled
		FROM sentry_error_events e`

	countQuery := `SELECT COUNT(DISTINCT e.fingerprint) FROM sentry_error_events e`

	var conditions []string
	var args []any

	if v := q.Get("level"); v != "" {
		conditions = append(conditions, "e.level = ?")
		args = append(args, v)
	}
	if v := q.Get("environment"); v != "" {
		conditions = append(conditions, "e.environment = ?")
		args = append(args, v)
	}
	if v := q.Get("project"); v != "" {
		conditions = append(conditions, "e.project_id = ?")
		args = append(args, v)
	}
	if v := q.Get("handled"); v != "" {
		if v == "true" {
			conditions = append(conditions, "e.handled = 1")
		} else {
			conditions = append(conditions, "e.handled = 0")
		}
	}

	// Period: from/to/window. received_at is covered by idx_sentry_errors_received_at.
	conditions, args = appendTimeConditions(conditions, args, r, "e.received_at", false)

	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}

	// The sample is the group's newest error among the filtered. received_at
	// counts whole seconds, so within one second the last stored (rowid) wins.
	// Looked up after LIMIT, for the page's groups only.
	sampleWhere := " WHERE " + strings.Join(append([]string{"e.received_at = g.last_seen", "e.fingerprint = g.fingerprint"}, conditions...), " AND ")
	query += where + ` GROUP BY e.fingerprint
		ORDER BY ` + order + ` LIMIT ? OFFSET ?
	) g
	LEFT JOIN sentry_error_events sample_e ON sample_e.rowid = (
		SELECT e.rowid FROM sentry_error_events e INDEXED BY idx_sentry_errors_received_at` + sampleWhere + `
		ORDER BY e.rowid DESC LIMIT 1)
	LEFT JOIN sentry_exceptions se ON se.error_event_id = sample_e.id AND se.position = 0
	ORDER BY g.` + strings.ReplaceAll(order, ", ", ", g.")
	countQuery += where

	// Get total.
	var total int
	scanCount(db.QueryRow(countQuery, args...), &total)

	queryArgs := append(append([]any{}, args...), limit, offset)
	queryArgs = append(queryArgs, args...)
	rows, err := db.Query(query, queryArgs...)
	if err != nil {
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var data []map[string]any
	for rows.Next() {
		var (
			fingerprint, sampleEventID string
			excType, excValue          sql.NullString
			level                      sql.NullString
			handled                    sql.NullBool
			count                      int
			firstSeen, lastSeen        string
			message                    sql.NullString
		)
		if err := rows.Scan(&fingerprint, &excType, &excValue, &count, &firstSeen, &lastSeen, &level, &handled, &sampleEventID, &message); err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data = append(data, map[string]any{
			"fingerprint":     fingerprint,
			"exception_type":  scanNullString(excType),
			"exception_value": scanNullString(excValue),
			"count":           count,
			"first_seen":      firstSeen,
			"last_seen":       lastSeen,
			"level":           scanNullString(level),
			"handled":         scanNullBool(handled),
			"sample_event_id": sampleEventID,
			"message":         scanNullString(message),
		})
	}

	if data == nil {
		data = []map[string]any{}
	}

	apiJSON(w, listResponse(data, total, currentPage(offset, limit), limit))
}

func handleExceptionsChronological(db *sql.DB, w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r, 50)
	q := r.URL.Query()

	query := `SELECT
		e.id, e.event_id, e.fingerprint,
		(SELECT COUNT(*) FROM sentry_error_events e2 WHERE e2.fingerprint = e.fingerprint) as occurrence_count,
		(SELECT se.exception_type FROM sentry_exceptions se WHERE se.error_event_id = e.id AND se.position = 0 LIMIT 1) as exception_type,
		(SELECT se.exception_value FROM sentry_exceptions se WHERE se.error_event_id = e.id AND se.position = 0 LIMIT 1) as exception_value,
		e.level, e.handled, e."transaction", ` + tsUTC("e.received_at") + ` as received_at, e.trace_id,
		` + eventMessageSQL("e") + ` as message
	FROM sentry_error_events e`

	countQuery := `SELECT COUNT(*) FROM sentry_error_events e`

	var conditions []string
	var args []any

	if v := q.Get("level"); v != "" {
		conditions = append(conditions, "e.level = ?")
		args = append(args, v)
	}
	if v := q.Get("environment"); v != "" {
		conditions = append(conditions, "e.environment = ?")
		args = append(args, v)
	}
	if v := q.Get("project"); v != "" {
		conditions = append(conditions, "e.project_id = ?")
		args = append(args, v)
	}
	if v := q.Get("handled"); v != "" {
		if v == "true" {
			conditions = append(conditions, "e.handled = 1")
		} else {
			conditions = append(conditions, "e.handled = 0")
		}
	}

	// Period: from/to/window. received_at is covered by idx_sentry_errors_received_at.
	conditions, args = appendTimeConditions(conditions, args, r, "e.received_at", false)

	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}

	query += where + " ORDER BY e.received_at DESC LIMIT ? OFFSET ?"
	countQuery += where

	var total int
	scanCount(db.QueryRow(countQuery, args...), &total)

	queryArgs := append(args, limit, offset)
	rows, err := db.Query(query, queryArgs...)
	if err != nil {
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var data []map[string]any
	for rows.Next() {
		var (
			id, eventID, fingerprint string
			occurrenceCount          int
			excType, excValue        sql.NullString
			level                    string
			handled                  sql.NullBool
			txn                      sql.NullString
			receivedAt               string
			traceID, message         sql.NullString
		)
		if err := rows.Scan(&id, &eventID, &fingerprint, &occurrenceCount, &excType, &excValue, &level, &handled, &txn, &receivedAt, &traceID, &message); err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data = append(data, map[string]any{
			"id":               id,
			"event_id":         eventID,
			"fingerprint":      fingerprint,
			"occurrence_count": occurrenceCount,
			"exception_type":   scanNullString(excType),
			"exception_value":  scanNullString(excValue),
			"level":            level,
			"handled":          scanNullBool(handled),
			"transaction":      scanNullString(txn),
			"received_at":      receivedAt,
			"trace_id":         scanNullString(traceID),
			"message":          scanNullString(message),
		})
	}

	if data == nil {
		data = []map[string]any{}
	}

	apiJSON(w, listResponse(data, total, currentPage(offset, limit), limit))
}

func handleExceptionDetail(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		// Load error event. The URL segment may be an internal id or a Sentry
		// event_id (the exceptions list and the frontend route both key on
		// event_id), so resolve by either and prefer the internal-id match.
		var (
			internalID, eventID, fingerprint, level, receivedAt, payloadStr string
			handled                                                         sql.NullBool
			platform, environment, serverName, txn, release                 sql.NullString
			traceID, spanID                                                 sql.NullString
			eventTS                                                         sql.NullString
		)
		err := db.QueryRow(
			`SELECT id, event_id, fingerprint, level, handled, platform, environment, server_name,
				"transaction", release, trace_id, span_id, ` + tsUTC("received_at") + ` as received_at, event_ts, payload
			FROM sentry_error_events WHERE id = ? OR event_id = ? ORDER BY (id = ?) DESC LIMIT 1`, id, id, id,
		).Scan(&internalID, &eventID, &fingerprint, &level, &handled, &platform, &environment,
			&serverName, &txn, &release, &traceID, &spanID, &receivedAt, &eventTS, &payloadStr)
		if err == sql.ErrNoRows {
			apiError(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Child tables key on the internal id, not the URL segment.
		exceptions := loadExceptions(db, internalID)
		breadcrumbs := loadBreadcrumbs(db, internalID)

		// Load trace summary if trace_id exists.
		var traceSummary any
		if traceID.Valid && traceID.String != "" {
			traceSummary = loadTraceSummary(db, traceID.String)
		}

		// Parse payload.
		var payload json.RawMessage
		if payloadStr != "" {
			payload = json.RawMessage(payloadStr)
		}

		result := map[string]any{
			"id":            internalID,
			"event_id":      eventID,
			"fingerprint":   fingerprint,
			"level":         level,
			"handled":       scanNullBool(handled),
			"platform":      scanNullString(platform),
			"environment":   scanNullString(environment),
			"server_name":   scanNullString(serverName),
			"transaction":   scanNullString(txn),
			"release":       scanNullString(release),
			"trace_id":      scanNullString(traceID),
			"span_id":       scanNullString(spanID),
			"received_at":   receivedAt,
			"event_ts":      scanNullString(eventTS),
			"exceptions":    exceptions,
			"breadcrumbs":   breadcrumbs,
			"trace_summary": traceSummary,
			"payload":       payload,
		}

		apiJSON(w, result)
	}
}

func loadExceptions(db *sql.DB, errorEventID string) []map[string]any {
	rows, err := db.Query(
		`SELECT position, exception_type, exception_value, mechanism_type, handled, stacktrace
		FROM sentry_exceptions WHERE error_event_id = ? ORDER BY position`, errorEventID,
	)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var (
			position       int
			excType        sql.NullString
			excValue       sql.NullString
			mechType       sql.NullString
			handled        sql.NullBool
			stacktraceStr  sql.NullString
		)
		if err := rows.Scan(&position, &excType, &excValue, &mechType, &handled, &stacktraceStr); err != nil {
			continue
		}

		var stacktrace any
		if stacktraceStr.Valid {
			_ = json.Unmarshal([]byte(stacktraceStr.String), &stacktrace)
		}

		result = append(result, map[string]any{
			"position":       position,
			"exception_type": scanNullString(excType),
			"exception_value": scanNullString(excValue),
			"mechanism_type": scanNullString(mechType),
			"handled":        scanNullBool(handled),
			"stacktrace":     stacktrace,
		})
	}

	if result == nil {
		result = []map[string]any{}
	}
	return result
}

func loadBreadcrumbs(db *sql.DB, errorEventID string) []map[string]any {
	rows, err := db.Query(
		`SELECT bc_type, category, level, message, bc_timestamp, data
		FROM sentry_breadcrumbs WHERE error_event_id = ? ORDER BY bc_timestamp`, errorEventID,
	)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var (
			bcType, category, level, message sql.NullString
			bcTimestamp                       sql.NullString
			dataStr                          sql.NullString
		)
		if err := rows.Scan(&bcType, &category, &level, &message, &bcTimestamp, &dataStr); err != nil {
			continue
		}

		var data any
		if dataStr.Valid {
			_ = json.Unmarshal([]byte(dataStr.String), &data)
		}

		result = append(result, map[string]any{
			"type":      scanNullString(bcType),
			"category":  scanNullString(category),
			"level":     scanNullString(level),
			"message":   scanNullString(message),
			"timestamp": scanNullString(bcTimestamp),
			"data":      data,
		})
	}

	if result == nil {
		result = []map[string]any{}
	}
	return result
}

func loadTraceSummary(db *sql.DB, traceID string) map[string]any {
	// The trace's earliest transaction, by time: as text "40.15Z" sorts
	// before "40Z".
	var (
		txnName    sql.NullString
		op         sql.NullString
		durationMS sql.NullInt64
		startTS    sql.NullString
	)

	err := db.QueryRow(
		`SELECT transaction_name, op, duration_ms, start_ts
		FROM sentry_transactions WHERE trace_id = ? ORDER BY julianday(start_ts), start_ts, id LIMIT 1`, traceID,
	).Scan(&txnName, &op, &durationMS, &startTS)
	if err != nil {
		return nil
	}

	// The whole trace, not its first request: the length and the preview's
	// offsets are those of the traces list.
	if ext := loadTraceExtent(db, traceID, "", nil); ext.start.Valid {
		startTS, durationMS = ext.start, ext.durationMS
	}

	// Same span count as the traces list and the trace page.
	spanCount := countTrace(db, traceID, "", nil).SpanCount

	// Load top 3 spans by duration for preview.
	previewSpans := loadPreviewSpans(db, traceID, startTS, 3, "", nil)

	return map[string]any{
		"trace_id":         traceID,
		"transaction_name": scanNullString(txnName),
		"op":               scanNullString(op),
		"duration_ms":      scanNullInt(durationMS),
		"span_count":       spanCount,
		"preview_spans":    previewSpans,
	}
}

// loadPreviewSpans loads the top N spans by duration for mini-waterfall preview.
func loadPreviewSpans(db *sql.DB, traceID string, txnStartTS sql.NullString, limit int, projectClause string, projectArgs []any) []map[string]any {
	rows, err := db.Query(
		fmt.Sprintf(`SELECT span_id, op, description, start_ts, duration_ms, is_error, peer_type
		FROM sentry_spans WHERE trace_id = ?`+projectClause+` ORDER BY duration_ms DESC LIMIT %d`, limit), append([]any{traceID}, projectArgs...)...,
	)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var result []map[string]any
	for rows.Next() {
		var (
			spanID      string
			op          sql.NullString // spans without op are kept
			description sql.NullString
			sStartTS    sql.NullString
			durationMS  sql.NullInt64
			isError     int
			peerType    sql.NullString
		)
		if err := rows.Scan(&spanID, &op, &description, &sStartTS, &durationMS, &isError, &peerType); err != nil {
			continue
		}

		startOffsetMS := computeOffsetMS(txnStartTS, sStartTS)

		result = append(result, map[string]any{
			"span_id":         spanID,
			"op":              scanNullString(op),
			"description":     scanNullString(description),
			"start_offset_ms": startOffsetMS,
			"duration_ms":     scanNullInt(durationMS),
			"is_error":        isError != 0,
			"peer_type":       scanNullString(peerType),
		})
	}

	if result == nil {
		result = []map[string]any{}
	}
	return result
}

// computeOffsetMS calculates the offset in ms between two RFC3339 timestamps.
func computeOffsetMS(baseTSStr, spanTSStr sql.NullString) int {
	if !baseTSStr.Valid || !spanTSStr.Valid {
		return 0
	}
	baseTime, err1 := parseRFC3339(baseTSStr.String)
	spanTime, err2 := parseRFC3339(spanTSStr.String)
	if err1 != nil || err2 != nil {
		return 0
	}
	return int(spanTime.Sub(baseTime).Milliseconds())
}

// eventMessageSQL is the event's message stored in <alias>.payload: message
// as a string or its {formatted, message} form, else logentry. Exception
// events carry one too when a log line came with the exception; lists title
// by it only where exception_type is empty. NULL when there is none.
func eventMessageSQL(alias string) string {
	p := alias + ".payload"
	return `COALESCE(
		CASE WHEN json_type(` + p + `, '$.message') = 'text' THEN NULLIF(json_extract(` + p + `, '$.message'), '') END,
		NULLIF(json_extract(` + p + `, '$.message.formatted'), ''),
		NULLIF(json_extract(` + p + `, '$.message.message'), ''),
		NULLIF(json_extract(` + p + `, '$.logentry.formatted'), ''),
		NULLIF(json_extract(` + p + `, '$.logentry.message'), ''))`
}
