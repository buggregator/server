package event

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

func TestParseUntil(t *testing.T) {
	for raw, want := range map[string]string{
		"1767323045":          "1767323045.000000",
		"1767323045.678":      "1767323045.678000",
		"1767323045.123457":   "1767323045.123457",
		"1.767323045e9":       "1767323045.000000",
		"1767323045.12345675": "1767323045.123456", // cut down, not rounded up to ...57
	} {
		if got, err := ParseUntil(raw); err != nil || got.String() != want {
			t.Errorf("%s: %v %v, want %s", raw, got, err, want)
		}
	}
	future := time.Now().Add(time.Hour)
	for _, raw := range []string{"", "null", `"1767323045"`, "true", "{}", "0", "-1", "NaN", "Inf", "1e400", "1e-9",
		strconv.FormatInt(future.Unix(), 10), strconv.FormatInt(time.Now().UnixMilli(), 10)} {
		if got, err := ParseUntil(raw); err == nil {
			t.Errorf("%q accepted as %v", raw, got)
		}
	}
}

// An event's own timestamp, through JSON, is the bound of that very event.
func TestParseUntil_EventTimestampExact(t *testing.T) {
	const start = 1767323045_000000
	for us := int64(start); us < start+50_000; us += 7 {
		ts := float64(us) / 1_000_000 // as New does
		got, err := ParseUntil(strconv.FormatFloat(ts, 'g', -1, 64))
		if err != nil || int64(got) != us || got.String() != fmt.Sprintf("%.6f", ts) {
			t.Fatalf("%d: got %d %v", us, got, err)
		}
	}
}
