-- Which answer of a model asked for a use of a tool, by the id the model gave it.
-- Without it that is a text search through whole conversations.
CREATE TABLE IF NOT EXISTS genai_tool_uses (
    tool_use_id TEXT NOT NULL,
    started_at  INTEGER NOT NULL, -- of the call, unix milliseconds
    call_id     TEXT NOT NULL,
    name        TEXT NOT NULL,
    PRIMARY KEY (tool_use_id, started_at, call_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_genai_tool_uses_call ON genai_tool_uses(call_id);
-- The calls that bring a new message of the person. The ones after them, up to the
-- next, work on that question.
CREATE TABLE IF NOT EXISTS genai_questions (
    call_id TEXT PRIMARY KEY,
    text    TEXT NOT NULL         -- its beginning, secrets hidden
) WITHOUT ROWID;
