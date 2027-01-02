package mqtt

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// The kinds of problems.
const (
	kindRefused  = "refused"   // an answer that says no
	kindLoop     = "loop"      // connects and breaks, again and again
	kindTwins    = "twins"     // two clients with one name throw each other out
	kindWill     = "will"      // gone without a goodbye, and it had a will
	kindNobody   = "nobody"    // a message that nobody had asked for
	kindNoAnswer = "no_answer" // QoS 1 or 2, and no acknowledgement
)

var problemKinds = []string{kindRefused, kindLoop, kindTwins, kindWill, kindNobody, kindNoAnswer}

const (
	maxProblems = 100 // of one kind, so that a loud one does not push out the others
	// stayTime is how long a problem was not seen before a new one may take its
	// place: with more than there is room for they would push each other out.
	stayTime   = time.Minute
	maxAwaited = 50_000
	lateAfter  = 5 * time.Second // without an answer
	loopLinks  = 5               // that break within loopTime
	twinTime   = time.Second     // for the broker to end the older connection
	// settleTime is how long after a start nobody is missed: the apps are on
	// their way back.
	settleTime = 10 * time.Second
)

// problem is one thing that is wrong, however often it happened. link, packet
// and message are those of the last time.
type problem struct {
	key, kind, client, topic string
	sure                     bool
	count                    int64
	first, last              time.Time
	link, packet, message    int64
	facts                    map[string]any
	gone                     bool
}

// problems are the recorder's part. They come and go with the writer's batches;
// those of a batch that failed are written with the next one.
type problems struct {
	found         map[string]*problem
	dirtyProblems map[*problem]bool
	goneProblems  []string
	problemNews   bool // there are more or fewer

	unanswered []*packet // with QoS 1 or 2, the oldest first
	broker     bool      // Buggregator is it
	settled    time.Time // from when on nobody is missed
}

// brokenLink is a connection that ended without a goodbye.
type brokenLink struct {
	at   time.Time // when it began
	host string
}

func (r *recorder) emptyProblems() {
	r.problemNews = r.problemNews || len(r.found) > 0
	for _, p := range r.found {
		p.gone = true
	}
	r.found, r.dirtyProblems, r.goneProblems, r.unanswered = map[string]*problem{}, map[*problem]bool{}, nil, nil
}

func problemKey(kind string, of ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(of, "\x00")))
	return kind + ":" + hex.EncodeToString(sum[:8])
}

// spot notes a problem of an app, nil: it is not an app, or there is no room. The names in also tell
// it from others with the same client and topic.
func (r *recorder) spot(kind string, row *packet, at time.Time, topic string, sure bool, facts map[string]any, also ...string) *problem {
	l := row.link
	if l.source != sourceApp {
		return nil
	}
	key := problemKey(kind, append([]string{r.project, l.client.name, topic}, also...)...)
	p := r.found[key]
	if p == nil {
		if !r.makeRoom(kind, l.client.name, at) {
			return nil
		}
		p = &problem{key: key, kind: kind, client: l.client.name, topic: topic, first: at}
		r.found[key], r.problemNews = p, true
	}
	p.sure, p.facts, p.link, p.packet, p.message = sure, facts, l.id, row.id, 0
	if row.message != nil {
		p.message = row.message.id
	}
	p.count++
	if at.After(p.last) {
		p.last = at
	}
	facts["version"] = orNull(l.version)
	r.dirtyProblems[p] = true
	return p
}

// makeRoom tells whether there is room for one more problem of a client. When
// not, the client with the most gives way to one with fewer, else what was not
// seen for a while.
func (r *recorder) makeRoom(kind, client string, at time.Time) bool {
	var old *problem
	n, of, most := 0, map[string]int{}, 0
	for _, p := range r.found {
		if p.kind != kind {
			continue
		}
		if n++; old == nil || p.last.Before(old.last) {
			old = p
		}
		of[p.client]++
		most = max(most, of[p.client])
	}
	switch {
	case n < maxProblems:
		return true
	case of[client]+1 < most:
		old = nil
		for _, p := range r.found {
			if p.kind == kind && of[p.client] == most && (old == nil || p.last.Before(old.last)) {
				old = p
			}
		}
	case at.Sub(old.last) < stayTime:
		return false
	}
	r.dropProblem(old)
	return true
}

func (r *recorder) dropProblem(p *problem) {
	p.gone, r.problemNews = true, true
	delete(r.found, p.key)
	delete(r.dirtyProblems, p)
	r.goneProblems = append(r.goneProblems, p.key)
}

func (r *recorder) dropOldProblems(before time.Time) {
	for _, p := range r.found {
		if p.last.Before(before) {
			r.dropProblem(p)
		}
	}
}

// tell adds a fact that is known only later.
func (r *recorder) tell(p *problem, name string, v any) {
	if p != nil && !p.gone {
		p.facts[name] = v
		r.dirtyProblems[p] = true
	}
}

// refused: by is who said no, filter the subscription it was about.
func (r *recorder) refused(row *packet, code uint8, by, reason, filter string) {
	what, topic := row.kind, ""
	switch what {
	case "CONNACK":
		what = "CONNECT"
	case "SUBACK":
		what = "SUBSCRIBE"
	}
	if row.topic != nil {
		topic = row.topic.name
	}
	r.spot(kindRefused, row, row.at, topic, true,
		map[string]any{"type": what, "code": code, "by": by, "reason": orNull(clean(reason)), "filter": orNull(filter)}, what, by, strconv.Itoa(int(code)), filter)
}

// closed looks at a connection that ended without the app's goodbye.
func (r *recorder) closed(row *packet) {
	l := row.link
	if l.endedBy == "buggregator" {
		return
	}
	code := any(nil)
	if l.refusal != nil {
		code = *l.refusal
	}
	silent := max(l.ended.Sub(l.said), 0).Milliseconds()
	if l.taken && l.will != nil {
		facts := map[string]any{"by": l.endedBy, "seen": !l.willSent.IsZero(), "text": nil, "silent_ms": silent, "keep_alive_s": l.keepAlive}
		if w := l.connect.Will; w != nil {
			_, start := describe(w.Content, l.will.size)
			facts["text"] = start
		}
		l.vanished = r.spot(kindWill, row, row.at, clean(l.will.topic), true, facts)
	}
	if r.thrownOut(row) {
		return // no loop besides
	}
	if l.nameless {
		return // they may be many apps, each here once
	}
	c, host := l.client, hostOf(l.addr)
	if c.broken = append(c.broken, brokenLink{l.at, host}); len(c.broken) < loopLinks {
		return
	}
	c.broken = slices.Clone(c.broken[len(c.broken)-loopLinks:])
	took := l.ended.Sub(c.broken[0].at)
	if took > loopTime || slices.ContainsFunc(c.broken, func(b brokenLink) bool { return b.host != host }) {
		return
	}
	r.spot(kindLoop, row, row.at, "", true, map[string]any{"by": l.endedBy, "code": code, "reason": orNull(l.reason), "address": host,
		"links": loopLinks, "within_ms": took.Milliseconds()})
}

// thrownOut tells whether another client with the same name took the place of
// this one. 5.0 says so, in 3.1.1 it is a guess by the time.
func (r *recorder) thrownOut(row *packet) bool {
	const takenOver = 0x8E
	l, at := row.link, row.at
	said := l.refusal != nil && *l.refusal == takenOver
	addresses := []string{hostOf(l.addr)}
	if l.rival != nil {
		if at = l.rival.at; !said && (!l.taken || l.ended.Sub(at) > twinTime || l.endedBy != "broker") {
			return false
		}
		addresses = append(addresses, hostOf(l.rival.addr))
	} else if !said {
		return false
	}
	// An app that lost its connection and came back: the broker had not noticed.
	// What the broker sent meanwhile, its DISCONNECT too, says nothing of the app.
	if keep := time.Duration(l.keepAlive) * time.Second; keep > 0 && at.Sub(l.said) >= keep {
		return false
	}
	facts := map[string]any{"addresses": addresses, "code": nil}
	if said {
		facts["code"] = takenOver
	}
	r.spot(kindTwins, row, row.at, "", said, facts)
	return true
}

func hostOf(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// willSeen: somebody got the will, maybe before the end of the connection was
// noticed here.
func (r *recorder) willSeen(l *link) { r.tell(l.vanished, "seen", true) }

// checkHeard notes a message that no client has asked for. Topics with a $ are
// for the broker, and a retained message waits for those who come.
func (r *recorder) checkHeard(row *packet) {
	m := row.message
	if m.retain || row.at.Before(r.settled) || strings.HasPrefix(m.topic.name, "$") || r.ears.hear(m.topic, m.qos) {
		return
	}
	way := "proxy"
	if r.broker {
		way = "broker"
	}
	m.unheard = r.spot(kindNobody, row, row.at, m.topic.name, true, map[string]any{"way": way, "qos": m.qos, "code": nil})
}

// heardAfterAll takes it back: the broker knows more than the client has asked
// for here.
func (r *recorder) heardAfterAll(l *link, m *message) {
	p := m.unheard
	if p == nil {
		return
	}
	m.unheard = nil
	r.ears.add(l, m.topic.name)
	if p.gone {
		return
	}
	if p.count--; p.count == 0 {
		r.dropProblem(p)
		return
	}
	r.dirtyProblems[p] = true
}

func (p *packet) waits() bool {
	return p.ack == nil && p.link.ended.IsZero() && p.link.waiting[ackKey{p.dir, p.number}] == p
}

// findLate notes what has no answer in time.
func (r *recorder) findLate(now time.Time) {
	n := 0
	for ; n < len(r.unanswered); n++ {
		p := r.unanswered[n]
		if !p.waits() {
			continue
		}
		if now.Sub(p.at) < lateAfter && len(r.unanswered)-n <= maxAwaited {
			break
		}
		if now.Sub(p.at) >= lateAfter {
			r.late(p)
		}
	}
	clear(r.unanswered[:n])
	r.unanswered = r.unanswered[n:]
}

func (r *recorder) late(p *packet) {
	by := "broker"
	if p.dir == mqttwire.Down {
		by = "app"
	}
	p.late = r.spot(kindNoAnswer, p, p.at, p.topic.name, true, map[string]any{"by": by, "qos": p.qos, "answered_ms": nil}, by)
}

// answeredLate adds to the facts what an answer says.
func (r *recorder) answeredLate(p *packet, took time.Duration) {
	if took >= lateAfter && p.late == nil {
		r.late(p)
	}
	if p.late != nil && p.late.packet == p.id {
		r.tell(p.late, "answered_ms", took.Milliseconds())
	}
	if m := p.message; m != nil && m.unheard != nil && *p.code == 0x10 {
		r.tell(m.unheard, "code", *p.code)
	}
}

// lookForLate has the writer look again when the oldest message without an
// answer is due: nothing else may come by then.
func (m *Module) lookForLate() {
	if m.rec.failed || m.queue == nil || len(m.rec.unanswered) == 0 || m.looks.Swap(true) {
		return
	}
	time.AfterFunc(max(time.Until(m.rec.unanswered[0].at.Add(lateAfter)), 10*time.Millisecond), func() {
		m.looks.Store(false)
		m.queue.Put(frame{at: time.Now()}, 1, true)
	})
}

var saveProblem = strings.Replace(upsert("mqtt_problems", "key, project, kind, client, topic, sure, count, first_at, last_at, link_id, packet_id, message_id, facts"),
	"(id)", "(key)", 1)

func (r *recorder) saveProblems(s *statements) {
	for _, key := range r.goneProblems {
		s.exec(`DELETE FROM mqtt_problems WHERE key = ?`, key)
	}
	for p := range r.dirtyProblems {
		facts, _ := json.Marshal(p.facts)
		s.exec(saveProblem, p.key, r.project, p.kind, p.client, p.topic, p.sure, p.count, millis(p.first), millis(p.last), p.link, p.packet, p.message, string(facts))
	}
}

func (r *recorder) loadProblems(ctx context.Context, db querier) error {
	return each(ctx, db, `SELECT key, kind, client, topic, sure, count, first_at, last_at, link_id, packet_id, message_id, facts FROM mqtt_problems WHERE project = ?`,
		r.project, func(rows *sql.Rows) error {
			p := &problem{}
			var first, last int64
			var facts []byte
			if err := rows.Scan(&p.key, &p.kind, &p.client, &p.topic, &p.sure, &p.count, &first, &last, &p.link, &p.packet, &p.message, &facts); err != nil {
				return err
			}
			p.first, p.last = fromMillis(first), fromMillis(last)
			if json.Unmarshal(facts, &p.facts) != nil || p.facts == nil {
				p.facts = map[string]any{}
			}
			r.found[p.key] = p
			return nil
		})
}

// countProblems counts those that are not hidden.
func (m *Module) countProblems(ctx context.Context) (n int, err error) {
	err = m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mqtt_problems WHERE key NOT IN (SELECT key FROM mqtt_muted) AND kind NOT IN (SELECT key FROM mqtt_muted)`).Scan(&n)
	return n, err
}

// problemRow is a problem as it is read.
type problemRow struct {
	problem
	project                                        string
	clientID, topicID, linkID, packetID, messageID sql.NullInt64
	muted, kindMuted                               bool
}

func (p *problemRow) level() string {
	if slices.Contains([]string{kindWill, kindNobody, kindNoAnswer}, p.kind) {
		return "warn"
	}
	return "err"
}

// readProblems gives errors first, then the last seen.
func (m *Module) readProblems(ctx context.Context, project, kind, client string) (list []*problemRow, err error) {
	if kind != "" && !slices.Contains(problemKinds, kind) {
		return nil, inputError("kind must be one of " + strings.Join(problemKinds, ", "))
	}
	err = m.query(ctx, func(rows *sql.Rows) error {
		p := &problemRow{}
		var first, last int64
		var facts []byte
		if err := rows.Scan(&p.key, &p.project, &p.kind, &p.client, &p.topic, &p.sure, &p.count, &first, &last, &facts,
			&p.clientID, &p.topicID, &p.linkID, &p.packetID, &p.messageID, &p.muted, &p.kindMuted); err != nil {
			return err
		}
		p.first, p.last = fromMillis(first), fromMillis(last)
		list = append(list, p)
		return json.Unmarshal(facts, &p.facts)
	}, `SELECT p.key, p.project, p.kind, p.client, p.topic, p.sure, p.count, p.first_at, p.last_at, p.facts, c.id, t.id,
		(SELECT id FROM mqtt_links WHERE id = p.link_id), (SELECT id FROM mqtt_packets WHERE id = p.packet_id), (SELECT id FROM mqtt_messages WHERE id = p.message_id),
		EXISTS (SELECT 1 FROM mqtt_muted WHERE key = p.key), EXISTS (SELECT 1 FROM mqtt_muted WHERE key = p.kind)
		FROM mqtt_problems p LEFT JOIN mqtt_clients c ON c.project = p.project AND c.name = p.client LEFT JOIN mqtt_topics t ON t.project = p.project AND t.name = p.topic
		WHERE ?1 IN ('', p.project) AND ?2 IN ('', p.kind) AND ?3 IN ('', p.client) ORDER BY p.last_at DESC, p.key`, project, kind, client)
	slices.SortStableFunc(list, func(a, b *problemRow) int { return strings.Compare(a.level(), b.level()) })
	return list, err
}

func (p *problemRow) json() map[string]any {
	topic := any(nil)
	if p.topic != "" {
		topic = map[string]any{"id": nullInt(p.topicID), "name": p.topic}
	}
	return map[string]any{"key": p.key, "project": p.project, "kind": p.kind, "level": p.level(), "sure": p.sure, "count": p.count,
		"first_at": stamp(p.first), "last_at": stamp(p.last), "client": map[string]any{"id": nullInt(p.clientID), "name": p.client}, "topic": topic,
		"link_id": nullInt(p.linkID), "packet_id": nullInt(p.packetID), "message_id": nullInt(p.messageID), "facts": p.facts, "muted": p.muted || p.kindMuted}
}

func (m *Module) mutedKinds(ctx context.Context) ([]string, error) {
	kinds := []string{}
	err := m.query(ctx, func(rows *sql.Rows) error {
		var key string
		err := rows.Scan(&key)
		if slices.Contains(problemKinds, key) {
			kinds = append(kinds, key)
		}
		return err
	}, `SELECT key FROM mqtt_muted ORDER BY key`)
	return kinds, err
}

func (m *Module) listProblems(r *http.Request, q url.Values) (any, error) {
	list, err := m.readProblems(r.Context(), strings.TrimSpace(q.Get("project")), q.Get("kind"), "")
	if err != nil {
		return nil, err
	}
	data := make([]any, len(list))
	for i, p := range list {
		data[i] = p.json()
	}
	kinds, err := m.mutedKinds(r.Context())
	return map[string]any{"data": data, "meta": map[string]any{"muted_kinds": kinds, "max_per_kind": maxProblems}}, err
}

// muteProblem hides a problem or a whole kind, for everybody and for good.
func (m *Module) muteProblem(r *http.Request, _ url.Values) (any, error) {
	var in struct {
		Key   string `json:"key"`
		Muted *bool  `json:"muted"`
	}
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	if in.Key == "" || in.Muted == nil {
		return nil, inputError(`key (of a problem, or a kind) and muted (true or false) are needed`)
	}
	ctx := r.Context()
	if *in.Muted {
		res, err := m.db.ExecContext(ctx, `INSERT INTO mqtt_muted (key, muted_at) SELECT ?1, ?2 WHERE ?3 OR EXISTS (SELECT 1 FROM mqtt_problems WHERE key = ?1)
			ON CONFLICT (key) DO UPDATE SET muted_at = excluded.muted_at`, in.Key, time.Now().UnixMilli(), slices.Contains(problemKinds, in.Key))
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return nil, sql.ErrNoRows
		}
	} else if _, err := m.db.ExecContext(ctx, `DELETE FROM mqtt_muted WHERE key = ?`, in.Key); err != nil {
		return nil, err
	}
	m.live.recount()
	return map[string]any{"key": in.Key, "muted": *in.Muted}, nil
}
