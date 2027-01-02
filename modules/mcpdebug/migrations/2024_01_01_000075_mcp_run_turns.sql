-- Of a run by model: the request to the model that brought the question, its id in
-- genai_calls.
ALTER TABLE mcp_runs ADD COLUMN turn_id TEXT NOT NULL DEFAULT '';
