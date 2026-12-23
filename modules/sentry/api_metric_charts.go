package sentry

import (
	"database/sql"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"
)

// maxChartMetrics is how many metrics one request may name or draw.
const maxChartMetrics = 100

// maxLabelValues caps the values listed per attribute.
const maxLabelValues = 50

// handleMetricNames is GET /api/sentry/metrics/names: the metrics of the
// period (default the last 60 minutes), one entry per name, type, unit and
// source, with what a chart of it can be split by. Filters: metricConditions.
func handleMetricNames(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conditions, args, err := metricConditions(r)
		if err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		from, to := graphPeriod(r)
		period, periodArgs := periodConds("metric_ts", from, to)
		// With a single MAX, SQLite takes the bare value from its row.
		rows, err := db.QueryContext(r.Context(), `SELECT name, type, COALESCE(unit, ''), source, COALESCE(service_name, ''),
				COALESCE(series, attributes, ''), series IS NOT NULL, COUNT(*), MAX(metric_ts), value,
				SUM(trace_id IS NOT NULL OR exemplars IS NOT NULL)
			FROM sentry_metrics`+whereOf(append(conditions, "metric_ts IS NOT NULL"))+period+`
			GROUP BY 1, 2, 3, 4, 5, 6, 7`, append(args, periodArgs...)...)
		if err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		type entry struct {
			services, temporalities map[string]bool
			series                  map[string]bool
			attributes              map[string]map[string]bool
			points, traced          int
			lastTS                  time.Time
			lastValue               float64
			buckets                 bool
		}
		entries := map[metricID]*entry{}
		reader := seriesReader{}
		for rows.Next() {
			var id metricID
			var service, text, ts string
			var stored bool
			var points, traced int
			var value float64
			if err := rows.Scan(&id.name, &id.kind, &id.unit, &id.source, &service, &text, &stored, &points, &ts, &value, &traced); err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			e := entries[id]
			if e == nil {
				e = &entry{services: map[string]bool{}, temporalities: map[string]bool{}, series: map[string]bool{}, attributes: map[string]map[string]bool{}}
				entries[id] = e
			}
			s := reader.read(text, stored, id.source)
			e.points += points
			e.traced += traced
			if service != "" {
				e.services[service] = true
			}
			if s.Temporality != "" {
				e.temporalities[s.Temporality] = true
			}
			e.series[service+"\x00"+s.id] = true
			e.buckets = e.buckets || s.Buckets || id.kind == metricDistribution && id.source != sourceOTel
			for key := range s.Attributes {
				if e.attributes[key] == nil {
					e.attributes[key] = map[string]bool{}
				}
				e.attributes[key][s.label(key)] = true
			}
			if t := parseTS(ts); !t.Before(e.lastTS) {
				e.lastTS, e.lastValue = t, value
			}
		}
		if err := rows.Err(); err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		ids := make([]metricID, 0, len(entries))
		for id := range entries {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i].less(ids[j]) })
		data := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			e := entries[id]
			attributes := map[string][]string{}
			for key, values := range e.attributes {
				list := sortedKeys(values)
				attributes[key] = list[:min(len(list), maxLabelValues)]
			}
			temporality := ""
			if len(e.temporalities) == 1 {
				temporality = sortedKeys(e.temporalities)[0]
			}
			data = append(data, map[string]any{
				"name": id.name, "type": id.kind, "unit": id.unit, "source": id.source,
				"services": sortedKeys(e.services), "points": e.points, "series": len(e.series),
				"last_value": e.lastValue, "last_ts": formatTS(e.lastTS), "temporality": temporality,
				"has_buckets": e.buckets, "has_traces": e.traced > 0, "attributes": attributes,
			})
		}
		apiJSON(w, map[string]any{"data": data})
	}
}

// handleMetricSeries is GET /api/sentry/metrics/series: per named metric the
// lines of its chart. Counters come as increases, not as the running totals
// they are stored as; see metric_series.go.
func handleMetricSeries(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params := r.URL.Query()
		conditions, args, err := metricConditions(r)
		if err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !slices.ContainsFunc(params["name"], func(s string) bool { return s != "" }) {
			apiError(w, "name is required", http.StatusBadRequest)
			return
		}
		q := chartQuery{by: params.Get("by"), limit: 8}
		if q.attributes, err = attributeFilters(r); err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if v := params.Get("step"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 || n > maxLogBucketSec {
				apiError(w, "step: seconds, a positive integer up to 31622400 (366 days)", http.StatusBadRequest)
				return
			}
			q.step = n
		}
		if v := params.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 50 {
				apiError(w, "limit: 1 to 50", http.StatusBadRequest)
				return
			}
			q.limit = n
		}
		if v := params.Get("buckets"); v != "" {
			if q.buckets, err = strconv.ParseBool(v); err != nil {
				apiError(w, "buckets must be true or false", http.StatusBadRequest)
				return
			}
		}

		q.from, q.to = graphPeriod(r)
		if q.from.IsZero() || q.to.IsZero() {
			var lo, hi sql.NullString
			if err := db.QueryRowContext(r.Context(), `SELECT MIN(metric_ts), MAX(metric_ts) FROM sentry_metrics`+whereOf(conditions), args...).Scan(&lo, &hi); err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			// A container's clock may run ahead a little; a point from the far
			// future must not stretch the chart.
			seen := []time.Time{parseTS(lo.String)}
			if t := parseTS(hi.String); t.Before(now().Add(5 * time.Minute)) {
				seen = append(seen, t)
			}
			q.from, q.to = resolveBounds(q.from, q.to, seen)
		} else if !q.from.Before(q.to) {
			q.to = q.from.Add(time.Minute)
		}

		metrics, err := loadMetrics(func(query string, args ...any) (*sql.Rows, error) {
			return db.QueryContext(r.Context(), query, args...)
		}, conditions, args, q)
		if err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]map[string]any, 0, len(metrics))
		for _, m := range metrics {
			out = append(out, m.chart(q))
		}
		apiJSON(w, map[string]any{"metrics": out})
	}
}
