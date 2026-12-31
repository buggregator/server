-- What was last seen of a server, and the size of each call for the limit
-- mcp_debug.max_size_mb.
ALTER TABLE mcp_servers ADD COLUMN state TEXT NOT NULL DEFAULT 'never_called';
-- The address as it was given, keys included. Only of servers added over the API.
ALTER TABLE mcp_servers ADD COLUMN url TEXT NOT NULL DEFAULT '';
-- How many it has. NULL: not seen, or listed in pages.
ALTER TABLE mcp_servers ADD COLUMN tools INTEGER;
ALTER TABLE mcp_servers ADD COLUMN resources INTEGER;
ALTER TABLE mcp_servers ADD COLUMN prompts INTEGER;
-- Bytes with its parts.
ALTER TABLE mcp_calls ADD COLUMN stored INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_mcp_calls_server ON mcp_calls(server_id, service, client);
