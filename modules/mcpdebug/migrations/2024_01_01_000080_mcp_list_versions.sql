-- The version the server gave of itself when a list was last seen: a name for it
-- when two are compared.
ALTER TABLE mcp_lists ADD COLUMN version TEXT NOT NULL DEFAULT '';
