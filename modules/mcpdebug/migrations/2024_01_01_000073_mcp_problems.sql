-- What the answer of a tool weighs for a model. NULL: not known.
ALTER TABLE mcp_calls ADD COLUMN answer_chars INTEGER; -- of its text, or of its structure when it has none
ALTER TABLE mcp_calls ADD COLUMN answer_twice INTEGER; -- 1: the same data as a text and as a structure
-- The call that showed the state of the server, '': none did, as a notification.
ALTER TABLE mcp_servers ADD COLUMN state_call TEXT NOT NULL DEFAULT '';
-- Problems a person does not want to see: the key of each, see problems.go.
CREATE TABLE IF NOT EXISTS mcp_muted (
    key       TEXT PRIMARY KEY,
    server_id TEXT NOT NULL,
    muted_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_muted_server ON mcp_muted(server_id);
