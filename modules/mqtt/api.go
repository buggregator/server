package mqtt

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
	"github.com/buggregator/server/v2/internal/waitapi"
)

const (
	loopTime   = 60 * time.Second // three links within it are a loop
	maxBreaks  = 20
	beforeTime = time.Second // before a break, whose packets are shown with it
)

// RegisterProtectedRoutes implements module.ProtectedRoutesRegistrar. The app
// calls it when all modules are initialized and nobody can connect yet.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	m.feed.begin(context.Background())
	// The names after f are the parameters it takes.
	answer := func(f func(*http.Request, url.Values) (any, error), params ...string) http.Handler {
		return protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// An unknown one too: DELETE with «projekt=» would clear all.
			q, err := waitapi.Query(r)
			if err != nil {
				err = inputError(err.Error())
			}
			for name := range q {
				if !slices.Contains(params, name) {
					err = inputError("unknown parameter: " + name)
				}
			}
			var v any
			if err == nil {
				v, err = f(r, q)
			}
			if err != nil {
				writeError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			e := json.NewEncoder(w)
			e.SetEscapeHTML(false)
			_ = e.Encode(v)
		}))
	}
	mux.Handle("GET /api/mqtt/status", answer(m.status))
	mux.Handle("GET /api/mqtt/clients", answer(m.listClients, "project", "q", "state", "order", "limit", "before"))
	mux.Handle("GET /api/mqtt/clients/{id}", answer(m.getClient))
	mux.Handle("GET /api/mqtt/clients/{id}/packets", answer(m.listPackets, "show", "q", "limit", "before", "after"))
	mux.Handle("GET /api/mqtt/packets/{id}", answer(m.getPacket))
	mux.Handle("GET /api/mqtt/topics", answer(m.listTopics, "project", "q", "order", "limit", "under"))
	mux.Handle("GET /api/mqtt/topics/{id}", answer(m.getTopic))
	mux.Handle("GET /api/mqtt/topics/{id}/messages", answer(m.listMessages, "q", "limit", "before", "after"))
	mux.Handle("GET /api/mqtt/topics/{id}/numbers", answer(m.listNumbers, "field", "range"))
	mux.Handle("GET /api/mqtt/messages/{id}", answer(m.getMessage))
	mux.Handle("GET /api/mqtt/problems", answer(m.listProblems, "project", "kind"))
	mux.Handle("POST /api/mqtt/problems/mute", answer(m.muteProblem))
	mux.Handle("GET /api/mqtt/charts", answer(m.listCharts))
	mux.Handle("POST /api/mqtt/charts", answer(m.addChart))
	mux.Handle("PUT /api/mqtt/charts/{id}", answer(m.putChart))
	mux.Handle("DELETE /api/mqtt/charts/{id}", answer(m.deleteChart))
	mux.Handle("GET /api/mqtt/charts/data", answer(m.boardData, "ids", "range", "until"))
	mux.Handle("POST /api/mqtt/publish", answer(m.publish))
	mux.Handle("POST /api/mqtt/publish/clear", answer(m.clearRetained))
	mux.Handle("GET /api/mqtt/wait", protect(http.HandlerFunc(m.waitMessage)))
	mux.Handle("GET "+wsPath, m.webSocket(mux))
	mux.Handle("DELETE /api/mqtt/messages", answer(m.deleteAll, "project"))
}

// inputError is a query that cannot be read.
type inputError string

func (e inputError) Error() string { return string(e) }

func writeError(w http.ResponseWriter, err error) {
	var bad inputError
	var not *notSent
	switch {
	case errors.As(err, &not):
		apierror.WriteKind(w, not.text, not.status, not.kind)
	case errors.As(err, &bad):
		apierror.Write(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, sql.ErrNoRows):
		apierror.Write(w, "not found: it may be deleted by now", http.StatusNotFound)
	default:
		apierror.Write(w, err.Error(), http.StatusInternalServerError)
	}
}

// stamp is a time as the API writes it: RFC 3339 with milliseconds.
func stamp(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// orNull is null for "".
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func inMs(us int64) float64 { return float64(us) / 1000 }

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, inputError("the id is a number")
	}
	return id, nil
}

func number(q url.Values, name string) (int64, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 {
		return 0, inputError(name + " must be a number from 1 on")
	}
	return n, nil
}

func pageLimit(q url.Values, usual int64) (int, error) {
	n, err := number(q, "limit")
	return int(min(cmp.Or(n, usual), 500)), err
}

// cursors are the places a page begins at: before an id, or after one.
func cursors(q url.Values) (before, after int64, newer bool, err error) {
	if before, err = number(q, "before"); err != nil {
		return 0, 0, false, err
	}
	if newer = q.Get("after") != ""; newer {
		if after, err = strconv.ParseInt(q.Get("after"), 10, 64); err != nil || after < 0 {
			return 0, 0, false, inputError("after must be an id, or 0")
		}
		if before != 0 {
			return 0, 0, false, inputError("before or after, not both")
		}
	}
	return before, after, newer, nil
}

func like(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

func pageMeta(next any, more bool) map[string]any {
	if !more {
		next = nil
	}
	return map[string]any{"next": next, "has_more": more}
}

// listening tells whether apps can connect, the port, and why they cannot.
func (m *Module) listening() (bool, any, any) {
	port, why := any(nil), m.why
	if m.front == nil {
		return false, port, orNull(why)
	}
	m.front.mu.Lock()
	defer m.front.mu.Unlock()
	if m.front.port != 0 {
		return true, m.front.port, nil
	}
	if _, p, err := net.SplitHostPort(m.front.addr); err == nil {
		if n, err := strconv.Atoi(p); err == nil {
			port = n
		}
	}
	return false, port, orNull(m.front.whyNot)
}

// listeningTLS is the port for TLS, and why there is none.
func (m *Module) listeningTLS() (port, why any) {
	if m.cfg.TLSAddr == "" {
		return nil, "off"
	}
	if m.front == nil {
		return nil, "no_mqtt_port"
	}
	m.front.mu.Lock()
	defer m.front.mu.Unlock()
	if p := m.front.tls.port; p != 0 {
		return p, nil
	}
	return nil, orNull(m.front.tls.whyNot)
}

func (m *Module) status(r *http.Request, _ url.Values) (any, error) {
	if m.upstream != nil {
		m.upstream.check(r.Context())
	}
	var clients, online, topics, messages int
	if err := m.db.QueryRowContext(r.Context(), `SELECT (SELECT COUNT(*) FROM mqtt_clients), (SELECT COUNT(*) FROM mqtt_clients WHERE online = 1),
		(SELECT COUNT(*) FROM mqtt_topics), (SELECT COUNT(*) FROM mqtt_messages WHERE topic_id IN (SELECT id FROM mqtt_topics))`).Scan(&clients, &online, &topics, &messages); err != nil {
		return nil, err
	}
	problems, err := m.countProblems(r.Context())
	if err != nil {
		return nil, err
	}
	stored, err := storedBytes(r.Context(), m.db)
	if err != nil {
		return nil, err
	}
	way := "none"
	switch {
	case m.upstream != nil:
		way = "proxy"
	case m.front != nil:
		way = "broker"
	}
	listening, port, why := m.listening()
	tlsPort, tlsWhy := m.listeningTLS()
	ws := any(nil)
	if listening {
		ws = wsPath
	}
	return map[string]any{
		"enabled": true, "way": way, "listening": listening, "why_not": why,
		"address":  map[string]any{"port": port, "tls_port": tlsPort, "tls_why_not": tlsWhy, "ws_path": ws},
		"upstream": m.upstream.json(), "password": way == "broker" && m.cfg.Username+m.cfg.Password != "", "open_to_network": listening && (!m.thisMachineOnly() || tlsPort != nil && !loopback(m.cfg.TLSAddr)),
		"clients": clients, "online": online, "topics": topics, "messages": messages, "dropped": m.queue.Dropped(),
		"publish": m.cfg.Publish, "problems": problems, "rules_on": 0, // the last is not built yet
		"max_messages": m.cfg.MaxMessages, "max_size_mb": m.cfg.MaxSizeMB, "stored_bytes": stored,
	}, nil
}

// query calls f for each row.
func (m *Module) query(ctx context.Context, f func(*sql.Rows) error, query string, args ...any) error {
	rows, err := m.db.QueryContext(ctx, query, args...)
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

// clientCursor is a place in the list of clients.
type clientCursor struct {
	Bad  bool  `json:"b"`
	Last int64 `json:"t"`
	ID   int64 `json:"i"`
}

const (
	clientBad   = `(c.broke = 1 OR c.refused > 0)`
	clientOrder = ` ORDER BY ` + clientBad + ` DESC, c.last_at DESC, c.id DESC`
)

// clients reads clients in the order of the list. where is about c.
func (m *Module) clients(ctx context.Context, where string, limit int, args ...any) (list []map[string]any, last clientCursor, err error) {
	list = []map[string]any{}
	now := time.Now()
	// The inner list first: what is counted for each is for the page only.
	err = m.query(ctx, func(rows *sql.Rows) error {
		var name, project, source, version, transport, login, addrs string
		var online, tls bool
		var since, links, third, sent, recv, refused, breaks int64
		var subs int
		if err := rows.Scan(&last.ID, &name, &project, &source, &version, &transport, &tls, &login, &online, &since, &links, &third, &sent, &recv, &refused, &breaks,
			&last.Last, &last.Bad, &subs, &addrs); err != nil {
			return err
		}
		state := "offline"
		if online {
			state = "online"
		}
		if third != 0 && source == sourceApp && now.Sub(time.UnixMilli(third)) <= loopTime {
			state = "loop"
		}
		hosts := []string{}
		for _, a := range strings.Fields(addrs) {
			if host, _, err := net.SplitHostPort(a); err == nil && !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
		list = append(list, map[string]any{
			"id": last.ID, "name": name, "project": project, "source": source, "version": orNull(version), "transport": transport, "tls": tls,
			"login": orNull(login), "addresses": hosts, "state": state, "since": stamp(time.UnixMilli(since)), "sent": sent, "recv": recv, "per_minute": m.live.perMinuteOf(last.ID),
			"refused": refused, "breaks": breaks, "links": links, "subs": subs, "last_at": stamp(time.UnixMilli(last.Last)),
		})
		return nil
	}, `SELECT c.id, c.name, c.project, c.source, c.version, c.transport, c.tls, c.login, c.online, c.since, c.links, c.third_at, c.sent, c.recv, c.refused, c.breaks,
		c.last_at, `+clientBad+`,
		(SELECT COUNT(*) FROM mqtt_subs WHERE link_id = (SELECT MAX(id) FROM mqtt_links WHERE client_id = c.id) AND COALESCE(granted, 0) < 128),
		COALESCE((SELECT GROUP_CONCAT(addr, ' ') FROM mqtt_links WHERE client_id = c.id AND (ended_at IS NULL OR id = (SELECT MAX(id) FROM mqtt_links WHERE client_id = c.id))), '')
		FROM (SELECT * FROM mqtt_clients c WHERE `+where+clientOrder+` LIMIT ?) c`+clientOrder, append(args, limit)...)
	return list, last, err
}

func (m *Module) listClients(r *http.Request, q url.Values) (any, error) {
	where, args := []string{`1 = 1`}, []any{}
	add := func(cond string, a ...any) { where, args = append(where, cond), append(args, a...) }
	limit, err := pageLimit(q, 100)
	if err != nil {
		return nil, err
	}
	if v := strings.TrimSpace(q.Get("project")); v != "" {
		add(`c.project = ?`, v)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		add(`(c.name LIKE ? ESCAPE '\' OR c.login LIKE ? ESCAPE '\')`, like(v), like(v))
	}
	switch q.Get("state") {
	case "":
	case "online":
		add(`c.online = 1`)
	case "offline":
		add(`c.online = 0`)
	case "bad":
		add(clientBad)
	default:
		return nil, inputError("state must be online, offline or bad")
	}
	if v := q.Get("before"); v != "" {
		var c clientCursor
		raw, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil || json.Unmarshal(raw, &c) != nil {
			return nil, inputError("before must be meta.next of the page before")
		}
		add(`(`+clientBad+`, c.last_at, c.id) < (?, ?, ?)`, c.Bad, c.Last, c.ID)
	}
	cond := strings.Join(where, " AND ")
	switch q.Get("order") {
	case "", "last":
	case "loud":
		if q.Get("before") != "" {
			return nil, inputError("order=loud has no pages: it changes all the time")
		}
		return m.loudClients(r.Context(), cond, limit, args...)
	default:
		return nil, inputError("order must be last or loud")
	}
	list, last, err := m.clients(r.Context(), cond, limit, args...)
	if err != nil {
		return nil, err
	}
	more := false
	if len(list) == limit {
		if err := m.db.QueryRowContext(r.Context(), `SELECT EXISTS (SELECT 1 FROM mqtt_clients c WHERE `+cond+` AND (`+clientBad+`, c.last_at, c.id) < (?, ?, ?))`,
			append(args, last.Bad, last.Last, last.ID)...).Scan(&more); err != nil {
			return nil, err
		}
	}
	raw, _ := json.Marshal(last)
	return map[string]any{"data": list, "meta": pageMeta(base64.RawURLEncoding.EncodeToString(raw), more)}, nil
}

// loudClients are those that send the most now.
func (m *Module) loudClients(ctx context.Context, cond string, limit int, args ...any) (any, error) {
	ids, err := m.ids(ctx, `SELECT c.id FROM mqtt_clients c WHERE `+cond+` ORDER BY c.sent DESC, c.id`, args...)
	if err != nil {
		return nil, err
	}
	m.live.loudest(true, ids)
	more := len(ids) > limit
	ids = ids[:min(len(ids), limit)]
	list, _, err := m.clients(ctx, `c.id IN `+marks(len(ids)), limit, anys(ids)...)
	return map[string]any{"data": inOrder(list, ids), "meta": pageMeta(nil, more)}, err
}

func (m *Module) ids(ctx context.Context, query string, args ...any) (ids []int64, err error) {
	err = m.query(ctx, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, query, args...)
	return ids, err
}

func anys(ids []int64) []any {
	list := make([]any, len(ids))
	for i, id := range ids {
		list[i] = id
	}
	return list
}

// inOrder puts rows in the order of their ids.
func inOrder(rows []map[string]any, ids []int64) []map[string]any {
	place := make(map[int64]int, len(ids))
	for i, id := range ids {
		place[id] = i
	}
	slices.SortFunc(rows, func(a, b map[string]any) int { return cmp.Compare(place[a["id"].(int64)], place[b["id"].(int64)]) })
	return rows
}

func (m *Module) getClient(r *http.Request, _ url.Values) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	return m.client(r.Context(), id)
}

// client is a client with its last connection, its breaks and refusals.
func (m *Module) client(ctx context.Context, id int64) (map[string]any, error) {
	list, _, err := m.clients(ctx, `c.id = ?`, 1, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, sql.ErrNoRows
	}
	link, subs, err := m.lastLink(ctx, id)
	if err != nil {
		return nil, err
	}
	breaks, err := m.breaks(ctx, id)
	if err != nil {
		return nil, err
	}
	refusals := []any{}
	err = m.query(ctx, func(rows *sql.Rows) error {
		var topic string
		var code, count int
		var last int64
		err := rows.Scan(&topic, &code, &count, &last)
		refusals = append(refusals, map[string]any{"topic": topic, "code": code, "count": count, "last_at": stamp(time.UnixMilli(last))})
		return err
	}, `SELECT t.name, p.code, COUNT(*), MAX(p.at) FROM mqtt_packets p JOIN mqtt_topics t ON t.id = p.topic_id
		WHERE p.client_id = ? AND p.bad = 1 AND p.dir = 'up' AND p.type = 'PUBLISH' AND p.code >= 128 GROUP BY t.id, p.code ORDER BY MAX(p.at) DESC LIMIT 50`, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"client": list[0], "link": link, "subs": subs, "breaks": breaks, "refusals": refusals}, nil
}

// lastLink is the newest connection of a client with its subscriptions.
func (m *Module) lastLink(ctx context.Context, client int64) (link any, subs []any, err error) {
	subs = []any{}
	var id, ackN, ackUs int64
	var addr string
	var keepAlive, willQoS, pinged sql.NullInt64
	var clean, willRetain sql.NullBool
	var willTopic sql.NullString
	var willBody []byte
	err = m.db.QueryRowContext(ctx, `SELECT id, addr, keep_alive, clean, will_topic, will_body, will_qos, will_retain, ack_n, ack_us, last_ping_at
		FROM mqtt_links WHERE client_id = ? ORDER BY id DESC LIMIT 1`, client).
		Scan(&id, &addr, &keepAlive, &clean, &willTopic, &willBody, &willQoS, &willRetain, &ackN, &ackUs, &pinged)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, subs, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var will, ack, ping any
	if willTopic.Valid {
		_, start := describe(willBody, int64(len(willBody)))
		will = map[string]any{"topic": willTopic.String, "text": start, "qos": willQoS.Int64, "retain": willRetain.Bool}
	}
	if ackN > 0 {
		ack = inMs(ackUs / ackN)
	}
	if pinged.Valid {
		ping = stamp(time.UnixMilli(pinged.Int64))
	}
	link = map[string]any{"id": id, "address": addr, "library": nil, "keep_alive_s": nullInt(keepAlive), "clean": nullBool(clean),
		"will": will, "ack_avg_ms": ack, "last_ping_at": ping, "certificate": false}
	err = m.query(ctx, func(rows *sql.Rows) error {
		var filter string
		var qos int
		var granted, code sql.NullInt64
		err := rows.Scan(&filter, &qos, &granted)
		if granted.Int64 >= 128 {
			granted, code = code, granted
		}
		subs = append(subs, map[string]any{"filter": filter, "qos": qos, "granted": nullInt(granted), "code": nullInt(code)})
		return err
	}, `SELECT filter, qos, granted FROM mqtt_subs WHERE link_id = ? ORDER BY filter`, id)
	return link, subs, err
}

func nullInt(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func nullBool(v sql.NullBool) any {
	if !v.Valid {
		return nil
	}
	return v.Bool
}

// breaks are the last links of a client that ended without a goodbye.
func (m *Module) breaks(ctx context.Context, client int64) ([]any, error) {
	type ended struct {
		link, at int64
		item     map[string]any
	}
	var list []ended
	if err := m.query(ctx, func(rows *sql.Rows) error {
		var e ended
		var by, reason string
		var code sql.NullInt64
		var last int64
		var will bool
		err := rows.Scan(&e.link, &e.at, &by, &code, &reason, &last, &will)
		e.item = map[string]any{"at": stamp(time.UnixMilli(e.at)), "by": by, "code": nullInt(code), "reason": orNull(reason),
			"silent_ms": max(e.at-last, 0), "will_sent": will}
		list = append(list, e)
		return err
	}, `SELECT id, ended_at, ended_by, end_code, end_reason, last_packet_at, will_sent_at IS NOT NULL FROM mqtt_links
		WHERE client_id = ? AND ended_by IN ('network', 'broker') ORDER BY id DESC LIMIT ?`, client, maxBreaks); err != nil {
		return nil, err
	}
	// Where the talk of each link ended. The packets before are near it.
	ends := map[int64]int64{}
	if len(list) > 0 {
		if err := m.query(ctx, func(rows *sql.Rows) error {
			var link, n int64
			err := rows.Scan(&link, &n)
			ends[link] = n
			return err
		}, `SELECT link_id, n FROM mqtt_packets WHERE client_id = ? AND bad = 1 AND type = 'closed' AND link_id >= ?`, client, list[len(list)-1].link); err != nil {
			return nil, err
		}
	}
	out := make([]any, len(list))
	for i, e := range list {
		before := []map[string]any{}
		if n, ok := ends[e.link]; ok {
			rows, err := m.packets(ctx, `p.client_id = ? AND p.n < ? AND p.n >= ? AND p.link_id = ? AND p.at >= ? ORDER BY p.n DESC LIMIT 5`,
				client, n, n-50, e.link, e.at-beforeTime.Milliseconds())
			if err != nil {
				return nil, err
			}
			for _, p := range rows {
				before = append(before, p.json())
			}
			slices.Reverse(before) // as they came
		}
		e.item["before"], out[i] = before, e.item
	}
	return out, nil
}

// packetRow is a packet with what it is tied to.
type packetRow struct {
	id, link, at      int64
	dir, kind         string
	bad, again        bool
	retain, sure      bool
	topic, start, sig sql.NullString // sig: the kind of the content
	topicID, message  sql.NullInt64
	size, ack, code   sql.NullInt64
	qos               int
	linkEnded         bool
	by, sender        sql.NullString
	senderID          sql.NullInt64
	source            sql.NullString // of the sender
	version           string
	info              info
}

// packets reads packets; tail begins with the condition, about p, t and m.
func (m *Module) packets(ctx context.Context, tail string, args ...any) (list []*packetRow, err error) {
	err = m.query(ctx, func(rows *sql.Rows) error {
		p := &packetRow{}
		var raw string
		if err := rows.Scan(&p.id, &p.link, &p.at, &p.dir, &p.kind, &p.bad, &p.topic, &p.topicID, &p.message, &p.start, &p.sig, &p.size, &p.qos, &p.retain,
			&p.again, &p.ack, &p.code, &p.sure, &raw, &p.linkEnded, &p.version, &p.by, &p.senderID, &p.sender, &p.source); err != nil {
			return err
		}
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &p.info)
		}
		list = append(list, p)
		return nil
	}, `SELECT p.id, p.link_id, p.at, p.dir, p.type, p.bad, t.name, p.topic_id, m.id, m.start, m.kind, p.size, p.qos, p.retain,
		p.again, p.ack_us, p.code, p.sure, p.info, l.id IS NULL OR l.ended_at IS NOT NULL, COALESCE(l.version, ''), m.by, m.client_id, c.name, c.source
		FROM mqtt_packets p LEFT JOIN mqtt_topics t ON t.id = p.topic_id LEFT JOIN mqtt_messages m ON m.id = p.message_id
		LEFT JOIN mqtt_links l ON l.id = p.link_id LEFT JOIN mqtt_clients c ON c.id = m.client_id WHERE `+tail, args...)
	return list, err
}

func (p *packetRow) json() map[string]any {
	out := map[string]any{
		"id": p.id, "link_id": p.link, "at": stamp(time.UnixMilli(p.at)), "dir": p.dir, "type": p.kind, "bad": p.bad,
		"topic": nil, "topic_id": nullInt(p.topicID), "message_id": nullInt(p.message), "start": nil, "kind": nil, "size": nullInt(p.size),
		"qos": nil, "retain": nil, "again": nil, "ack": nil, "from": nil, "rule": nil, "note": nil,
	}
	note := p.info.Note
	if note == nil {
		note = map[string]any{}
	}
	if p.info.Error != "" {
		note["error"] = p.info.Error
	}
	if p.kind == "PUBLISH" {
		out["qos"], out["retain"], out["again"] = p.qos, p.retain, p.again
		if p.topic.Valid {
			out["topic"] = p.topic.String
		} else if v, ok := note["topic"]; ok { // of a faulty one
			out["topic"] = v
			delete(note, "topic")
		}
		if p.message.Valid {
			out["start"], out["kind"] = p.start.String, p.sig.String
		}
		if p.info.Error == "" {
			out["ack"] = p.answer()
		}
		if p.dir == "down" && p.by.Valid {
			var client, id any
			if p.sender.Valid {
				client, id = p.sender.String, p.senderID.Int64
			}
			out["from"] = map[string]any{"client": client, "client_id": id, "source": nullText(p.source), "by": p.by.String, "sure": p.sure}
		}
	} else if p.code.Valid {
		note["code"] = p.code.Int64
	}
	if len(note) > 0 {
		out["note"] = note
	}
	return out
}

// answer is what the other side said to a PUBLISH.
func (p *packetRow) answer() any {
	state, by, took, code := "none", any(nil), any(nil), any(nil)
	switch {
	case p.qos == 0:
	case p.ack.Valid:
		state, by, took = "ok", "broker", inMs(p.ack.Int64)
		if p.dir == "down" {
			by = "app"
		}
		if p.code.Int64 >= 128 {
			state = "refused"
		}
		if p.code.Int64 != 0 {
			code = p.code.Int64
		}
	case p.linkEnded:
		state = "lost"
	default:
		state = "waiting"
	}
	return map[string]any{"state": state, "by": by, "ms": took, "code": code}
}

func (m *Module) listPackets(r *http.Request, q url.Values) (any, error) {
	client, err := pathID(r)
	if err != nil {
		return nil, err
	}
	limit, err := pageLimit(q, 60)
	if err != nil {
		return nil, err
	}
	before, after, newer, err := cursors(q)
	if err != nil {
		return nil, err
	}
	var there int
	if err := m.db.QueryRowContext(r.Context(), `SELECT 1 FROM mqtt_clients WHERE id = ?`, client).Scan(&there); err != nil {
		return nil, err
	}
	cond, args := `p.client_id = ?`, []any{client}
	switch q.Get("show") {
	case "", "all":
	case "messages":
		cond += ` AND p.type = 'PUBLISH'`
	case "bad":
		cond += ` AND p.bad = 1`
	default:
		return nil, inputError("show must be messages, all or bad")
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		cond += ` AND (t.name LIKE ? ESCAPE '\' OR SUBSTR(m.start, 1, 200) LIKE ? ESCAPE '\')`
		args = append(args, like(v), like(v))
	}
	order := ` ORDER BY p.n DESC LIMIT ?`
	switch {
	case newer: // the oldest of the newer ones: no hole is left behind
		cond, args, order = cond+` AND p.id > ?`, append(args, after), ` ORDER BY p.n LIMIT ?`
	case before != 0:
		cond, args = cond+` AND p.id < ?`, append(args, before)
	}
	list, err := m.packets(r.Context(), cond+order, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	var next any
	if len(list) > 0 {
		next = list[len(list)-1].id
	}
	if newer {
		slices.Reverse(list)
	}
	data := make([]any, len(list))
	for i, p := range list {
		data[i] = p.json()
	}
	return map[string]any{"data": data, "meta": pageMeta(next, more)}, nil
}

func (m *Module) getPacket(r *http.Request, _ url.Values) (any, error) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	list, err := m.packets(ctx, `p.id = ? AND p.client_id IN (SELECT id FROM mqtt_clients)`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, sql.ErrNoRows
	}
	p := list[0]
	out := map[string]any{"packet": p.json(), "properties": nil, "payload": nil, "bytes": nil, "listeners": []any{}, "listeners_online": 0}
	if p.version == "5.0" {
		props := map[string]any{"content_type": nil, "response_topic": nil, "expiry_s": nil, "user": []any{}}
		maps.Copy(props, p.info.Props)
		out["properties"] = props
	}
	var head []byte
	if err := m.db.QueryRowContext(ctx, `SELECT head FROM mqtt_packets WHERE id = ?`, id).Scan(&head); err != nil {
		return nil, err
	}
	if len(head) > 0 {
		hidden := p.info.Hidden
		if hidden == nil {
			hidden = []string{}
		}
		out["bytes"] = map[string]any{"hex": fmt.Sprintf("% x", head), "shown": len(head), "size": sizeOf(head), "hidden": hidden}
	}
	if !p.message.Valid {
		return out, nil
	}
	if out["payload"], err = m.payload(ctx, p.message.Int64); err != nil {
		return nil, err
	}
	listeners, online := []any{}, 0
	err = m.query(ctx, func(rows *sql.Rows) error {
		var name string
		var qos int
		var on bool
		err := rows.Scan(&name, &qos, &on)
		listeners = append(listeners, map[string]any{"client": name, "qos": qos})
		if on {
			online++
		}
		return err
	}, `SELECT c.name, MAX(p.qos), c.online FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id
		WHERE p.message_id = ? AND p.dir = 'down' GROUP BY c.id ORDER BY c.name`, p.message.Int64)
	out["listeners"], out["listeners_online"] = listeners, online
	return out, err
}

// payload is the kept content of a message.
func (m *Module) payload(ctx context.Context, message int64) (any, error) {
	var size int64
	var kind string
	var body []byte
	err := m.db.QueryRowContext(ctx, `SELECT size, kind, body FROM mqtt_messages WHERE id = ?`, message).Scan(&size, &kind, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // deleted a moment ago
	}
	if err != nil {
		return nil, err
	}
	return content(body, size), nil
}

// content is what is kept of size bytes, as the API shows it.
func content(body []byte, size int64) map[string]any {
	whole := size == int64(len(body))
	out := map[string]any{"text": nil, "base64": nil, "size": size, "truncated": !whole}
	if text, ok := asText(body, whole); ok {
		out["text"] = text
	} else {
		out["base64"] = base64.StdEncoding.EncodeToString(body)
	}
	return out
}

// sizeOf reads the size of a packet from its first bytes; null when they do not
// tell it.
func sizeOf(head []byte) any {
	length := 0
	for i := 1; i < min(len(head), 5); i++ {
		length |= int(head[i]&0x7f) << (7 * (i - 1))
		if head[i] < 0x80 {
			if size := 1 + i + length; size >= len(head) {
				return size
			}
			break
		}
	}
	return nil
}

func (m *Module) deleteAll(_ *http.Request, q url.Values) (any, error) {
	c := &clearing{project: strings.TrimSpace(q.Get("project"))}
	if !m.queue.Put(frame{at: time.Now(), clear: c}, 0, true) {
		return nil, errors.New("nothing is deleted: too much waits to be stored, try again")
	}
	m.queue.Flush()
	if c.err != nil {
		return nil, c.err
	}
	return map[string]any{"status": true}, nil
}

// tickData are the clients and topics of a tick, as the lists have them.
func (m *Module) tickData(ctx context.Context, clients, topics map[int64]bool) (map[string]any, error) {
	in := func(ids map[int64]bool) (string, []any) {
		args := make([]any, 0, len(ids))
		for id := range ids {
			args = append(args, id)
		}
		return `(` + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + `)`, args
	}
	marks, args := in(clients)
	list, _, err := m.clients(ctx, `c.id IN `+marks, tickClients, args...)
	if err != nil {
		return nil, err
	}
	marks, args = in(topics)
	names, err := m.topics(ctx, tickStart, `t.id IN `+marks+` ORDER BY t.last_at DESC, t.id DESC`, args...)
	return map[string]any{"clients": list, "topics": names}, err
}

// topics reads topics; tail begins with the condition, about t.
func (m *Module) topics(ctx context.Context, start int, tail string, args ...any) ([]map[string]any, error) {
	list := []map[string]any{}
	err := m.query(ctx, func(rows *sql.Rows) error {
		var id, count, lastAt, lastID, size int64
		var name, text, kind, client string
		var retained bool
		var qos int
		if err := rows.Scan(&id, &name, &count, &retained, &lastAt, &lastID, &text, &kind, &size, &qos, &client); err != nil {
			return err
		}
		list = append(list, map[string]any{
			"id": id, "name": name, "count": count, "per_minute": m.live.perMinute(id), "retained": retained, "qos": qos,
			"last": map[string]any{"id": lastID, "at": stamp(time.UnixMilli(lastAt)), "start": firstRunes(text, start), "kind": kind, "size": size, "client": orNull(client)},
		})
		return nil
	}, `SELECT t.id, t.name, t.count, t.retained != 0, t.last_at, t.last_id, t.last_start, t.last_kind, t.last_size, t.last_qos, t.last_client
		FROM mqtt_topics t WHERE `+tail, args...)
	return list, err
}
