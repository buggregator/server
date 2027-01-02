-- Whether the app connected over TLS: a client as of its last connection.
ALTER TABLE mqtt_clients ADD COLUMN tls INTEGER NOT NULL DEFAULT 0;
ALTER TABLE mqtt_links ADD COLUMN tls INTEGER NOT NULL DEFAULT 0;
