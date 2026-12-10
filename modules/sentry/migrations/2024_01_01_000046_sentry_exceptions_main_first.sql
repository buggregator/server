-- position 0 is now the main (thrown) exception, then its causes. Sentry
-- lists a chain oldest first, and position used to follow that order, so
-- lists titled chained errors by the root cause. Reverse it for stored rows.
UPDATE sentry_exceptions
SET position = (
    SELECT COUNT(*) FROM sentry_exceptions s
    WHERE s.error_event_id = sentry_exceptions.error_event_id
) - 1 - position;
