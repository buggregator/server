-- What went wrong, once for each kind, client and topic, see problems.go. By
-- names, not ids: a client and a topic get new ones after a clearing.
CREATE TABLE IF NOT EXISTS mqtt_problems (
    key        TEXT PRIMARY KEY,
    project    TEXT NOT NULL,
    kind       TEXT NOT NULL,
    client     TEXT NOT NULL,
    topic      TEXT NOT NULL DEFAULT '',  -- '': it is about a connection
    sure       INTEGER NOT NULL,
    count      INTEGER NOT NULL,
    first_at   INTEGER NOT NULL,
    last_at    INTEGER NOT NULL,
    link_id    INTEGER NOT NULL,          -- of the last time, as the next two
    packet_id  INTEGER NOT NULL DEFAULT 0,
    message_id INTEGER NOT NULL DEFAULT 0,
    facts      TEXT NOT NULL              -- JSON
);
-- What a person does not want to see: the key of a problem, or a whole kind.
CREATE TABLE IF NOT EXISTS mqtt_muted (
    key      TEXT PRIMARY KEY,
    muted_at INTEGER NOT NULL
);

-- 1: the broker keeps the session after the end. In 5.0 its expiry says so, not
-- the clean start. Of older rows only the latter is known.
ALTER TABLE mqtt_links ADD COLUMN kept INTEGER NOT NULL DEFAULT 0;
UPDATE mqtt_links SET kept = 1 WHERE clean = 0;
