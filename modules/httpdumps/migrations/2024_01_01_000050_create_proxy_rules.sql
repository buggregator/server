-- HTTP proxy rules (#11558): answer, delay or break a request that goes
-- through the proxy. The rule itself is JSON, the columns are what SQL needs.
CREATE TABLE IF NOT EXISTS proxy_rules (
    id          TEXT PRIMARY KEY,
    rule        TEXT NOT NULL,
    position    INTEGER NOT NULL DEFAULT 0,
    source      TEXT NOT NULL DEFAULT 'api',
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_proxy_rules_position ON proxy_rules(position);
