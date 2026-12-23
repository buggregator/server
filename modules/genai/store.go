package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// Where a call was seen.
const (
	SourceProxy = "proxy"
	SourceSpan  = "span"
)

const callColumns = `id, source, event_uuid, trace_id, span_id, conversation_id, response_id, project, service,
	provider, api, host, model, request_model, stream, status_code, error, finish_reason,
	input_tokens, output_tokens, cached_tokens, cache_write_tokens, reasoning_tokens, cost_usd,
	started_at, duration_ms, ttft_ms, tool_calls, prompt, answer`

func scanCall(row interface{ Scan(...any) error }, extra ...any) (*Call, error) {
	var c Call
	var started int64
	dest := []any{&c.ID, &c.Source, &c.EventUUID, &c.TraceID, &c.SpanID, &c.ConversationID, &c.ResponseID, &c.Project, &c.Service,
		&c.Provider, &c.API, &c.Host, &c.Model, &c.RequestModel, &c.Stream, &c.StatusCode, &c.Error, &c.FinishReason,
		&c.Input, &c.Output, &c.Cached, &c.CacheWrite, &c.Reasoning, &c.CostUSD,
		&started, &c.DurationMs, &c.TTFTMs, &c.ToolCalls, &c.Prompt, &c.Answer}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	c.StartedAt = time.UnixMilli(started).UTC()
	return &c, nil
}

// store saves a call. An app with tracing that also goes through the proxy
// shows one call twice; the provider's response id joins them into one row,
// with the proxy's view of the exchange and the span's place in the trace. It
// reports whether anything was written.
func store(ctx context.Context, db *sql.DB, c *Call) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if c.ResponseID != "" {
		other := SourceSpan
		if c.Source == SourceSpan {
			other = SourceProxy
		}
		twin, detail, err := findTwin(ctx, tx, c, other)
		if err != nil {
			return false, err
		}
		if twin != nil {
			if c.Source == SourceSpan {
				c.ID, c.Detail = twin.ID, detail
				placed := *twin
				place(&placed, c)
				placed.Detail = detail
				c = &placed
			} else {
				c.ID = twin.ID
				place(c, twin)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM genai_calls WHERE id = ?`, twin.ID); err != nil {
				return false, err
			}
		}
	}
	if c.ID == "" {
		c.ID = event.GenerateUUID()
	}
	if c.Project == "" {
		c.Project = "default"
	}
	detail, err := searchableJSON(c.Detail)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO genai_calls (`+callColumns+`, detail)
		VALUES (?`+strings.Repeat(", ?", 30)+`)`,
		c.ID, c.Source, c.EventUUID, c.TraceID, c.SpanID, c.ConversationID, c.ResponseID, c.Project, c.Service,
		c.Provider, c.API, c.Host, c.Model, c.RequestModel, c.Stream, c.StatusCode, c.Error, c.FinishReason,
		c.Input, c.Output, c.Cached, c.CacheWrite, c.Reasoning, c.CostUSD,
		c.StartedAt.UnixMilli(), c.DurationMs, c.TTFTMs, c.ToolCalls, c.Prompt, c.Answer, detail)
	if err != nil {
		return false, err
	}
	// A span sent again is not stored, and the call it matched stays.
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit()
}

// searchableJSON is JSON with <, > and & as they are, for the text search.
func searchableJSON(v any) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return strings.TrimSpace(b.String()), err
}

// place gives a proxied call what only its span knows.
func place(proxied, span *Call) {
	proxied.TraceID = first(span.TraceID, proxied.TraceID)
	proxied.SpanID = span.SpanID
	proxied.ConversationID = first(span.ConversationID, proxied.ConversationID)
	proxied.Project = first(span.Project, proxied.Project)
	proxied.Service = first(span.Service, proxied.Service)
	// OpenAI streams carry no usage unless asked; the SDK may know it.
	if proxied.Input == nil && proxied.Output == nil {
		proxied.Usage, proxied.CostUSD = span.Usage, span.CostUSD
	}
}

// twinWithin is how far apart the two sources may see one call start. Test
// servers often give every answer the same id.
const twinWithin = 5 * time.Minute

// findTwin is the same answer seen by the other source and not joined yet, the
// closest in time.
func findTwin(ctx context.Context, tx *sql.Tx, c *Call, source string) (*Call, Detail, error) {
	var raw string
	var d Detail
	started := c.StartedAt.UnixMilli()
	twin, err := scanCall(tx.QueryRowContext(ctx, `SELECT `+callColumns+`, detail FROM genai_calls
		WHERE response_id = ? AND source = ? AND (event_uuid = '' OR span_id = '') AND ABS(started_at - ?) <= ?
		ORDER BY ABS(started_at - ?) LIMIT 1`, c.ResponseID, source, started, twinWithin.Milliseconds(), started), &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, d, nil
	}
	if err != nil {
		return nil, d, err
	}
	return twin, d, json.Unmarshal([]byte(raw), &d)
}

// deleteBatch bounds the UUIDs of one statement (SQL parameters).
const deleteBatch = 500

func deleteByEvents(ctx context.Context, db *sql.DB, uuids []string) error {
	for start := 0; start < len(uuids); start += deleteBatch {
		chunk := uuids[start:min(start+deleteBatch, len(uuids))]
		args := make([]any, len(chunk))
		for i, u := range chunk {
			args[i] = u
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM genai_calls WHERE event_uuid IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// unkept are the rows retention may delete: a proxied call lives as long as
// its HTTP dump, which may be pinned.
const unkept = `(event_uuid = '' OR event_uuid NOT IN (SELECT uuid FROM events))`

// PruneBefore deletes calls older than cutoff that no event card keeps. It
// implements module.AgePruner for retention.
func (m *Module) PruneBefore(ctx context.Context, cutoff time.Time) (int, error) {
	if m.db == nil {
		return 0, nil
	}
	res, err := m.db.ExecContext(ctx, `DELETE FROM genai_calls WHERE started_at < ? AND `+unkept, cutoff.UnixMilli())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// OldestShare returns the time of the last row of the oldest share (0..1) of
// the rows PruneBefore deletes, zero when there are none.
func (m *Module) OldestShare(ctx context.Context, share float64) (time.Time, error) {
	if m.db == nil {
		return time.Time{}, nil
	}
	var n int
	if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM genai_calls WHERE `+unkept).Scan(&n); err != nil || n == 0 {
		return time.Time{}, err
	}
	var ms int64
	err := m.db.QueryRowContext(ctx, `SELECT started_at FROM genai_calls WHERE `+unkept+` ORDER BY started_at LIMIT 1 OFFSET ?`,
		int(float64(n-1)*share)).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.UnixMilli(ms), err
}

// OnEventsDeleted removes the calls of deleted HTTP dumps: they hold the same
// conversation.
func (m *Module) OnEventsDeleted(uuids []string) {
	if m.db == nil || len(uuids) == 0 {
		return
	}
	if err := deleteByEvents(context.Background(), m.db, uuids); err != nil {
		logDeleteFailed(err)
	}
}
