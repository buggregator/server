-- Profiles of deleted events used to stay. New ones go by the trigger
-- events_delete_profile (module.go), this removes the ones left before it.
DELETE FROM profile_edges WHERE profile_uuid NOT IN (
    SELECT uuid FROM (
        SELECT CASE WHEN json_valid(payload) THEN json_extract(payload, '$.profile_uuid') END AS uuid
        FROM events WHERE type = 'profiler'
    ) WHERE uuid IS NOT NULL
);

DELETE FROM profiles WHERE uuid NOT IN (
    SELECT uuid FROM (
        SELECT CASE WHEN json_valid(payload) THEN json_extract(payload, '$.profile_uuid') END AS uuid
        FROM events WHERE type = 'profiler'
    ) WHERE uuid IS NOT NULL
);
