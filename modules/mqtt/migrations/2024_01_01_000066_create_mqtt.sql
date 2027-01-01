-- Talks between apps and an MQTT broker (module mqtt). Times are unix
-- milliseconds. Contents are in mqtt_messages.body only, the last column:
-- SQLite reads a column that follows a large one through all of it.

-- An app by the name it signs in with. All its connections are links.
CREATE TABLE IF NOT EXISTS mqtt_clients (
    id        INTEGER PRIMARY KEY,
    project   TEXT NOT NULL,
    name      TEXT NOT NULL,
    version   TEXT NOT NULL DEFAULT '',     -- 3.1, 3.1.1 or 5.0, '': did not sign in
    login     TEXT NOT NULL DEFAULT '',
    transport TEXT NOT NULL,                -- tcp or ws
    source    TEXT NOT NULL,                -- app
    online    INTEGER NOT NULL DEFAULT 0,
    since     INTEGER NOT NULL,             -- of being online or not
    broke     INTEGER NOT NULL DEFAULT 0,   -- 1: the last link ended without a goodbye
    links     INTEGER NOT NULL DEFAULT 0,   -- ever, as all counters here
    third_at  INTEGER NOT NULL DEFAULT 0,   -- when the last link but two began
    sent      INTEGER NOT NULL DEFAULT 0,
    recv      INTEGER NOT NULL DEFAULT 0,
    refused   INTEGER NOT NULL DEFAULT 0,
    breaks    INTEGER NOT NULL DEFAULT 0,
    packets   INTEGER NOT NULL DEFAULT 0,   -- the last n of mqtt_packets
    first_at  INTEGER NOT NULL,
    last_at   INTEGER NOT NULL,
    UNIQUE (project, name)
);
CREATE INDEX IF NOT EXISTS idx_mqtt_clients_last ON mqtt_clients(project, last_at);

CREATE TABLE IF NOT EXISTS mqtt_links (
    id             INTEGER PRIMARY KEY,
    client_id      INTEGER NOT NULL,
    addr           TEXT NOT NULL,
    transport      TEXT NOT NULL,
    version        TEXT NOT NULL DEFAULT '',
    login          TEXT NOT NULL DEFAULT '',
    keep_alive     INTEGER,                 -- seconds, NULL: did not sign in
    clean          INTEGER,
    will_topic     TEXT,                    -- NULL: no will
    will_body      BLOB,                    -- its beginning
    will_qos       INTEGER,
    will_retain    INTEGER,
    will_sent_at   INTEGER,                 -- a listener got it
    connected_at   INTEGER NOT NULL,
    ended_at       INTEGER,
    ended_by       TEXT NOT NULL DEFAULT '', -- app, broker, network or buggregator
    end_code       INTEGER,
    end_reason     TEXT NOT NULL DEFAULT '',
    last_packet_at INTEGER NOT NULL,
    pings          INTEGER NOT NULL DEFAULT 0,
    last_ping_at   INTEGER,
    ack_n          INTEGER NOT NULL DEFAULT 0, -- answers of the broker to messages
    ack_us         INTEGER NOT NULL DEFAULT 0  -- how long all of them took
);
CREATE INDEX IF NOT EXISTS idx_mqtt_links_client ON mqtt_links(client_id, id);

CREATE TABLE IF NOT EXISTS mqtt_subs (
    link_id INTEGER NOT NULL,
    filter  TEXT NOT NULL,
    qos     INTEGER NOT NULL,
    granted INTEGER,                        -- NULL: no answer yet, from 128 on: refused
    at      INTEGER NOT NULL,
    PRIMARY KEY (link_id, filter)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS mqtt_topics (
    id          INTEGER PRIMARY KEY,
    project     TEXT NOT NULL,
    name        TEXT NOT NULL,
    count       INTEGER NOT NULL DEFAULT 0, -- the last n of mqtt_messages
    bytes       INTEGER NOT NULL DEFAULT 0,
    retained    INTEGER NOT NULL DEFAULT 0, -- id of the retained message, 0: none
    first_at    INTEGER NOT NULL,
    last_at     INTEGER NOT NULL,
    last_id     INTEGER NOT NULL DEFAULT 0,
    last_start  TEXT NOT NULL DEFAULT '',
    last_kind   TEXT NOT NULL DEFAULT '',
    last_size   INTEGER NOT NULL DEFAULT 0,
    last_qos    INTEGER NOT NULL DEFAULT 0,
    last_client TEXT NOT NULL DEFAULT '',
    UNIQUE (project, name)
);
CREATE INDEX IF NOT EXISTS idx_mqtt_topics_last ON mqtt_topics(project, last_at);

-- What was published, once, however many clients got it.
CREATE TABLE IF NOT EXISTS mqtt_messages (
    id        INTEGER PRIMARY KEY,
    topic_id  INTEGER NOT NULL,
    n         INTEGER NOT NULL,
    at        INTEGER NOT NULL,
    client_id INTEGER,                      -- the sender, NULL: unknown
    by        TEXT NOT NULL,                -- link, will or unknown
    qos       INTEGER NOT NULL,
    retain    INTEGER NOT NULL,
    kind      TEXT NOT NULL,                -- json, number, word, text, bytes or empty
    size      INTEGER NOT NULL,             -- the true one, body has 256 KiB at most
    heard     INTEGER NOT NULL DEFAULT 0,
    start     TEXT NOT NULL DEFAULT '',
    props     TEXT NOT NULL DEFAULT '',     -- JSON
    body      BLOB NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_mqtt_messages_topic ON mqtt_messages(topic_id, n);
CREATE INDEX IF NOT EXISTS idx_mqtt_messages_at ON mqtt_messages(at);

-- A line of a client's talk. Acknowledgements are the ack_us and code of their
-- PUBLISH, pings are counted on the link.
CREATE TABLE IF NOT EXISTS mqtt_packets (
    id         INTEGER PRIMARY KEY,
    client_id  INTEGER NOT NULL,
    n          INTEGER NOT NULL,
    link_id    INTEGER NOT NULL,
    at         INTEGER NOT NULL,
    dir        TEXT NOT NULL,               -- up: app to broker, or down
    type       TEXT NOT NULL,               -- as in the protocol, unreadable or closed
    message_id INTEGER,
    topic_id   INTEGER,
    qos        INTEGER NOT NULL DEFAULT 0,
    retain     INTEGER NOT NULL DEFAULT 0,
    again      INTEGER NOT NULL DEFAULT 0,  -- sent once more (DUP)
    size       INTEGER,                     -- of the content, NULL: not a PUBLISH
    code       INTEGER,                     -- of the packet, or of the answer to it
    ack_us     INTEGER,                     -- NULL: no answer
    bad        INTEGER NOT NULL DEFAULT 0,
    sure       INTEGER NOT NULL DEFAULT 1,  -- 0: another message could be meant
    head       BLOB,                        -- first 512 bytes, secrets overwritten
    info       TEXT NOT NULL DEFAULT ''     -- JSON: note, props, hidden, error
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_mqtt_packets_client ON mqtt_packets(client_id, n);
CREATE INDEX IF NOT EXISTS idx_mqtt_packets_bad ON mqtt_packets(client_id, id) WHERE bad = 1;
CREATE INDEX IF NOT EXISTS idx_mqtt_packets_message ON mqtt_packets(message_id);
