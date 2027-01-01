-- The trace contexts of the later rounds of a call, where a round came with one
-- of its own: mcp-tap -trace gives each message one. That of the first round is
-- in mcp_calls.
CREATE TABLE IF NOT EXISTS mcp_traces (
    id       INTEGER PRIMARY KEY, -- in the order of the rounds
    call_id  TEXT NOT NULL,
    trace_id TEXT NOT NULL,
    span_id  TEXT NOT NULL,
    trace_by TEXT NOT NULL,       -- agent, buggregator
    UNIQUE (call_id, trace_id, span_id)
);
CREATE INDEX IF NOT EXISTS idx_mcp_traces_trace ON mcp_traces(trace_id);
