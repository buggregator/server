// Package kinds says which kinds of data each project has: GET /api/kinds,
// for a menu that shows only what there is.
package kinds

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
)

// Kind is one kind of data in one project.
type Kind struct {
	Project string  `json:"project"`
	Kind    string  `json:"kind"`
	Count   int     `json:"count"`
	LastAt  *string `json:"last_at"` // null: not known (a monitor that never reported)
}

// sources are the tables besides the feed. Each query gives project, count and
// the newest time, and reads an index, not the rows. A module that is off has
// no table, or an old one, and no page to show it on.
var sources = []struct{ module, kind, table, project, query, where string }{
	{"sentry", "traces", "sentry_transactions", "project_id", `COUNT(DISTINCT trace_id), MAX(start_ts)`, ""},
	{"sentry", "logs", "sentry_logs", "project_id", `COUNT(*), MAX(log_ts)`, ""},
	{"sentry", "metrics", "sentry_metrics", "project_id", `COUNT(*), MAX(metric_ts)`, ""},
	{"sentry", "feedback", "sentry_feedback", "project_id", `COUNT(*), MAX(received_at)`, ""},
	{"sentry", "queues", "sentry_queue_jobs", "project_id", `COUNT(DISTINCT COALESCE(message_id, transaction_id)), MAX(finished_at)`, ""},
	{"sentry", "crons", "cron_monitors", "project_id", `COUNT(*), MAX(last_checkin_at)`, ""},
	{"genai", "llm", "genai_calls", "project", `COUNT(*), MAX(started_at) / 1000.0`, ""},
	{"mcp-debug", "mcp", "mcp_calls", "project", `COUNT(*), MAX(started_at) / 1000.0`, "service = 0"},
	{"mqtt", "mqtt", "mqtt_clients", "project", `COUNT(*), MAX(last_at) / 1000.0`, ""},
}

// Register adds GET /api/kinds; enabled tells whether a module is on, protect
// is the API auth middleware.
func Register(mux *http.ServeMux, db *sql.DB, enabled func(module string) bool, protect func(http.Handler) http.Handler) {
	mux.Handle("GET /api/kinds", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		list, err := List(r.Context(), db, enabled, strings.TrimSpace(r.URL.Query().Get("project")))
		if err != nil {
			apierror.Write(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": list})
	})))
}

// List counts what is stored, of one project or ("") of all, by project and
// kind. A feed event's kind is its type; "logs" is what GET /api/logs lists:
// Monolog records are in it and are a kind of their own.
func List(ctx context.Context, db *sql.DB, enabled func(module string) bool, project string) ([]Kind, error) {
	out := []Kind{}
	logs := map[string]int{} // project → index in out
	add := func(k Kind) {
		if k.Count == 0 {
			return
		}
		if k.Kind == "logs" {
			if i, ok := logs[k.Project]; ok {
				out[i].Count += k.Count
				if out[i].LastAt == nil || k.LastAt != nil && *k.LastAt > *out[i].LastAt {
					out[i].LastAt = k.LastAt
				}
				return
			}
			logs[k.Project] = len(out)
		}
		out = append(out, k)
	}

	// The kind mcp is the calls, below: the cards of the failed ones are not
	// counted beside them, nor those of MQTT clients beside the clients.
	feed, err := read(ctx, db, "events", "project", "type", "COUNT(*), MAX(timestamp)", "type NOT IN ('mcp', 'mqtt')", project)
	if err != nil {
		return nil, err
	}
	for _, k := range feed {
		add(k)
		if k.Kind == "monolog" && enabled("sentry") { // it serves /api/logs
			k.Kind = "logs"
			add(k)
		}
	}

	for _, s := range sources {
		if !enabled(s.module) {
			continue
		}
		list, err := read(ctx, db, s.table, s.project, "'"+s.kind+"'", s.query, s.where, project)
		if err != nil {
			return nil, err
		}
		for _, k := range list {
			add(k)
		}
	}
	slices.SortFunc(out, func(a, b Kind) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Kind, b.Kind))
	})
	return out, nil
}

func read(ctx context.Context, db *sql.DB, table, projectCol, kind, columns, only, project string) ([]Kind, error) {
	where, args := " WHERE "+cmp.Or(only, "1 = 1"), []any{}
	if project != "" {
		where, args = where+" AND "+projectCol+" = ?", []any{project}
	}
	group := projectCol
	if table == "events" {
		group += ", type"
	}
	rows, err := db.QueryContext(ctx, "SELECT COALESCE("+projectCol+", ''), "+kind+", "+columns+" FROM "+table+where+" GROUP BY "+group, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to count %s: %w", table, err)
	}
	defer rows.Close()
	var out []Kind
	for rows.Next() {
		var k Kind
		var last sql.NullString
		if err := rows.Scan(&k.Project, &k.Kind, &k.Count, &last); err != nil {
			return nil, err
		}
		k.LastAt = isoTime(last.String)
		out = append(out, k)
	}
	return out, rows.Err()
}

// isoTime brings the stored forms of a time (unix seconds, RFC 3339, SQLite's
// datetime) to one, in UTC with milliseconds; nil when there is none.
func isoTime(v string) *string {
	var t time.Time
	if sec, err := strconv.ParseFloat(v, 64); err == nil {
		t = time.UnixMilli(int64(math.Round(sec * 1000)))
	} else {
		for _, layout := range []string{time.RFC3339Nano, time.DateTime} {
			if t, err = time.Parse(layout, v); err == nil {
				break
			}
		}
		if err != nil {
			return nil
		}
	}
	s := t.UTC().Format("2006-01-02T15:04:05.000Z")
	return &s
}
