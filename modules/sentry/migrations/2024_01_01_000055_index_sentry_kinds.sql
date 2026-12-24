-- GET /api/kinds counts traces, logs and metrics of each project and takes
-- the newest from these indexes alone. Each begins with project_id, so it
-- also does what the index it replaces did.
CREATE INDEX IF NOT EXISTS idx_sentry_txn_project_start ON sentry_transactions(project_id, start_ts, trace_id);
DROP INDEX IF EXISTS idx_sentry_txn_project;
CREATE INDEX IF NOT EXISTS idx_sentry_logs_project_ts ON sentry_logs(project_id, log_ts);
DROP INDEX IF EXISTS idx_sentry_logs_project;
CREATE INDEX IF NOT EXISTS idx_sentry_metrics_project_ts ON sentry_metrics(project_id, metric_ts);
DROP INDEX IF EXISTS idx_sentry_metrics_project;
