package mqtt

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxN     = math.MaxInt64
	maxTitle = 200  // characters
	maxName  = 1000 // bytes of a filter and of the name of a client: clean cuts them there
	secondly = 5    // s of a point of a rate in short periods: fewer would be nothing but spikes
	// settled is how long after its end a step of a rate is shown: its last
	// messages may not be stored before.
	settled  = time.Second
	fillTime = 20 * time.Second
)

// chartInput is a chart as it is sent. What is not given stays as it is.
type chartInput struct {
	Title  *string `json:"title"`
	Kind   *string `json:"kind"`
	Topic  *string `json:"topic"`
	Field  *string `json:"field"`
	Client *string `json:"client"`
	Mode   *string `json:"mode"`
	Place  *int64  `json:"place"`
}

// into puts it over a chart and checks the whole.
func (in chartInput) into(d *chartDef) error {
	set := func(to, from *string) {
		if from != nil {
			*to = strings.TrimSpace(*from)
		}
	}
	set(&d.title, in.Title)
	set(&d.kind, in.Kind)
	set(&d.mode, in.Mode)
	for to, from := range map[*string]*string{&d.topic: in.Topic, &d.field: in.Field, &d.party: in.Client} {
		if from != nil { // spaces belong to the name
			*to = *from
		}
	}
	if in.Place != nil {
		d.place = *in.Place
	}
	switch {
	case d.kind != chartValue && d.kind != chartRate && d.kind != chartDelay:
		return inputError("kind must be value, rate or delay")
	case d.mode != "auto" && d.mode != "line" && d.mode != "step":
		return inputError("mode must be auto, line or step")
	case utf8.RuneCountInString(d.title) > maxTitle:
		return inputError("title is too long")
	case len(d.topic) > maxName, len(d.field) > maxPath, len(d.party) > maxName:
		return inputError("topic, field and client have 1000 bytes at most")
	case d.kind == chartValue && d.topic == "":
		return inputError("a chart of values needs a topic")
	case d.kind != chartValue && d.field != "":
		return inputError("only a chart of values has a field")
	case d.kind == chartDelay && d.topic != "":
		return inputError("a chart of delays has no topic")
	}
	return checkFilter(d.topic)
}

// checkFilter refuses a topic with + or # where they mean nothing.
func checkFilter(topic string) error {
	parts := strings.Split(topic, "/")
	for i, p := range parts {
		if strings.ContainsAny(p, "+#") && (len(p) > 1 || p == "#" && i < len(parts)-1) {
			return inputError("in a topic + stands for one whole level, and # for all at the end")
		}
	}
	return nil
}

func (d chartDef) json() map[string]any {
	field := any(nil)
	if d.kind == chartValue {
		field = d.field
	}
	return map[string]any{"id": d.id, "title": orNull(d.title), "kind": d.kind, "topic": orNull(d.topic), "field": field,
		"client": orNull(d.party), "mode": d.mode, "place": d.place}
}

func (m *Module) listCharts(r *http.Request, _ url.Values) (any, error) {
	list := []any{}
	err := m.query(r.Context(), func(rows *sql.Rows) error {
		var d chartDef
		err := rows.Scan(d.columns()...)
		list = append(list, d.json())
		return err
	}, `SELECT `+chartColumns+` FROM mqtt_charts ORDER BY place, id`)
	return map[string]any{"data": list, "meta": map[string]any{"max": maxCharts}}, err
}

// change has the writer change the board, and returns when it is stored.
func (m *Module) change(do func(*recorder) error) error {
	op := &boardOp{do: do}
	if !m.queue.Put(frame{at: time.Now(), board: op}, 0, true) {
		return errors.New("nothing is changed: too much waits to be stored, try again")
	}
	m.queue.Flush()
	return op.err
}

func (m *Module) addChart(r *http.Request, _ url.Values) (any, error) {
	return m.setChart(r, 0)
}

func (m *Module) putChart(r *http.Request, _ url.Values) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	return m.setChart(r, id)
}

// setChart changes a chart, or adds one for the id 0. One with other numbers is
// filled from the messages that are kept.
func (m *Module) setChart(r *http.Request, id int64) (any, error) {
	var in chartInput
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	m.filling.Lock() // one at a time: it takes memory
	defer m.filling.Unlock()
	// Who asked may leave: what is stored is filled all the same.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), fillTime)
	defer cancel()

	var p *pinned // nil: its numbers are the same
	var def chartDef
	pin := pinning{now: time.Now()} // answers that wait for the writer are later than that, and not read
	if err := m.change(func(r *recorder) error {
		def = chartDef{kind: chartValue, mode: "auto"}
		was := r.chart(id)
		switch {
		case id != 0 && was == nil:
			return sql.ErrNoRows
		case was != nil:
			def = was.chartDef
		case len(r.charts) >= maxCharts:
			return &notSent{http.StatusConflict, "too_many", "the board is full: " + strconv.Itoa(maxCharts) + " charts are the most"}
		default:
			for _, o := range r.charts {
				def.place = max(def.place, o.place+1)
			}
		}
		if err := in.into(&def); err != nil {
			return err
		}
		if was == nil {
			if err := r.tx.QueryRow(`INSERT INTO mqtt_charts (place, kind) VALUES (?, ?) RETURNING id`, def.place, def.kind).Scan(&def.id); err != nil {
				return errors.Join(errBoard, err)
			}
		}
		if _, err := r.tx.Exec(`UPDATE mqtt_charts SET place = ?, title = ?, kind = ?, topic = ?, field = ?, client = ?, mode = ? WHERE id = ?`,
			append(def.columns()[1:], def.id)...); err != nil {
			return errors.Join(errBoard, err)
		}
		if was != nil && was.counts(def) {
			was.chartDef = def
			return nil
		}
		p = r.pin(def, was)
		pin.lastMessage, pin.lastPacket, pin.clears, pin.caps = r.lastMessage, r.lastPacket, r.clears, r.caps
		return nil
	}); err != nil {
		return nil, err
	}
	if p != nil {
		list, err := m.histories(ctx, def, pin)
		if err == nil && len(list) > 0 {
			err = m.change(func(r *recorder) error {
				if r.clears == pin.clears { // else the messages are deleted by now
					r.fill(p, list)
				}
				return nil
			})
		}
		if err != nil { // it is on the board, and goes on with what comes
			slog.Warn("mqtt: a chart is not filled from the kept messages", "chart", def.id, "err", err)
		}
	}
	m.live.boardChanged()
	return def.json(), nil
}

func (m *Module) deleteChart(r *http.Request, _ url.Values) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	if err := m.change(func(r *recorder) error {
		p := r.chart(id)
		if p == nil {
			return sql.ErrNoRows
		}
		if _, err := r.tx.Exec(`DELETE FROM mqtt_charts WHERE id = ?`, id); err != nil {
			return errors.Join(errBoard, err)
		}
		r.unpin(p)
		return nil
	}); err != nil {
		return nil, err
	}
	m.live.boardChanged()
	return map[string]any{"status": true}, nil
}

var errBoard = errors.New("the board is not changed")

// boardData are the points of many charts over one period.
func (m *Module) boardData(r *http.Request, q url.Values) (any, error) {
	ctx := r.Context()
	period, ok := ranges[q.Get("range")]
	if !ok {
		return nil, inputError("range must be 1m, 5m, 15m or 1h")
	}
	now := time.Now()
	until := now
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, inputError("until must be a time as 2006-01-02T15:04:05Z")
		}
		if t.Before(now) {
			until = t
		}
	}
	var ids []int64
	if v := q.Get("ids"); v != "" {
		for _, s := range strings.Split(v, ",") {
			id, err := strconv.ParseInt(s, 10, 64)
			if err != nil || len(ids) == maxCharts {
				return nil, inputError("ids are up to " + strconv.Itoa(maxCharts) + " numbers with commas between them")
			}
			ids = append(ids, id)
		}
	}

	type chartLine struct {
		id    int64
		topic string
	}
	type item struct {
		chartDef
		more  int
		lines []chartLine
	}
	var charts []*item
	if err := m.query(ctx, func(rows *sql.Rows) error {
		c := &item{}
		err := rows.Scan(append(c.columns(), &c.more)...)
		if ids == nil || slices.Contains(ids, c.id) {
			charts = append(charts, c)
		}
		return err
	}, `SELECT `+chartColumns+`, more FROM mqtt_charts ORDER BY place, id`); err != nil {
		return nil, err
	}
	if err := m.query(ctx, func(rows *sql.Rows) error {
		var l chartLine
		var chart int64
		err := rows.Scan(&l.id, &chart, &l.topic)
		for _, c := range charts {
			if c.id == chart {
				c.lines = append(c.lines, l)
			}
		}
		return err
	}, `SELECT id, chart_id, topic FROM mqtt_lines ORDER BY topic`); err != nil {
		return nil, err
	}

	s := newSpan(until.Add(-period), until, now)
	data := []any{}
	for _, c := range charts {
		lines, words := []any{}, false
		for _, l := range c.lines {
			points, word, err := m.points(ctx, l.id, c.kind, s)
			if err != nil {
				return nil, err
			}
			words = words || word
			lines = append(lines, map[string]any{"topic": orNull(l.topic), "points": points})
		}
		mode := c.mode
		if mode == "auto" {
			if mode = "line"; words {
				mode = "step"
			}
		}
		data = append(data, map[string]any{"id": c.id, "unit": units[c.kind], "mode": mode, "step_s": s.stepOf(c.kind), "lines_more": c.more, "lines": lines})
	}
	return map[string]any{"from": stamp(s.from), "until": stamp(until), "step_s": s.step, "data": data}, nil
}

var units = map[string]any{chartValue: nil, chartRate: "per_second", chartDelay: "ms"}

// span is a period and the steps it is drawn in.
type span struct {
	from, until time.Time
	first, last int64 // seconds in it
	settled     int64 // the last second whose messages are all stored
	base        int64 // size of the steps that are read: the short ones are not kept for long
	step        int64 // and of those drawn
}

func newSpan(from, until, now time.Time) span {
	s := span{from: from, until: until, base: fineStep, last: until.Unix(), settled: min(until.Unix(), now.Add(-settled).Unix())}
	if s.first = from.Unix(); from.Nanosecond() > 0 {
		s.first++
	}
	s.step = int64(math.Ceil(until.Sub(from).Seconds() / chartPoints))
	if s.step >= wideStep || from.Before(now.Add(-fineTime)) {
		s.base, s.step = wideStep, wideStep
	}
	return s
}

func (s span) stepOf(kind string) int64 {
	if kind == chartRate && s.base == fineStep {
		return secondly
	}
	return s.step
}

// points are [unix second, last, smallest, largest, word], as of chart.
func (m *Module) points(ctx context.Context, line int64, kind string, s span) (list [][5]any, words bool, err error) {
	list = [][5]any{}
	size := s.stepOf(kind)
	var starts []int64
	sums := map[int64]*point{}
	first := s.first
	if kind == chartRate { // whole steps only
		first = (s.first + size - 1) / size * size
	}
	if err := m.query(ctx, func(rows *sql.Rows) error {
		var at int64
		var p point
		if err := rows.Scan(&at, &p.last, &p.low, &p.high, &p.n, &p.word); err != nil {
			return err
		}
		at = at / size * size
		if q := sums[at]; q != nil {
			q.add(p, kind)
		} else {
			sums[at], starts = &p, append(starts, at)
		}
		return nil
	}, `SELECT at, last, low, high, n, word FROM mqtt_points WHERE line_id = ? AND step = ? AND at BETWEEN ? AND ? ORDER BY at`, line, s.base, first, s.last); err != nil {
		return nil, false, err
	}

	if kind == chartRate {
		// Silence is 0, but only since something is known.
		var known sql.NullInt64
		if err := m.db.QueryRowContext(ctx, `SELECT MIN(at) FROM mqtt_points WHERE line_id = ? AND step = ?`, line, wideStep).Scan(&known); err != nil || !known.Valid {
			return list, false, err
		}
		if known.Int64 >= first {
			if len(starts) == 0 {
				return list, false, nil
			}
			first = starts[0]
		}
		for at := first; at+size <= s.settled; at += size {
			n := int64(0)
			if p := sums[at]; p != nil {
				n = p.n
			}
			v := thousandths(float64(n) / float64(size))
			list = append(list, [5]any{at, v, v, v, nil})
		}
		return list, false, nil
	}

	add := func(at int64, p *point) {
		var word any
		if p.word != "" {
			word, words = p.word, true
		}
		list = append(list, [5]any{at, p.last, p.low, p.high, word})
	}
	if kind == chartValue && (len(starts) == 0 || starts[0] > s.first) {
		at, p, err := m.edge(ctx, line, s)
		if err != nil {
			return nil, false, err
		}
		if p != nil {
			add(at, p)
		}
	}
	for _, at := range starts {
		if kind == chartDelay {
			sums[at].last = thousandths(sums[at].last) // an average
		}
		add(at, sums[at])
	}
	return list, words, nil
}

func thousandths(v float64) float64 { return math.Round(v*1000) / 1000 }

// edge is the last value before a period: with it a line begins at the edge.
func (m *Module) edge(ctx context.Context, line int64, s span) (at int64, p *point, err error) {
	for _, size := range []int64{fineStep, wideStep} {
		if size < s.base {
			continue
		}
		p = &point{}
		err = m.db.QueryRowContext(ctx, `SELECT at, last, word FROM mqtt_points WHERE line_id = ? AND step = ? AND at < ? ORDER BY at DESC LIMIT 1`,
			line, size, s.first-(size-s.base)).Scan(&at, &p.last, &p.word)
		if !errors.Is(err, sql.ErrNoRows) {
			p.low, p.high = p.last, p.last
			return at, p, err
		}
	}
	return 0, nil, nil
}
