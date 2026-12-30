-- The traces from before the numbers of 000061 in their order, for
-- /api/traces/find. The expression is traceStoredSQL. Only old rows are in it,
-- so it does not grow.
CREATE INDEX IF NOT EXISTS idx_sentry_traces_old
    ON sentry_traces(COALESCE(changed_at, CAST(strftime('%s', last_seen) AS INTEGER) * 1000000 + 999999), trace_id) WHERE seq IS NULL;
