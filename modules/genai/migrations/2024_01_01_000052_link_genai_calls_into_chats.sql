-- Which chat a call belongs to and which call it continues. The table is
-- rebuilt because SQLite reads a column that follows detail only through all of
-- detail. Calls stored before this stay a chat of their own.
CREATE TABLE IF NOT EXISTS genai_calls_new (
    id                 TEXT PRIMARY KEY,
    source             TEXT NOT NULL,              -- proxy or span
    event_uuid         TEXT NOT NULL DEFAULT '',   -- the HTTP dump of a proxied call
    trace_id           TEXT NOT NULL DEFAULT '',
    span_id            TEXT NOT NULL DEFAULT '',
    conversation_id    TEXT NOT NULL DEFAULT '',
    response_id        TEXT NOT NULL DEFAULT '',   -- the id the provider gave the answer
    project            TEXT NOT NULL DEFAULT 'default',
    service            TEXT NOT NULL DEFAULT '',
    provider           TEXT NOT NULL DEFAULT '',
    api                TEXT NOT NULL DEFAULT '',
    host               TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    request_model      TEXT NOT NULL DEFAULT '',
    stream             INTEGER NOT NULL DEFAULT 0,
    status_code        INTEGER NOT NULL DEFAULT 0,
    error              TEXT NOT NULL DEFAULT '',
    finish_reason      TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER,                    -- cached and cache write tokens included
    output_tokens      INTEGER,                    -- reasoning tokens included
    cached_tokens      INTEGER,
    cache_write_tokens INTEGER,
    reasoning_tokens   INTEGER,
    cost_usd           REAL,                       -- NULL: not known
    started_at         INTEGER NOT NULL,           -- unix milliseconds
    duration_ms        INTEGER NOT NULL DEFAULT 0,
    ttft_ms            INTEGER,
    tool_calls         INTEGER NOT NULL DEFAULT 0,
    prompt             TEXT NOT NULL DEFAULT '',
    answer             TEXT NOT NULL DEFAULT '',
    chat_id            TEXT NOT NULL,              -- the id of one of the calls of the chat
    parent_id          TEXT NOT NULL DEFAULT '',   -- the call this one continues
    known_messages     INTEGER NOT NULL DEFAULT 0, -- how many messages the parent has already
    request_hash       INTEGER NOT NULL DEFAULT 0, -- everything sent, 0 in these columns: not known
    chain_hash         INTEGER NOT NULL DEFAULT 0, -- everything sent and the answer
    tail_hash          INTEGER NOT NULL DEFAULT 0, -- the last message and the answer
    system_hash        INTEGER NOT NULL DEFAULT 0,
    history_hash       INTEGER NOT NULL DEFAULT 0, -- chain_hash of the call before this one
    history_messages   INTEGER NOT NULL DEFAULT 0, -- how many messages that is
    turn               TEXT NOT NULL DEFAULT '',   -- what the parent does not have, JSON, empty: all of detail
    detail             TEXT NOT NULL DEFAULT '{}'  -- the conversation, JSON
);
INSERT OR IGNORE INTO genai_calls_new (id, source, event_uuid, trace_id, span_id, conversation_id, response_id, project, service,
    provider, api, host, model, request_model, stream, status_code, error, finish_reason,
    input_tokens, output_tokens, cached_tokens, cache_write_tokens, reasoning_tokens, cost_usd,
    started_at, duration_ms, ttft_ms, tool_calls, prompt, answer, chat_id, detail)
SELECT id, source, event_uuid, trace_id, span_id, conversation_id, response_id, project, service,
    provider, api, host, model, request_model, stream, status_code, error, finish_reason,
    input_tokens, output_tokens, cached_tokens, cache_write_tokens, reasoning_tokens, cost_usd,
    started_at, duration_ms, ttft_ms, tool_calls, prompt, answer, id, detail
FROM genai_calls;
DROP TABLE genai_calls;
ALTER TABLE genai_calls_new RENAME TO genai_calls;
CREATE INDEX IF NOT EXISTS idx_genai_calls_started ON genai_calls(started_at);
CREATE INDEX IF NOT EXISTS idx_genai_calls_trace ON genai_calls(trace_id) WHERE trace_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_conversation ON genai_calls(conversation_id) WHERE conversation_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_response ON genai_calls(response_id) WHERE response_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_event ON genai_calls(event_uuid) WHERE event_uuid != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_genai_calls_span ON genai_calls(trace_id, span_id) WHERE span_id != '';
-- The list of chats reads this index only.
CREATE INDEX IF NOT EXISTS idx_genai_calls_chat ON genai_calls(chat_id, started_at, project);
CREATE INDEX IF NOT EXISTS idx_genai_calls_parent ON genai_calls(parent_id) WHERE parent_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_chain ON genai_calls(chain_hash, started_at) WHERE chain_hash != 0;
CREATE INDEX IF NOT EXISTS idx_genai_calls_refused ON genai_calls(request_hash, started_at) WHERE request_hash != 0 AND error != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_tail ON genai_calls(tail_hash, started_at) WHERE tail_hash != 0;
CREATE INDEX IF NOT EXISTS idx_genai_calls_history ON genai_calls(history_hash, started_at) WHERE history_hash != 0;
