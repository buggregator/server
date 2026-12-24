package sentry

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// metricConditions reads the filters the metric routes share: name (may
// repeat), type, unit, trace_id, source (sentry, otel), service, project,
// and search - a part of the name, case-insensitive for ASCII as LIKE is.
func metricConditions(r *http.Request) (conditions []string, args []any, err error) {
	q := r.URL.Query()
	source, ok := sourceParam(r)
	if !ok {
		return nil, nil, errors.New("source must be sentry or otel")
	}
	var names []any
	for _, name := range q["name"] {
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) > maxChartMetrics {
		return nil, nil, fmt.Errorf("name: at most %d in one request", maxChartMetrics)
	}
	if len(names) > 0 {
		conditions = append(conditions, "name IN (?"+strings.Repeat(", ?", len(names)-1)+")")
		args = append(args, names...)
	}
	for _, f := range []struct{ column, value string }{
		{"type", q.Get("type")}, {"unit", q.Get("unit")}, {"trace_id", q.Get("trace_id")},
		{"source", source}, {"service_name", q.Get("service")},
	} {
		if f.value != "" {
			conditions = append(conditions, f.column+" = ?")
			args = append(args, f.value)
		}
	}
	if v := q.Get("search"); v != "" {
		conditions = append(conditions, `name LIKE ? ESCAPE '\'`)
		args = append(args, "%"+likeEscaper.Replace(v)+"%")
	}
	projectColumn := "project_id"
	if q.Get("trace_id") != "" || len(names) > 0 {
		projectColumn = "+project_id" // by the trace or the name index: see traceProjectClause
	}
	conditions, args = appendProject(conditions, args, r, projectColumn)
	return conditions, args, nil
}

// attributeFilters reads attr.<key>=<value>.
func attributeFilters(r *http.Request) (map[string]string, error) {
	out := map[string]string{}
	for param, values := range r.URL.Query() {
		key, ok := strings.CutPrefix(param, "attr.")
		if !ok {
			continue
		}
		if key == "" || strings.ContainsAny(key, `"\`) {
			return nil, errors.New("attr.<key>: a key without quotes or backslashes")
		}
		out[key] = values[0]
	}
	return out, nil
}

// appendAttributes narrows a query to the attribute filters.
func appendAttributes(conditions []string, args []any, filters map[string]string) ([]string, []any) {
	for key, value := range filters {
		// A Sentry attribute is {"value": …, "type": …}, an OpenTelemetry one
		// the plain value. true and false read as 1 and 0 in SQLite.
		path := `$."` + key + `"`
		text := `CASE json_type(attributes, ?) WHEN 'true' THEN 'true' WHEN 'false' THEN 'false'
			ELSE CAST(json_extract(attributes, ?) AS TEXT) END`
		conditions = append(conditions, `CASE json_type(attributes, ?) WHEN 'object' THEN `+text+` ELSE `+text+` END = ?`)
		args = append(args, path, path+".value", path+".value", path, path, value)
	}
	return conditions, args
}

// handleMetricsList lists stored metric points, newest first. Filters:
// metricConditions, attr.<key> and from/to/window.
func handleMetricsList(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit, offset := pagination(r, 100)
		conditions, args, err := metricConditions(r)
		if err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		attributes, err := attributeFilters(r)
		if err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		conditions, args = appendAttributes(conditions, args, attributes)

		query := `SELECT id, trace_id, span_id, name, type, value, unit, attributes, metric_ts, source, service_name, exemplars
			FROM sentry_metrics`
		countQuery := `SELECT COUNT(*) FROM sentry_metrics`

		// Period: metric_ts is stored in ISO form, same window as /api/sentry/counts.
		conditions, args = appendTimeConditions(conditions, args, r, "metric_ts", true)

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
				exemplarsStr         sql.NullString
			)
			if err := rows.Scan(&id, &traceID, &spanID, &name, &metricType, &value, &unit, &attrsStr, &metricTS, &metricSource, &serviceName, &exemplarsStr); err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}

			var attrs any
			if attrsStr.Valid {
				_ = json.Unmarshal([]byte(attrsStr.String), &attrs)
			}

			exemplars := []MetricExemplar{}
			if exemplarsStr.Valid {
				_ = json.Unmarshal([]byte(exemplarsStr.String), &exemplars)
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
				"exemplars":    exemplars,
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
