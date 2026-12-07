-- The profiler event made of the transaction's Sentry profile (its uuid),
-- NULL when the transaction came without one.
ALTER TABLE sentry_transactions ADD COLUMN profile_uuid TEXT;
