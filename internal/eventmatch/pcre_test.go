package eventmatch_test

import (
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
)

// A tag that is opened over and over and never closed: StripTags is quadratic.
func TestPlain_IsLinear(t *testing.T) {
	for _, unit := range []string{"<!-- x>", "<script><style></style>"} {
		s := strings.Repeat(unit, 50<<10/len(unit))
		started := time.Now()
		event.Plain(s)
		if d := time.Since(started); d > 300*time.Millisecond {
			t.Errorf("50 KB of %q: %v", unit, d)
		}
	}
}

// What the second engine does not know must be 400, not the letter itself.
func TestPattern_Escapes(t *testing.T) {
	for _, tt := range [][2]string{{`foo\Kbar`, "foobar"}, {`a\hb`, "a b"}, {`a\Rb`, "a\nb"}, {`a\Nb`, "axb"}, {`(a)\g1`, "aa"}, {`(a)\g{1}`, "aa"}, {`\Qcost $5\E`, "cost $5"}, {`[[:alpha:]$]x`, "$x"}} {
		re, err := eventmatch.Pattern(tt[0])
		if err != nil {
			if tt[0] != `foo\Kbar` { // the only one of these that is refused
				t.Errorf("%s: %v", tt[0], err)
			}
			continue
		}
		if ok, _ := re.Matches(func() string { return tt[1] }); !ok {
			t.Errorf("%s compiles and does not match %q, as PCRE does", tt[0], tt[1])
		}
	}
	for _, tt := range []struct {
		pattern, text string
		want          bool
	}{
		{`a[\h]b`, "a\tb", true}, {`a\Hb`, "a b", false}, {`a\vb`, "a\nb", true}, {`a\Vb`, "a\nb", false}, {`a\Nb`, "a\nb", false},
		{`\Qa.b\E+`, "a.bbb", true}, {`\Qa.b`, "axb", false}, {`[\Q^-]\E]x`, "]x", true}, {`(a|b)\g{1}1`, "aa1", true},
		{`(?P<n>a)(?P=n)`, "aa", true}, {`(?P<n>a)(?P=n)`, "ab", false}, {`(?<n>a)\k{n}`, "aa", true},
		{`done\Z`, "done\n", true}, {`done\Z`, "done\nx", false}, {`done\z`, "done\n", false},
		{`^(a|b$)`, "b\n", true}, {`(a$)\n`, "a\n", true}, {`a$|b`, "xb", true}, {`a$|b`, "a\nc", false}, {`(a$)*c`, "c", true},
		{`[[:alpha:]$]x`, "?x", false}, {`(?=\d)[[:digit:]]x`, "4x", true}, {`\$\.\/`, "$./", true}, {`\cA`, "\x01", true},
		{`^\R{2}$`, "\r\n", false}, {`\R{2}`, "\r\n\n", true}, {`\R\n`, "\r\n", false}, {`(\R|a)\n`, "\r\n", false}, {`a\R`, "a\r\n", true}, {`a\R|b`, "a\r", true},
	} {
		re, err := eventmatch.Pattern(tt.pattern)
		if err != nil {
			t.Errorf("%s: %v", tt.pattern, err)
			continue
		}
		if ok, err := re.Matches(func() string { return tt.text }); ok != tt.want || err != nil {
			t.Errorf("%s on %q: %v %v", tt.pattern, tt.text, ok, err)
		}
	}
	for _, bad := range []string{`\K`, `\X`, `\u0041`, `\g{-1}`, `\g`, `\k`, `[\N]`, `[\H]`, `\Lx`, `(?P=n`, `(?P>n)`} {
		if _, err := eventmatch.Pattern(bad); err == nil {
			t.Errorf("%s compiles", bad)
		}
	}
}

// A $ at the end needs no backtracking, so no limit of time ends it.
func TestPattern_EndIsLinear(t *testing.T) {
	re, err := eventmatch.Pattern(`(a+)+$`)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := re.Matches(func() string { return strings.Repeat("a", 5000) + "!" }); ok || err != nil {
		t.Error(ok, err)
	}
}

func TestPlain_Tags(t *testing.T) {
	for text, want := range map[string]string{
		"a <b>c</b> &lt;d&gt;": "a c <d>", "1 < 2 > 0": "1 < 2 > 0", "a<br/>b": "ab", "<!-- x > y -->z": "z", "<!-- x > y": "y",
		"<SCRIPT src=x>if (a<b) {}</script>k": "k", "<script>a</SCRIPT>b<style x>c</style>d": "bd", "<scripts>a</script>": "a",
		"<!DOCTYPE html><p>x": "x", "<": "<", "</": "</", "a <b": "a <b", "<script>x<style>y</style>z": "xz", "İ<script>a</script>b": "İb",
	} {
		if got := event.Plain(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}
