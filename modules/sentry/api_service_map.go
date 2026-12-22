package sentry

import (
	"database/sql"
	"net/http"
	"time"
)

// now is the clock of the service-map window; tests pin it.
var now = time.Now

func labelForNode(address, opType string) string {
	switch opType {
	case "db":
		return "DB: " + address
	case "cache":
		return "Cache: " + address
	case "queue":
		return "Queue: " + address
	default:
		return address
	}
}

func handleCounts(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var exceptions, traces, logs, metrics, feedback int
		// The counters follow the same project and period as the lists they label.
		// They used to count the whole database, so the project selected in the UI
		// had no effect on the numbers next to the tabs.
		var errConds, txnConds, logConds, metricConds, fbConds []string
		var errArgs, txnArgs, logArgs, metricArgs, fbArgs []any
		errConds, errArgs = appendTimeConditions(errConds, errArgs, r, "received_at", false)
		txnConds, txnArgs = appendTimeConditions(txnConds, txnArgs, r, "start_ts", true)
		logConds, logArgs = appendTimeConditions(logConds, logArgs, r, "log_ts", true)
		metricConds, metricArgs = appendTimeConditions(metricConds, metricArgs, r, "metric_ts", true)
		errConds, errArgs = appendProject(errConds, errArgs, r, "project_id")
		txnConds, txnArgs = appendProject(txnConds, txnArgs, r, "project_id")
		logConds, logArgs = appendProject(logConds, logArgs, r, "project_id")
		metricConds, metricArgs = appendProject(metricConds, metricArgs, r, "project_id")
		fbConds, fbArgs = appendTimeConditions(fbConds, fbArgs, r, "received_at", false)
		fbConds, fbArgs = appendProject(fbConds, fbArgs, r, "project_id")

		scanCount(db.QueryRow(`SELECT COUNT(*) FROM sentry_error_events`+whereOf(errConds), errArgs...), &exceptions)
		// Counted over sentry_transactions rather than sentry_traces: that is what
		// the traces list shows (one row per trace), and it is the table carrying
		// a timestamp to filter on.
		scanCount(db.QueryRow(`SELECT COUNT(DISTINCT trace_id) FROM sentry_transactions`+whereOf(txnConds), txnArgs...), &traces)
		scanCount(db.QueryRow(`SELECT COUNT(*) FROM sentry_logs`+whereOf(logConds), logArgs...), &logs)
		scanCount(db.QueryRow(`SELECT COUNT(*) FROM sentry_metrics`+whereOf(metricConds), metricArgs...), &metrics)
		scanCount(db.QueryRow(`SELECT COUNT(*) FROM sentry_feedback`+whereOf(fbConds), fbArgs...), &feedback)

		// by_source: traces and logs per source, so a badge or the Home page
		// can say what arrived from Sentry and what from OpenTelemetry. A
		// trace with data from both counts under each; exceptions come from
		// Sentry only.
		bySource := func(query string, args []any) map[string]int {
			out := map[string]int{sourceSentry: 0, sourceOTel: 0}
			rows, err := db.Query(query, args...)
			if err != nil {
				return out
			}
			defer rows.Close()
			for rows.Next() {
				var src string
				var n int
				if rows.Scan(&src, &n) == nil {
					out[src] = n
				}
			}
			return out
		}
		traceSources := bySource(`SELECT source, COUNT(DISTINCT trace_id) FROM (
			SELECT source, trace_id FROM sentry_transactions`+whereOf(txnConds)+`
			UNION ALL
			SELECT source, trace_id FROM sentry_spans WHERE trace_id IN (SELECT trace_id FROM sentry_transactions`+whereOf(txnConds)+`))
			GROUP BY source`, append(append([]any{}, txnArgs...), txnArgs...))
		logSources := bySource(`SELECT source, COUNT(*) FROM sentry_logs`+whereOf(logConds)+` GROUP BY source`, logArgs)

		apiJSON(w, map[string]any{
			"exceptions": exceptions,
			"traces":     traces,
			"logs":       logs,
			"metrics":    metrics,
			"feedback":   feedback,
			"by_source": map[string]any{
				"exceptions": map[string]int{sourceSentry: exceptions, sourceOTel: 0},
				"traces":     traceSources,
				"logs":       logSources,
			},
		})
	}
}
