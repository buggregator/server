-- MCP servers that Buggregator plays itself, see mocks.go. Each is also a server
-- of mcp_servers, named mock/{name}.
CREATE TABLE IF NOT EXISTS mcp_mocks (
    server_id    TEXT PRIMARY KEY,
    name         TEXT NOT NULL UNIQUE,     -- as in /mcp/mock/{name}
    project      TEXT NOT NULL,
    made_from    TEXT NOT NULL DEFAULT '', -- name of the server it is made of, '' by hand
    title        TEXT NOT NULL DEFAULT '', -- what it says about itself
    version      TEXT NOT NULL DEFAULT '',
    instructions TEXT NOT NULL DEFAULT '',
    tools        TEXT NOT NULL,            -- JSON as the API shows it: tools with their answers
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);
