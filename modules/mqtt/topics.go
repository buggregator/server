package mqtt

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	usualTopics = 2000
	maxTopics   = 10_000 // of one answer
	maxFind     = 1000   // bytes of a text to look for

	// What is read at once. The database in memory has one connection, and who
	// writes waits for it.
	sliceRows  = 1000
	sliceBytes = 4 << 20
	// pageBytes ends a page of messages before its limit.
	pageBytes = 4 << 20

	namedOf    = 20   // messages whose fields are offered for a chart
	maxNumbers = 100  // of these fields
	maxPath    = 1000 // bytes of the name of a field; what is deeper is left out

	chartPoints = 600
	chartBytes  = 16 << 20 // of contents for one chart
	edgeTries   = 100      // messages before the period to find a value in
)

// find is a text to look for, as a pattern of LIKE, "" for none.
func find(q url.Values) (string, error) {
	v := strings.TrimSpace(q.Get("q"))
	if len(v) > maxFind {
		return "", inputError("q is too long")
	}
	if v == "" {
		return "", nil
	}
	return like(v), nil
}

func (m *Module) listTopics(r *http.Request, q url.Values) (any, error) {
	where, args := []string{`1 = 1`}, []any{}
	add := func(cond string, a ...any) { where, args = append(where, cond), append(args, a...) }
	n, err := number(q, "limit")
	if err != nil {
		return nil, err
	}
	limit := int(min(cmp.Or(n, usualTopics), maxTopics))
	order := q.Get("order")
	if order != "" && order != "name" && order != "loud" {
		return nil, inputError("order must be name or loud")
	}
	if v := strings.TrimSpace(q.Get("project")); v != "" {
		add(`t.project = ?`, v)
	}
	if v := q.Get("under"); v != "" { // as the filter v/# has it: with v itself
		add(`(t.name = ? OR (t.name >= ? AND t.name < ?))`, v, v+"/", v+"0") // 0 comes after /
	}
	v, err := find(q)
	if err != nil {
		return nil, err
	}
	if v != "" {
		add(`(t.name LIKE ? ESCAPE '\' OR t.last_start LIKE ? ESCAPE '\')`, v, v)
	}
	cond := strings.Join(where, " AND ")
	if order == "loud" {
		return m.loudTopics(r.Context(), cond, limit, args...)
	}
	// In slices too: all of them at once would hold up who writes.
	list, name, id := []map[string]any{}, "", int64(0)
	for len(list) <= limit {
		most := min(limit+1-len(list), sliceRows)
		part, err := m.topics(r.Context(), tickStart, cond+` AND (t.name, t.id) > (?, ?) ORDER BY t.name, t.id LIMIT ?`, append(slices.Clone(args), name, id, most)...)
		if err != nil {
			return nil, err
		}
		if list = append(list, part...); len(part) < most {
			break
		}
		last := part[most-1]
		name, id = last["name"].(string), last["id"].(int64)
	}
	total, more := len(list), len(list) > limit
	if more {
		list = list[:limit]
		if err := m.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mqtt_topics t WHERE `+cond, args...).Scan(&total); err != nil {
			return nil, err
		}
	}
	return map[string]any{"data": list, "meta": map[string]any{"total": total, "more": more}}, nil
}

// loudTopics are those with the most messages now.
func (m *Module) loudTopics(ctx context.Context, cond string, limit int, args ...any) (any, error) {
	ids, err := m.ids(ctx, `SELECT t.id FROM mqtt_topics t WHERE `+cond+` ORDER BY t.count DESC, t.name`, args...)
	if err != nil {
		return nil, err
	}
	m.live.loudest(false, ids)
	total := len(ids)
	ids = ids[:min(total, limit)]
	list := []map[string]any{}
	for some := range slices.Chunk(ids, sliceRows) {
		part, err := m.topics(ctx, tickStart, `t.id IN `+marks(len(some)), anys(some)...)
		if err != nil {
			return nil, err
		}
		list = append(list, part...)
	}
	return map[string]any{"data": inOrder(list, ids), "meta": map[string]any{"total": total, "more": total > limit}}, nil
}

func (m *Module) getTopic(r *http.Request, _ url.Values) (any, error) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	list, err := m.topics(ctx, maxStart, `t.id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, sql.ErrNoRows
	}
	senders := []any{}
	if err := m.query(ctx, func(rows *sql.Rows) error {
		var name, source sql.NullString
		var client sql.NullInt64
		var by string
		var count int
		err := rows.Scan(&client, &name, &source, &by, &count)
		senders = append(senders, map[string]any{"client": nullText(name), "client_id": nullInt(client), "source": nullText(source), "by": by, "count": count})
		return err
	}, `SELECT c.id, c.name, c.source, m.by, COUNT(*) FROM mqtt_messages m LEFT JOIN mqtt_clients c ON c.id = m.client_id
		WHERE m.topic_id = ? GROUP BY c.id, m.by ORDER BY COUNT(*) DESC, c.id`, id); err != nil {
		return nil, err
	}
	numbers := []string{}
	err = m.walk(ctx, id, math.MaxInt64, false, namedOf, func(lo, hi int64) (bool, error) {
		contents, err := m.contents(ctx, id, lo, hi)
		for _, c := range contents {
			c.values(func(field string, _ reading) bool {
				if !slices.Contains(numbers, field) {
					numbers = append(numbers, field)
				}
				return len(numbers) < maxNumbers
			})
		}
		return false, err
	})
	if err != nil {
		return nil, err
	}
	listeners, all, err := m.listenersOf(ctx, list[0]["name"].(string))
	return map[string]any{"topic": list[0], "senders": senders, "numbers": numbers, "listeners": listeners, "listeners_more": !all}, err
}

func nullText(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

// walk goes through the messages of a topic from a place on, to the older or
// the newer ones. f gets a slice as the first and the last n of it, and tells
// whether to go on. Between two slices the database is free for others.
func (m *Module) walk(ctx context.Context, topic, from int64, newer bool, most int, f func(lo, hi int64) (bool, error)) error {
	query := `SELECT n, MIN(size, ?) FROM mqtt_messages WHERE topic_id = ? AND n < ? ORDER BY n DESC LIMIT ?`
	if newer {
		query = `SELECT n, MIN(size, ?) FROM mqtt_messages WHERE topic_id = ? AND n > ? ORDER BY n LIMIT ?`
	}
	for {
		var first, last, bytes int64
		count, full := 0, false
		if err := m.query(ctx, func(rows *sql.Rows) error {
			var n, size int64
			if err := rows.Scan(&n, &size); err != nil || full {
				return err
			}
			if bytes += size; count > 0 && bytes > sliceBytes {
				full = true
				return nil
			}
			if count++; count == 1 {
				first = n
			}
			last = n
			return nil
		}, query, maxStored, topic, from, most); err != nil || count == 0 {
			return err
		}
		if on, err := f(min(first, last), max(first, last)); err != nil || !on {
			return err
		}
		from = last
	}
}

// messages reads messages with their contents; tail begins with the condition,
// about m, t and c.
func (m *Module) messages(ctx context.Context, tail string, args ...any) (list []map[string]any, bytes int, err error) {
	err = m.query(ctx, func(rows *sql.Rows) error {
		var id, topic, at, size int64
		var name, by, kind string
		var client sql.NullInt64
		var sender, source sql.NullString
		var qos, heard int
		var retain, sure bool
		var body sql.RawBytes
		if err := rows.Scan(&id, &topic, &name, &at, &client, &sender, &source, &by, &sure, &qos, &retain, &kind, &size, &heard, &body); err != nil {
			return err
		}
		bytes += len(body)
		out := content(body, size)
		maps.Copy(out, map[string]any{"id": id, "topic": name, "topic_id": topic, "at": stamp(time.UnixMilli(at)),
			"from": map[string]any{"client": nullText(sender), "client_id": nullInt(client), "source": nullText(source), "by": by, "sure": sure},
			"qos":  qos, "retain": retain, "kind": kind, "heard": heard})
		list = append(list, out)
		return nil
		// Who published is known. Of a will it is a guess sometimes, kept with the deliveries.
	}, `SELECT m.id, t.id, t.name, m.at, c.id, c.name, c.source, m.by, m.by != 'will' OR NOT EXISTS (SELECT 1 FROM mqtt_packets WHERE message_id = m.id AND sure = 0),
		m.qos, m.retain, m.kind, m.size, m.heard, m.body
		FROM mqtt_messages m JOIN mqtt_topics t ON t.id = m.topic_id LEFT JOIN mqtt_clients c ON c.id = m.client_id WHERE `+tail, args...)
	return list, bytes, err
}

func (m *Module) getMessage(r *http.Request, _ url.Values) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	list, _, err := m.messages(r.Context(), `m.id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, sql.ErrNoRows
	}
	return list[0], nil
}

func (m *Module) listMessages(r *http.Request, q url.Values) (any, error) {
	ctx := r.Context()
	topic, err := pathID(r)
	if err != nil {
		return nil, err
	}
	limit, err := pageLimit(q, 30)
	if err != nil {
		return nil, err
	}
	before, after, newer, err := cursors(q)
	if err != nil {
		return nil, err
	}
	text, err := find(q)
	if err != nil {
		return nil, err
	}
	var there int
	if err := m.db.QueryRowContext(ctx, `SELECT 1 FROM mqtt_topics WHERE id = ?`, topic).Scan(&there); err != nil {
		return nil, err
	}
	// The cursor is an id, the index has n. Both grow together.
	from, order := int64(math.MaxInt64), ` ORDER BY m.n DESC LIMIT ?`
	switch {
	case newer: // the oldest of the newer ones: no hole is left behind
		order = ` ORDER BY m.n LIMIT ?`
		err = m.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) FROM mqtt_messages WHERE topic_id = ? AND id <= ?`, topic, after).Scan(&from)
	case before != 0:
		err = m.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) + 1 FROM mqtt_messages WHERE topic_id = ? AND id < ?`, topic, before).Scan(&from)
	}
	if err != nil {
		return nil, err
	}
	cond, most := `m.topic_id = ? AND m.n BETWEEN ? AND ?`, limit+1
	if text != "" {
		cond, most = cond+` AND m.kind != 'bytes' AND CAST(m.body AS TEXT) LIKE ? ESCAPE '\'`, sliceRows
	}
	data, bytes, more := []map[string]any{}, 0, false
	err = m.walk(ctx, topic, from, newer, most, func(lo, hi int64) (bool, error) {
		left := limit - len(data)
		if bytes >= pageBytes {
			left = 0
		}
		args := []any{topic, lo, hi}
		if text != "" {
			args = append(args, text)
		}
		list, size, err := m.messages(ctx, cond+order, append(args, left+1)...) // one more tells that there is more
		if len(list) > left {
			list, more = list[:left], true
		}
		data, bytes = append(data, list...), bytes+size
		return !more, err
	})
	if err != nil {
		return nil, err
	}
	var next any
	if len(data) > 0 {
		next = data[len(data)-1]["id"]
	}
	if newer {
		slices.Reverse(data)
	}
	return map[string]any{"data": data, "meta": pageMeta(next, more)}, nil
}

// ranges are the periods of a chart.
var ranges = map[string]time.Duration{"1m": time.Minute, "": 5 * time.Minute, "5m": 5 * time.Minute, "15m": 15 * time.Minute, "1h": time.Hour}

// listNumbers is the chart of one topic, from the messages that are kept.
func (m *Module) listNumbers(r *http.Request, q url.Values) (any, error) {
	ctx := r.Context()
	topic, err := pathID(r)
	if err != nil {
		return nil, err
	}
	period, ok := ranges[q.Get("range")]
	if !ok {
		return nil, inputError("range must be 1m, 5m, 15m or 1h")
	}
	var name string
	if err := m.db.QueryRowContext(ctx, `SELECT name FROM mqtt_topics WHERE id = ?`, topic).Scan(&name); err != nil {
		return nil, err
	}
	until := time.Now()
	from := until.Add(-period)
	c := chart{field: q.Get("field"), from: from.UnixMilli(), step: int64(max(1, math.Ceil(period.Seconds()/chartPoints)))}
	if err := m.walk(ctx, topic, math.MaxInt64, false, sliceRows, func(lo, hi int64) (bool, error) {
		list, err := m.contents(ctx, topic, lo, hi)
		return c.add(list), err
	}); err != nil {
		return nil, err
	}
	if c.before == 0 && c.oldest != 0 { // the messages do not reach back to the start
		from = time.UnixMilli(c.oldest)
	}
	points, mode := c.points()
	return map[string]any{"from": stamp(from), "until": stamp(until), "step_s": c.step, "data": []any{map[string]any{
		"id": nil, "unit": nil, "mode": mode, "lines_more": 0, "lines": []any{map[string]any{"topic": name, "points": points}}}}}, nil
}
