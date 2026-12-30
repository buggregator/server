package event

import (
	"encoding/base64"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Place is a point in the order the store took its changes in: right after
// the change with number Seq. Rows stored before the server numbered changes
// come before Seq 1, by time and then id; a place among them has OldID.
type Place struct {
	Seq     int64
	OldTime int64 // unix microseconds
	OldID   string
}

// IsOld reports a place among the rows without a number.
func (p Place) IsOld() bool { return p.OldID != "" }

func (p Place) String() string {
	if p.IsOld() {
		// The id may be anything a client sent.
		return fmt.Sprintf("-%d-%s", p.OldTime, base64.RawURLEncoding.EncodeToString([]byte(p.OldID)))
	}
	return strconv.FormatInt(p.Seq, 10)
}

func parsePlace(s string) (Place, bool) {
	if rest, ok := strings.CutPrefix(s, "-"); ok {
		at, id, ok := strings.Cut(rest, "-")
		t, err := strconv.ParseInt(at, 10, 64)
		raw, err2 := base64.RawURLEncoding.DecodeString(id)
		return Place{OldTime: t, OldID: string(raw)}, ok && err == nil && err2 == nil && t >= 0 && len(raw) > 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return Place{Seq: n}, err == nil && n >= 0
}

// Cursor is a moment for ?since=: the time, and the exact place in the store
// it was taken from. In that store the place decides; in another one, or for a
// plain time (Store is empty), the time does.
type Cursor struct {
	At    int64 // unix microseconds
	Store string

	Events, Traces, Logs Place
}

// CursorAt is the cursor of the change seq of a store, now.
func CursorAt(store string, seq int64) Cursor {
	p := Place{Seq: seq}
	return Cursor{At: time.Now().UnixMicro(), Store: store, Events: p, Traces: p, Logs: p}
}

// String is the cursor as the API gives it; clients treat it as opaque.
func (c Cursor) String() string {
	at := time.UnixMicro(c.At).UTC().Format("2006-01-02T15:04:05.000000Z")
	if c.Store == "" {
		return at
	}
	return fmt.Sprintf("%s~%s.%s.%s.%s", at, c.Store, c.Events, c.Traces, c.Logs)
}

// placedIn reports whether the store now was read from has all of the places of
// c: one it has not reached yet is of a later state of it (a restored backup).
func (c Cursor) placedIn(now Cursor) bool {
	last := now.Events.Seq
	return c.Store != "" && c.Store == now.Store && c.Events.Seq <= last && c.Traces.Seq <= last && c.Logs.Seq <= last
}

// Seconds is the time in the unit of Event.Timestamp.
func (c Cursor) Seconds() float64 { return float64(c.At) / 1_000_000 }

// Before reports whether c is an earlier moment than o.
func (c Cursor) Before(o Cursor) bool {
	if c.Store != "" && c.Store == o.Store && c.Events != o.Events && !c.Events.IsOld() && !o.Events.IsOld() {
		return c.Events.Seq < o.Events.Seq
	}
	return c.At < o.At
}

// CursorTime cuts a cursor to its time, for a parameter that takes a time only.
// Anything else stays as it is.
func CursorTime(v string) string {
	at, _, _ := strings.Cut(v, "~")
	return at
}

// ParseCursor reads a cursor or a plain time: RFC 3339, unix seconds or unix
// milliseconds. name is the parameter, for the error.
func ParseCursor(name, v string) (Cursor, error) {
	v = strings.TrimSpace(v)
	bad := fmt.Errorf("%s: not a time: %q (a cursor, RFC 3339 or unix seconds)", name, v)
	at, place, isCursor := strings.Cut(v, "~")
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		c := Cursor{At: t.UnixMicro()}
		if !isCursor {
			return c, nil
		}
		parts := strings.Split(place, ".")
		if len(parts) != 4 || parts[0] == "" {
			return Cursor{}, bad
		}
		c.Store = parts[0]
		for i, p := range []*Place{&c.Events, &c.Traces, &c.Logs} {
			var ok bool
			if *p, ok = parsePlace(parts[i+1]); !ok {
				return Cursor{}, bad
			}
		}
		return c, nil
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && !math.IsInf(f, 0) {
		if f > 1e12 { // milliseconds: JavaScript's Date.now()
			f /= 1000
		}
		if f < 1e12 {
			return Cursor{At: int64(math.Round(f * 1_000_000))}, nil
		}
		// Later than any clock: kept as such for the check of since.
		return Cursor{At: math.MaxInt64}, nil
	}
	return Cursor{}, bad
}

// SinceParam reads ?since=, nil when it is absent. Empty, given twice,
// unreadable or later than the server's clock is an error: read as absent, it
// would let a test pass on the wrong events. now is the cursor of the store: a
// cursor of its own goes by the place, whatever the clock says, one of another
// store by its time.
func SinceParam(q url.Values, now Cursor) (*Cursor, error) {
	values, ok := q["since"]
	switch {
	case !ok:
		return nil, nil
	case len(values) > 1:
		return nil, fmt.Errorf("since: given twice")
	case strings.TrimSpace(values[0]) == "":
		return nil, fmt.Errorf("since: empty, leave it out instead")
	}
	c, err := ParseCursor("since", values[0])
	if err != nil {
		return nil, err
	}
	if !c.placedIn(now) && c.At > time.Now().UnixMicro() {
		return nil, fmt.Errorf("since: %q is later than the server's clock; take it from /api/events/cursor", values[0])
	}
	return &c, nil
}
