package sentry

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// GET /api/logs is one stream of every log the server holds: Monolog
// records (generic events of type monolog), Sentry logs and OpenTelemetry
// logs (sentry_logs), newest first. Levels are one vocabulary — trace,
// debug, info, warn, error, fatal — with Monolog's own name kept in
// level_name. Live: a new Monolog record arrives as event.received, a new
// Sentry or OTel log as sentry.stored with kinds ["log"]; the client
// refetches.

const sourceMonolog = "monolog"

// logStreamSQL is the stream as one relation; ts is Unix seconds.
const logStreamSQL = `SELECT 'monolog' AS source, uuid AS id,
		CASE lower(COALESCE(json_extract(payload, '$.level_name'), ''))
			WHEN 'warning' THEN 'warn'
			WHEN 'notice' THEN 'info'
			WHEN 'critical' THEN 'fatal'
			WHEN 'alert' THEN 'fatal'
			WHEN 'emergency' THEN 'fatal'
			WHEN '' THEN 'info'
			ELSE lower(json_extract(payload, '$.level_name')) END AS level,
		json_extract(payload, '$.level_name') AS level_name,
		CAST(json_extract(payload, '$.message') AS TEXT) AS body,
		json_extract(payload, '$.channel') AS channel,
		NULL AS service_name,
		COALESCE(NULLIF(json_extract(payload, '$.extra.trace_id'), ''), NULLIF(json_extract(payload, '$.context.trace_id'), '')) AS trace_id,
		NULL AS span_id,
		CAST(timestamp AS REAL) AS ts,
		project,
		json_object('context', json(COALESCE(json_extract(payload, '$.context'), 'null')),
			'extra', json(COALESCE(json_extract(payload, '$.extra'), 'null'))) AS attributes
	FROM events WHERE type = 'monolog' AND json_valid(payload)
	UNION ALL
	SELECT source, id, level, level, body, NULL, service_name, trace_id, span_id,
		(julianday(log_ts) - 2440587.5) * 86400.0, project_id, attributes
	FROM sentry_logs`

func handleLogStream(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, code, err := logStream(db, r, 100)
		if err != nil {
			apiError(w, err.Error(), code)
			return
		}
		apiJSON(w, res)
	}
}

// logStream reads the stream with the request's filters: source (monolog,
// sentry, otel; comma list), level (comma list, the shared vocabulary),
// channel, service, trace_id, search (body contains, any case), project,
// from/to/window, page/limit.
func logStream(db *sql.DB, r *http.Request, defaultLimit int) (map[string]any, int, error) {
	q := r.URL.Query()
	limit, offset := pagination(r, defaultLimit)
	var conds []string
	var args []any

	in := func(column, param string, allowed map[string]bool) error {
		var vals []any
		for _, v := range strings.Split(q.Get(param), ",") {
			if v = strings.ToLower(strings.TrimSpace(v)); v == "" {
				continue
			}
			if allowed != nil && !allowed[v] {
				return errors.New(param + ": unknown value " + v)
			}
			vals = append(vals, v)
		}
		if len(vals) > 0 {
			conds = append(conds, column+" IN (?"+strings.Repeat(", ?", len(vals)-1)+")")
			args = append(args, vals...)
		}
		return nil
	}
	if err := in("source", "source", map[string]bool{sourceMonolog: true, sourceSentry: true, sourceOTel: true}); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if err := in("level", "level", map[string]bool{"trace": true, "debug": true, "info": true, "warn": true, "error": true, "fatal": true}); err != nil {
		return nil, http.StatusBadRequest, err
	}
	for param, column := range map[string]string{"channel": "channel", "service": "service_name", "trace_id": "trace_id", "project": "project"} {
		if v := strings.TrimSpace(q.Get(param)); v != "" {
			conds = append(conds, column+" = ?")
			args = append(args, v)
		}
	}
	if v := strings.TrimSpace(q.Get("search")); v != "" {
		conds = append(conds, "instr(lower(body), lower(?)) > 0")
		args = append(args, v)
	}
	from, to := timeWindow(r)
	if !from.IsZero() {
		conds = append(conds, "ts >= ?")
		args = append(args, float64(from.UnixMicro())/1e6)
	}
	if !to.IsZero() {
		conds = append(conds, "ts <= ?")
		args = append(args, float64(to.UnixMicro())/1e6)
	}
	where := whereOf(conds)

	var total int
	if err := db.QueryRow(`SELECT COUNT(*) FROM (`+logStreamSQL+`)`+where, args...).Scan(&total); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	rows, err := db.Query(`SELECT source, id, level, level_name, body, channel, service_name, trace_id, span_id,
			strftime('%Y-%m-%dT%H:%M:%fZ', ts, 'unixepoch'), project, attributes
		FROM (`+logStreamSQL+`)`+where+`
		ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	defer rows.Close()

	data := []map[string]any{}
	for rows.Next() {
		var (
			source, id                                      string
			level, levelName, body, channel, service, trace sql.NullString
			span, ts, project, attrs                        sql.NullString
		)
		if err := rows.Scan(&source, &id, &level, &levelName, &body, &channel, &service, &trace, &span, &ts, &project, &attrs); err != nil {
			return nil, http.StatusInternalServerError, err
		}
		var a any
		if attrs.Valid {
			_ = json.Unmarshal([]byte(attrs.String), &a)
		}
		data = append(data, map[string]any{
			"source":       source,
			"id":           id,
			"level":        scanNullString(level),
			"level_name":   scanNullString(levelName),
			"body":         scanNullString(body),
			"channel":      scanNullString(channel),
			"service_name": scanNullString(service),
			"trace_id":     scanNullString(trace),
			"span_id":      scanNullString(span),
			"timestamp":    scanNullString(ts),
			"project":      scanNullString(project),
			"attributes":   a,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return listResponse(data, total, currentPage(offset, limit), limit), http.StatusOK, nil
}

// handleTraceRelated is GET /api/traces/{traceId}/related: the trace's
// exceptions and its logs from every source (newest first, at most 200;
// logs_total counts all), in one call. ?project narrows it.
func handleTraceRelated(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		traceID := r.PathValue("traceId")
		pc, pa := projectClause(r, "project_id")
		q := r.URL.Query()
		q.Set("trace_id", traceID)
		q.Del("page")
		q.Set("limit", "200")
		for _, k := range []string{"source", "level", "channel", "service", "search", "from", "to", "window"} {
			q.Del(k)
		}
		lr := r.Clone(r.Context())
		lr.URL.RawQuery = q.Encode()
		logs, code, err := logStream(db, lr, 200)
		if err != nil {
			apiError(w, err.Error(), code)
			return
		}
		apiJSON(w, map[string]any{
			"trace_id":   traceID,
			"exceptions": loadRelatedErrors(db, traceID, pc, pa),
			"logs":       logs["data"],
			"logs_total": logs["meta"].(map[string]any)["total"],
		})
	}
}
