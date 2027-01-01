-- When a call was over, in unix microseconds. NULL: it goes on. The time a person
-- was asked is not in duration_ms.
ALTER TABLE mcp_calls ADD COLUMN ended_us INTEGER;
-- The order in which the ends were stored: the cursor of those who wait. Each has
-- a number of its own that also reads as a time, unix microseconds.
ALTER TABLE mcp_calls ADD COLUMN end_seq INTEGER;
UPDATE mcp_calls SET ended_us = (started_at + COALESCE(duration_ms, 0)) * 1000 WHERE state NOT IN ('running', 'waiting', 'listening');
UPDATE mcp_calls SET end_seq = n.seq FROM (
    SELECT id, i + MAX(ended_us - i) OVER (ORDER BY i) AS seq
    FROM (SELECT id, ended_us, ROW_NUMBER() OVER (ORDER BY ended_us, id) AS i FROM mcp_calls WHERE ended_us IS NOT NULL)
) n WHERE n.id = mcp_calls.id;
CREATE INDEX IF NOT EXISTS idx_mcp_calls_ended ON mcp_calls(end_seq) WHERE service = 0 AND end_seq IS NOT NULL;
