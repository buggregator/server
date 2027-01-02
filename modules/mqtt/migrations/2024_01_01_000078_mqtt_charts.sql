-- The board: charts that are pinned. Their numbers are kept apart from the
-- messages, which go long before an hour is over on a busy topic. Times here
-- are unix seconds.
CREATE TABLE IF NOT EXISTS mqtt_charts (
    id     INTEGER PRIMARY KEY AUTOINCREMENT, -- no id comes twice: a page may still have the old one
    place  INTEGER NOT NULL,
    title  TEXT NOT NULL DEFAULT '',
    kind   TEXT NOT NULL,                     -- value, rate (messages a second) or delay (of the broker's answers)
    topic  TEXT NOT NULL DEFAULT '',          -- a filter, '': all together
    field  TEXT NOT NULL DEFAULT '',          -- of JSON, '': the whole content
    client TEXT NOT NULL DEFAULT '',          -- the name of the sender, '': all
    mode   TEXT NOT NULL DEFAULT 'auto',      -- auto, line or step
    more   INTEGER NOT NULL DEFAULT 0         -- topics that have no line: there are too many
);
INSERT INTO mqtt_charts (place, kind) SELECT 1, 'rate' WHERE NOT EXISTS (SELECT 1 FROM mqtt_charts);
INSERT INTO mqtt_charts (place, kind) SELECT 2, 'delay' WHERE NOT EXISTS (SELECT 1 FROM mqtt_charts WHERE kind = 'delay');

-- By the name of the topic: its id changes when it was gone for a while.
CREATE TABLE IF NOT EXISTS mqtt_lines (
    id       INTEGER PRIMARY KEY,
    chart_id INTEGER NOT NULL,
    topic    TEXT NOT NULL,                   -- '': all together
    last_at  INTEGER NOT NULL,
    UNIQUE (chart_id, topic)
);

-- Each number is in two rows: in that of its second, for short periods, and in
-- that of its 6 seconds, which are kept longer.
CREATE TABLE IF NOT EXISTS mqtt_points (
    line_id INTEGER NOT NULL,
    step    INTEGER NOT NULL,                 -- seconds: 1 or 6
    at      INTEGER NOT NULL,                 -- the start of the step
    last    REAL NOT NULL,                    -- of a delay the average
    low     REAL NOT NULL,
    high    REAL NOT NULL,
    n       INTEGER NOT NULL,
    word    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (line_id, step, at)
) WITHOUT ROWID;
