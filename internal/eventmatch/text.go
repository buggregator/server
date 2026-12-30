// Package eventmatch holds the conditions of the API on what an event shows:
// where[field]=value on its fields, search and match on its summary and text.
// They are those of Buggregator Trap's HTTP API.
package eventmatch

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"

	"github.com/buggregator/server/v2/internal/event"
)

// regexBudget is how long the backtracking patterns of one request may match
// in all. Go's own regular expressions need no bound: their time is linear.
var regexBudget = 2 * time.Second

// LimitError is a pattern that took too long, a bad request and no failure of
// the server.
type LimitError struct{ Param string }

func (e *LimitError) Error() string {
	return e.Param + ": the regular expression takes too long; simplify it, as by avoiding nested quantifiers, or narrow the request"
}

// Text is a search of texts: words that must all occur, or a pattern.
type Text struct {
	words  []string // lowered
	re     *regexp.Regexp
	slow   *regexp2.Regexp // for what re cannot express
	mu     sync.Mutex
	budget time.Duration
}

// ParseText reads ?search= and ?match=, nil without either. A search of no
// word, a pattern that does not compile, both of them or one given twice is an
// error: read as absent, it would widen the request.
func ParseText(q url.Values) (*Text, error) {
	search, hasSearch, err := one(q, "search")
	if err != nil {
		return nil, err
	}
	pattern, hasMatch, err := one(q, "match")
	switch {
	case err != nil:
		return nil, err
	case hasSearch && hasMatch:
		return nil, errors.New("search, match: give one of them")
	case hasMatch:
		return Pattern(pattern)
	case hasSearch:
		t := &Text{}
		for _, w := range event.SearchTerms(search) {
			t.words = append(t.words, lower(w))
		}
		if len(t.words) == 0 {
			return nil, errors.New("search: no word in it, leave it out instead")
		}
		return t, nil
	}
	return nil, nil
}

func one(q url.Values, name string) (string, bool, error) {
	values, ok := q[name]
	switch {
	case !ok:
		return "", false, nil
	case len(values) > 1:
		return "", false, fmt.Errorf("%s: given twice", name)
	case strings.TrimSpace(values[0]) == "":
		return "", false, fmt.Errorf("%s: empty, leave it out instead", name)
	case !utf8.ValidString(values[0]):
		return "", false, fmt.Errorf("%s: not UTF-8", name)
	}
	return values[0], true, nil
}

// inlineMultiline finds a (?m) of a pattern, which gives $ another meaning.
var inlineMultiline = regexp.MustCompile(`\(\?[a-zA-Z]*m`)

// Pattern is a regular expression in any case. It is written for PCRE, so one
// Go cannot run (lookarounds, backreferences) goes to a backtracking engine,
// and so does one with $, which PCRE also matches before a last line break.
func Pattern(source string) (*Text, error) {
	t := &Text{budget: regexBudget}
	if !strings.Contains(source, "$") {
		if re, err := regexp.Compile("(?i)" + source); err == nil {
			t.re = re
			return t, nil
		}
	}
	if !inlineMultiline.MatchString(source) {
		source = dollarToEnd(source)
	}
	// RE2: \d, \w and \s are of ASCII, as in PCRE.
	re, err := regexp2.Compile(source, regexp2.IgnoreCase|regexp2.RE2)
	if err != nil {
		return nil, fmt.Errorf("match: not a regular expression: %w", err)
	}
	t.slow = re
	return t, nil
}

// dollarToEnd writes each $ that is an anchor as PCRE reads it: \Z is the very
// end in the RE2 mode of regexp2.
func dollarToEnd(source string) string {
	var b strings.Builder
	class := false
	for i := 0; i < len(source); i++ {
		switch c := source[i]; {
		case c == '\\' && i+1 < len(source):
			b.WriteByte(c)
			i++
			b.WriteByte(source[i])
		case c == '$' && !class:
			b.WriteString(`(?=\n?\z)`)
		default:
			if c == '[' && !class {
				class = true
				b.WriteByte(c)
				// A ] right after the opening is of the class.
				if i+1 < len(source) && source[i+1] == '^' {
					i++
					b.WriteByte('^')
				}
				if i+1 < len(source) && source[i+1] == ']' {
					i++
					b.WriteString(`\]`)
				}
				continue
			}
			if c == ']' {
				class = false
			}
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Matches reports whether the texts together match: each word occurs in any of
// them, or the pattern matches one. A text is asked for only when those before
// it do not do.
func (t *Text) Matches(texts ...func() string) (bool, error) {
	left := t.words
	for _, text := range texts {
		s := text()
		if t.re != nil || t.slow != nil {
			if ok, err := t.matchPattern(s); ok || err != nil {
				return ok, err
			}
			continue
		}
		s = lower(s)
		var missing []string
		for _, w := range left {
			if !strings.Contains(s, w) {
				missing = append(missing, w)
			}
		}
		if left = missing; len(left) == 0 {
			return true, nil
		}
	}
	return false, nil
}

func (t *Text) matchPattern(s string) (bool, error) {
	if t.re != nil {
		return t.re.MatchString(s), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.budget <= 0 {
		return false, &LimitError{Param: "match"}
	}
	t.slow.MatchTimeout = t.budget
	started := time.Now()
	ok, err := t.slow.MatchString(s)
	t.budget -= time.Since(started)
	if err != nil { // the only one it has: the timeout
		t.budget = 0
		return false, &LimitError{Param: "match"}
	}
	return ok, nil
}

// lower folds the case of the ASCII letters only, as Buggregator Trap does.
func lower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
