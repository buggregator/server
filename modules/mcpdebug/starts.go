package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	keptStarts = 20 // per server
	maxStderr  = 64 << 10
	maxStray   = 20
)

// startRow is one run of an MCP server that is a program.
type startRow struct {
	ID, ServerID, Project string
	Client, Command       string
	Content               bool
	Started, Last         time.Time
	FirstAnswerMs         *int64
	LastMethod            string
	Ended                 time.Time
	ExitCode              *int
	Signal, Error         string
	Dropped               int
	Stray                 []string
	StrayCount            int
	StderrSize            int
	Stderr                string
}

// States of a program.
const (
	startRunning     = "running" // and has not answered yet
	startAnswers     = "answers"
	startDidNotStart = "did_not_start" // it ended before its first answer
	startEnded       = "ended"
)

func (s *startRow) state() string {
	switch {
	case s.Ended.IsZero() && s.FirstAnswerMs == nil:
		return startRunning
	case s.Ended.IsZero():
		return startAnswers
	case s.FirstAnswerMs == nil:
		return startDidNotStart
	}
	return startEnded
}

func startJSON(s *startRow) map[string]any {
	kept := func(v string) any {
		if !s.Content {
			return nil
		}
		return v
	}
	var ended, lived any
	if !s.Ended.IsZero() {
		ended, lived = stamp(s.Ended), s.Ended.Sub(s.Started).Milliseconds()
	}
	stray := any(s.Stray)
	if !s.Content {
		stray = nil
	}
	return map[string]any{
		"id": s.ID, "state": s.state(), "client": orNull(s.Client), "command": s.Command, "content": s.Content,
		"started_at": stamp(s.Started), "ended_at": ended, "lived_ms": lived, "first_answer_ms": s.FirstAnswerMs, "last_method": orNull(s.LastMethod),
		"exit_code": s.ExitCode, "signal": orNull(s.Signal), "error": orNull(s.Error), "dropped": s.Dropped,
		"stderr": kept(s.Stderr), "stderr_size": s.StderrSize, "stray": stray, "stray_count": s.StrayCount,
	}
}

const startColumns = `id, server_id, project, client, command, content, started_at, last_at, first_answer_ms, last_method, ended_at, exit_code, signal, error,
	dropped, stray, stray_count, stderr_size, stderr`

func scanStart(row interface{ Scan(...any) error }) (*startRow, error) {
	s := &startRow{}
	var started, last int64
	var ended sql.NullInt64
	var stray string
	err := row.Scan(&s.ID, &s.ServerID, &s.Project, &s.Client, &s.Command, &s.Content, &started, &last, &s.FirstAnswerMs, &s.LastMethod, &ended, &s.ExitCode,
		&s.Signal, &s.Error, &s.Dropped, &stray, &s.StrayCount, &s.StderrSize, &s.Stderr)
	s.Started, s.Last = time.UnixMilli(started), time.UnixMilli(last)
	if ended.Valid {
		s.Ended = time.UnixMilli(ended.Int64)
	}
	s.Stray = []string{}
	_ = json.Unmarshal([]byte(stray), &s.Stray)
	return s, err
}

func saveStart(ctx context.Context, tx *sql.Tx, s *startRow) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_starts (`+startColumns+`) VALUES (?`+strings.Repeat(", ?", strings.Count(startColumns, ","))+`)
		ON CONFLICT (id) DO UPDATE SET client = excluded.client, started_at = excluded.started_at, last_at = excluded.last_at, first_answer_ms = excluded.first_answer_ms,
			last_method = excluded.last_method, ended_at = excluded.ended_at, exit_code = excluded.exit_code, signal = excluded.signal, error = excluded.error,
			dropped = excluded.dropped, stray = excluded.stray, stray_count = excluded.stray_count, stderr_size = excluded.stderr_size, stderr = excluded.stderr`,
		s.ID, s.ServerID, s.Project, s.Client, s.Command, s.Content, millis(s.Started), millis(s.Last), s.FirstAnswerMs, s.LastMethod, millis(s.Ended), s.ExitCode,
		s.Signal, s.Error, s.Dropped, string(marshal(s.Stray)), s.StrayCount, s.StderrSize, s.Stderr); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM mcp_starts WHERE ended_at IS NOT NULL AND id IN
		(SELECT id FROM mcp_starts WHERE server_id = ? ORDER BY started_at DESC, id DESC LIMIT -1 OFFSET ?)`, s.ServerID, keptStarts)
	return err
}

// starts are the last runs of a program, the newest first.
func (m *Module) starts(ctx context.Context, serverID string) ([]any, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+startColumns+` FROM mcp_starts WHERE server_id = ? ORDER BY started_at DESC, id DESC LIMIT ?`, serverID, keptStarts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []any{}
	for rows.Next() {
		s, err := scanStart(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, startJSON(s))
	}
	return list, rows.Err()
}

// listStarts answers GET /api/mcp/servers/{id}/starts. A program that did not
// start has no call to take the id from, so the name does as well.
func (m *Module) listStarts(r *http.Request) (any, error) {
	id, err := m.serverID(r.Context(), r.PathValue("id"), strings.TrimSpace(r.URL.Query().Get("project")))
	if err != nil {
		return nil, err
	}
	list, err := m.starts(r.Context(), id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"data": list}, nil
}

// serverID finds a server by its id or its name, the last seen one when several
// projects have the name.
func (m *Module) serverID(ctx context.Context, server, project string) (id string, err error) {
	err = m.db.QueryRowContext(ctx, `SELECT id FROM mcp_servers WHERE id = ?1 OR name = ?1 AND (?2 = '' OR project = ?2)
		ORDER BY id = ?1 DESC, COALESCE(last_seen, 0) DESC LIMIT 1`, server, project).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = notFoundError("there is no such server")
	}
	return id, err
}

// closeStarts: nobody saw the end of the starts that were open when
// Buggregator stopped. A tap that is still there opens its own again.
func closeStarts(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_servers SET state = CASE state WHEN 'running' THEN 'did_not_start' WHEN 'answers' THEN 'ended' ELSE state END
		WHERE transport = 'stdio'`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE mcp_starts SET ended_at = last_at WHERE ended_at IS NULL`)
	return err
}

func (s *startRow) addStray(text string, count int) {
	s.StrayCount += max(count, 1)
	if text != "" && len(s.Stray) < maxStray {
		s.Stray = append(slices.Clone(s.Stray), start(text, startLen)) // stored rows share the old one
	}
}

func (s *startRow) addStderr(text string, size int) {
	s.StderrSize += size
	all := s.Stderr + text
	if over := len(all) - maxStderr; over > 0 {
		all = all[over:]
		// Not from the middle of a line, nor of a character.
		if n := strings.IndexByte(all, '\n'); n >= 0 && n < len(all)-1 {
			all = all[n+1:]
		}
		all = strings.Clone(strings.ToValidUTF8(all, ""))
	}
	s.Stderr = all
}
