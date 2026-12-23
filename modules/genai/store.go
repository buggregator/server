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
	started_at, duration_ms, ttft_ms, tool_calls, prompt, answer, chat_id, parent_id`

// historyColumns are the ones that link a call to its chat, not part of the API.
const historyColumns = `known_messages, request_hash, chain_hash, tail_hash, system_hash, history_hash, history_messages`

func scanCall(row interface{ Scan(...any) error }, extra ...any) (*Call, error) {
	var c Call
	var started int64
	dest := []any{&c.ID, &c.Source, &c.EventUUID, &c.TraceID, &c.SpanID, &c.ConversationID, &c.ResponseID, &c.Project, &c.Service,
		&c.Provider, &c.API, &c.Host, &c.Model, &c.RequestModel, &c.Stream, &c.StatusCode, &c.Error, &c.FinishReason,
		&c.Input, &c.Output, &c.Cached, &c.CacheWrite, &c.Reasoning, &c.CostUSD,
		&started, &c.DurationMs, &c.TTFTMs, &c.ToolCalls, &c.Prompt, &c.Answer, &c.ChatID, &c.ParentID}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	c.StartedAt = time.UnixMilli(started).UTC()
	return &c, nil
}

// store saves a call. One call may be seen twice, by the proxy and by a span or
// by two spans: it is one row (findSame), with the proxy's view of the exchange
// and the span's place in the trace. It returns the call as stored, nil when
// nothing was written.
func store(ctx context.Context, db *sql.DB, c *Call) (*Call, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	seen, err := findSame(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	if seen != nil {
		if c.Source == SourceProxy {
			c.ID = seen.ID
			fill(c, seen)
			place(c, seen)
			c.ChatID = seen.ChatID
		} else {
			if seen.SpanID == "" {
				place(seen, c)
			}
			fill(seen, c)
			c = seen
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM genai_calls WHERE id = ?`, seen.ID); err != nil {
			return nil, err
		}
	}
	if c.ID == "" {
		c.ID = event.GenerateUUID()
	}
	if c.Project == "" {
		c.Project = "default"
	}
	if err := link(ctx, tx, c, seen != nil && seen.ParentID == ""); err != nil {
		return nil, err
	}
	turn, err := storedTurn(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	detail, err := searchableJSON(c.Detail)
	if err != nil {
		return nil, err
	}
	h := &c.history
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO genai_calls (`+callColumns+`, `+historyColumns+`, turn, detail)
		VALUES (?`+strings.Repeat(", ?", 40)+`)`,
		c.ID, c.Source, c.EventUUID, c.TraceID, c.SpanID, c.ConversationID, c.ResponseID, c.Project, c.Service,
		c.Provider, c.API, c.Host, c.Model, c.RequestModel, c.Stream, c.StatusCode, c.Error, c.FinishReason,
		c.Input, c.Output, c.Cached, c.CacheWrite, c.Reasoning, c.CostUSD,
		c.StartedAt.UnixMilli(), c.DurationMs, c.TTFTMs, c.ToolCalls, c.Prompt, c.Answer, c.ChatID, c.ParentID,
		c.knownMessages, h.request, h.chain, h.tail, h.system, h.before, h.beforeAt, turn, detail)
	if err != nil {
		return nil, err
	}
	// A span sent again is not stored, and the call it matched stays.
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	return c, tx.Commit()
}

// searchableJSON is JSON with <, > and & as they are, for the text search.
func searchableJSON(v any) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return strings.TrimSpace(b.String()), err
}

// place gives a proxied call the span's place in the trace.
func place(proxied, span *Call) {
	proxied.TraceID, proxied.SpanID = first(span.TraceID, proxied.TraceID), span.SpanID
	proxied.Project = first(span.Project, proxied.Project)
}

// fill adds what only the other view of the same call knows.
func fill(c, other *Call) {
	c.ConversationID = first(c.ConversationID, other.ConversationID)
	c.Service = first(c.Service, other.Service)
	c.Host = first(c.Host, other.Host)
	c.FinishReason = first(c.FinishReason, other.FinishReason)
	c.Error = first(c.Error, other.Error)
	c.Stream = c.Stream || other.Stream
	if c.StatusCode == 0 {
		c.StatusCode = other.StatusCode
	}
	if c.TTFTMs == nil {
		c.TTFTMs = other.TTFTMs
	}
	// OpenAI streams carry no usage unless asked; the SDK may know it.
	if c.Input == nil && c.Output == nil {
		c.Usage, c.CostUSD = other.Usage, other.CostUSD
	}
	if len(c.Detail.Messages) == 0 {
		c.Detail.Messages, c.Detail.OmittedMessages, c.Prompt = other.Detail.Messages, other.Detail.OmittedMessages, other.Prompt
		if !c.history.partial {
			c.history, c.ParentID, c.knownMessages = other.history, other.ParentID, other.knownMessages
			c.history.answered(c.Detail.Output)
		}
	}
	if len(c.Detail.Output) == 0 {
		c.Detail.Output, c.Answer, c.ToolCalls = other.Detail.Output, other.Answer, other.ToolCalls
		c.history.answered(c.Detail.Output)
	}
	if len(c.Detail.Tools) == 0 {
		c.Detail.Tools = other.Detail.Tools
	}
}

// joinWithin is how far apart the proxy and a span may see one call start.
// Test servers often give every answer the same id.
const joinWithin = 5 * time.Minute

// findSame finds the stored call that c is another view of.
func findSame(ctx context.Context, tx *sql.Tx, c *Call) (*Call, error) {
	if c.ResponseID != "" {
		if same, err := findByResponse(ctx, tx, c); same != nil || err != nil {
			return same, err
		}
	}
	return findAlike(ctx, tx, c)
}

// oneCall reads the single row of a query for callColumns, historyColumns and
// detail, nil when there is none.
func oneCall(row *sql.Row) (*Call, error) {
	c, err := scanStored(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func scanStored(row interface{ Scan(...any) error }) (*Call, error) {
	var raw string
	var h history
	var known int
	c, err := scanCall(row, &known, &h.request, &h.chain, &h.tail, &h.system, &h.before, &h.beforeAt, &raw)
	if err != nil {
		return nil, err
	}
	h.partial = h.before != 0 && h.beforeAt == 0
	c.history, c.knownMessages = h, known
	return c, json.Unmarshal([]byte(raw), &c.Detail)
}

// alikeSlack covers the clocks of an app and of Buggregator in a container.
const alikeSlack = time.Second

// findAlike joins a proxied call and a span when one of them has no id of the
// answer (Sentry's OpenAI integration for Python, Ollama): the request went
// through the proxy while the span was open, to the same model, with the same
// token counts or the same prompt. In one trace the model and the time are
// enough when a view lacks its tokens and a view lacks its prompt (Sentry sends
// no prompts by default, a stream or a refusal has no usage). An SDK retries inside one span: a span that
// ended well is not the request that was refused.
func findAlike(ctx context.Context, tx *sql.Tx, c *Call) (*Call, error) {
	if c.RequestModel == "" {
		return nil, nil
	}
	started, slack := c.StartedAt.UnixMilli(), alikeSlack.Milliseconds()
	cond := `source = 'proxy' AND span_id = '' AND started_at BETWEEN ? AND ?
		AND (? OR error = '' OR status_code BETWEEN 200 AND 299)`
	args := []any{started - slack, started + c.DurationMs + slack, c.Error != ""}
	if c.Source == SourceProxy {
		cond = `source = 'span' AND started_at BETWEEN ? AND ? AND started_at + duration_ms >= ?
			AND (? OR error != '')`
		answered := c.Error == "" || c.StatusCode >= 200 && c.StatusCode < 300
		args = []any{started - time.Hour.Milliseconds(), started + slack, started - slack, answered}
	}
	args = append(args, c.RequestModel, c.ResponseID, c.TraceID, c.TraceID, c.Input, c.Output, c.Prompt,
		c.TraceID, c.Input == nil && c.Output == nil, c.Prompt == "", c.Error == "", c.Prompt, started)
	return oneCall(tx.QueryRowContext(ctx, `SELECT `+callColumns+`, `+historyColumns+`, detail FROM genai_calls
		WHERE `+cond+` AND request_model = ? AND (response_id = '' OR ? = '') AND (trace_id IN ('', ?) OR ? = '')
			AND ((input_tokens = ? AND output_tokens = ?) OR (prompt != '' AND prompt = ?)
				OR (trace_id != '' AND trace_id = ? AND (? OR (input_tokens IS NULL AND output_tokens IS NULL)) AND (? OR prompt = '')))
		ORDER BY (error = '') = ? DESC, prompt = ? DESC, ABS(started_at - ?) LIMIT 1`, args...))
}

// SQLite takes an index on the rows with a value (idx_genai_calls_response and
// others) only when the query itself says != ''.

// findByResponse finds the same call by the provider's
// id of the answer: a proxied call and a span not joined yet, the closest in
// time, or two spans of one trace, one within the time
// of the other (give or take the rounding; a joined row has the proxy's time, which may
// end later). Those come from an SDK that has
// tracing built in and an instrumentation on top of it.
func findByResponse(ctx context.Context, tx *sql.Tx, c *Call) (*Call, error) {
	started := c.StartedAt.UnixMilli()
	cond, args := `source = 'span' AND event_uuid = ''`, []any{}
	if c.Source == SourceSpan {
		cond = `((source = 'proxy' AND span_id = '')
			OR (trace_id = ? AND span_id NOT IN ('', ?) AND (started_at - 1 <= ? AND started_at + duration_ms + 1 >= ?
				OR started_at + 1 >= ? AND started_at + duration_ms - 1 <= ?
				OR source = 'proxy' AND started_at < ? AND started_at + duration_ms > ?)))`
		end := started + c.DurationMs
		args = append(args, c.TraceID, c.SpanID, started, end, started, end, end, started)
	}
	args = append(append([]any{c.ResponseID}, args...), started, joinWithin.Milliseconds(), c.TraceID, started)
	return oneCall(tx.QueryRowContext(ctx, `SELECT `+callColumns+`, `+historyColumns+`, detail FROM genai_calls
		WHERE response_id = ? AND response_id != '' AND `+cond+` AND ABS(started_at - ?) <= ?
		ORDER BY span_id != '' AND trace_id = ? DESC, ABS(started_at - ?) LIMIT 1`, args...))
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
		if _, err := db.ExecContext(ctx, `DELETE FROM genai_calls WHERE event_uuid != '' AND event_uuid IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...); err != nil {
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
