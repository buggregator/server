package sentry

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
)

// handleMetricsList lists stored trace metrics, newest first.
// Filters: name, type (counter, gauge, distribution), trace_id, source (sentry,
// otel), service, from/to/window, and search -
// a part of the name, case-insensitive for ASCII as LIKE is.
func handleMetricsList(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit, offset := pagination(r, 100)
		q := r.URL.Query()

		source, ok := sourceParam(r)
		if !ok {
			apiError(w, "source must be sentry or otel", http.StatusBadRequest)
			return
		}

		query := `SELECT id, trace_id, span_id, name, type, value, unit, attributes, metric_ts, source, service_name
			FROM sentry_metrics`
		countQuery := `SELECT COUNT(*) FROM sentry_metrics`

		var conditions []string
		var args []any

		for _, filter := range []string{"name", "type", "trace_id"} {
			if v := q.Get(filter); v != "" {
				conditions = append(conditions, filter+" = ?")
				args = append(args, v)
			}
		}
		if source != "" {
			conditions = append(conditions, "source = ?")
			args = append(args, source)
		}
		if v := q.Get("service"); v != "" {
			conditions = append(conditions, "service_name = ?")
			args = append(args, v)
		}
		if v := q.Get("search"); v != "" {
			conditions = append(conditions, `name LIKE ? ESCAPE '\'`)
			args = append(args, "%"+likeEscaper.Replace(v)+"%")
		}

		// Period: metric_ts is stored in ISO form, same window as /api/sentry/counts.
		conditions, args = appendTimeConditions(conditions, args, r, "metric_ts", true)
		conditions, args = appendProject(conditions, args, r, "project_id")

		where := ""
		if len(conditions) > 0 {
			where = " WHERE " + strings.Join(conditions, " AND ")
		}

		query += where + " ORDER BY metric_ts DESC, rowid DESC LIMIT ? OFFSET ?"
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
				id, name, metricType string
				value                float64
				traceID, spanID      sql.NullString
				unit                 sql.NullString
				attrsStr             sql.NullString
				metricTS             sql.NullString
				metricSource         string
				serviceName          sql.NullString
			)
			if err := rows.Scan(&id, &traceID, &spanID, &name, &metricType, &value, &unit, &attrsStr, &metricTS, &metricSource, &serviceName); err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}

			var attrs any
			if attrsStr.Valid {
				_ = json.Unmarshal([]byte(attrsStr.String), &attrs)
			}

			data = append(data, map[string]any{
				"id":           id,
				"name":         name,
				"type":         metricType,
				"value":        value,
				"unit":         scanNullString(unit),
				"trace_id":     scanNullString(traceID),
				"span_id":      scanNullString(spanID),
				"metric_ts":    scanNullString(metricTS),
				"attributes":   attrs,
				"source":       metricSource,
				"service_name": scanNullString(serviceName),
			})
		}

		if data == nil {
			data = []map[string]any{}
		}

		apiJSON(w, listResponse(data, total, currentPage(offset, limit), limit))
	}
}

// likeEscaper escapes the wildcards of a LIKE pattern whose ESCAPE is a backslash.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
