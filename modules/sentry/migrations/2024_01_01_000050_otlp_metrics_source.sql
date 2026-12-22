-- OpenTelemetry (OTLP) metrics land in the same table as Sentry ones: source
-- ("sentry" or "otel") and the OTel resource service.name, as for logs.
ALTER TABLE sentry_metrics ADD COLUMN source TEXT NOT NULL DEFAULT 'sentry';
ALTER TABLE sentry_metrics ADD COLUMN service_name TEXT;
