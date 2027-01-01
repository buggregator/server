-- What the broker said in its CONNACK: 1, it goes on with the session and has
-- the subscriptions of the connection before, 0: a new one. NULL: not signed in.
ALTER TABLE mqtt_links ADD COLUMN session INTEGER;
