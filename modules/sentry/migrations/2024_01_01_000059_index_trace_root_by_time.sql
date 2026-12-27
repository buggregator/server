-- The root of a trace is its earliest transaction by time, not by text:
-- "…:40.15Z" sorts before "…:40Z". Without the Z the text sorts as the time.
-- The new index takes the place of the old one: rootOrder in api_traces.go.
DROP INDEX IF EXISTS idx_sentry_txn_trace_root;
CREATE INDEX idx_sentry_txn_trace_root ON sentry_transactions(trace_id, (parent_span_id IS NOT NULL), rtrim(start_ts, 'Z'));
