-- Agents that registered at the sign-in server of an MCP server through
-- Buggregator, see signin.go: where their one-time codes may go. No secrets.
CREATE TABLE IF NOT EXISTS mcp_signin_clients (
    server_id     TEXT NOT NULL,
    client_id     TEXT NOT NULL,
    issuer        TEXT NOT NULL, -- the sign-in server that gave the client_id
    redirect_uris TEXT NOT NULL, -- JSON list, as the agent gave it
    callback      TEXT NOT NULL, -- our address that is registered instead
    created_at    INTEGER NOT NULL,
    PRIMARY KEY (server_id, client_id, issuer)
);
