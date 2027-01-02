-- Tells this database from another one: a cursor of mqtt_wait has it. One in
-- memory is a new one after each start, and its ids begin anew.
ALTER TABLE mqtt_total ADD COLUMN mark TEXT NOT NULL DEFAULT '';
UPDATE mqtt_total SET mark = LOWER(HEX(RANDOMBLOB(4)));
