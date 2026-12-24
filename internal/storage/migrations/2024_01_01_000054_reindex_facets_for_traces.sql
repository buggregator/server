-- Sentry errors and profiles got the trace facet. Those stored before are
-- indexed again, in the background as the first time (000042), starting at
-- the oldest of them. A first run that is not done yet keeps its place when
-- that is earlier.
UPDATE event_facets_backfill SET
    cursor = MIN(CASE WHEN cursor < cutoff THEN cursor ELSE 9223372036854775807 END,
        (SELECT MIN(rowid) - 1 FROM events WHERE type IN ('sentry', 'profiler'))),
    cutoff = (SELECT MAX(rowid) FROM events)
WHERE id = 1 AND EXISTS (SELECT 1 FROM events WHERE type IN ('sentry', 'profiler'));
