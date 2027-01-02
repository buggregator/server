package mqtt

import (
	"context"
	"database/sql"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/storage"
)

func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func transport(ws bool) string {
	if ws {
		return "ws"
	}
	return "tcp"
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// store records a batch in one transaction. The queue calls it, one at a time.
// Where the slice was smaller than what came, more of them follow at once: what
// comes meanwhile waits in the queue, which drops what it cannot hold.
func (m *Module) store(frames []frame) {
	m.write(frames)
	for m.rec.debt > repayFrom {
		time.Sleep(repayPause)
		m.write([]frame{{at: time.Now()}})
	}
	m.goOn()
	m.lookForLate()
}

func (m *Module) write(frames []frame) {
	ctx := context.Background()
	err := func() error {
		tx, err := m.db.BeginTx(ctx, nil)
		if err == nil {
			defer tx.Rollback()
			m.rec.tx = tx
			if m.rec.stale {
				err = m.rec.loadBoard(ctx, tx)
			}
		}
		// The recorder takes them also when nothing can be stored: without an
		// answer or a subscription it would miss them later.
		for _, f := range frames {
			if f.clear != nil {
				m.rec.clear(f.clear.project)
				continue
			}
			if f.aging != nil {
				m.rec.goneTo = max(m.rec.goneTo, f.aging.before.UnixMilli()-1)
				if f.aging.begins {
					continue
				}
				m.rec.cutoff, m.rec.aged = f.aging.before, m.rec.aged || f.aging.rows > 0
				m.rec.dropSilentLines(f.aging.before)
				m.rec.dropOldProblems(f.aging.before)
				continue
			}
			if f.board != nil {
				if err != nil {
					f.board.err = err
				} else if f.board.err = f.board.do(m.rec); f.board.err != nil && !forPerson(f.board.err) {
					err = f.board.err
				}
				continue
			}
			m.take(f)
		}
		m.rec.forget(frames[len(frames)-1].at)
		m.rec.findLate(frames[len(frames)-1].at)
		if err != nil {
			return err
		}
		if err := m.rec.save(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	}()
	for _, f := range frames {
		if f.clear != nil {
			f.clear.err = err
		}
		if f.board != nil && f.board.err == nil {
			f.board.err = err
		}
	}
	if err == nil {
		m.live.stored(m.rec)
		m.feed.stored(m.rec)
		if len(m.rec.messages) > 0 {
			m.arrivals.tell(m.rec.lastMessage)
		}
	}
	m.rec.saved(err == nil)
	if err != nil {
		m.queue.Lost(len(frames))
		slog.Warn("mqtt: packets are not stored", "err", err)
	}
}

// goOn has the next slice deleted also when nothing else comes. After a batch
// that failed the next packet does it.
func (m *Module) goOn() {
	if m.rec.failed || !m.rec.left() || m.queue == nil || m.goesOn.Swap(true) {
		return
	}
	// The pause is for other writers: in a hurry the queue makes none.
	time.AfterFunc(storage.BatchPause, func() {
		m.goesOn.Store(false)
		m.queue.Put(frame{at: time.Now()}, 1, true)
	})
}

// take keeps a fault in the recording of one frame from ending the server.
func (m *Module) take(f frame) {
	if f.link == nil {
		return // of goOn
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("mqtt: cannot record a packet", "panic", p)
		}
	}()
	m.rec.take(f)
}

// saved ends a batch. What was not stored of messages and packets is lost,
// clients, links, topics, subscriptions and updates are written with the next
// batch.
func (r *recorder) saved(ok bool) {
	r.tx, r.failed = nil, !ok
	if !ok {
		r.stale = true
		r.debt = 0
	}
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
		for _, id := range r.purged {
			delete(r.purges, id)
		}
	} else {
		for l := range r.dirtyLinks {
			l.trimmed = false
		}
		c.goneClients, c.goneTopics, c.cleared, c.aged = r.goneClients, r.goneTopics, r.cleared, r.aged
		c.updates = updates{acks: newest(r.acks), heard: newest(r.heard), subs: newest(r.subs), wills: newest(r.updates.wills), cuts: newest(r.cuts)}
	}
	r.changes = c
	if ok {
		clear(r.dirtyProblems)
		r.goneProblems, r.problemNews = nil, false
	}
}

// newest bounds what waits while nothing can be stored.
func newest[T any](list []T) []T {
	if over := len(list) - maxLate; over > 0 {
		return slices.Clone(list[over:])
	}
	return list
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
	saveClient = upsert("mqtt_clients", "id, project, name, version, login, transport, tls, source, online, since, broke, links, third_at, sent, recv, refused, breaks, packets, first_at, last_at")
	saveLink   = upsert("mqtt_links", "id, client_id, addr, transport, tls, version, login, keep_alive, clean, will_topic, will_body, will_qos, will_retain, will_sent_at, connected_at, ended_at, ended_by, end_code, end_reason, last_packet_at, pings, last_ping_at, ack_n, ack_us, session, kept")
	saveTopic  = upsert("mqtt_topics", "id, project, name, count, bytes, retained, first_at, last_at, last_id, last_start, last_kind, last_size, last_qos, last_client, used_at")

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

func (s *statements) prepare(query string) *sql.Stmt {
	st := s.list[query]
	if st == nil {
		if st, s.err = s.tx.PrepareContext(s.ctx, query); s.err == nil {
			s.list[query] = st
		}
	}
	return st
}

func (s *statements) exec(query string, args ...any) {
	if s.err != nil {
		return
	}
	if st := s.prepare(query); s.err == nil {
		_, s.err = st.ExecContext(s.ctx, args...)
	}
}

// each reads rows of two numbers until f returns false.
func (s *statements) each(query string, f func(a, b int64) bool, args ...any) {
	if s.err != nil {
		return
	}
	st := s.prepare(query)
	if s.err != nil {
		return
	}
	rows, err := st.QueryContext(s.ctx, args...)
	if err != nil {
		s.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		var a, b int64
		if s.err = rows.Scan(&a, &b); s.err != nil || !f(a, b) {
			return
		}
	}
	s.err = rows.Err()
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
		if c.gone {
			continue
		}
		s.exec(saveClient, c.id, r.project, c.name, c.version, c.login, transport(c.ws), c.tls, c.source, c.live > 0, millis(c.since), c.broke, c.links,
			orZero(c.began[2]), c.sent, c.recv, c.refused, c.breaks, c.packets, millis(c.first), millis(c.last))
	}
	for l := range r.dirtyLinks {
		if l.client.gone {
			continue
		}
		var keepAlive, fresh, session, topic, body, qos, retain any
		if l.taken {
			session = l.session
		}
		if i := l.connect; i != nil {
			keepAlive, fresh = l.keepAlive, i.Clean
			if w := i.Will; w != nil {
				topic, body, qos, retain = clean(w.Topic), w.Content[:min(len(w.Content), maxWill)], w.QoS, w.Retain
			}
		}
		s.exec(saveLink, l.id, l.client.id, l.addr, transport(l.ws), l.tls, l.version, l.login, keepAlive, fresh, topic, body, qos, retain, millis(l.willSent),
			millis(l.at), millis(l.ended), l.endedBy, orNil(l.refusal), l.reason, millis(l.last), l.pings, millis(l.pinged), l.ackN, l.ackTime.Microseconds(), session, l.sticky)
	}
	for t := range r.dirtyTopics {
		last := t.lastMessage
		if last == nil {
			last = &message{}
		}
		s.exec(saveTopic, t.id, r.project, t.name, t.count, t.bytes, t.retained.id, millis(t.first), millis(t.last),
			last.id, last.start, last.kind, last.size, last.qos, last.sender(), orZero(t.used))
	}
	added := int64(0)
	for _, m := range r.messages {
		added += m.weight()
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
		if p.link.client.gone {
			continue
		}
		added += p.weight()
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
	for _, l := range r.updates.wills {
		s.exec(`UPDATE mqtt_links SET will_sent_at = ? WHERE id = ?`, millis(l.willSent), l.id)
	}
	for _, p := range r.cuts {
		added += int64(len(`{"error":""}`) + len(mqttwire.ErrCut.Error()))
		s.exec(`UPDATE mqtt_packets SET bad = 1, info = json_set(CASE info WHEN '' THEN '{}' ELSE info END, '$.error', ?) WHERE id = ?`, mqttwire.ErrCut.Error(), p.id)
	}
	for _, b := range r.subs {
		if b.link.client.gone {
			continue
		}
		if b.gone {
			if b.link.nameless {
				s.exec(`DELETE FROM mqtt_subs WHERE filter = ? AND link_id = ?`, b.filter, b.link.id)
				continue
			}
			// Of the links before too: the session may go on since then.
			s.exec(`DELETE FROM mqtt_subs WHERE filter = ? AND link_id IN (SELECT id FROM mqtt_links WHERE client_id = ?)`, b.filter, b.link.client.id)
			continue
		}
		s.sub(b)
	}
	r.saveBoard(s)
	r.saveProblems(s)
	r.trim(s, added)
	return s.err
}

func (s *statements) sub(b sub) {
	s.exec(`INSERT OR REPLACE INTO mqtt_subs (link_id, filter, qos, granted, at) VALUES (?, ?, ?, ?, ?)`, b.link.id, b.filter, b.qos, orNil(b.granted), millis(b.at))
}

// wipe deletes the topics and clients of a project. Those who are connected are
// written again, as new ones: clear has marked them and their links.
func (r *recorder) wipe(s *statements, project string) {
	// The rest is left to purge: clear gives who stays a new id.
	s.each(`SELECT id, 0 FROM mqtt_topics WHERE ? IN ('', project)`, func(id, _ int64) bool {
		r.purges[owner{kindMessages, id}] = math.MaxInt64
		return true
	}, project)
	s.each(`SELECT id, 0 FROM mqtt_clients WHERE ? IN ('', project)`, func(id, _ int64) bool {
		r.purgeClient(id)
		return true
	}, project)
	s.exec(`DELETE FROM mqtt_topics WHERE ? IN ('', project)`, project)
	s.exec(`DELETE FROM mqtt_clients WHERE ? IN ('', project)`, project)
	s.exec(`DELETE FROM mqtt_problems WHERE ? IN ('', project)`, project)
	if project == "" || project == r.project {
		s.exec(`DELETE FROM mqtt_points`)
		s.exec(`DELETE FROM mqtt_lines`)
	}
}

// purgeClient leaves all rows of a client to purge.
func (r *recorder) purgeClient(id int64) {
	r.purges[owner{kindPackets, id}] = math.MaxInt64
	r.purges[owner{kindLinks, id}] = math.MaxInt64
}

// left tells whether there is more to delete, for the batches to come.
func (r *recorder) left() bool { return len(r.purges) > 0 || r.over || !r.cutoff.IsZero() }

// purge deletes a slice of the rows that are over the cap of their owner or
// have none any more, those of the topics and clients of this batch first.
func (r *recorder) purge(s *statements, gone *slice) {
	left := func() bool { return s.err == nil && !gone.full() }
	of := func(o owner, upTo int64) {
		t := tables[o.kind]
		rest := t.name + ` WHERE ` + t.owner + ` = ? AND ` + t.n + ` <= ?`
		gone.rows++ // looking costs too
		last, all := int64(-1), true
		s.each(`SELECT `+t.n+`, `+t.weight+` FROM `+rest+` ORDER BY `+t.n, func(n, weight int64) bool {
			if !left() {
				all = false
				return false
			}
			last = n
			gone.add(o.kind, weight)
			return true
		}, o.id, upTo)
		if last >= 0 {
			if o.kind == kindLinks {
				s.exec(`DELETE FROM mqtt_subs WHERE link_id IN (SELECT id FROM `+rest+`)`, o.id, last)
			}
			s.exec(`DELETE FROM `+rest, o.id, last)
		}
		if all {
			r.purged = append(r.purged, o)
		}
	}
	var first []owner
	for t := range r.dirtyTopics {
		if over := t.count - int64(r.caps.messages); over > 0 {
			first = append(first, owner{kindMessages, t.id})
			r.purges[first[len(first)-1]] = over
		}
	}
	for c := range r.dirtyClients {
		if over := c.packets - int64(r.caps.packets); over > 0 && !c.gone {
			first = append(first, owner{kindPackets, c.id})
			r.purges[first[len(first)-1]] = over
		}
	}
	for _, o := range first {
		if left() {
			of(o, r.purges[o])
		}
	}
	tried := r.purged
	for o, upTo := range r.purges {
		if !left() {
			break
		}
		if !slices.Contains(tried, o) {
			of(o, upTo)
		}
	}
}

// trim deletes what is over the caps, in the transaction that adds.
func (r *recorder) trim(s *statements, added int64) {
	gone, started := r.nextSlice(added), time.Now()
	r.purge(s, gone)
	r.shrink(s, gone, added)
	r.paced(gone, time.Since(started))
	for l := range r.dirtyLinks {
		if c := l.client; !c.gone && c.links > int64(r.caps.links) && !l.trimmed {
			l.trimmed = true
			const old = `client_id = ? AND ended_at IS NOT NULL AND id < (SELECT id FROM mqtt_links WHERE client_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`
			s.exec(`DELETE FROM mqtt_subs WHERE link_id IN (SELECT id FROM mqtt_links WHERE `+old+`)`, c.id, c.id, r.caps.links-1)
			s.exec(`DELETE FROM mqtt_links WHERE `+old, c.id, c.id, r.caps.links-1)
		}
	}
	r.deleteGone(s)
}

// deleteGone deletes the topics and clients that forget has dropped. Their rows
// are left to purge, their names are free at once.
func (r *recorder) deleteGone(s *statements) {
	for _, id := range r.goneTopics {
		s.exec(`DELETE FROM mqtt_topics WHERE id = ?`, id)
	}
	for _, id := range r.goneClients {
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
	stored, err := storedBytes(ctx, db)
	if err != nil {
		return err
	}
	r.setOver(stored)
	if err := r.loadBoard(ctx, db); err != nil {
		return err
	}
	if err := r.loadProblems(ctx, db); err != nil {
		return err
	}
	if !r.broker {
		if err := r.loadSessions(ctx, db); err != nil {
			return err
		}
	}
	// Rows whose owner went before them. Each step finds the next owner in the
	// index, so that not all rows are read.
	for k, t := range tables {
		list := "mqtt_clients"
		if kind(k) == kindMessages {
			list = "mqtt_topics"
		}
		if err := each(ctx, db, strings.NewReplacer("ROWS", t.name, "OWNER", t.owner, "LIST", list).Replace(`WITH RECURSIVE k(id) AS (SELECT MIN(OWNER) FROM ROWS UNION ALL
			SELECT (SELECT MIN(OWNER) FROM ROWS WHERE OWNER > k.id) FROM k WHERE k.id IS NOT NULL)
			SELECT id FROM k WHERE id > ? AND id NOT IN (SELECT id FROM LIST)`), 0, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			r.purges[owner{kind(k), id}] = math.MaxInt64
			return err
		}); err != nil {
			return err
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT MAX(COALESCE((SELECT MAX(id) FROM mqtt_clients), 0), COALESCE((SELECT MAX(client_id) FROM mqtt_packets), 0), COALESCE((SELECT MAX(client_id) FROM mqtt_links), 0)), COALESCE((SELECT MAX(id) FROM mqtt_links), 0),
		MAX(COALESCE((SELECT MAX(id) FROM mqtt_topics), 0), COALESCE((SELECT MAX(topic_id) FROM mqtt_messages), 0)), COALESCE((SELECT MAX(id) FROM mqtt_messages), 0), COALESCE((SELECT MAX(id) FROM mqtt_packets), 0)`).
		Scan(&r.lastClient, &r.lastLink, &r.lastTopic, &r.lastMessage, &r.lastPacket); err != nil {
		return err
	}
	// Rows that are gone had ids that others still have.
	var lastClient, lastLink, lastTopic, lastMessage, lastPacket int64
	if err := db.QueryRowContext(ctx, `SELECT last_client, last_link, last_topic, last_message, last_packet FROM mqtt_total`).
		Scan(&lastClient, &lastLink, &lastTopic, &lastMessage, &lastPacket); err != nil {
		return err
	}
	r.lastClient, r.lastLink, r.lastTopic = max(r.lastClient, lastClient), max(r.lastLink, lastLink), max(r.lastTopic, lastTopic)
	r.lastMessage, r.lastPacket = max(r.lastMessage, lastMessage), max(r.lastPacket, lastPacket)
	if err := each(ctx, db, `SELECT id, name, source, version, login, transport = 'ws', tls, since, broke, links, third_at, sent, recv, refused, breaks, packets, first_at, last_at
		FROM mqtt_clients WHERE project = ?`, r.project, func(rows *sql.Rows) error {
		c := &client{}
		var since, third, first, last int64
		err := rows.Scan(&c.id, &c.name, &c.source, &c.version, &c.login, &c.ws, &c.tls, &since, &c.broke, &c.links, &third, &c.sent, &c.recv, &c.refused, &c.breaks, &c.packets, &first, &last)
		c.since, c.first, c.last, c.began[2] = fromMillis(since), fromMillis(first), fromMillis(last), fromMillis(third)
		c.used = fromMillis(max(since, last))
		r.clients[c.name] = c
		return err
	}); err != nil {
		return err
	}
	return each(ctx, db, `SELECT id, name, count, bytes, retained, first_at, last_at, last_id, last_start, last_kind, last_size, last_qos, last_client, used_at
		FROM mqtt_topics WHERE project = ?`, r.project, func(rows *sql.Rows) error {
		t, last := &topic{}, &message{stored: true}
		var firstAt, lastAt, usedAt int64
		var from string
		err := rows.Scan(&t.id, &t.name, &t.count, &t.bytes, &t.retained.id, &firstAt, &lastAt, &last.id, &last.start, &last.kind, &last.size, &last.qos, &from, &usedAt)
		t.answered = t.retained
		t.first, t.last, t.used, t.lastMessage = fromMillis(firstAt), fromMillis(lastAt), fromMillis(max(usedAt, lastAt)), last
		if from != "" {
			last.client = &client{name: from}
		}
		r.topics[t.name] = t
		return err
	})
}

func each(ctx context.Context, db querier, query string, arg any, f func(*sql.Rows) error) error {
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
