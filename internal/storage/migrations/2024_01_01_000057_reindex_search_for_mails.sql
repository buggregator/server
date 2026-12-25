-- Mails are found by the words of their text (GET /api/events?q=). SMS were
-- before (2.23.0), but not those stored earlier. Both are indexed in the
-- background as the first time (000043), starting at the oldest of them. A
-- first run that is not done yet keeps its place when that is earlier.
UPDATE event_search_backfill SET
    cursor = MIN(CASE WHEN cursor < cutoff THEN cursor ELSE 9223372036854775807 END,
        (SELECT MIN(rowid) - 1 FROM events WHERE type IN ('smtp', 'sms'))),
    cutoff = (SELECT MAX(rowid) FROM events)
WHERE id = 1 AND EXISTS (SELECT 1 FROM events WHERE type IN ('smtp', 'sms'));
