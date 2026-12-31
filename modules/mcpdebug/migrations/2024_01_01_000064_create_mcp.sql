-- Talks between agents and MCP servers (module mcpdebug). Times are unix
-- milliseconds. Large texts are in mcp_parts only: SQLite reads a column that
-- follows a large one through all of it.
CREATE TABLE IF NOT EXISTS mcp_servers (
    id           TEXT PRIMARY KEY,
    project      TEXT NOT NULL,
    name         TEXT NOT NULL,              -- as in /mcp/{name}
    transport    TEXT NOT NULL,              -- http, sse or stdio
    source       TEXT NOT NULL,              -- config, api or tap
    target       TEXT NOT NULL DEFAULT '',   -- address or command, secrets hidden
    title        TEXT NOT NULL DEFAULT '',   -- what the server says about itself
    version      TEXT NOT NULL DEFAULT '',
    protocol     TEXT NOT NULL DEFAULT '',
    instructions TEXT NOT NULL DEFAULT '',
    capabilities TEXT NOT NULL DEFAULT '',   -- JSON
    first_seen   INTEGER NOT NULL,
    last_seen    INTEGER,                    -- NULL: never called
    UNIQUE (project, name)
);

-- The calls of one question to the agent, as far as they can be told apart.
CREATE TABLE IF NOT EXISTS mcp_runs (
    id             TEXT PRIMARY KEY,
    project        TEXT NOT NULL,
    by             TEXT NOT NULL,              -- model, trace or time
    title          TEXT NOT NULL DEFAULT '',
    client         TEXT NOT NULL DEFAULT '',
    client_title   TEXT NOT NULL DEFAULT '',
    client_version TEXT NOT NULL DEFAULT '',
    trace_id       TEXT NOT NULL DEFAULT '',
    chat_id        TEXT NOT NULL DEFAULT '',
    servers        TEXT NOT NULL DEFAULT '[]', -- names, JSON
    started_at     INTEGER NOT NULL,
    last_at        INTEGER NOT NULL,
    calls          INTEGER NOT NULL DEFAULT 0,
    failed         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_mcp_runs_last ON mcp_runs(last_at, id);
CREATE INDEX IF NOT EXISTS idx_mcp_runs_project ON mcp_runs(project, last_at, id);
CREATE INDEX IF NOT EXISTS idx_mcp_runs_trace ON mcp_runs(trace_id) WHERE trace_id != '';

CREATE TABLE IF NOT EXISTS mcp_calls (
    id             TEXT PRIMARY KEY,
    project        TEXT NOT NULL,
    server_id      TEXT NOT NULL,
    run_id         TEXT NOT NULL DEFAULT '',   -- '' for a service message
    service        INTEGER NOT NULL DEFAULT 0, -- 1: tools/list, ping and the like
    source         TEXT NOT NULL,              -- agent, repeat or mock
    method         TEXT NOT NULL,
    name           TEXT NOT NULL DEFAULT '',   -- tool, address of a resource, prompt
    state          TEXT NOT NULL,
    error_code     INTEGER,
    error          TEXT NOT NULL DEFAULT '',   -- its beginning
    http_status    INTEGER,
    started_at     INTEGER NOT NULL,
    duration_ms    INTEGER,                    -- without the time a person was asked; NULL: runs
    bytes_in       INTEGER NOT NULL DEFAULT 0,
    bytes_out      INTEGER NOT NULL DEFAULT 0,
    rounds         INTEGER NOT NULL DEFAULT 1,
    progress       REAL,
    progress_total REAL,
    progress_text  TEXT NOT NULL DEFAULT '',
    client         TEXT NOT NULL DEFAULT '',
    client_title   TEXT NOT NULL DEFAULT '',
    client_version TEXT NOT NULL DEFAULT '',
    protocol       TEXT NOT NULL DEFAULT '',
    trace_id       TEXT NOT NULL DEFAULT '',
    span_id        TEXT NOT NULL DEFAULT '',
    trace_by       TEXT NOT NULL DEFAULT '',   -- agent or buggregator
    tool_use_id    TEXT NOT NULL DEFAULT '',
    args_hash      TEXT NOT NULL DEFAULT '',
    content        INTEGER NOT NULL DEFAULT 1, -- 0: only names, sizes and times are kept
    args_start     TEXT NOT NULL DEFAULT '',   -- the beginnings, for lists and search
    answer_start   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_mcp_calls_run ON mcp_calls(run_id, started_at) WHERE run_id != '';
CREATE INDEX IF NOT EXISTS idx_mcp_calls_tool ON mcp_calls(server_id, name, started_at) WHERE service = 0;
CREATE INDEX IF NOT EXISTS idx_mcp_calls_started ON mcp_calls(started_at, id);
CREATE INDEX IF NOT EXISTS idx_mcp_calls_feed ON mcp_calls(started_at, id) WHERE service = 0;
CREATE INDEX IF NOT EXISTS idx_mcp_calls_project ON mcp_calls(project, started_at, id) WHERE service = 0;
CREATE INDEX IF NOT EXISTS idx_mcp_calls_failed ON mcp_calls(started_at, id)
    WHERE service = 0 AND state IN ('tool_error', 'protocol_error', 'lost');
CREATE INDEX IF NOT EXISTS idx_mcp_calls_trace ON mcp_calls(trace_id) WHERE trace_id != '';
CREATE INDEX IF NOT EXISTS idx_mcp_calls_tool_use ON mcp_calls(tool_use_id) WHERE tool_use_id != '';

CREATE TABLE IF NOT EXISTS mcp_parts (
    call_id   TEXT NOT NULL,
    seq       INTEGER NOT NULL,
    at        INTEGER NOT NULL,
    kind      TEXT NOT NULL,              -- request, headers, question, reply, answer, sizes, progress, log
    size      INTEGER NOT NULL DEFAULT 0, -- as it was sent
    truncated INTEGER NOT NULL DEFAULT 0, -- body is less than that
    body      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (call_id, seq)
) WITHOUT ROWID;
