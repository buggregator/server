-- What messages and packets take together, for mqtt.max_size_mb. Every
-- transaction that adds or deletes some changes it: counting them would read a
-- whole table at each start.
CREATE TABLE IF NOT EXISTS mqtt_total (
    id    INTEGER PRIMARY KEY CHECK (id = 1),
    bytes INTEGER NOT NULL,
    -- The last ids ever given: a packet may name a message, a topic or a client
    -- that is deleted, and no new one may take its id after a restart.
    last_client  INTEGER NOT NULL DEFAULT 0,
    last_link    INTEGER NOT NULL DEFAULT 0,
    last_topic   INTEGER NOT NULL DEFAULT 0,
    last_message INTEGER NOT NULL DEFAULT 0,
    last_packet  INTEGER NOT NULL DEFAULT 0
);
-- The sizes are those of keep.go.
INSERT OR IGNORE INTO mqtt_total (id, bytes, last_client, last_link, last_topic, last_message) SELECT 1,
    (SELECT COALESCE(SUM(MIN(size, 262144) + OCTET_LENGTH(start) + OCTET_LENGTH(props) + 200), 0) FROM mqtt_messages) +
    (SELECT COALESCE(SUM(COALESCE(OCTET_LENGTH(head), 0) + OCTET_LENGTH(info) + 200), 0) FROM mqtt_packets),
    (SELECT COALESCE(MAX(client_id), 0) FROM mqtt_messages),
    (SELECT COALESCE(MAX(link_id), 0) FROM mqtt_packets),
    (SELECT COALESCE(MAX(topic_id), 0) FROM mqtt_packets),
    (SELECT COALESCE(MAX(message_id), 0) FROM mqtt_packets);

-- When the topic was last named by a packet, a delivery of an older message too.
ALTER TABLE mqtt_topics ADD COLUMN used_at INTEGER NOT NULL DEFAULT 0;

-- The oldest packets go first, for their age or for the size.
CREATE INDEX IF NOT EXISTS idx_mqtt_packets_at ON mqtt_packets(at);
