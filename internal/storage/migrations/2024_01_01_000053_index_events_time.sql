-- Events of a time window (a period of the feed, what happened around an
-- event) without reading every stored event. The expression is the one the
-- queries use: timestamp is text, compared as a number.
CREATE INDEX IF NOT EXISTS events_idx_time ON events(CAST(timestamp AS REAL));
