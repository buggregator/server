package htmltext

import (
	"strings"
	"testing"
	"time"
)

func TestFromHTML(t *testing.T) {
	for in, want := range map[string]string{
		`a <b>b</b>c`:                                                      "a bc",
		`1 < 2 and 3 > 2`:                                                  "1 < 2 and 3 > 2",
		`x<div hidden>no</div>y`:                                           "xy",
		`<div data-hidden="1">yes</div>`:                                   "yes",
		`<p style="opacity:0.8">yes</p>`:                                   "yes",
		`<p style="opacity:0">no</p>yes`:                                   "yes",
		`<p style='max-height:0'>no</p>yes`:                                "yes",
		`<a href="x?a>b">link</a>`:                                         "link",
		`<ul><li>one<li>two</ul>end`:                                       "one\ntwo\n\nend",
		`Hi,<br><br />one<br>two`:                                          "Hi,\n\none\ntwo",
		`<address>a</address>b`:                                            "a\nb",
		`<style>a</styles>b</STYLE >c`:                                     "c",
		`<style>p{}</style>a<STYLE>b`:                                      "a",
		`<div style="display:none">never closed`:                           "",
		`<details><summary>More</summary>Body</details>After`:              "More\nBody\nAfter",
		`<form>One</form>Two<dialog>Three</dialog>Four`:                    "One\nTwo\nThree\nFour",
		`<fieldset><legend>Card</legend>Number</fieldset>Next`:             "Card Number\nNext",
		`<body style="opacity:0"><p>shown by its script</p></body>`:        "shown by its script",
		`<table><tr><td><p hidden>no<td>yes</table>`:                       "yes",
		`<table><tr><th><p hidden>no<th>yes</table>`:                       "yes",
		`<table><tr><td><p hidden>no<td hidden>no<div>no</div></table>yes`: "yes",
		// A hidden element without its closing tag ends where a browser ends it.
		`<p hidden>no<p>yes`:                                                          "yes",
		`<div><p hidden>no</div>yes`:                                                  "yes",
		`<p hidden>no<b>no</b><br>no</p>yes`:                                          "yes",
		`<p hidden>no<div hidden>no</div>yes`:                                         "yes",
		`<ul><li hidden>no<li>yes</ul>`:                                               "yes",
		`<ul><li hidden>no<ul><li>no</ul>no</ul>yes`:                                  "yes",
		`<dl><dt hidden>no<dd>yes</dl>`:                                               "yes",
		`<table><tr><td hidden>no<td>yes</table>`:                                     "yes",
		`<table><tr><td hidden>no</table>yes`:                                         "yes",
		`<table><tr hidden><td>no<tr><td>yes</table>`:                                 "yes",
		`<table><tr><td hidden><table><tr><td>no<td>no</table>no</td><td>yes</table>`: "yes",
		`<div hidden><div>no</div>no</div>yes`:                                        "yes",
		"a<pre>\none\n  two\n\n\nthree &lt;\n</pre>b\nc":                              "a\none\ntwo\n\nthree <\nb c",
		"<pre>one\r\n<b>two</b>\r\nthree</pre>":                                       "one\ntwo\nthree",
		`<button>Save</button><button>Cancel</button>`:                                "Save Cancel",
		"می\u200cخواهم \u200c":                                                        "می\u200cخواهم",
	} {
		if got := FromHTML(in, 1000); got != want {
			t.Errorf("%s\n%q, want %q", in, got, want)
		}
	}
}

// A broken mail must not stall the list: reading it takes time in proportion
// to its size. Eight times the text takes about 8 times as long, and would take
// 64 times if quadratic. Seconds alone say nothing on a busy machine.
func TestFromHTML_BrokenIsFast(t *testing.T) {
	const small, times = 16 << 10, 8
	for _, tc := range []struct{ open, unit string }{
		{"<style>", "</a "}, {"<style>", "</stylex "}, {"<script>", "</"}, {"", "<"}, {"", "</ "}, {"", "<!--"}, {"", "<a "},
		{"<div hidden>", "<div>"}, {"", `<p style="`}, {"", "&"}, {"<i ", ` style="`},
		{"", "<p hidden>"}, {"<td hidden>", "<table>"}, {"", "<pre>\n"},
	} {
		// The fastest of some runs, the two sizes in turn: the one that other
		// programs disturbed least.
		fastest := [2]time.Duration{time.Hour, time.Hour}
		for range 7 {
			for i, size := range []int{small, small * times} {
				s := tc.open + strings.Repeat(tc.unit, size/len(tc.unit))
				start := time.Now()
				FromHTML(s, 4000)
				fastest[i] = min(fastest[i], time.Since(start))
			}
		}
		// Under 10 ms no quadratic fault hides, only the noise of the clock.
		if fastest[1] > 10*time.Millisecond && fastest[1] > 3*times*fastest[0] {
			t.Errorf("%s%s…: %s, and %s for %d times the text", tc.open, tc.unit, fastest[0], fastest[1], times)
		}
	}
}
