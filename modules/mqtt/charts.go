package mqtt

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// The kinds of a chart.
const (
	chartValue = "value" // numbers in messages, a line a topic
	chartRate  = "rate"  // messages a second
	chartDelay = "delay" // ms until the broker has answered
)

// What the board takes is bounded by these alone, whatever is sent: so many
// lines with a row a step, for as long as steps are kept.
const (
	maxCharts = 20
	maxLines  = 10   // of a chart
	maxMore   = 1000 // topics without a line that are counted

	fineStep = 1 // s
	wideStep = 6 // one of an hour's 600 points
	fineTime = 20 * time.Minute
	wideTime = 2 * time.Hour

	trimEvery = time.Minute
)

// chartDef is a chart as the person has set it.
type chartDef struct {
	id, place           int64
	title, kind         string
	topic, field, party string // party is the name of the sender, "" for all
	mode                string
}

// counts tells whether both draw the same numbers.
func (d chartDef) counts(o chartDef) bool {
	return d.kind == o.kind && d.topic == o.topic && d.field == o.field && d.party == o.party
}

// pinned is a chart with its lines. One whose numbers are others is a new one.
type pinned struct {
	chartDef
	lines map[string]*line // by topic, "" for all together
	more  map[string]bool  // topics that would have one
	told  int              // how many of more are stored
}

type line struct {
	id    int64
	chart *pinned
	topic string
	last  int64 // unix second of the newest number
	gone  bool
}

// point is a step of a line.
type point struct {
	last, low, high float64
	n               int64
	word            string
}

// add puts a newer one into the same step.
func (p *point) add(q point, kind string) {
	if kind == chartDelay {
		p.last = (p.last*float64(p.n) + q.last*float64(q.n)) / float64(p.n+q.n)
	} else {
		p.last, p.word = q.last, q.word
	}
	p.low, p.high, p.n = min(p.low, q.low), max(p.high, q.high), p.n+q.n
}

type step struct{ size, at int64 }

// steps are the two that a second is in.
func steps(at int64) [2]step {
	return [2]step{{fineStep, at}, {wideStep, at / wideStep * wideStep}}
}

type pointKey struct {
	line *line
	step step
}

// board is the part of the recorder that fills the charts.
type board struct {
	charts   []*pinned
	version  int // of the list of charts
	lastLine int64
	stale    bool // a batch failed: the tables know better
	trimmed  time.Time
}

// boardChanges are not in the tables yet. Those of a batch that failed are lost,
// as its messages are.
type boardChanges struct {
	lines     map[*line]bool
	points    map[pointKey]*point
	filled    []*history
	goneLines []int64
}

// history is what the kept messages have for a line that begins.
type history struct {
	line   *line
	topic  string
	last   int64
	fine   int64 // the short steps begin here
	points map[step]*point
}

// add wants the older ones first.
func (h *history) add(at int64, v point, kind string) {
	for _, s := range steps(at) {
		if s.size == fineStep && at < h.fine {
			continue
		}
		if p := h.points[s]; p != nil {
			p.add(v, kind)
		} else {
			h.points[s] = new(v)
		}
	}
	h.last = max(h.last, at)
}

// boardOp is a change of the board that the writer makes between two packets.
// An error for the person comes before anything is changed. err is there when
// the queue is flushed.
type boardOp struct {
	do  func(*recorder) error
	err error
}

// forPerson tells an error of an answer from one of the database.
func forPerson(err error) bool {
	var bad inputError
	var not *notSent
	return errors.As(err, &bad) || errors.As(err, &not) || errors.Is(err, sql.ErrNoRows)
}

// matches tells whether a topic is among those of a filter.
func matches(filter, topic string) bool {
	if strings.HasPrefix(topic, "$") && !strings.HasPrefix(filter, "$") {
		return false // $SYS/… is not in #
	}
	for {
		f, restF, moreF := strings.Cut(filter, "/")
		if f == "#" {
			return true
		}
		t, restT, moreT := strings.Cut(topic, "/")
		if f != "+" && f != t {
			return false
		}
		if !moreT {
			return !moreF || restF == "#" // a/# has a itself
		}
		if !moreF {
			return false
		}
		filter, topic = restF, restT
	}
}

// chartsOf are the charts that messages of a topic are drawn on.
func (r *recorder) chartsOf(t *topic) []*pinned {
	if t.board != r.version {
		t.board, t.charts = r.version, nil
		for _, p := range r.charts {
			if p.kind != chartDelay && (p.topic == "" || matches(p.topic, t.name)) {
				t.charts = append(t.charts, p)
			}
		}
	}
	return t.charts
}

// draw puts a message on the charts.
func (r *recorder) draw(m *message) {
	var open []*pinned // that look for a number
	at := m.at.Unix()
	for _, p := range r.chartsOf(m.topic) {
		switch {
		case p.party != "" && p.party != m.sender():
		case p.kind == chartRate:
			name := m.topic.name
			if p.topic == "" {
				name = ""
			}
			r.plot(p, name, at, point{n: 1})
		case p.wants(m.topic.name, at):
			open = append(open, p)
		}
	}
	if len(open) == 0 || m.size > maxStored || m.size != int64(len(m.body)) {
		return
	}
	if m.kind != "json" && m.kind != "number" && m.kind != "word" {
		return
	}
	kept{kind: m.kind, body: m.body}.values(func(field string, v reading) bool {
		open = slices.DeleteFunc(open, func(p *pinned) bool {
			if p.field != field {
				return false
			}
			r.plot(p, m.topic.name, at, point{v.v, v.v, v.v, 1, v.word})
			return true
		})
		return len(open) > 0
	})
}

// drawDelay does the same with an answer of the broker.
func (r *recorder) drawDelay(c *client, at time.Time, took time.Duration) {
	ms := inMs(took.Microseconds())
	for _, p := range r.charts {
		if p.kind == chartDelay && (p.party == "" || p.party == c.name) {
			r.plot(p, "", at.Unix(), point{last: ms, low: ms, high: ms, n: 1})
		}
	}
}

// silent is the line that got no number for the longest time.
func (p *pinned) silent() (l *line) {
	for _, o := range p.lines {
		if l == nil || o.last < l.last {
			l = o
		}
	}
	return l
}

// outdated tells whether a line may give its place to another.
func (l *line) outdated(at int64) bool { return l.last < at-int64(wideTime.Seconds()) }

// wants tells whether a number of this topic would change anything: to look for
// one takes time.
func (p *pinned) wants(topic string, at int64) bool {
	return p.lines[topic] != nil || len(p.lines) < maxLines || !p.more[topic] && len(p.more) < maxMore || p.silent().outdated(at)
}

// line finds the line of a topic or begins one, nil: there are too many.
func (r *recorder) line(p *pinned, topic string, at int64) *line {
	if l := p.lines[topic]; l != nil {
		return l
	}
	if len(p.lines) >= maxLines {
		old := p.silent()
		if !old.outdated(at) {
			if len(p.more) < maxMore {
				p.more[topic] = true
			}
			return nil
		}
		r.dropLine(old)
	}
	r.lastLine++
	l := &line{id: r.lastLine, chart: p, topic: topic}
	p.lines[topic] = l
	delete(p.more, topic)
	return l
}

func (r *recorder) dropLine(l *line) {
	l.gone = true
	delete(l.chart.lines, l.topic)
	r.goneLines = append(r.goneLines, l.id)
}

func (r *recorder) plot(p *pinned, topic string, at int64, v point) {
	l := r.line(p, topic, at)
	if l == nil {
		return
	}
	if r.points == nil {
		r.points = map[pointKey]*point{}
	}
	for _, s := range steps(at) {
		if q := r.points[pointKey{l, s}]; q != nil {
			q.add(v, p.kind)
		} else {
			r.points[pointKey{l, s}] = new(v)
		}
	}
	r.heardOf(l, at)
}

// heardOf notes that a line has a number of this time.
func (r *recorder) heardOf(l *line, at int64) {
	if r.lines == nil {
		r.lines = map[*line]bool{}
	}
	l.last = max(l.last, at)
	r.lines[l] = true
}

// fill adds what the kept messages had when the chart was pinned.
func (r *recorder) fill(p *pinned, list []*history) {
	if !slices.Contains(r.charts, p) {
		return // it was changed or deleted meanwhile
	}
	for _, h := range list {
		if h.line = r.line(p, h.topic, h.last); h.line != nil {
			r.filled = append(r.filled, h)
			r.heardOf(h.line, h.last)
		}
	}
}

// pin puts a chart on the board. was is the one it replaces, or nil.
func (r *recorder) pin(d chartDef, was *pinned) *pinned {
	p := &pinned{chartDef: d, lines: map[string]*line{}, more: map[string]bool{}, told: -1}
	if was != nil {
		r.unpin(was)
	}
	r.charts = append(r.charts, p)
	r.version++
	return p
}

func (r *recorder) unpin(p *pinned) {
	for _, l := range p.lines {
		r.dropLine(l)
	}
	r.charts = slices.DeleteFunc(r.charts, func(o *pinned) bool { return o == p })
	r.version++
}

func (r *recorder) chart(id int64) *pinned {
	for _, p := range r.charts {
		if p.id == id {
			return p
		}
	}
	return nil
}

// emptyBoard forgets all numbers. The charts are the person's work and stay.
func (r *recorder) emptyBoard() {
	for _, p := range r.charts {
		p.lines, p.more = map[string]*line{}, map[string]bool{}
	}
}

// dropSilentLines deletes the lines without a number since a time.
func (r *recorder) dropSilentLines(before time.Time) {
	for _, p := range r.charts {
		for _, l := range p.lines {
			if l.last < before.Unix() {
				r.dropLine(l)
			}
		}
	}
}

// querier is a database or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadBoard reads charts and lines.
func (r *recorder) loadBoard(ctx context.Context, db querier) error {
	r.charts, r.version = nil, r.version+1
	if err := each(ctx, db, `SELECT `+chartColumns+` FROM mqtt_charts WHERE id > ?`, 0, func(rows *sql.Rows) error {
		p := &pinned{lines: map[string]*line{}, more: map[string]bool{}, told: -1}
		r.charts = append(r.charts, p)
		return rows.Scan(p.columns()...)
	}); err != nil {
		return err
	}
	err := each(ctx, db, `SELECT id, chart_id, topic, last_at FROM mqtt_lines WHERE id > ?`, 0, func(rows *sql.Rows) error {
		l, chart := &line{}, int64(0)
		if err := rows.Scan(&l.id, &chart, &l.topic, &l.last); err != nil {
			return err
		}
		r.lastLine = max(r.lastLine, l.id)
		if l.chart = r.chart(chart); l.chart != nil {
			l.chart.lines[l.topic] = l
		}
		return nil
	})
	if slices.Contains(r.cleared, "") || slices.Contains(r.cleared, r.project) {
		r.emptyBoard() // about to be deleted
	}
	r.stale = err != nil
	return err
}

const chartColumns = `id, place, title, kind, topic, field, client, mode`

func (d *chartDef) columns() []any {
	return []any{&d.id, &d.place, &d.title, &d.kind, &d.topic, &d.field, &d.party, &d.mode}
}

const addPoint = `INSERT INTO mqtt_points (line_id, step, at, last, low, high, n, word) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT DO UPDATE SET low = MIN(low, excluded.low), high = MAX(high, excluded.high), n = n + excluded.n`

var (
	addOlder   = addPoint
	addNewer   = addPoint + `, last = excluded.last, word = excluded.word`
	addAverage = addPoint + `, last = (last * n + excluded.last * excluded.n) / (n + excluded.n)`
)

// saveBoard writes what the batch has changed.
func (r *recorder) saveBoard(s *statements) {
	for _, id := range r.goneLines {
		s.exec(`DELETE FROM mqtt_points WHERE line_id = ?`, id)
		s.exec(`DELETE FROM mqtt_lines WHERE id = ?`, id)
	}
	for l := range r.lines {
		if !l.gone {
			s.exec(`INSERT INTO mqtt_lines (id, chart_id, topic, last_at) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET last_at = excluded.last_at`,
				l.id, l.chart.id, l.topic, l.last)
		}
	}
	add := func(l *line, at step, p *point, query string) {
		if l.gone {
			return
		}
		if l.chart.kind == chartDelay {
			query = addAverage
		}
		s.exec(query, l.id, at.size, at.at, p.last, p.low, p.high, p.n, p.word)
	}
	for _, h := range r.filled {
		for at, p := range h.points {
			add(h.line, at, p, addOlder)
		}
	}
	for key, p := range r.points {
		add(key.line, key.step, p, addNewer)
	}
	for _, p := range r.charts {
		if p.told != len(p.more) {
			p.told = len(p.more)
			s.exec(`UPDATE mqtt_charts SET more = ? WHERE id = ?`, p.told, p.id)
		}
	}
	r.trimBoard(s, time.Now())
}

// trimBoard deletes old steps, all but the last one of a line: a switch may say
// nothing for hours and still be on.
func (r *recorder) trimBoard(s *statements, now time.Time) {
	if now.Sub(r.trimmed) < trimEvery {
		return
	}
	r.trimmed = now
	for _, p := range r.charts {
		for _, l := range p.lines {
			const old = `DELETE FROM mqtt_points WHERE line_id = ? AND step = ? AND at < ?`
			s.exec(old, l.id, fineStep, now.Add(-fineTime).Unix())
			s.exec(old, l.id, wideStep, min(now.Add(-wideTime).Unix(), l.last/wideStep*wideStep))
		}
	}
}

// The kept messages that a new chart is filled from.
const (
	fillTopics = 200      // that are looked into
	fillBytes  = 32 << 20 // of contents
	fillSlice  = 5 * time.Minute
)

// pinning is where the writer was when it pinned a chart: what comes later is
// on it already.
type pinning struct {
	lastMessage, lastPacket int64
	now                     time.Time
	clears                  int
	caps                    caps
}

// histories reads what the kept messages have for a chart.
func (m *Module) histories(ctx context.Context, d chartDef, pin pinning) ([]*history, error) {
	now := pin.now
	since := now.Add(-wideTime)
	party := int64(0)
	if d.party != "" {
		err := m.db.QueryRowContext(ctx, `SELECT id FROM mqtt_clients WHERE project = ? AND name = ?`, m.cfg.Project, d.party).Scan(&party)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if d.kind != chartValue && d.topic == "" {
		h, err := m.historyOfAll(ctx, d.kind, party, pin)
		if err != nil || len(h.points) == 0 {
			return nil, err
		}
		return []*history{h}, nil
	}

	type candidate struct {
		id   int64
		name string
	}
	var topics []candidate
	if err := m.query(ctx, func(rows *sql.Rows) error {
		var c candidate
		err := rows.Scan(&c.id, &c.name)
		if matches(d.topic, c.name) {
			topics = append(topics, c)
		}
		return err
	}, `SELECT id, name FROM mqtt_topics WHERE project = ? ORDER BY last_at DESC, id DESC`, m.cfg.Project); err != nil {
		return nil, err
	}
	var list []*history
	bytes := 0
	for _, t := range topics[:min(len(topics), fillTopics)] {
		if bytes > fillBytes {
			break
		}
		h := &history{topic: t.name, fine: now.Add(-fineTime).Unix(), points: map[step]*point{}}
		var err error
		if d.kind == chartRate {
			err = m.counts(ctx, h, chartRate, `SELECT at / 1000, 0, 0, 0, COUNT(*) FROM mqtt_messages
				WHERE topic_id = ? AND n > 0 AND id <= ? AND at >= ? AND ? IN (0, client_id) GROUP BY 1 ORDER BY 1`, t.id, pin.lastMessage, since.UnixMilli(), party)
			if err == nil {
				err = m.cutPart(ctx, h, kindMessages, t.id, pin.caps.messages)
			}
		} else {
			c := chart{field: d.field, from: since.UnixMilli(), step: fineStep}
			most, full := sliceRows, len(list) >= maxLines
			if full { // it is only counted as one without a line
				most = namedOf
			}
			err = m.walk(ctx, t.id, maxN, false, most, func(lo, hi int64) (bool, error) {
				part, err := m.contents(ctx, t.id, lo, hi)
				part = slices.DeleteFunc(part, func(k kept) bool { return k.id > pin.lastMessage || party != 0 && k.client != party })
				return c.add(part) && !full, err
			})
			bytes += c.bytes
			if c.edge != nil {
				c.list = append(c.list, *c.edge)
			}
			slices.Reverse(c.list)
			slices.SortStableFunc(c.list, func(a, b sample) int { return cmp.Compare(a.at, b.at) })
			for _, s := range c.list {
				h.add(s.at/1000, point{s.v, s.v, s.v, 1, s.word}, chartValue)
			}
		}
		if err != nil {
			return nil, err
		}
		if len(h.points) > 0 {
			list = append(list, h)
		}
	}
	return list, nil
}

// historyOfAll counts messages, or the delays of their answers, of all topics
// together. All clients are read in slices of time: who writes waits for each.
func (m *Module) historyOfAll(ctx context.Context, kind string, party int64, pin pinning) (*history, error) {
	now, lastMessage, lastPacket := pin.now, pin.lastMessage, pin.lastPacket
	since := now.Add(-wideTime)
	h := &history{fine: now.Add(-fineTime).Unix(), points: map[step]*point{}}
	const delays = `SELECT (at * 1000 + ack_us) / 1000000, AVG(ack_us) / 1000.0, MIN(ack_us) / 1000.0, MAX(ack_us) / 1000.0, COUNT(*) FROM mqtt_packets
		WHERE dir = 'up' AND ack_us IS NOT NULL AND id <= ? AND at * 1000 + ack_us <= ?`
	const order = ` GROUP BY 1 ORDER BY 1`
	if party != 0 {
		if kind == chartRate {
			if err := m.counts(ctx, h, kind, `SELECT at / 1000, 0, 0, 0, COUNT(DISTINCT message_id) FROM mqtt_packets
				WHERE client_id = ? AND n > 0 AND type = 'PUBLISH' AND dir = 'up' AND message_id IS NOT NULL AND again = 0 AND id <= ? AND +at >= ?`+order, party, lastPacket, since.UnixMilli()); err != nil {
				return nil, err
			}
			return h, m.cutPart(ctx, h, kindPackets, party, pin.caps.packets)
		}
		return h, m.counts(ctx, h, kind, delays+` AND client_id = ? AND n > 0 AND +at >= ?`+order, lastPacket, now.UnixMicro(), party, since.UnixMilli())
	}
	// A slice more than up to now: what came while the writer was busy is told by its id.
	for from := since; !from.After(now); from = from.Add(fillSlice) {
		to := from.Add(fillSlice).UnixMilli()
		var err error
		if kind == chartRate {
			err = m.counts(ctx, h, kind, `SELECT at / 1000, 0, 0, 0, COUNT(*) FROM mqtt_messages WHERE at >= ? AND at < ? AND id <= ?
				AND +topic_id IN (SELECT id FROM mqtt_topics)`+order, from.UnixMilli(), to, lastMessage)
		} else {
			err = m.counts(ctx, h, kind, delays+` AND at >= ? AND at < ? AND +client_id IN (SELECT id FROM mqtt_clients)`+order, lastPacket, now.UnixMicro(), from.UnixMilli(), to)
		}
		if err != nil {
			return nil, err
		}
	}
	if kind == chartRate {
		return h, m.cutUneven(ctx, h, kindMessages, pin.caps.topics, pin.caps.messages)
	}
	return h, m.cutUneven(ctx, h, kindPackets, pin.caps.clients, pin.caps.packets)
}

// wholeSteps is how far a history that lacks its beginning is cut: to the start
// of a step of any size.
const wholeSteps = secondly * wideStep

// cut drops what is before a time, in ms, and the step that it is in.
func (h *history) cut(before int64) {
	if before == 0 {
		return
	}
	from := (before/1000/wholeSteps + 1) * wholeSteps
	maps.DeleteFunc(h.points, func(s step, _ *point) bool { return s.at < from })
}

// cutPart leaves out the step in which the rows of a topic or a client begin,
// when it has as many as are kept of one: older ones are deleted.
func (m *Module) cutPart(ctx context.Context, h *history, k kind, owner int64, kept int) error {
	var first, last, at int64
	t := tables[k]
	err := m.db.QueryRowContext(ctx, `SELECT n, at, (SELECT MAX(n) FROM `+t.name+` WHERE `+t.owner+` = ?) FROM `+t.name+` WHERE `+t.owner+` = ? ORDER BY n LIMIT 1`, owner, owner).
		Scan(&first, &at, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if first > 1 && last-first+1 >= int64(kept) {
		h.cut(at)
	}
	return err
}

// cutUneven has a history of all begin where the rows of every topic, or client,
// are still there: a busy one keeps its newest only, a quiet one all. What goes by
// age or size goes for all up to one time, so only the first step lacks a part. It
// is asked after the rows were read, since more may have gone meanwhile. With as many
// owners as are kept, others went with all their rows, the longest silent first.
func (m *Module) cutUneven(ctx context.Context, h *history, k kind, most, kept int) error {
	owners, used := "mqtt_clients", "last_at"
	if k == kindMessages {
		owners, used = "mqtt_topics", "used_at"
	}
	rows, newest := tables[k], "packets"
	if k == kindMessages {
		newest = "count"
	}
	var begins, first, silent sql.NullInt64
	var count int
	err := m.db.QueryRowContext(ctx, `SELECT MAX(CASE WHEN f.n > 1 AND o.`+newest+` - f.n + 1 >= ? THEN f.at END), CASE WHEN MAX(f.n) > 1 THEN MIN(f.at) END,
		COUNT(*), MIN(o.`+used+`) FROM `+owners+` o LEFT JOIN `+rows.name+` f ON f.`+rows.owner+` = o.id
		AND f.n = (SELECT MIN(n) FROM `+rows.name+` WHERE `+rows.owner+` = o.id)`, kept).Scan(&begins, &first, &count, &silent)
	h.cut(max(begins.Int64, first.Int64))
	if count >= most {
		h.cut(silent.Int64)
	}
	return err
}

// counts adds rows of a second, its average, smallest and largest, and how many.
func (m *Module) counts(ctx context.Context, h *history, kind, query string, args ...any) error {
	return m.query(ctx, func(rows *sql.Rows) error {
		var at int64
		var p point
		err := rows.Scan(&at, &p.last, &p.low, &p.high, &p.n)
		h.add(at, p, kind)
		return err
	}, query, args...)
}
