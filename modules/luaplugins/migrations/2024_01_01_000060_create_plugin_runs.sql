-- The numbers of cards that name a series (module luaplugins). They outlive
-- their events: clearing the feed keeps the history.
CREATE TABLE IF NOT EXISTS plugin_runs (
    event_uuid TEXT PRIMARY KEY,
    project    TEXT NOT NULL,
    plugin     TEXT NOT NULL,
    series     TEXT NOT NULL,
    at         INTEGER NOT NULL,  -- unix milliseconds
    title      TEXT NOT NULL,
    labels     TEXT NOT NULL,     -- JSON, as in the card
    numbers    TEXT NOT NULL      -- JSON, as in the card
);
CREATE INDEX IF NOT EXISTS idx_plugin_runs_series ON plugin_runs(project, plugin, series, at);
CREATE INDEX IF NOT EXISTS idx_plugin_runs_at ON plugin_runs(at);
