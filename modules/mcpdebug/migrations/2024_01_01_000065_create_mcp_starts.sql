-- Runs of MCP servers that are programs, seen by buggregator mcp-tap.
CREATE TABLE IF NOT EXISTS mcp_starts (
    id              TEXT PRIMARY KEY,
    server_id       TEXT NOT NULL,
    project         TEXT NOT NULL,
    client          TEXT NOT NULL DEFAULT '',   -- the agent, as it names itself
    command         TEXT NOT NULL DEFAULT '',   -- secrets hidden
    content         INTEGER NOT NULL DEFAULT 1, -- 0: only names, sizes and times are kept
    started_at      INTEGER NOT NULL,
    last_at         INTEGER NOT NULL,           -- the tap was heard
    first_answer_ms INTEGER,                    -- NULL: it never answered
    last_method     TEXT NOT NULL DEFAULT '',   -- what the agent asked last
    ended_at        INTEGER,                    -- NULL: runs
    exit_code       INTEGER,                    -- NULL with ended_at: killed, or the end was not seen
    signal          TEXT NOT NULL DEFAULT '',
    error           TEXT NOT NULL DEFAULT '',   -- why it could not be started
    dropped         INTEGER NOT NULL DEFAULT 0, -- pieces the tap could not send
    stray           TEXT NOT NULL DEFAULT '[]', -- the first lines on stdout that are no messages, JSON
    stray_count     INTEGER NOT NULL DEFAULT 0,
    stderr_size     INTEGER NOT NULL DEFAULT 0,
    stderr          TEXT NOT NULL DEFAULT ''    -- its end
);
CREATE INDEX IF NOT EXISTS idx_mcp_starts_server ON mcp_starts(server_id, started_at, id);
CREATE INDEX IF NOT EXISTS idx_mcp_starts_open ON mcp_starts(last_at) WHERE ended_at IS NULL;
