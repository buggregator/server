package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/retention"
	"github.com/buggregator/server/v2/internal/storage"
)

// clearBatch bounds one transaction of a deletion: others store meanwhile.
const clearBatch = 500

func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func micros(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMicro()
}

// store writes a batch. It is called by the queue, one at a time.
func (m *Module) store(items []write) {
	from := 0
	for i, w := range items {
		if w.clear == nil && w.drop == nil {
			continue
		}
		m.storeRows(items[from:i])
		from = i + 1
		var projects []string
		var err error
		if w.drop != nil {
			projects, err = m.dropServer(context.Background(), w.drop)
		} else {
			projects, err = m.clear(*w.clear)
		}
		if err != nil {
			slog.Error("mcp-debug: cannot delete the calls", "err", err)
		}
		m.live.changed(projects...)
	}
	m.storeRows(items[from:])
	if _, err := m.cap.Trim(context.Background()); err != nil {
		slog.Warn("mcp-debug: cannot delete the oldest calls", "err", err)
	}
}

func (m *Module) storeRows(items []write) {
	if len(items) == 0 {
		return
	}
	defer m.storeSignIns(items) // in a transaction of their own, after the server
	seq, err := m.insert(context.Background(), items)
	if err != nil {
		m.rec.queue.Lost(len(items))
		slog.Warn("mcp-debug: calls are not stored", "err", err)
		return
	}
	m.ends.tell(seq, items)
	// A page gets a call once per batch, as it is now.
	last := map[string]int{}
	servers := map[string]*serverRow{}
	for i, w := range items {
		if w.news {
			servers[w.server.ID] = w.server
		}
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
	for _, s := range servers {
		m.live.server(s)
	}
	m.live.calls(notices)
	for _, w := range items {
		if w.moved != nil {
			m.live.changed(w.moved.project)
		}
	}
	m.cards(items)
}

// insert writes the last state of each row and all parts. seq is the number of
// the last end.
func (m *Module) insert(ctx context.Context, items []write) (seq int64, err error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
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
			return 0, err
		}
	}
	for _, w := range items {
		if w.list != nil {
			if err := saveList(ctx, tx, w.list); err != nil {
				return 0, err
			}
		}
	}
	for _, s := range starts {
		if err := saveStart(ctx, tx, s); err != nil {
			return 0, err
		}
	}
	for _, r := range runs {
		names, _ := json.Marshal(r.Servers)
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_runs (id, project, by, title, client, client_title, client_version, trace_id, chat_id, servers, started_at, last_at, calls, failed, turn_id)
			VALUES (?`+strings.Repeat(", ?", 14)+`)
			ON CONFLICT (id) DO UPDATE SET by = excluded.by, title = excluded.title, trace_id = excluded.trace_id, chat_id = excluded.chat_id, servers = excluded.servers,
				started_at = excluded.started_at, last_at = excluded.last_at, calls = excluded.calls, failed = excluded.failed`,
			r.ID, r.Project, r.By, r.Title, r.Client, r.ClientTitle, r.ClientVersion, r.TraceID, r.ChatID, string(names),
			millis(r.Started), millis(r.Last), r.Calls, r.Failed, r.Turn); err != nil {
			return 0, err
		}
	}
	seq = m.ends.last()
	for _, c := range slices.SortedFunc(maps.Values(calls), func(a, b *callRow) int { return a.Ended.Compare(b.Ended) }) {
		var end any
		if !c.Ended.IsZero() {
			seq = max(time.Now().UnixMicro(), seq+1)
			end = seq
		}
		// An end that is stored again keeps its number, another end gets a new one.
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_calls (`+callColumns+`) VALUES (?`+strings.Repeat(", ?", strings.Count(callColumns, ","))+`)
			ON CONFLICT (id) DO UPDATE SET run_id = excluded.run_id, state = excluded.state, error_code = excluded.error_code, error = excluded.error,
				http_status = excluded.http_status, duration_ms = excluded.duration_ms, bytes_in = excluded.bytes_in, bytes_out = excluded.bytes_out,
				rounds = excluded.rounds, progress = excluded.progress, progress_total = excluded.progress_total, progress_text = excluded.progress_text,
				protocol = excluded.protocol, answer_start = excluded.answer_start, answer_chars = excluded.answer_chars,
				answer_twice = excluded.answer_twice, changed = excluded.changed, started_at = excluded.started_at,
				ended_us = excluded.ended_us,
				end_seq = CASE WHEN end_seq IS NOT NULL AND ended_us = excluded.ended_us AND state = excluded.state THEN end_seq ELSE excluded.end_seq END`,
			c.ID, c.Project, c.ServerID, c.RunID, c.Service, c.Source, c.Method, c.Name, c.State, c.ErrorCode, c.Error, c.HTTPStatus,
			millis(c.Started), c.DurationMs, c.BytesIn, c.BytesOut, c.Rounds, c.Progress, c.ProgressTotal, c.ProgressText,
			c.Client, c.ClientTitle, c.ClientVersion, c.Protocol, c.TraceID, c.SpanID, c.TraceBy, c.ToolUseID, c.ArgsHash,
			c.Content, c.ArgsStart, c.AnswerStart, micros(c.Ended), end, c.AnswerChars, c.AnswerTwice, c.Changed); err != nil {
			return 0, err
		}
	}
	sizes := map[string]int64{} // of the parts, by call
	for id := range calls {
		sizes[id] = 0
	}
	for _, w := range items {
		for _, p := range w.parts {
			// The call may be deleted by now.
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO mcp_parts (call_id, seq, at, kind, size, truncated, body)
				SELECT ?1, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM mcp_calls WHERE id = ?1)`,
				p.call, p.seq, millis(p.at), p.kind, p.size, p.cut, p.body); err != nil {
				return 0, err
			}
			sizes[p.call] += int64(len(p.body))
		}
	}
	for _, w := range items {
		if t := w.trace; t != nil { // the call may be deleted by now
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mcp_traces (call_id, trace_id, span_id, trace_by)
				SELECT ?1, ?, ?, ? WHERE EXISTS (SELECT 1 FROM mcp_calls WHERE id = ?1)`, t.call, t.id, t.span, t.by); err != nil {
				return 0, err
			}
		}
	}
	for _, w := range items {
		if w.hit == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_rules SET hits = hits + 1 WHERE id = ?`, w.hit); err != nil {
			return 0, err
		}
	}
	if err := saveMoves(ctx, tx, items); err != nil {
		return 0, err
	}
	var grown int64
	for id, more := range sizes {
		// Counted anew: a part may have replaced another one.
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_calls SET stored = ? + (SELECT COALESCE(SUM(octet_length(body)), 0) FROM mcp_parts WHERE call_id = ?) WHERE id = ?`,
			rowSize, id, id); err != nil {
			return 0, err
		}
		grown += rowSize + more
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	m.cap.Grew(len(sizes), grown)
	return seq, nil
}

// saveMoves puts calls into their new runs. A run that is left empty goes, also
// a new one whose call is deleted by now.
func saveMoves(ctx context.Context, tx *sql.Tx, items []write) error {
	runs := []string{}
	for _, w := range items {
		if w.moved == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_calls SET run_id = ? WHERE id = ?`, w.moved.to, w.moved.call); err != nil {
			return err
		}
		runs = append(runs, w.moved.from, w.moved.to)
	}
	if len(runs) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM mcp_runs WHERE id IN (SELECT value FROM json_each(?))
		AND NOT EXISTS (SELECT 1 FROM mcp_calls WHERE run_id = mcp_runs.id AND run_id != '')`, string(marshal(runs)))
	return err
}

// rowSize is about what a call takes without its parts, indexes included.
const rowSize = 1500

const callColumns = `id, project, server_id, run_id, service, source, method, name, state, error_code, error, http_status,
	started_at, duration_ms, bytes_in, bytes_out, rounds, progress, progress_total, progress_text,
	client, client_title, client_version, protocol, trace_id, span_id, trace_by, tool_use_id, args_hash,
	content, args_start, answer_start, ended_us, end_seq, answer_chars, answer_twice, changed`

func saveServer(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, s *serverRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO mcp_servers (id, project, name, transport, source, target, title, version, protocol, instructions, capabilities, first_seen, last_seen,
			state, url, tools, resources, prompts, state_call)
		VALUES (?`+strings.Repeat(", ?", 18)+`)
		ON CONFLICT (id) DO UPDATE SET project = excluded.project, transport = excluded.transport, source = excluded.source, target = excluded.target, title = excluded.title,
			version = excluded.version, protocol = excluded.protocol, instructions = excluded.instructions, capabilities = excluded.capabilities,
			last_seen = excluded.last_seen, state = excluded.state, url = excluded.url,
			tools = excluded.tools, resources = excluded.resources, prompts = excluded.prompts, state_call = excluded.state_call`,
		s.ID, s.Project, s.Name, s.Transport, s.Source, s.Target, s.Title, s.Version, s.Protocol, s.Instructions, s.Capabilities,
		time.Now().UnixMilli(), millis(s.Seen), s.State, s.URL, s.Tools, s.Resources, s.Prompts, s.StateCall)
	return err
}

// oldCalls are the calls that may go for their age or for a limit: not those
// that go on. A question nobody answered in time does not.
const oldCalls = `state NOT IN ('running', 'listening') AND (state != 'waiting' OR started_at < unixepoch() * 1000 - 600000)`

// clear deletes the calls of a project, "" for all, with their runs, and the
// ended starts of its programs and the sign-ins: they hold texts as well. It returns the projects
// that may have lost some.
func (m *Module) clear(project string) ([]string, error) {
	ctx := context.Background()
	where, args := "1 = 1", []any{}
	if project != "" {
		where, args = "project = ?", []any{project}
	}
	_, projects, err := m.deleteWhere(ctx, where, args...)
	if err != nil {
		return projects, err
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM mcp_runs WHERE `+where, args...); err != nil {
		return projects, err
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM mcp_starts WHERE ended_at IS NOT NULL AND `+where, args...); err != nil {
		return projects, err
	}
	_, err = m.db.ExecContext(ctx, `DELETE FROM mcp_signins WHERE server_id IN (SELECT id FROM mcp_servers WHERE `+where+`)`, args...)
	return projects, err
}

// deleteWhere deletes calls in batches: others store meanwhile. It returns how
// many, and of which projects.
func (m *Module) deleteWhere(ctx context.Context, where string, args ...any) (n int, projects []string, err error) {
	err = storage.InBatches(ctx, func(size int) (bool, error) {
		size = min(size, clearBatch)
		ids, err := m.texts(ctx, `SELECT id FROM mcp_calls WHERE `+where+` LIMIT ?`, append(slices.Clone(args), size)...)
		if err != nil || len(ids) == 0 {
			return false, err
		}
		of, err := m.deleteCalls(ctx, ids)
		if err != nil {
			return false, err
		}
		n += len(ids)
		for _, p := range of {
			if !slices.Contains(projects, p) {
				projects = append(projects, p)
			}
		}
		return len(ids) == size, nil
	})
	return n, projects, err
}

// deleteCalls deletes calls with their parts, and the runs they leave empty. A
// run that keeps some still says how many it had. It returns their projects.
func (m *Module) deleteCalls(ctx context.Context, ids []string) ([]string, error) {
	list := string(marshal(ids))
	projects, err := m.texts(ctx, `SELECT DISTINCT project FROM mcp_calls WHERE id IN (SELECT value FROM json_each(?))`, list)
	if err != nil {
		return nil, err
	}
	runs, err := m.texts(ctx, `SELECT DISTINCT run_id FROM mcp_calls WHERE run_id != '' AND id IN (SELECT value FROM json_each(?))`, list)
	if err != nil {
		return nil, err
	}
	return projects, m.inTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct{ query, list string }{
			{`DELETE FROM mcp_parts WHERE call_id IN (SELECT value FROM json_each(?))`, list},
			{`DELETE FROM mcp_traces WHERE call_id IN (SELECT value FROM json_each(?))`, list},
			{`DELETE FROM mcp_calls WHERE id IN (SELECT value FROM json_each(?))`, list},
			{`DELETE FROM mcp_runs WHERE id IN (SELECT value FROM json_each(?))
				AND NOT EXISTS (SELECT 1 FROM mcp_calls WHERE run_id = mcp_runs.id AND run_id != '')`, string(marshal(runs))},
		} {
			if _, err := tx.ExecContext(ctx, q.query, q.list); err != nil {
				return err
			}
		}
		return nil
	})
}

// dropServer deletes a server with its calls and takes them out of the runs
// that have others too.
func (m *Module) dropServer(ctx context.Context, s *serverRow) ([]string, error) {
	const its = `(SELECT COUNT(*) FROM mcp_calls WHERE run_id = mcp_runs.id AND run_id != '' AND server_id = ?1`
	if _, err := m.db.ExecContext(ctx, `UPDATE mcp_runs SET calls = calls - `+its+`), failed = failed - `+its+` AND state IN `+failedStates+`),
			servers = (SELECT json_group_array(value) FROM json_each(mcp_runs.servers) WHERE value != ?2)
		WHERE id IN (SELECT run_id FROM mcp_calls WHERE server_id = ?1 AND run_id != '')`, s.ID, s.Name); err != nil {
		return nil, err
	}
	// A run may have its name and none of its calls: they went by a limit.
	if _, err := m.db.ExecContext(ctx, `UPDATE mcp_runs SET servers = (SELECT json_group_array(value) FROM json_each(mcp_runs.servers) WHERE value != ?2)
		WHERE project = ?1 AND EXISTS (SELECT 1 FROM json_each(mcp_runs.servers) WHERE value = ?2)`, s.Project, s.Name); err != nil {
		return nil, err
	}
	for _, table := range []string{"mcp_starts", "mcp_lists", "mcp_muted", "mcp_rules", "mcp_mocks", "mcp_signin_clients", "mcp_signins"} {
		if _, err := m.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE server_id = ?`, s.ID); err != nil {
			return nil, err
		}
	}
	_, projects, err := m.deleteWhere(ctx, `server_id = ?`, s.ID)
	if err != nil {
		return projects, err
	}
	if !slices.Contains(projects, s.Project) {
		projects = append(projects, s.Project)
	}
	_, err = m.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE id = ?`, s.ID)
	return projects, err
}

// PruneBefore deletes calls and starts older than cutoff. It implements
// module.AgePruner for retention.
func (m *Module) PruneBefore(ctx context.Context, cutoff time.Time) (int, error) {
	if m.db == nil {
		return 0, nil
	}
	n, projects, err := m.deleteWhere(ctx, `started_at < ? AND `+oldCalls, cutoff.UnixMilli())
	m.live.changed(projects...)
	if err != nil {
		return n, err
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM mcp_starts WHERE ended_at < ?`, cutoff.UnixMilli()); err != nil {
		return n, err
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM mcp_signins WHERE last_at < ?`, cutoff.UnixMilli()); err != nil {
		return n, err
	}
	if err := m.pruneLists(ctx, cutoff); err != nil {
		return n, err
	}
	return n, m.dropIdleServers(ctx)
}

// OldestShare implements module.AgePruner.
func (m *Module) OldestShare(ctx context.Context, share float64) (time.Time, error) {
	if m.db == nil {
		return time.Time{}, nil
	}
	return retention.OldestShare(ctx, m.db, "mcp_calls", "started_at", oldCalls, share)
}

// dropIdleServers deletes the servers nobody configured, or nobody does any
// more, once they have no calls and no starts. One with an address of the API
// waits until the file gives its name back.
func (m *Module) dropIdleServers(ctx context.Context) error {
	configured := []string{}
	m.rec.mu.Lock()
	for _, s := range m.servers {
		configured = append(configured, s.row.ID)
	}
	m.rec.mu.Unlock()
	_, err := m.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE source NOT IN ('api', 'mock') AND url = '' AND id NOT IN (SELECT value FROM json_each(?))
		AND NOT EXISTS (SELECT 1 FROM mcp_starts WHERE server_id = mcp_servers.id) AND NOT EXISTS (SELECT 1 FROM mcp_calls WHERE server_id = mcp_servers.id)`, string(marshal(configured)))
	for _, table := range []string{"mcp_lists", "mcp_muted", "mcp_rules", "mcp_mocks", "mcp_signin_clients", "mcp_signins"} {
		if err == nil {
			_, err = m.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE server_id NOT IN (SELECT id FROM mcp_servers)`)
		}
	}
	return err
}

// texts reads one column.
func (m *Module) texts(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		list = append(list, s)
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
	var seq int64
	err := m.inTx(ctx, func(tx *sql.Tx) error {
		if err := closeStarts(ctx, tx); err != nil {
			return err
		}
		now := time.Now().UnixMicro()
		if err := tx.QueryRowContext(ctx, `SELECT MAX(?, COALESCE(MAX(end_seq), 0)) FROM mcp_calls WHERE service = 0 AND end_seq IS NOT NULL`, now).Scan(&seq); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE mcp_calls SET state = 'lost', ended_us = ?, end_seq = ? + n.i
			FROM (SELECT id, ROW_NUMBER() OVER (ORDER BY started_at, id) AS i FROM mcp_calls WHERE state IN ('running', 'waiting', 'listening')) n WHERE n.id = mcp_calls.id`, now, seq)
		if err != nil {
			return err
		}
		lost, err := res.RowsAffected()
		if err != nil {
			return err
		}
		seq += lost
		_, err = tx.ExecContext(ctx, `UPDATE mcp_runs SET failed = (SELECT COUNT(*) FROM mcp_calls WHERE run_id = mcp_runs.id AND run_id != '' AND state IN `+failedStates+`)
			WHERE id IN (SELECT run_id FROM mcp_calls WHERE state = 'lost' AND service = 0)`)
		return err
	})
	if err != nil {
		return err
	}
	m.ends.tell(seq, nil)
	for _, s := range m.servers {
		s.row.ID = newID()
		if _, err := m.loadServer(ctx, &s.row); err != nil {
			return err
		}
		s.told = s.row.face
		if err := saveServer(ctx, m.db, &s.row); err != nil {
			return err
		}
	}
	if err := m.restoreAdded(ctx); err != nil {
		return err
	}
	if err := m.restoreMocks(ctx); err != nil {
		return err
	}
	if err := m.dropIdleServers(ctx); err != nil {
		return err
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
		names, err := m.db.QueryContext(ctx, `SELECT id, name, started_at, content FROM mcp_calls WHERE run_id = ? AND run_id != '' ORDER BY started_at, id`, r.ID)
		if err != nil {
			return err
		}
		for names.Next() {
			var one member
			var started int64
			var content bool
			if err := names.Scan(&one.id, &one.name, &started, &content); err != nil {
				names.Close()
				return err
			}
			one.started = time.UnixMilli(started)
			r.members = append(r.members, one)
			r.namesOnly = r.namesOnly || !content
			if !slices.Contains(r.names, one.name) {
				r.names = append(r.names, one.name)
			}
		}
		if err := names.Err(); err != nil {
			return err
		}
		if r.By == "model" && r.Title != runTitle(r.names) {
			r.question = r.Title
		}
		if err := m.loadShares(ctx, r); err != nil {
			return err
		}
		m.rec.runs = append(m.rec.runs, r)
	}
	return nil
}

// loadShares counts the calls of a run by server.
func (m *Module) loadShares(ctx context.Context, r *run) error {
	rows, err := m.db.QueryContext(ctx, `SELECT server_id, COUNT(*), COALESCE(SUM(state IN `+failedStates+`), 0) FROM mcp_calls WHERE run_id = ? AND run_id != '' GROUP BY server_id`, r.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	r.of = map[string]*share{}
	for rows.Next() {
		var id string
		s := &share{}
		if err := rows.Scan(&id, &s.calls, &s.failed); err != nil {
			return err
		}
		r.of[id] = s
	}
	return rows.Err()
}

const runColumns = `id, project, by, title, client, client_title, client_version, trace_id, chat_id, servers, started_at, last_at, calls, failed, turn_id`

func scanRuns(rows *sql.Rows) ([]*runRow, error) {
	defer rows.Close()
	list := []*runRow{}
	for rows.Next() {
		r := &runRow{}
		var servers string
		var started, last int64
		if err := rows.Scan(&r.ID, &r.Project, &r.By, &r.Title, &r.Client, &r.ClientTitle, &r.ClientVersion, &r.TraceID, &r.ChatID, &servers,
			&started, &last, &r.Calls, &r.Failed, &r.Turn); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(servers), &r.Servers)
		r.Started, r.Last = time.UnixMilli(started), time.UnixMilli(last)
		list = append(list, r)
	}
	return list, rows.Err()
}
