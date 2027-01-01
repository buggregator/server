-- What messages and packets take together, for mqtt.max_size_mb. Every
-- transaction that adds or deletes some changes it: counting them would read a
-- whole table at each start.
CREATE TABLE IF NOT EXISTS mqtt_total (
    id    INTEGER PRIMARY KEY CHECK (id = 1),
    bytes INTEGER NOT NULL
);
-- The sizes are those of keep.go.
INSERT OR IGNORE INTO mqtt_total (id, bytes) SELECT 1,
    (SELECT COALESCE(SUM(MIN(size, 262144) + OCTET_LENGTH(start) + OCTET_LENGTH(props) + 200), 0) FROM mqtt_messages) +
    (SELECT COALESCE(SUM(COALESCE(OCTET_LENGTH(head), 0) + OCTET_LENGTH(info) + 200), 0) FROM mqtt_packets);

-- The oldest packets go first, for their age or for the size.
CREATE INDEX IF NOT EXISTS idx_mqtt_packets_at ON mqtt_packets(at);
