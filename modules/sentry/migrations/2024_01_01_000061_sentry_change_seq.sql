-- The number of the last change of a trace, with its time in unix
-- microseconds, and of a log line: what since of /api/traces and /api/logs
-- compares (see change_seq in the core migrations, 000060). NULL on rows
-- stored before. Both indexes are empty at first, so the start stays quick.
ALTER TABLE sentry_traces ADD COLUMN seq INTEGER;
ALTER TABLE sentry_traces ADD COLUMN changed_at INTEGER;
ALTER TABLE sentry_logs ADD COLUMN seq INTEGER;

CREATE INDEX IF NOT EXISTS idx_sentry_traces_seq ON sentry_traces(seq) WHERE seq IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sentry_logs_seq ON sentry_logs(seq) WHERE seq IS NOT NULL;

-- As in 000060, for a database with this module's tables alone.
CREATE TABLE IF NOT EXISTS change_seq (
    id    INTEGER PRIMARY KEY CHECK (id = 1),
    seq   INTEGER NOT NULL,
    store TEXT NOT NULL
);

INSERT OR IGNORE INTO change_seq (id, seq, store) VALUES (1, 0, lower(hex(randomblob(4))));

CREATE TABLE IF NOT EXISTS event_changes (
    seq  INTEGER PRIMARY KEY,
    uuid TEXT NOT NULL UNIQUE,
    at   INTEGER NOT NULL
);
