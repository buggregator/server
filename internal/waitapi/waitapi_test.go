package waitapi

import (
	"testing"
	"time"
)

func TestParseTimeout(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"": DefaultTimeout, "500ms": 500 * time.Millisecond, "7": 7 * time.Second, "5m": MaxTimeout, "0s": 0, "soon": 0,
	} {
		if got, err := parseTimeout(v); got != want || (err != nil) != (want == 0) {
			t.Errorf("%q: %v, %v; want %v", v, got, err, want)
		}
	}
}
