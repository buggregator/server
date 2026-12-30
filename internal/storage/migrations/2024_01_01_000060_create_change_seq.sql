-- The order of changes: every stored or changed event, trace and log line
-- takes the next number, in its own write transaction. The numbers make the
-- since of the API exact, where a time is not. One counter serves all three,
-- as the log stream mixes events (Monolog) and sentry_logs. The store id tells
-- a cursor of this database from one of another.
--
-- Rows from before have no number. They come before all the numbered ones, by
-- time, so nothing stored is written here. An event keeps its number in a
-- table of its own: a column of events would lie behind the payload.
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
