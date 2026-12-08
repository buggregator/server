-- SMTP mock rules (#531): answer a step of an SMTP session (auth, mail,
-- rcpt, data) with an error, a pause or a dropped connection.
CREATE TABLE IF NOT EXISTS smtp_rules (
    id             TEXT PRIMARY KEY,
    project        TEXT,
    name           TEXT NOT NULL DEFAULT '',
    stage          TEXT NOT NULL,
    conditions     TEXT NOT NULL DEFAULT '[]',
    action         TEXT NOT NULL DEFAULT 'reply',
    reply_code     INTEGER NOT NULL DEFAULT 0,
    reply_enhanced TEXT NOT NULL DEFAULT '',
    reply_message  TEXT NOT NULL DEFAULT '',
    delay_ms       INTEGER NOT NULL DEFAULT 0,
    probability    INTEGER NOT NULL DEFAULT 100,
    enabled        INTEGER NOT NULL DEFAULT 1,
    position       INTEGER NOT NULL DEFAULT 0,
    source         TEXT NOT NULL DEFAULT 'api',
    created_at     TEXT NOT NULL,
    updated_at     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_smtp_rules_position ON smtp_rules(position);
