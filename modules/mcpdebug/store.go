package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

// clearBatch bounds one transaction of a deletion: others store meanwhile.
const clearBatch = 500

func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// store writes a batch. It is called by the queue, one at a time.
func (m *Module) store(items []write) {
	from := 0
	for i, w := range items {
		if w.clear == nil {
			continue
		}
		m.storeRows(items[from:i])
		from = i + 1
		projects, err := m.clear(*w.clear)
		if err != nil {
			slog.Error("mcp-debug: cannot delete the calls", "err", err)
		}
		m.live.changed(projects...)
	}
	m.storeRows(items[from:])
}

func (m *Module) storeRows(items []write) {
	if len(items) == 0 {
		return
	}
	if err := m.insert(context.Background(), items); err != nil {
		m.rec.queue.Lost(len(items))
		slog.Warn("mcp-debug: calls are not stored", "err", err)
		return
	}
	// A page gets a call once per batch, as it is now.
	last := map[string]int{}
	for i, w := range items {
		if w.call != nil && w.notify {
			last[w.call.ID] = i
		}
	}
	var notices []write
	for i, w := range items {
		if w.call != nil && w.notify && last[w.call.ID] == i {
			notices = append(notices, w)
		}
	}
	m.live.calls(notices)
}

// insert writes the last state of each row and all parts.
func (m *Module) insert(ctx context.Context, items []write) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	servers, runs, calls, starts := map[string]*serverRow{}, map[string]*runRow{}, map[string]*callRow{}, map[string]*startRow{}
	for _, w := range items {
		if w.server != nil {
			servers[w.server.ID] = w.server
		}
		if w.run != nil {
			runs[w.run.ID] = w.run
		}
		if w.call != nil {
			calls[w.call.ID] = w.call
		}
		if w.start != nil {
			starts[w.start.ID] = w.start
		}
	}
	for _, s := range servers {
		if err := saveServer(ctx, tx, s); err != nil {
			return err
		}
	}
	for _, s := range starts {
		if err := saveStart(ctx, tx, s); err != nil {
			return err
		}
	}
	for _, r := range runs {
		names, _ := json.Marshal(r.Servers)
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_runs (id, project, by, title, client, client_title, client_version, trace_id, chat_id, servers, started_at, last_at, calls, failed)
			VALUES (?`+strings.Repeat(", ?", 13)+`)
			ON CONFLICT (id) DO UPDATE SET by = excluded.by, title = excluded.title, chat_id = excluded.chat_id, servers = excluded.servers,
				started_at = excluded.started_at, last_at = excluded.last_at, calls = excluded.calls, failed = excluded.failed`,
			r.ID, r.Project, r.By, r.Title, r.Client, r.ClientTitle, r.ClientVersion, r.TraceID, r.ChatID, string(names),
			millis(r.Started), millis(r.Last), r.Calls, r.Failed); err != nil {
			return err
		}
	}
	for _, c := range calls {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_calls (`+callColumns+`) VALUES (?`+strings.Repeat(", ?", strings.Count(callColumns, ","))+`)
			ON CONFLICT (id) DO UPDATE SET run_id = excluded.run_id, state = excluded.state, error_code = excluded.error_code, error = excluded.error,
				http_status = excluded.http_status, duration_ms = excluded.duration_ms, bytes_in = excluded.bytes_in, bytes_out = excluded.bytes_out,
				rounds = excluded.rounds, progress = excluded.progress, progress_total = excluded.progress_total, progress_text = excluded.progress_text,
				protocol = excluded.protocol, answer_start = excluded.answer_start, started_at = excluded.started_at`,
			c.ID, c.Project, c.ServerID, c.RunID, c.Service, c.Source, c.Method, c.Name, c.State, c.ErrorCode, c.Error, c.HTTPStatus,
			millis(c.Started), c.DurationMs, c.BytesIn, c.BytesOut, c.Rounds, c.Progress, c.ProgressTotal, c.ProgressText,
			c.Client, c.ClientTitle, c.ClientVersion, c.Protocol, c.TraceID, c.SpanID, c.TraceBy, c.ToolUseID, c.ArgsHash,
			c.Content, c.ArgsStart, c.AnswerStart); err != nil {
			return err
		}
	}
	for _, w := range items {
		for _, p := range w.parts {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO mcp_parts (call_id, seq, at, kind, size, truncated, body) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				p.call, p.seq, millis(p.at), p.kind, p.size, p.cut, p.body); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

const callColumns = `id, project, server_id, run_id, service, source, method, name, state, error_code, error, http_status,
	started_at, duration_ms, bytes_in, bytes_out, rounds, progress, progress_total, progress_text,
	client, client_title, client_version, protocol, trace_id, span_id, trace_by, tool_use_id, args_hash,
	content, args_start, answer_start`

func saveServer(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, s *serverRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO mcp_servers (id, project, name, transport, source, target, title, version, protocol, instructions, capabilities, first_seen, last_seen)
		VALUES (?`+strings.Repeat(", ?", 12)+`)
		ON CONFLICT (id) DO UPDATE SET transport = excluded.transport, source = excluded.source, target = excluded.target, title = excluded.title,
			version = excluded.version, protocol = excluded.protocol, instructions = excluded.instructions, capabilities = excluded.capabilities,
			last_seen = COALESCE(excluded.last_seen, last_seen)`,
		s.ID, s.Project, s.Name, s.Transport, s.Source, s.Target, s.Title, s.Version, s.Protocol, s.Instructions, s.Capabilities,
		time.Now().UnixMilli(), millis(s.Seen))
	return err
}

// clear deletes the calls of a project, "" for all, with their runs, and the
// ended starts of its programs: they hold texts as well. It returns
// the projects that may have lost some.
func (m *Module) clear(project string) ([]string, error) {
	ctx := context.Background()
	where, args, projects := " WHERE project = ?", []any{project}, []string{project}
	if project == "" {
		where, args = "", []any{}
		var err error
		if projects, err = m.projects(ctx); err != nil {
			return nil, err
		}
	}
	for {
		more := false
		err := m.inTx(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM mcp_calls`+where+` LIMIT ?`, append(args, clearBatch)...)
			if err != nil {
				return err
			}
			var ids []any
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil || len(ids) == 0 {
				return err
			}
			more = len(ids) == clearBatch
			marks := "(?" + strings.Repeat(", ?", len(ids)-1) + ")"
			if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_parts WHERE call_id IN `+marks, ids...); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM mcp_calls WHERE id IN `+marks, ids...)
			return err
		})
		if err != nil {
			return projects, err
		}
		if !more {
			break
		}
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM mcp_runs`+where, args...); err != nil {
		return projects, err
	}
	if where == "" {
		where = " WHERE 1 = 1"
	}
	_, err := m.db.ExecContext(ctx, `DELETE FROM mcp_starts`+where+` AND ended_at IS NOT NULL`, args...)
	return projects, err
}

// projects are those with calls.
func (m *Module) projects(ctx context.Context) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT DISTINCT project FROM mcp_calls`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

func (m *Module) inTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// restore reads what the last run of Buggregator left: the servers, the runs
// that may go on. Calls that were open then have no answer to wait for.
func (m *Module) restore(ctx context.Context) error {
	err := m.inTx(ctx, func(tx *sql.Tx) error {
		if err := closeStarts(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_calls SET state = 'lost' WHERE state IN ('running', 'waiting', 'listening')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE mcp_runs SET failed = (SELECT COUNT(*) FROM mcp_calls WHERE run_id = mcp_runs.id AND run_id != '' AND state IN `+failedStates+`)
			WHERE id IN (SELECT run_id FROM mcp_calls WHERE state = 'lost' AND service = 0)`)
		return err
	})
	if err != nil {
		return err
	}
	for _, s := range m.servers {
		row := &s.row
		var seen sql.NullInt64
		err := m.db.QueryRowContext(ctx, `SELECT id, title, version, protocol, instructions, capabilities, last_seen FROM mcp_servers WHERE project = ? AND name = ?`,
			row.Project, row.Name).Scan(&row.ID, &row.Title, &row.Version, &row.Protocol, &row.Instructions, &row.Capabilities, &seen)
		if err == sql.ErrNoRows {
			row.ID, err = newID(), nil
		}
		if err != nil {
			return err
		}
		if seen.Valid {
			row.Seen = time.UnixMilli(seen.Int64)
		}
		if err := saveServer(ctx, m.db, row); err != nil {
			return err
		}
	}
	return m.restoreRuns(ctx)
}

func (m *Module) restoreRuns(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT `+runColumns+` FROM mcp_runs WHERE last_at > ? ORDER BY last_at DESC, id DESC LIMIT 20`,
		m.rec.now().Add(-time.Hour).UnixMilli())
	if err != nil {
		return err
	}
	list, err := scanRuns(rows)
	if err != nil {
		return err
	}
	for i := len(list) - 1; i >= 0; i-- {
		r := &run{runRow: *list[i], lastEnd: list[i].Last}
		names, err := m.db.QueryContext(ctx, `SELECT name FROM mcp_calls WHERE run_id = ? AND run_id != '' GROUP BY name ORDER BY MIN(started_at)`, r.ID)
		if err != nil {
			return err
		}
		for names.Next() {
			var name string
			if err := names.Scan(&name); err != nil {
				names.Close()
				return err
			}
			r.names = append(r.names, name)
		}
		if err := names.Err(); err != nil {
			return err
		}
		m.rec.runs = append(m.rec.runs, r)
	}
	return nil
}

const runColumns = `id, project, by, title, client, client_title, client_version, trace_id, chat_id, servers, started_at, last_at, calls, failed`

func scanRuns(rows *sql.Rows) ([]*runRow, error) {
	defer rows.Close()
	list := []*runRow{}
	for rows.Next() {
		r := &runRow{}
		var servers string
		var started, last int64
		if err := rows.Scan(&r.ID, &r.Project, &r.By, &r.Title, &r.Client, &r.ClientTitle, &r.ClientVersion, &r.TraceID, &r.ChatID, &servers,
			&started, &last, &r.Calls, &r.Failed); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(servers), &r.Servers)
		r.Started, r.Last = time.UnixMilli(started), time.UnixMilli(last)
		list = append(list, r)
	}
	return list, rows.Err()
}
