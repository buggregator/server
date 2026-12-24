package sentry

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Signal kinds of the structured tables.
const (
	SignalException   = "exception"
	SignalTransaction = "transaction"
	SignalSpan        = "span"
	SignalLog         = "log"
)

// Signal is one row of the structured tables (exception, transaction, failed
// span, Sentry or OpenTelemetry log) on the timeline of internal/related.
type Signal struct {
	Kind, ID, TraceID, SpanID, ParentSpanID string
	Project, Service, Level, Title          string
	Start, End                              time.Time // End is Start for a moment
	DurationMS                              *int64
	IsError                                 bool
}

// Each kind is read at most this many rows per call.
const signalRows = 200

// nearestFirst is the order of a capped read: errors first, then the rows
// nearest center (unix seconds). Without a center (0) the earliest errors and
// the latest other rows, those that led to the end of the request.
func nearestFirst(isErr, ts string, center float64) string {
	near := fmt.Sprintf("abs((julianday(%s) - 2440587.5) * 86400 - %f)", ts, center)
	if center == 0 {
		near = fmt.Sprintf("julianday(%s) * CASE WHEN %s THEN 1 ELSE -1 END", ts, isErr)
	}
	return " ORDER BY (" + isErr + ") DESC, " + near + " LIMIT ?"
}

// HasSignals tells whether the tables the functions below read are there. With
// the module off they are missing, or as old as when it was last on: the column
// checked is the newest one they use.
func HasSignals(ctx context.Context, db *sql.DB) (bool, error) {
	var has bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('sentry_transactions') WHERE name = 'profile_uuid')`).Scan(&has)
	return has, err
}

// TraceSignals reads a trace's exceptions, transactions, failed spans and
// logs. project narrows it when given; center (unix seconds, 0 = none) is
// where rows are kept when a kind has too many, which truncated reports.
func TraceSignals(ctx context.Context, db *sql.DB, traceID, project string, center float64) (out []Signal, truncated bool, err error) {
	cond, args := "x.trace_id = ?", []any{traceID}
	pc, pa := traceProjectClause(project, "x.project_id")
	cond, args = cond+pc, append(args, pa...)
	for _, read := range []func(context.Context, *sql.DB, string, []any, float64) ([]Signal, bool, error){
		readExceptions, readTransactions, readFailedSpans, readLogs,
	} {
		list, more, err := read(ctx, db, cond, args, center)
		if err != nil {
			return nil, false, err
		}
		out, truncated = append(out, list...), truncated || more
	}
	return out, truncated, nil
}

// WindowSignals reads the transactions that ran and the logs written between
// from and to. projects narrows it when not empty. Exceptions are feed
// events; the caller has them already. A transaction that began over an hour
// before from is left out: without that bound every older one would be read.
// center and truncated: as TraceSignals.
func WindowSignals(ctx context.Context, db *sql.DB, from, to time.Time, projects []string, center float64) (out []Signal, truncated bool, err error) {
	inProjects, pa := "", []any{}
	if len(projects) > 0 {
		inProjects = " AND +x.project_id IN (?" + strings.Repeat(", ?", len(projects)-1) + ")"
		for _, p := range projects {
			pa = append(pa, p)
		}
	}
	// The columns are ISO text: whole seconds here, exact bounds below.
	lo, hi := from.UTC().Format(isoSecond), to.UTC().Add(time.Second).Format(isoSecond)
	started := from.UTC().Add(-time.Hour).Format(isoSecond)
	txns, moreTxns, err := readTransactions(ctx, db, "x.start_ts < ? AND x.start_ts >= ? AND COALESCE(x.end_ts, x.start_ts) >= ?"+inProjects, append([]any{hi, started, lo}, pa...), center)
	if err != nil {
		return nil, false, err
	}
	logs, moreLogs, err := readLogs(ctx, db, "x.log_ts < ? AND x.log_ts >= ?"+inProjects, append([]any{hi, lo}, pa...), center)
	if err != nil {
		return nil, false, err
	}
	for _, s := range append(txns, logs...) {
		if !s.Start.After(to) && !s.End.Before(from) {
			out = append(out, s)
		}
	}
	return out, moreTxns || moreLogs, nil
}

// EventTraceID is the trace of a Sentry error event, or of the request a
// profiler event made of a Sentry profile belongs to; "" when there is none.
// Without the tables (hasSignals false, see HasSignals) only a profile has one.
func EventTraceID(ctx context.Context, db *sql.DB, uuid string, hasSignals bool) (string, error) {
	of, args := "NULL", []any{}
	if hasSignals {
		of, args = "(SELECT trace_id FROM sentry_error_events WHERE event_id = ?)", []any{uuid}
	}
	var id sql.NullString
	err := db.QueryRowContext(ctx, `SELECT COALESCE(`+of+`,
		(SELECT json_extract(payload, '$.trace_id') FROM events WHERE uuid = ? AND type = 'profiler' AND json_valid(payload)))`, append(args, uuid)...).Scan(&id)
	return id.String, err
}

// TracesMentioning returns the traces (at most five) whose transaction or
// log carries text, among the newest rows: a request id has no index.
func TracesMentioning(ctx context.Context, db *sql.DB, text, project string) ([]string, error) {
	pc, args := "", []any{}
	add := func() {
		if project != "" {
			args = append(args, project)
		}
		args = append(args, text)
	}
	if project != "" {
		pc = " WHERE project_id = ?"
	}
	add()
	add()
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT trace_id FROM (
			SELECT trace_id FROM (SELECT trace_id, payload AS doc FROM sentry_transactions`+pc+` ORDER BY start_ts DESC LIMIT 2000)
				WHERE instr(doc, ?) > 0
			UNION ALL
			SELECT trace_id FROM (SELECT trace_id, body || ' ' || COALESCE(attributes, '') AS doc FROM sentry_logs`+pc+` ORDER BY log_ts DESC LIMIT 5000)
				WHERE instr(doc, ?) > 0)
		WHERE trace_id <> '' LIMIT 5`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func readExceptions(ctx context.Context, db *sql.DB, cond string, args []any, center float64) ([]Signal, bool, error) {
	return readSignals(ctx, db, SignalException, `SELECT x.event_id, x.trace_id, x.span_id, NULL, x.project_id, NULL, x.level,
			COALESCE(NULLIF(COALESCE(se.exception_type, '') || ': ' || COALESCE(se.exception_value, ''), ': '), `+eventMessageSQL("x")+`),
			COALESCE(x.event_ts, x.received_at), NULL, NULL, x.level IN ('error', 'fatal'), x.received_at
		FROM sentry_error_events x
		LEFT JOIN sentry_exceptions se ON se.error_event_id = x.id AND se.position = 0
		WHERE `+cond+nearestFirst("x.level IN ('error', 'fatal')", "COALESCE(x.event_ts, x.received_at)", center), args)
}

func readTransactions(ctx context.Context, db *sql.DB, cond string, args []any, center float64) ([]Signal, bool, error) {
	return readSignals(ctx, db, SignalTransaction, `SELECT x.id, x.trace_id, NULL, x.parent_span_id, x.project_id, x.service_name, x.status,
			CASE WHEN x.op <> '' THEN x.op || ' ' ELSE '' END || x.transaction_name,
			x.start_ts, x.end_ts, x.duration_ms, COALESCE(x.status, '') NOT IN ('', 'ok', 'unset'), NULL
		FROM sentry_transactions x WHERE `+cond+nearestFirst("COALESCE(x.status, '') NOT IN ('', 'ok', 'unset')", "x.start_ts", center), args)
}

func readFailedSpans(ctx context.Context, db *sql.DB, cond string, args []any, center float64) ([]Signal, bool, error) {
	return readSignals(ctx, db, SignalSpan, `SELECT x.id, x.trace_id, x.span_id, x.parent_span_id, x.project_id, x.service_name, x.status,
			trim(COALESCE(x.op, '') || ' ' || COALESCE(x.description, '')),
			x.start_ts, x.end_ts, x.duration_ms, 1, NULL
		FROM sentry_spans x WHERE x.is_error = 1 AND `+cond+nearestFirst("1", "x.start_ts", center), args)
}

func readLogs(ctx context.Context, db *sql.DB, cond string, args []any, center float64) ([]Signal, bool, error) {
	return readSignals(ctx, db, SignalLog, `SELECT x.id, x.trace_id, x.span_id, NULL, x.project_id, x.service_name, x.level, x.body,
			x.log_ts, NULL, NULL, x.level IN ('error', 'fatal'), x.received_at
		FROM sentry_logs x WHERE `+cond+nearestFirst("x.level IN ('error', 'fatal')", "x.log_ts", center), args)
}

func readSignals(ctx context.Context, db *sql.DB, kind, query string, args []any) (out []Signal, truncated bool, err error) {
	rows, err := db.QueryContext(ctx, query, append(append([]any{}, args...), signalRows+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out) == signalRows {
			return out, true, nil
		}
		s := Signal{Kind: kind}
		var trace, span, parent, project, service, level, title, start, end, received sql.NullString
		var duration, isErr sql.NullInt64
		if err := rows.Scan(&s.ID, &trace, &span, &parent, &project, &service, &level, &title,
			&start, &end, &duration, &isErr, &received); err != nil {
			return nil, false, err
		}
		s.TraceID, s.SpanID, s.ParentSpanID = trace.String, span.String, parent.String
		s.Project, s.Service, s.Level, s.Title = project.String, service.String, level.String, title.String
		s.IsError = isErr.Int64 != 0
		if duration.Valid {
			s.DurationMS = &duration.Int64
		}
		if s.Start = parseTS(start.String); s.Start.IsZero() {
			s.Start = parseWhen(strings.Replace(received.String, " ", "T", 1))
		}
		if s.End = parseTS(end.String); s.End.Before(s.Start) {
			s.End = s.Start
		}
		out = append(out, s)
	}
	return out, false, rows.Err()
}
