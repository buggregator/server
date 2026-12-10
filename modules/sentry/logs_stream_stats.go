package sentry

import (
	"database/sql"
	"math"
	"net/http"
	"strconv"

	"github.com/buggregator/server/v2/internal/storage"
)

// logFacetColumns are the facets of GET /api/logs/facets and their columns.
var logFacetColumns = map[string]string{"source": "source", "level": "level", "channel": "channel", "service": "service_name"}

// handleLogFacets is GET /api/logs/facets: per facet (source, level,
// channel, service) its values with log counts under the same filters as
// /api/logs. A facet's counts ignore that facet's own filter, so picking one
// level still lists the others. Source and level list every value of their
// vocabulary, zero included.
func handleLogFacets(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, err := parseLogFilter(r)
		if err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := map[string]map[string]int{}
		for key, column := range logFacetColumns {
			counts := map[string]int{}
			switch key {
			case "source":
				for v := range logSources {
					counts[v] = 0
				}
			case "level":
				for v := range logLevels {
					counts[v] = 0
				}
			}
			rel, args := f.relation(key)
			rows, err := db.Query(`SELECT `+column+`, COUNT(*) `+rel+` AND `+column+` IS NOT NULL AND `+column+` != '' GROUP BY 1`, args...)
			if err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			for rows.Next() {
				var v string
				var n int
				if err := rows.Scan(&v, &n); err != nil {
					rows.Close()
					apiError(w, err.Error(), http.StatusInternalServerError)
					return
				}
				counts[v] = n
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			out[key] = counts
		}
		apiJSON(w, out)
	}
}

// maxLogBucketSec caps ?bucket= at 366 days, as /api/events/histogram does.
const maxLogBucketSec = 366 * 24 * 3600

// handleLogHistogram is GET /api/logs/histogram: logs per time bucket
// (?bucket=seconds, default 60) under the same filters as /api/logs, as
// {bucket, data: [{t, total, error}]}, oldest first. t is the bucket start
// in Unix seconds, error counts error and fatal. Empty buckets are left
// out; a selection wider than 1440 buckets gets wider buckets, and bucket
// in the reply is the width used.
func handleLogHistogram(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, err := parseLogFilter(r)
		if err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return
		}
		var bucket int64 = 60
		if v := r.URL.Query().Get("bucket"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 || n > maxLogBucketSec {
				apiError(w, "bucket: seconds, a positive integer up to 31622400 (366 days)", http.StatusBadRequest)
				return
			}
			bucket = n
		}
		rel, args := f.relation("")

		var lo, hi sql.NullFloat64
		if err := db.QueryRow(`SELECT MIN(ts), MAX(ts) `+rel, args...).Scan(&lo, &hi); err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data := []map[string]any{}
		if !lo.Valid {
			apiJSON(w, map[string]any{"bucket": bucket, "data": data})
			return
		}
		if span := hi.Float64 - lo.Float64; span > float64(bucket*storage.MaxHistogramBuckets) {
			wide := math.Ceil(span/float64(bucket*storage.MaxHistogramBuckets)) * float64(bucket)
			bucket = int64(math.Min(wide, 100*365*24*3600))
		}

		rows, err := db.Query(`SELECT CAST(ts / ? AS INTEGER) * ? AS t, COUNT(*),
				SUM(CASE WHEN level IN ('error', 'fatal') THEN 1 ELSE 0 END) `+rel+`
			GROUP BY t ORDER BY t`, append([]any{bucket, bucket}, args...)...)
		if err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var t int64
			var total, errs int
			if err := rows.Scan(&t, &total, &errs); err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			data = append(data, map[string]any{"t": t, "total": total, "error": errs})
		}
		if err := rows.Err(); err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		apiJSON(w, map[string]any{"bucket": bucket, "data": data})
	}
}
