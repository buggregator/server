-- One row per call to a language model (module genai).
CREATE TABLE IF NOT EXISTS genai_calls (
    id                 TEXT PRIMARY KEY,
    source             TEXT NOT NULL,              -- proxy or span
    event_uuid         TEXT NOT NULL DEFAULT '',   -- the HTTP dump of a proxied call
    trace_id           TEXT NOT NULL DEFAULT '',
    span_id            TEXT NOT NULL DEFAULT '',
    conversation_id    TEXT NOT NULL DEFAULT '',
    response_id        TEXT NOT NULL DEFAULT '',   -- the provider's id of the answer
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
    detail             TEXT NOT NULL DEFAULT '{}'  -- the conversation, JSON
);
CREATE INDEX IF NOT EXISTS idx_genai_calls_started ON genai_calls(started_at);
CREATE INDEX IF NOT EXISTS idx_genai_calls_trace ON genai_calls(trace_id) WHERE trace_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_conversation ON genai_calls(conversation_id) WHERE conversation_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_response ON genai_calls(response_id) WHERE response_id != '';
CREATE INDEX IF NOT EXISTS idx_genai_calls_event ON genai_calls(event_uuid) WHERE event_uuid != '';
-- A span sent twice is one call.
CREATE UNIQUE INDEX IF NOT EXISTS idx_genai_calls_span ON genai_calls(trace_id, span_id) WHERE span_id != '';
