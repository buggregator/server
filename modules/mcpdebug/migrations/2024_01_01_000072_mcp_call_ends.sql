-- When a call was over, in unix microseconds as the cursors for since. NULL: it
-- goes on. The time a person was asked is not in duration_ms.
ALTER TABLE mcp_calls ADD COLUMN ended_us INTEGER;
UPDATE mcp_calls SET ended_us = (started_at + COALESCE(duration_ms, 0)) * 1000 WHERE state NOT IN ('running', 'waiting', 'listening');
CREATE INDEX IF NOT EXISTS idx_mcp_calls_ended ON mcp_calls(ended_us) WHERE service = 0 AND ended_us IS NOT NULL;
