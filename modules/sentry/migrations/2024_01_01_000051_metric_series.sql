-- What the metric charts need of a row without reading its attributes:
-- series    the attribute set, resource and temporality it belongs to (JSON);
-- start_ts  when a running total started, so a restart is told from an increase;
-- exemplars single measurements with their trace, as an OpenTelemetry SDK sent them.
-- Rows stored before have none: the charts read their attributes instead.
ALTER TABLE sentry_metrics ADD COLUMN series TEXT;
ALTER TABLE sentry_metrics ADD COLUMN start_ts TEXT;
ALTER TABLE sentry_metrics ADD COLUMN exemplars TEXT;
CREATE INDEX IF NOT EXISTS idx_sentry_metrics_name_ts ON sentry_metrics(name, metric_ts);
DROP INDEX IF EXISTS idx_sentry_metrics_name;
