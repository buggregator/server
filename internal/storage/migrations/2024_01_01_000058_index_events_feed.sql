-- The feed (GET /api/events, /api/events/preview) lists pinned events first,
-- then the newest: of everything, of a project, of a type, or of a type in a
-- project. One index each gives that order, so a page reads its own rows and
-- does not sort all payloads. The one that begins with type also does what
-- events_idx_type did.
CREATE INDEX IF NOT EXISTS events_idx_feed ON events(is_pinned, timestamp);
CREATE INDEX IF NOT EXISTS events_idx_feed_project ON events(project, is_pinned, timestamp);
CREATE INDEX IF NOT EXISTS events_idx_feed_type ON events(type, is_pinned, timestamp);
CREATE INDEX IF NOT EXISTS events_idx_feed_project_type ON events(project, type, is_pinned, timestamp);
DROP INDEX IF EXISTS events_idx_type;
