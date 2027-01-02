-- Rules that spoil the answers of a server on purpose, see rules.go.
CREATE TABLE IF NOT EXISTS mcp_rules (
    id         TEXT PRIMARY KEY,
    server_id  TEXT NOT NULL,
    name       TEXT NOT NULL,
    tool       TEXT NOT NULL DEFAULT '', -- '': every call to the server
    action     TEXT NOT NULL,            -- delay, error, cut, drop, hide
    delay_ms   INTEGER NOT NULL DEFAULT 0,
    text       TEXT NOT NULL DEFAULT '',
    enabled    INTEGER NOT NULL DEFAULT 1,
    hits       INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_rules_server ON mcp_rules(server_id);
-- What a rule did to the call, JSON as the API shows it. '': nothing did.
ALTER TABLE mcp_calls ADD COLUMN changed TEXT NOT NULL DEFAULT '';
