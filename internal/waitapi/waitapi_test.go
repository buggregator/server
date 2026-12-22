package waitapi

import (
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestParseSince(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.UTC)
	for v, ok := range map[string]bool{
		at.Format(time.RFC3339Nano):                              true,
		strconv.FormatFloat(Unix(at), 'f', 6, 64):                true,
		strconv.FormatInt(at.UnixMicro(), 10):                    false, // read as a far future
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano): false,
		"yesterday": false, "-5": false, "NaN": false, "Inf": false,
	} {
		got, err := ParseSince(url.Values{"since": {v}})
		if (err == nil) != ok || (ok && got != Unix(at)) {
			t.Errorf("%s: %f, %v", v, got, err)
		}
	}
	if got, err := ParseSince(url.Values{"since": {strconv.FormatInt(at.UnixMilli(), 10)}}); err != nil || got != 1767323045.678 {
		t.Errorf("milliseconds: %f, %v", got, err)
	}
	if got, err := ParseSince(url.Values{"since": {time.Now().UTC().Format(time.RFC3339Nano)}}); err != nil {
		t.Errorf("a cursor taken just now: %f, %v", got, err)
	}
}

func TestParseTimeout(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"": DefaultTimeout, "500ms": 500 * time.Millisecond, "7": 7 * time.Second, "5m": MaxTimeout, "0s": 0, "soon": 0,
	} {
		if got, err := parseTimeout(v); got != want || (err != nil) != (want == 0) {
			t.Errorf("%q: %v, %v; want %v", v, got, err, want)
		}
	}
}
