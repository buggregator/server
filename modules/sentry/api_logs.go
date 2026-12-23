package sentry

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
)

func handleLogsList(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit, offset := pagination(r, 100)
		q := r.URL.Query()

		// LEFT JOIN sentry_traces to check if the referenced trace actually exists.
		source, ok := sourceParam(r)
		if !ok {
			apiError(w, "source must be sentry or otel", http.StatusBadRequest)
			return
		}

		query := `SELECT l.id, l.trace_id, l.span_id, l.level, l.severity_number, l.body, l.attributes, l.log_ts, l.source, l.service_name,
			CASE WHEN t.trace_id IS NOT NULL THEN 1 ELSE 0 END AS trace_exists
			FROM sentry_logs l
			LEFT JOIN sentry_traces t ON t.trace_id = l.trace_id`
		countQuery := `SELECT COUNT(*) FROM sentry_logs l`

		var conditions []string
		var args []any

		// One level or several, comma-separated: "warn,warning".
		var levels []any
		for _, level := range strings.Split(q.Get("level"), ",") {
			if level = strings.TrimSpace(level); level != "" {
				levels = append(levels, level)
			}
		}
		if len(levels) > 0 {
			conditions = append(conditions, "l.level IN (?"+strings.Repeat(", ?", len(levels)-1)+")")
			args = append(args, levels...)
		}
		if v := q.Get("trace_id"); v != "" {
			conditions = append(conditions, "l.trace_id = ?")
			args = append(args, v)
		}
		if v := q.Get("span_id"); v != "" {
			conditions = append(conditions, "l.span_id = ?")
			args = append(args, v)
		}
		// Period: log_ts is stored in ISO form and covered by idx_sentry_logs_ts.
		conditions, args = appendTimeConditions(conditions, args, r, "l.log_ts", true)
		projectColumn := "l.project_id"
		if q.Get("trace_id") != "" {
			projectColumn = "+l.project_id" // by the trace index: see traceProjectClause
		}
		conditions, args = appendProject(conditions, args, r, projectColumn)
		if source != "" {
			conditions = append(conditions, "l.source = ?")
			args = append(args, source)
		}

		where := ""
		if len(conditions) > 0 {
			where = " WHERE " + strings.Join(conditions, " AND ")
		}

		query += where + " ORDER BY l.log_ts DESC, l.rowid DESC LIMIT ? OFFSET ?"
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
				id, level, body string
				traceID, spanID sql.NullString
				sevNum          sql.NullInt64
				attrsStr        sql.NullString
				logTS           sql.NullString
				logSource       string
				serviceName     sql.NullString
				traceExists     int
			)
			if err := rows.Scan(&id, &traceID, &spanID, &level, &sevNum, &body, &attrsStr, &logTS, &logSource, &serviceName, &traceExists); err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}

			var attrs any
			if attrsStr.Valid {
				_ = json.Unmarshal([]byte(attrsStr.String), &attrs)
			}

			data = append(data, map[string]any{
				"id":              id,
				"level":           level,
				"severity_number": scanNullInt(sevNum),
				"body":            body,
				"trace_id":        scanNullString(traceID),
				"span_id":         scanNullString(spanID),
				"log_ts":          scanNullString(logTS),
				"attributes":      attrs,
				"trace_exists":    traceExists != 0,
				"source":          logSource,
				"service_name":    scanNullString(serviceName),
			})
		}

		if data == nil {
			data = []map[string]any{}
		}

		apiJSON(w, listResponse(data, total, currentPage(offset, limit), limit))
	}
}
