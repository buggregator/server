package mqtt

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// store records a batch in one transaction. The queue calls it, one at a time.
func (m *Module) store(frames []frame) {
	ctx := context.Background()
	err := func() error {
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		m.rec.tx = tx
		for _, f := range frames {
			if f.clear != nil {
				m.rec.clear(f.clear.project)
				continue
			}
			m.take(f)
		}
		m.rec.forget(frames[len(frames)-1].at)
		if err := m.rec.save(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	}()
	for _, f := range frames {
		if f.clear != nil {
			f.clear.err = err
		}
	}
	if err == nil {
		m.live.stored(m.rec)
	}
	m.rec.saved(err == nil)
	if err != nil {
		m.queue.Lost(len(frames))
		slog.Warn("mqtt: packets are not stored", "err", err)
	}
}

// take keeps a fault in the recording of one frame from ending the server.
func (m *Module) take(f frame) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("mqtt: cannot record a packet", "panic", p)
		}
	}()
	m.rec.take(f)
}

// saved ends a batch. What was not stored of messages and packets is lost,
// clients, links and topics are written with the next batch.
func (r *recorder) saved(ok bool) {
	r.tx = nil
	for _, m := range r.messages {
		m.body, m.props, m.stored = nil, "", true
	}
	for _, p := range r.packets {
		p.head, p.info, p.stored = nil, "", true
	}
	c := changes{dirtyClients: r.dirtyClients, dirtyLinks: r.dirtyLinks, dirtyTopics: r.dirtyTopics}
	if ok {
		clear(c.dirtyClients)
		clear(c.dirtyLinks)
		clear(c.dirtyTopics)
	} else {
		c.goneClients, c.goneTopics, c.cleared = r.goneClients, r.goneTopics, r.cleared
	}
	r.changes = c
}

// upsert is an INSERT that updates all columns but the first when the row is
// there.
func upsert(table, columns string) string {
	list := strings.Split(columns, ", ")
	set := make([]string, len(list)-1)
	for i, c := range list[1:] {
		set[i] = c + " = excluded." + c
	}
	return insert(table, columns) + ` ON CONFLICT (id) DO UPDATE SET ` + strings.Join(set, ", ")
}

func insert(table, columns string) string {
	return `INSERT INTO ` + table + ` (` + columns + `) VALUES (?` + strings.Repeat(", ?", strings.Count(columns, ",")) + `)`
}

var (
	saveClient = upsert("mqtt_clients", "id, project, name, version, login, transport, source, online, since, broke, links, third_at, sent, recv, refused, breaks, packets, first_at, last_at")
	saveLink   = upsert("mqtt_links", "id, client_id, addr, transport, version, login, keep_alive, clean, will_topic, will_body, will_qos, will_retain, will_sent_at, connected_at, ended_at, ended_by, end_code, end_reason, last_packet_at, pings, last_ping_at, ack_n, ack_us")
	saveTopic  = upsert("mqtt_topics", "id, project, name, count, bytes, retained, first_at, last_at, last_id, last_start, last_kind, last_size, last_qos, last_client")

	addMessage = insert("mqtt_messages", "id, topic_id, n, at, client_id, by, qos, retain, kind, size, heard, start, props, body")
	addPacket  = insert("mqtt_packets", "id, client_id, n, link_id, at, dir, type, message_id, topic_id, qos, retain, again, size, code, ack_us, bad, sure, head, info")
)

// statements prepares each text once in a transaction.
type statements struct {
	ctx  context.Context
	tx   *sql.Tx
	list map[string]*sql.Stmt
	err  error // the first
}

func (s *statements) exec(query string, args ...any) {
	if s.err != nil {
		return
	}
	st := s.list[query]
	if st == nil {
		if st, s.err = s.tx.PrepareContext(s.ctx, query); s.err != nil {
			return
		}
		s.list[query] = st
	}
	_, s.err = st.ExecContext(s.ctx, args...)
}

func (s *statements) close() {
	for _, st := range s.list {
		st.Close()
	}
}

func (r *recorder) save(ctx context.Context, tx *sql.Tx) error {
	s := &statements{ctx: ctx, tx: tx, list: map[string]*sql.Stmt{}}
	defer s.close()
	for _, project := range r.cleared {
		r.wipe(s, project)
	}
	// Left from a batch that failed: their names may be taken again by now.
	r.deleteGone(s)
	for c := range r.dirtyClients {
		s.exec(saveClient, c.id, r.project, c.name, c.version, c.login, "tcp", "app", c.live > 0, millis(c.since), c.broke, c.links,
			orZero(c.began[2]), c.sent, c.recv, c.refused, c.breaks, c.packets, millis(c.first), millis(c.last))
	}
	for l := range r.dirtyLinks {
		var keepAlive, session, topic, body, qos, retain any
		if i := l.connect; i != nil {
			keepAlive, session = l.keepAlive, i.Clean
			if w := i.Will; w != nil {
				topic, body, qos, retain = clean(w.Topic), w.Content[:min(len(w.Content), maxWill)], w.QoS, w.Retain
			}
		}
		s.exec(saveLink, l.id, l.client.id, l.addr, "tcp", l.version, l.login, keepAlive, session, topic, body, qos, retain, millis(l.willSent),
			millis(l.at), millis(l.ended), l.endedBy, orNil(l.refusal), l.reason, millis(l.last), l.pings, millis(l.pinged), l.ackN, l.ackTime.Microseconds())
	}
	for t := range r.dirtyTopics {
		last := t.lastMessage
		if last == nil {
			last = &message{}
		}
		s.exec(saveTopic, t.id, r.project, t.name, t.count, t.bytes, t.retainedID, millis(t.first), millis(t.last),
			last.id, last.start, last.kind, last.size, last.qos, last.sender())
	}
	for _, m := range r.messages {
		var from any
		if m.client != nil {
			from = m.client.id
		}
		body := m.body
		if body == nil {
			body = []byte{}
		}
		s.exec(addMessage, m.id, m.topic.id, m.n, millis(m.at), from, m.by, m.qos, m.retain, m.kind, m.size, m.heard, m.start, m.props, body)
	}
	for _, p := range r.packets {
		var message, topic, ack any
		if p.message != nil {
			message = p.message.id
		}
		if p.topic != nil {
			topic = p.topic.id
		}
		if p.ack != nil {
			ack = p.ack.Microseconds()
		}
		s.exec(addPacket, p.id, p.link.client.id, p.n, p.link.id, millis(p.at), dirName(p.dir), p.kind, message, topic,
			p.qos, p.retain, p.again, orNil(p.size), orNil(p.code), ack, p.bad, !p.unsure, p.head, p.info)
	}
	for _, p := range r.acks {
		s.exec(`UPDATE mqtt_packets SET code = ?, ack_us = ?, bad = ? WHERE id = ?`, *p.code, p.ack.Microseconds(), p.bad, p.id)
	}
	for _, m := range r.heard {
		s.exec(`UPDATE mqtt_messages SET heard = heard + 1 WHERE id = ?`, m.id)
	}
	for _, b := range r.subs {
		if b.gone {
			s.exec(`DELETE FROM mqtt_subs WHERE link_id = ? AND filter = ?`, b.link.id, b.filter)
			continue
		}
		s.sub(b)
	}
	r.trim(s)
	return s.err
}

func (s *statements) sub(b sub) {
	s.exec(`INSERT OR REPLACE INTO mqtt_subs (link_id, filter, qos, granted, at) VALUES (?, ?, ?, ?, ?)`, b.link.id, b.filter, b.qos, orNil(b.granted), millis(b.at))
}

// wipe deletes the rows of a project. Those of open connections are written
// again: clear has marked them, but for the subscriptions.
func (r *recorder) wipe(s *statements, project string) {
	const clients, topics = `(SELECT id FROM mqtt_clients WHERE ? IN ('', project))`, `(SELECT id FROM mqtt_topics WHERE ? IN ('', project))`
	s.exec(`DELETE FROM mqtt_messages WHERE topic_id IN `+topics, project)
	s.exec(`DELETE FROM mqtt_topics WHERE ? IN ('', project)`, project)
	s.exec(`DELETE FROM mqtt_packets WHERE client_id IN `+clients, project)
	s.exec(`DELETE FROM mqtt_subs WHERE link_id IN (SELECT id FROM mqtt_links WHERE client_id IN `+clients+`)`, project)
	s.exec(`DELETE FROM mqtt_links WHERE client_id IN `+clients, project)
	s.exec(`DELETE FROM mqtt_clients WHERE ? IN ('', project)`, project)
	if project != "" && project != r.project {
		return
	}
	for l := range r.online {
		for _, b := range l.filters {
			s.sub(b)
		}
	}
}

// trim deletes what is over the caps, in the transaction that adds: the tables
// never have more.
func (r *recorder) trim(s *statements) {
	for t := range r.dirtyTopics {
		if over := t.count - int64(r.caps.messages); over > 0 {
			s.exec(`DELETE FROM mqtt_messages WHERE topic_id = ? AND n <= ?`, t.id, over)
		}
	}
	for c := range r.dirtyClients {
		if over := c.packets - int64(r.caps.packets); over > 0 {
			s.exec(`DELETE FROM mqtt_packets WHERE client_id = ? AND n <= ?`, c.id, over)
		}
	}
	for l := range r.dirtyLinks {
		if c := l.client; c.links > int64(r.caps.links) && !l.trimmed {
			l.trimmed = true
			const old = `client_id = ? AND ended_at IS NOT NULL AND id < (SELECT id FROM mqtt_links WHERE client_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`
			s.exec(`DELETE FROM mqtt_subs WHERE link_id IN (SELECT id FROM mqtt_links WHERE `+old+`)`, c.id, c.id, r.caps.links-1)
			s.exec(`DELETE FROM mqtt_links WHERE `+old, c.id, c.id, r.caps.links-1)
		}
	}
	r.deleteGone(s)
}

// deleteGone deletes the topics and clients that forget has dropped.
func (r *recorder) deleteGone(s *statements) {
	for _, id := range r.goneTopics {
		s.exec(`DELETE FROM mqtt_messages WHERE topic_id = ?`, id)
		s.exec(`DELETE FROM mqtt_topics WHERE id = ?`, id)
	}
	for _, id := range r.goneClients {
		s.exec(`DELETE FROM mqtt_packets WHERE client_id = ?`, id)
		s.exec(`DELETE FROM mqtt_subs WHERE link_id IN (SELECT id FROM mqtt_links WHERE client_id = ?)`, id)
		s.exec(`DELETE FROM mqtt_links WHERE client_id = ?`, id)
		s.exec(`DELETE FROM mqtt_clients WHERE id = ?`, id)
	}
}

func (m *message) sender() string {
	if m.client == nil {
		return ""
	}
	return m.client.name
}

func dirName(d mqttwire.Direction) string {
	if d == mqttwire.Up {
		return "up"
	}
	return "down"
}

func orZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// orNil is what p points to, for a column.
func orNil[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// restore reads the clients and topics of the last run. Its links are over.
func (r *recorder) restore(ctx context.Context, db *sql.DB) error {
	for _, q := range []string{
		`UPDATE mqtt_links SET ended_at = last_packet_at, ended_by = 'buggregator' WHERE ended_at IS NULL`,
		`UPDATE mqtt_clients SET online = 0, since = last_at WHERE online = 1`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT MAX(id) FROM mqtt_clients), 0), COALESCE((SELECT MAX(id) FROM mqtt_links), 0),
		COALESCE((SELECT MAX(id) FROM mqtt_topics), 0), COALESCE((SELECT MAX(id) FROM mqtt_messages), 0), COALESCE((SELECT MAX(id) FROM mqtt_packets), 0)`).
		Scan(&r.lastClient, &r.lastLink, &r.lastTopic, &r.lastMessage, &r.lastPacket); err != nil {
		return err
	}
	if err := each(ctx, db, `SELECT id, name, version, login, since, broke, links, third_at, sent, recv, refused, breaks, packets, first_at, last_at
		FROM mqtt_clients WHERE project = ?`, r.project, func(rows *sql.Rows) error {
		c := &client{}
		var since, third, first, last int64
		err := rows.Scan(&c.id, &c.name, &c.version, &c.login, &since, &c.broke, &c.links, &third, &c.sent, &c.recv, &c.refused, &c.breaks, &c.packets, &first, &last)
		c.since, c.first, c.last, c.began[2] = fromMillis(since), fromMillis(first), fromMillis(last), fromMillis(third)
		r.clients[c.name] = c
		return err
	}); err != nil {
		return err
	}
	return each(ctx, db, `SELECT id, name, count, bytes, retained, first_at, last_at, last_id, last_start, last_kind, last_size, last_qos, last_client
		FROM mqtt_topics WHERE project = ?`, r.project, func(rows *sql.Rows) error {
		t, last := &topic{}, &message{stored: true}
		var firstAt, lastAt int64
		var from string
		err := rows.Scan(&t.id, &t.name, &t.count, &t.bytes, &t.retainedID, &firstAt, &lastAt, &last.id, &last.start, &last.kind, &last.size, &last.qos, &from)
		t.first, t.last, t.lastMessage = fromMillis(firstAt), fromMillis(lastAt), last
		if from != "" {
			last.client = &client{name: from}
		}
		r.topics[t.name] = t
		return err
	})
}

func each(ctx context.Context, db *sql.DB, query string, arg any, f func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, arg)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
