package mqtt

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// reading is a value for a chart.
type reading struct {
	v    float64
	word string // what was written, when it is no number
}

// words that are drawn as 1 and 0.
var words = map[string]float64{"on": 1, "true": 1, "open": 1, "online": 1, "off": 0, "false": 0, "closed": 0, "offline": 0}

func read(text string) (reading, bool) {
	text = strings.TrimSpace(text)
	if v, ok := words[strings.ToLower(text)]; ok {
		return reading{v, text}, true
	}
	v, ok := parseNumber(text)
	return reading{v: v}, ok
}

// kept is the content of a message, as far as a chart needs it: without one
// that has no numbers, or was cut.
type kept struct {
	id, client int64 // client 0: the sender is not known

	at   int64
	kind string
	body []byte
}

// contents reads a slice of the messages of a topic, the newest first.
func (m *Module) contents(ctx context.Context, topic, lo, hi int64) (list []kept, err error) {
	err = m.query(ctx, func(rows *sql.Rows) error {
		var k kept
		err := rows.Scan(&k.id, &k.client, &k.at, &k.kind, &k.body)
		list = append(list, k)
		return err
	}, `SELECT id, COALESCE(client_id, 0), at, kind, CASE WHEN kind IN ('json', 'number', 'word') AND size <= ? THEN body END FROM mqtt_messages
		WHERE topic_id = ? AND n BETWEEN ? AND ? ORDER BY n DESC`, maxStored, topic, lo, hi)
	return list, err
}

// values calls f for each value of a content until it returns false: with the
// path of its field, the names joined by dots, or "" when the content is the
// value. Lists are left out, and what is very deep.
func (k kept) values(f func(field string, v reading) bool) {
	if k.kind != "json" {
		if v, ok := read(string(k.body)); ok {
			f("", v)
		}
		return
	}
	d := json.NewDecoder(bytes.NewReader(k.body))
	d.UseNumber()
	// value reads one value, and skips it when it is none for a chart. false:
	// that is all.
	var value func(path string, skip bool) bool
	value = func(path string, skip bool) bool {
		t, err := d.Token()
		if err != nil {
			return false
		}
		var text string
		switch t := t.(type) {
		case json.Delim:
			for d.More() {
				child, skip := path, skip || t == '['
				if t == '{' {
					key, err := d.Token()
					if err != nil {
						return false
					}
					name, _ := key.(string)
					if skip = skip || len(path)+len(name) > maxPath; skip {
						child = ""
					} else if child = name; path != "" {
						child = path + "." + name
					}
				}
				if !value(child, skip) {
					return false
				}
			}
			_, err := d.Token()
			return err == nil
		case json.Number:
			text = t.String()
		case bool:
			text = strconv.FormatBool(t)
		case string:
			text = t
		}
		if v, ok := read(text); ok && !skip {
			return f(path, v)
		}
		return true
	}
	value("", false)
}

// chart gathers the values of a field, from the newest message to the oldest.
type chart struct {
	field      string
	from, step int64 // ms, s

	list   []sample
	edge   *sample // the last one before the period
	before int     // messages before the period
	oldest int64   // time of the oldest message that was read
	bytes  int
}

type sample struct {
	at int64
	reading
}

// add tells whether more is needed.
func (c *chart) add(list []kept) bool {
	for _, k := range list {
		if c.bytes += len(k.body); c.bytes > chartBytes {
			return false
		}
		if c.oldest == 0 || k.at < c.oldest {
			c.oldest = k.at
		}
		var s *sample
		k.values(func(field string, v reading) bool {
			if field == c.field {
				s = &sample{k.at, v}
			}
			return s == nil
		})
		switch {
		case k.at >= c.from:
			if s != nil {
				c.list = append(c.list, *s)
			}
		case s != nil:
			c.before++
			c.edge = s
			return false
		default:
			if c.before++; c.before >= edgeTries {
				return false
			}
		}
	}
	return true
}

// points are [unix second, last, smallest, largest, word], one a step. A line
// with words is drawn in steps.
func (c *chart) points() (list [][5]any, mode string) {
	list, mode = [][5]any{}, "line"
	slices.Reverse(c.list)
	slices.SortStableFunc(c.list, func(a, b sample) int { return cmp.Compare(a.at, b.at) })
	second := func(s sample) int64 { return s.at / 1000 / c.step * c.step }
	point := func(at int64, last reading, low, high float64) {
		var word any
		if last.word != "" {
			word, mode = last.word, "step"
		}
		list = append(list, [5]any{at, last.v, low, high, word})
	}
	if c.edge != nil && (len(c.list) == 0 || second(*c.edge) != second(c.list[0])) {
		point(c.edge.at/1000, c.edge.reading, c.edge.v, c.edge.v)
	}
	for i := 0; i < len(c.list); {
		first, low, high := c.list[i], c.list[i].v, c.list[i].v
		for i++; i < len(c.list) && second(c.list[i]) == second(first); i++ {
			low, high = min(low, c.list[i].v), max(high, c.list[i].v)
		}
		point(second(first), c.list[i-1].reading, low, high)
	}
	return list, mode
}

// parseNumber reads a number as people and devices write it.
func parseNumber(s string) (float64, bool) {
	if s == "" || len(s) > 64 || !strings.ContainsRune("0123456789+-.", rune(s[0])) || strings.ContainsAny(s, "xXpP_iI") {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}
