package sms

import (
	"strings"
	"testing"
)

func TestSegments(t *testing.T) {
	r := strings.Repeat
	for _, tt := range []struct {
		name, text string
		want       int
	}{
		{"empty", "", 1},
		{"GSM-7 160", r("a", 160), 1},
		{"GSM-7 161", r("a", 161), 2},
		{"GSM-7 306", r("a", 306), 2},
		{"GSM-7 307", r("a", 307), 3},
		{"line breaks and accents are GSM-7", r("é\n", 80), 1},
		{"Cyrillic 70", r("я", 70), 1},
		{"Cyrillic 71", r("я", 71), 2},
		{"Cyrillic 134", r("я", 134), 2},
		{"Cyrillic 135", r("я", 135), 3},
		{"extension 80", r("€", 80), 1},
		{"extension 81", r("€", 81), 2},
		// 153 is odd: a two-place character moves whole to the next part.
		{"extension 152", r("€", 152), 2},
		{"extension 153", r("€", 153), 3},
		{"emoji 35", r("🎉", 35), 1},
		{"emoji 36", r("🎉", 36), 2},
		{"emoji 67", r("🎉", 67), 3},
		{"one curly quote makes it Unicode", r("a", 159) + "’", 3},
	} {
		if got := segments(tt.text); got != tt.want {
			t.Errorf("%s: segments = %d, want %d", tt.name, got, tt.want)
		}
	}
}
