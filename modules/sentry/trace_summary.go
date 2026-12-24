package sentry

import (
	"database/sql"
	"net/http"
	"strings"
)

// A trace's summary is one definition, shared by the traces list, the trace
// detail and the MCP tools, so every view shows the same numbers:
//
//   - span_count: every node of the trace across its services — span rows
//     plus each transaction (a Sentry transaction, an OTel segment) whose
//     span is not stored as a span row too. The root counts.
//   - error_count: failed spans and transactions (isErrorStatus), plus the
//     trace's exceptions and its error and fatal logs.
//   - status: "error" when error_count > 0, else the root transaction's.

// errorStatusSQL is isErrorStatus as an SQL list.
const errorStatusSQL = `('internal_error', 'unknown_error', 'error')`

// errorLogLevelsSQL are the log levels that count as a trace error.
const errorLogLevelsSQL = `('error', 'fatal')`

// txnSpanIDSQL is a transaction's own span id, from its payload (a segment:
// span_id; a Sentry transaction: contexts.trace.span_id).
const txnSpanIDSQL = `COALESCE(NULLIF(json_extract(t.payload, '$.span_id'), ''),
	NULLIF(json_extract(t.payload, '$.contexts.trace.span_id'), ''))`

type traceSummary struct {
	SpanCount   int
	FailedSpans int // failed spans and transactions
	Exceptions  int
	ErrorLogs   int
}

func (s traceSummary) errorCount() int { return s.FailedSpans + s.Exceptions + s.ErrorLogs }

// status is "error" when the trace has errors, else rootStatus ("ok" when
// the root has none).
func (s traceSummary) status(rootStatus string) string {
	if s.errorCount() > 0 {
		return "error"
	}
	if rootStatus == "" {
		return "ok"
	}
	return rootStatus
}

// fields is the summary as the API returns it.
func (s traceSummary) fields(rootStatus string) map[string]any {
	return map[string]any{
		"span_count":   s.SpanCount,
		"error_count":  s.errorCount(),
		"failed_spans": s.FailedSpans,
		"exceptions":   s.Exceptions,
		"error_logs":   s.ErrorLogs,
		"status":       s.status(rootStatus),
	}
}

// countTrace counts a trace over the selected project (all when none).
// projectClause is empty or what traceProjectClause builds for project_id.
func countTrace(db *sql.DB, traceID, projectClause string, projectArgs []any) traceSummary {
	tc := strings.Replace(projectClause, "project_id", "t.project_id", 1)
	sc := strings.Replace(projectClause, "project_id", "s.project_id", 1)
	// A transaction whose span is also a span row is counted once, as the row.
	txnOnly := `FROM sentry_transactions t WHERE t.trace_id = ?` + tc + `
		AND NOT EXISTS (SELECT 1 FROM sentry_spans s WHERE s.trace_id = t.trace_id AND s.span_id = ` + txnSpanIDSQL + sc + `)`

	scoped := append([]any{traceID}, projectArgs...)
	txnArgs := append(append([]any{}, scoped...), projectArgs...)
	var args []any
	for _, a := range [][]any{scoped, txnArgs, scoped, txnArgs, scoped, scoped} {
		args = append(args, a...)
	}

	var s traceSummary
	var spanRows, txns, failedRows, failedTxns int
	scanCount(db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM sentry_spans WHERE trace_id = ?`+projectClause+`),
		(SELECT COUNT(*) `+txnOnly+`),
		(SELECT COUNT(*) FROM sentry_spans WHERE trace_id = ?`+projectClause+` AND is_error <> 0),
		(SELECT COUNT(*) `+txnOnly+` AND t.status IN `+errorStatusSQL+`),
		(SELECT COUNT(*) FROM sentry_error_events WHERE trace_id = ?`+projectClause+`),
		(SELECT COUNT(*) FROM sentry_logs WHERE trace_id = ?`+projectClause+` AND level IN `+errorLogLevelsSQL+`)`,
		args...), &spanRows, &txns, &failedRows, &failedTxns, &s.Exceptions, &s.ErrorLogs)
	s.SpanCount = spanRows + txns
	s.FailedSpans = failedRows + failedTxns
	return s
}

// hasErrorsCondition is the list filter ?has_errors=1 over a root row t: the
// trace has a failed span or transaction, an exception or an error log, in
// the selected project when one is.
func hasErrorsCondition(project string) (string, []any) {
	var args []any
	pc := func(alias string) string {
		clause, a := traceProjectClause(project, alias+".project_id")
		args = append(args, a...)
		return clause
	}
	cond := `(EXISTS (SELECT 1 FROM sentry_spans s5 WHERE s5.trace_id = t.trace_id AND s5.is_error <> 0` + pc("s5") + `)
		OR EXISTS (SELECT 1 FROM sentry_transactions t5 WHERE t5.trace_id = t.trace_id AND t5.status IN ` + errorStatusSQL + pc("t5") + `)
		OR EXISTS (SELECT 1 FROM sentry_error_events e5 WHERE e5.trace_id = t.trace_id` + pc("e5") + `)
		OR EXISTS (SELECT 1 FROM sentry_logs l5 WHERE l5.trace_id = t.trace_id AND l5.level IN ` + errorLogLevelsSQL + pc("l5") + `))`
	return cond, args
}

// tracesKnownMax caps the ids of one /api/sentry/traces/known call.
const tracesKnownMax = 200

// handleTracesKnown is GET /api/sentry/traces/known?ids=a,b,…: which of these
// traces have a transaction stored, so a feed card links to a trace only
// when its page exists. SDKs put a trace id on every error, also without
// tracing, and the transaction arrives after the error: the answer is read
// now, not at ingest. ?project narrows it.
func handleTracesKnown(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ids := idsParam(r)
		if len(ids) > tracesKnownMax {
			apiError(w, "at most 200 ids", http.StatusBadRequest)
			return
		}
		known := []string{}
		if len(ids) > 0 {
			args := make([]any, 0, len(ids)+1)
			for _, id := range ids {
				args = append(args, id)
			}
			pc, pa := projectClause(r, "project_id")
			args = append(args, pa...)
			rows, err := db.Query(`SELECT DISTINCT trace_id FROM sentry_transactions
				WHERE trace_id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`+pc, args...)
			if err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					known = append(known, id)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		apiJSON(w, map[string]any{"known": known})
	}
}

// idsParam reads ?ids: comma separated or the parameter repeated, each once.
func idsParam(r *http.Request) []string {
	var ids []string
	seen := map[string]bool{}
	for _, v := range r.URL.Query()["ids"] {
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}
