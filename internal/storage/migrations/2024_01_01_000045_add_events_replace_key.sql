-- An event with a replace key is updated in place by later events of the
-- same project and type with that key (frontend issue 416).
ALTER TABLE events ADD COLUMN replace_key TEXT;

CREATE INDEX IF NOT EXISTS events_idx_replace_key ON events(project, type, replace_key) WHERE replace_key IS NOT NULL;
