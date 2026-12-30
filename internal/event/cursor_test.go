package event

import (
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestSinceParam(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.UTC)
	for v, ok := range map[string]bool{
		at.Format(time.RFC3339Nano):                                  true,
		strconv.FormatFloat(float64(at.UnixMicro())/1e6, 'f', 6, 64): true,
		strconv.FormatInt(at.UnixMicro(), 10):                        false, // read as a far future
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano):     false,
		"yesterday": false, "-5": false, "NaN": false, "Inf": false,
	} {
		got, err := SinceParam(url.Values{"since": {v}}, Cursor{})
		if (err == nil) != ok || (ok && got.Seconds() != float64(at.UnixMicro())/1e6) {
			t.Errorf("%s: %v, %v", v, got, err)
		}
	}
	if got, err := SinceParam(url.Values{"since": {strconv.FormatInt(at.UnixMilli(), 10)}}, Cursor{}); err != nil || got.Seconds() != 1767323045.678 {
		t.Errorf("milliseconds: %v, %v", got, err)
	}
	for _, bad := range []url.Values{{"since": {""}}, {"since": {"1", "2"}}, {"since": {"2026-01-02T03:04:05Z~ab.1.2"}}, {"since": {"2026-01-02T03:04:05Z~ab.1.2.x"}}} {
		if got, err := SinceParam(bad, Cursor{}); err == nil {
			t.Errorf("%v is read as %v", bad, got)
		}
	}
	if got, err := SinceParam(url.Values{}, Cursor{}); got != nil || err != nil {
		t.Errorf("absent: %v, %v", got, err)
	}
	// An id in a place may hold any characters.
	c := Cursor{At: at.UnixMicro(), Store: "ab", Events: Place{Seq: 7}, Traces: Place{OldTime: 5, OldID: "a.b~-c"}}
	if got, err := ParseCursor("since", c.String()); err != nil || got != c {
		t.Errorf("%s: %+v, %v", c, got, err)
	}
	if got, err := SinceParam(url.Values{"since": {time.Now().UTC().Format(time.RFC3339Nano)}}, Cursor{}); err != nil {
		t.Errorf("a cursor taken just now: %v, %v", got, err)
	}
}

// A cursor of another store goes by its time, so one later than the clock is
// refused as a plain time is; one of this store goes by its place.
func TestSinceParam_LaterCursor(t *testing.T) {
	now := CursorAt("here", 7)
	later := time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000000Z")
	for since, ok := range map[string]bool{
		later + "~here.7.7.7":                        true,
		later + "~here.8.7.7":                        false, // a state it has not reached
		later + "~other.1.1.1":                       false,
		"2026-01-01T00:00:00.000000Z~other.99.99.99": true,
	} {
		if _, err := SinceParam(url.Values{"since": {since}}, now); (err == nil) != ok {
			t.Errorf("%s: %v", since, err)
		}
	}
}
