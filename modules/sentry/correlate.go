package sentry

import (
	"context"
	"database/sql"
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
// span, Sentry or OpenTelemetry log) on the timeline of debug_correlate.
type Signal struct {
	Kind, ID, TraceID, SpanID, ParentSpanID string
	Project, Service, Level, Title          string
	Start, End                              time.Time // End is Start for a moment
	DurationMS                              *int64
	IsError                                 bool
	// ProfileUUID is the profiler event recorded with a transaction.
	ProfileUUID string
}

// Each kind is read at most this many rows per call.
const signalRows = 200

// TraceSignals reads a trace's exceptions, transactions, failed spans and
// logs. project narrows it when given.
func TraceSignals(ctx context.Context, db *sql.DB, traceID, project string) ([]Signal, error) {
	cond, args := "x.trace_id = ?", []any{traceID}
	if project != "" {
		cond += " AND x.project_id = ?"
		args = append(args, project)
	}
	var out []Signal
	for _, read := range []func(context.Context, *sql.DB, string, []any) ([]Signal, error){
		readExceptions, readTransactions, readFailedSpans, readLogs,
	} {
		list, err := read(ctx, db, cond, args)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	return out, nil
}

// WindowSignals reads the transactions that ran and the logs written between
// from and to. projects narrows it when not empty. Exceptions are feed
// events; the caller has them already.
func WindowSignals(ctx context.Context, db *sql.DB, from, to time.Time, projects []string) ([]Signal, error) {
	inProjects, pa := "", []any{}
	if len(projects) > 0 {
		inProjects = " AND x.project_id IN (?" + strings.Repeat(", ?", len(projects)-1) + ")"
		for _, p := range projects {
			pa = append(pa, p)
		}
	}
	// The columns are ISO text: whole seconds here, exact bounds below.
	lo, hi := from.UTC().Format(isoSecond), to.UTC().Add(time.Second).Format(isoSecond)
	txns, err := readTransactions(ctx, db, "x.start_ts < ? AND COALESCE(x.end_ts, x.start_ts) >= ?"+inProjects, append([]any{hi, lo}, pa...))
	if err != nil {
		return nil, err
	}
	logs, err := readLogs(ctx, db, "x.log_ts < ? AND x.log_ts >= ?"+inProjects, append([]any{hi, lo}, pa...))
	if err != nil {
		return nil, err
	}
	var out []Signal
	for _, s := range append(txns, logs...) {
		if !s.Start.After(to) && !s.End.Before(from) {
			out = append(out, s)
		}
	}
	return out, nil
}

// EventTraceID is the trace of a Sentry error event, or of the transaction a
// profiler event was recorded with; "" when there is none.
func EventTraceID(ctx context.Context, db *sql.DB, uuid string) (string, error) {
	var id sql.NullString
	err := db.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT trace_id FROM sentry_error_events WHERE event_id = ?),
		(SELECT trace_id FROM sentry_transactions WHERE profile_uuid = ? LIMIT 1))`, uuid, uuid).Scan(&id)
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

func readExceptions(ctx context.Context, db *sql.DB, cond string, args []any) ([]Signal, error) {
	return readSignals(ctx, db, SignalException, `SELECT x.event_id, x.trace_id, x.span_id, NULL, x.project_id, NULL, x.level,
			COALESCE(NULLIF(COALESCE(se.exception_type, '') || ': ' || COALESCE(se.exception_value, ''), ': '), `+eventMessageSQL("x")+`),
			COALESCE(x.event_ts, x.received_at), NULL, NULL, x.level IN ('error', 'fatal'), NULL, x.received_at
		FROM sentry_error_events x
		LEFT JOIN sentry_exceptions se ON se.error_event_id = x.id AND se.position = 0
		WHERE `+cond+` ORDER BY x.received_at LIMIT ?`, args)
}

func readTransactions(ctx context.Context, db *sql.DB, cond string, args []any) ([]Signal, error) {
	return readSignals(ctx, db, SignalTransaction, `SELECT x.id, x.trace_id, NULL, x.parent_span_id, x.project_id, x.service_name, x.status,
			CASE WHEN x.op <> '' THEN x.op || ' ' ELSE '' END || x.transaction_name,
			x.start_ts, x.end_ts, x.duration_ms, COALESCE(x.status, '') NOT IN ('', 'ok', 'unset'), x.profile_uuid, NULL
		FROM sentry_transactions x WHERE `+cond+` ORDER BY x.start_ts LIMIT ?`, args)
}

func readFailedSpans(ctx context.Context, db *sql.DB, cond string, args []any) ([]Signal, error) {
	return readSignals(ctx, db, SignalSpan, `SELECT x.id, x.trace_id, x.span_id, x.parent_span_id, x.project_id, x.service_name, x.status,
			trim(COALESCE(x.op, '') || ' ' || COALESCE(x.description, '')),
			x.start_ts, x.end_ts, x.duration_ms, 1, NULL, NULL
		FROM sentry_spans x WHERE x.is_error = 1 AND `+cond+` ORDER BY x.start_ts LIMIT ?`, args)
}

func readLogs(ctx context.Context, db *sql.DB, cond string, args []any) ([]Signal, error) {
	return readSignals(ctx, db, SignalLog, `SELECT x.id, x.trace_id, x.span_id, NULL, x.project_id, x.service_name, x.level, x.body,
			x.log_ts, NULL, NULL, x.level IN ('error', 'fatal'), NULL, x.received_at
		FROM sentry_logs x WHERE `+cond+` ORDER BY x.log_ts LIMIT ?`, args)
}

func readSignals(ctx context.Context, db *sql.DB, kind, query string, args []any) ([]Signal, error) {
	rows, err := db.QueryContext(ctx, query, append(append([]any{}, args...), signalRows)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Signal
	for rows.Next() {
		s := Signal{Kind: kind}
		var trace, span, parent, project, service, level, title, start, end, profile, received sql.NullString
		var duration, isErr sql.NullInt64
		if err := rows.Scan(&s.ID, &trace, &span, &parent, &project, &service, &level, &title,
			&start, &end, &duration, &isErr, &profile, &received); err != nil {
			return nil, err
		}
		s.TraceID, s.SpanID, s.ParentSpanID = trace.String, span.String, parent.String
		s.Project, s.Service, s.Level, s.Title = project.String, service.String, level.String, title.String
		s.IsError, s.ProfileUUID = isErr.Int64 != 0, profile.String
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
	return out, rows.Err()
}
