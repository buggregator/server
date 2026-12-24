-- When the server stored the row, unix microseconds: what a clear with
-- ?until= compares. received_at has whole seconds, and start_ts is the
-- client's time, before a long request even arrived. NULL on rows stored
-- before this column.
ALTER TABLE sentry_transactions ADD COLUMN stored_at INTEGER;
ALTER TABLE sentry_spans ADD COLUMN stored_at INTEGER;
ALTER TABLE sentry_logs ADD COLUMN stored_at INTEGER;
ALTER TABLE sentry_metrics ADD COLUMN stored_at INTEGER;
ALTER TABLE sentry_feedback ADD COLUMN stored_at INTEGER;
ALTER TABLE cron_checkins ADD COLUMN stored_at INTEGER;
