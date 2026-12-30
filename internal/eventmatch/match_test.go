package eventmatch

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPattern(t *testing.T) {
	for _, tt := range []struct {
		pattern, text string
		want          bool
	}{
		{"pay(ment|ing)", "PAYMENT declined", true},
		{`order \d+`, "order ٣", false}, // digits of ASCII only, in both engines
		{`(?=.*order)\d+`, "order ٣", false},
		{`(?=.*order)\d+`, "3 order", true},
		{`(?<!un)paid`, "unpaid", false},
		{`(?<!un)paid`, "PAID", true},
		{`(\w)\1`, "abba", true},
		{`(\w)\1`, "abab", false},
		{"done$", "done\n", true}, // before a last line break, as PCRE
		{"done$", "done\nmore", false},
		{"(?m)done$", "done\nmore", true},
		{`cost[$]5`, "cost$5", true},
		{`[]$]x$`, "]x", true},
		{`\$5$`, "a $5", true},
		{"a.c", "a\nc", false},
	} {
		re, err := Pattern(tt.pattern)
		if err != nil {
			t.Errorf("%q: %v", tt.pattern, err)
			continue
		}
		if got, err := re.Matches(func() string { return tt.text }); got != tt.want || err != nil {
			t.Errorf("%q on %q: %v, %v", tt.pattern, tt.text, got, err)
		}
	}
	for _, bad := range []string{"(", "[a", "a++", `a\`, "(?R)", "*a"} {
		if _, err := Pattern(bad); err == nil {
			t.Errorf("%q compiles", bad)
		}
	}
}

// The time limit is of the request: many texts that each take a while end it
// as one that takes for ever does.
func TestPattern_Limit(t *testing.T) {
	defer func(d time.Duration) { regexBudget = d }(regexBudget)
	regexBudget = 300 * time.Millisecond
	for name, text := range map[string]string{"one": strings.Repeat("a", 60), "many": strings.Repeat("a", 18)} {
		re, err := Pattern(`^(?=a)(a+)+$`)
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		for err == nil && time.Since(started) < 30*time.Second {
			_, err = re.Matches(func() string { return text + "!" })
		}
		var limit *LimitError
		if !errors.As(err, &limit) {
			t.Errorf("%s: %v after %s", name, err, time.Since(started))
		}
	}
}

func TestParseText(t *testing.T) {
	match := func(query string, texts ...string) bool {
		t.Helper()
		q, _ := url.ParseQuery(query)
		text, err := ParseText(q)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		var fns []func() string
		for _, s := range texts {
			fns = append(fns, func() string { return s })
		}
		ok, err := text.Matches(fns...)
		return ok && err == nil
	}
	if !match("search=DECL+pay", "Payment", "declined") || match("search=pay+declined", "Payment") {
		t.Error("all the words, in any of the texts")
	}
	if !match("search=%22card+declined%22", "Card declined") || match("search=%22card+declined%22", "declined card") {
		t.Error("a phrase")
	}
	for _, bad := range []string{"search=", "search=%22%22", "search=a&search=b", "match=", "match=a&match=b", "match=(", "search=a&match=b", "match=%ff"} {
		q, _ := url.ParseQuery(bad)
		if _, err := ParseText(q); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}
