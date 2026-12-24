-- GET /api/kinds counts events by project and type and takes the newest of
-- each from this index alone, without reading payloads. It begins with
-- project, so it also does what events_idx_project did.
CREATE INDEX IF NOT EXISTS events_idx_project_type ON events(project, type, timestamp);
DROP INDEX IF EXISTS events_idx_project;
