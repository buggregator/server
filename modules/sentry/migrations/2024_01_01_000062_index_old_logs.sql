-- The log lines from before the numbers of 000061 in their order, for
-- order=oldest of /api/logs. The expression is logStoredSQL. Only old rows are
-- in it, so it does not grow.
CREATE INDEX IF NOT EXISTS idx_sentry_logs_old
    ON sentry_logs(COALESCE(stored_at, CAST(strftime('%s', received_at) AS INTEGER) * 1000000 + 999999), id) WHERE seq IS NULL;
