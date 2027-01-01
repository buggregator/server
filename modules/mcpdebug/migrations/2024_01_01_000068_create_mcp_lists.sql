-- What a server has: each different list of its tools, resources or prompts is
-- kept once.
CREATE TABLE IF NOT EXISTS mcp_lists (
    server_id  TEXT NOT NULL,
    kind       TEXT NOT NULL,            -- tools, resources or prompts
    target     TEXT NOT NULL,            -- the address it is from, secrets hidden, '' for a program
    hash       TEXT NOT NULL,            -- of the entries, in any order
    by         TEXT NOT NULL,            -- who asked last: agent or buggregator
    client     TEXT NOT NULL DEFAULT '', -- the agent, as it names itself
    first_seen INTEGER NOT NULL,
    last_seen  INTEGER NOT NULL,         -- the newest one is the list as it is now
    count      INTEGER NOT NULL,
    size       INTEGER,                  -- bytes of the entries as sent, NULL: not known
    content    INTEGER NOT NULL,         -- 0: only names and sizes are kept
    truncated  INTEGER NOT NULL,         -- of the entries at the end only names and sizes are
    items      TEXT NOT NULL,            -- JSON: [{"size", "item"}]
    PRIMARY KEY (server_id, kind, target, hash)
);
