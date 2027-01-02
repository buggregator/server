-- Sign-ins of agents to MCP servers through Buggregator, step by step, see
-- signinsteps.go. No codes, tokens or client secrets.
CREATE TABLE IF NOT EXISTS mcp_signins (
    id           TEXT PRIMARY KEY,
    server_id    TEXT NOT NULL,
    kind         TEXT NOT NULL,            -- sign_in, or refresh: a refresh of a token that failed
    agent        TEXT NOT NULL DEFAULT '', -- as it registered, or its User-Agent
    client_id    TEXT NOT NULL DEFAULT '',
    started_at   INTEGER NOT NULL,
    last_at      INTEGER NOT NULL,
    steps        TEXT NOT NULL,            -- JSON as the API shows it
    refreshes    INTEGER NOT NULL DEFAULT 0, -- that went well since
    refreshed_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_mcp_signins_server ON mcp_signins (server_id, last_at);
