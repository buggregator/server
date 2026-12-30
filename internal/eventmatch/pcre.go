package eventmatch

import (
	"fmt"
	"regexp"
	"strings"
)

// inlineMultiline finds a (?m) of a pattern, which gives $ another meaning.
var inlineMultiline = regexp.MustCompile(`\(\?[a-zA-Z]*m`)

// The escapes both engines read as PCRE does, by the letter: outside of a class
// of characters and in one. The others are in pcreSets, or are refused: the
// backtracking engine would read \K as the letter K.
const (
	knownEscapes      = "bBAGzwWsSdDpPaefnrtxc0123456789"
	knownClassEscapes = "bwWsSdDpPaefnrtxc0123456789"
)

const verticalSpace = `\n\x0b\f\r\x{85}\x{2028}\x{2029}`

// pcreSets are the characters of the escapes the engines lack or read otherwise.
var pcreSets = map[byte]string{'h': `\t \x{a0}`, 'v': verticalSpace}

// pcreEscapes are the other escapes PCRE has outside of a class.
var pcreEscapes = map[byte]string{
	'H': `[^` + pcreSets['h'] + `]`, 'V': `[^` + verticalSpace + `]`, 'N': `[^\n]`,
}

// lineBreak is \R. PCRE takes \r\n whole and does not give the \n back.
const lineBreak = `\r\n|[` + verticalSpace + `]`

// fromPCRE writes a PCRE pattern for Go's regular expressions and for the
// backtracking engine. linear is "" when only the second can have the meaning.
// An escape that neither has is an error.
func fromPCRE(source string) (linear, backtracking string, err error) {
	var fast, slow strings.Builder
	onlySlow, multiline := false, inlineMultiline.MatchString(source)
	both := func(s string) { fast.WriteString(s); slow.WriteString(s) }
	// $ and \Z match at the very end and before a last line break. Go has no
	// such anchor: taking the line break in is the same when nothing follows.
	depth := 0
	followed := func(rest string) bool {
		return strings.Trim(rest, ")") != "" && (depth > 0 || rest[0] != '|')
	}
	anchor := func(rest string) {
		onlySlow = onlySlow || followed(rest)
		fast.WriteString(`(?:\n?\z)`)
		slow.WriteString(`(?=\n?\z)`)
	}

	class := false
	for i := 0; i < len(source); {
		c := source[i]
		rest := source[i+1:]
		i++
		switch {
		case c == '\\' && rest == "":
			return "", "", fmt.Errorf(`\ at the end`)
		case c == '\\':
			e := rest[0]
			rest = rest[1:]
			i++
			set, isSet := pcreSets[e]
			other, isOther := pcreEscapes[e]
			known := knownEscapes
			if class {
				known = knownClassEscapes
			}
			isLetter := 'a' <= e && e <= 'z' || 'A' <= e && e <= 'Z' || '0' <= e && e <= '9'
			switch {
			case e == 'Q':
				quoted, _, closed := strings.Cut(rest, `\E`)
				i += len(quoted)
				if closed {
					i += 2
				}
				for j := range len(quoted) {
					if q := quoted[j]; q < 0x80 && !('a' <= q && q <= 'z' || 'A' <= q && q <= 'Z' || '0' <= q && q <= '9') {
						both(`\`)
					}
					both(quoted[j : j+1])
				}
			case e == 'E':
			case isSet && class:
				both(set)
			case isSet:
				both("[" + set + "]")
			case class && !isLetter, class && strings.IndexByte(known, e) >= 0 && e != 'c':
				both(source[i-2 : i])
			case !class && isOther:
				both(other)
			case !class && e == 'R':
				// Go has no atomic group: the same when nothing follows.
				onlySlow = onlySlow || followed(rest)
				fast.WriteString("(?:" + lineBreak + ")")
				slow.WriteString("(?>" + lineBreak + ")")
			case !class && e == 'Z':
				anchor(rest)
			case !class && (e == 'g' || e == 'k'):
				ref, n := reference(rest)
				if n == 0 {
					return "", "", fmt.Errorf(`\%c without a number or a name of a group`, e)
				}
				slow.WriteString(ref)
				onlySlow = true
				i += n
			case e == 'c' && rest != "":
				both(source[i-2 : i+1])
				i++
			case !isLetter, strings.IndexByte(known, e) >= 0:
				both(source[i-2 : i])
			default:
				return "", "", fmt.Errorf(`\%c is not supported here`, e)
			}
		case class && c == '[' && strings.HasPrefix(rest, ":") && strings.Contains(rest, ":]"):
			end := i + strings.Index(rest, ":]") + 2 // [:alpha:]
			both(source[i-1 : end])
			i = end
		case class:
			class = c != ']'
			both(source[i-1 : i])
		case c == '[':
			class = true
			both("[")
			if strings.HasPrefix(source[i:], "^") {
				both("^")
				i++
			}
			if strings.HasPrefix(source[i:], "]") { // right after the opening it is of the class
				both(`\]`)
				i++
			}
		case c == '$' && multiline:
			onlySlow = true
			both("$")
		case c == '$':
			anchor(rest)
		case c == '(' && strings.HasPrefix(rest, "?P="):
			name, _, ok := strings.Cut(rest[3:], ")")
			if !ok {
				return "", "", fmt.Errorf("(?P= is not closed")
			}
			slow.WriteString(`\k<` + name + `>`)
			onlySlow = true
			i += 3 + len(name) + 1
		default:
			switch c {
			case '(':
				depth++
			case ')':
				depth--
			}
			both(source[i-1 : i])
		}
	}
	if onlySlow {
		return "", slow.String(), nil
	}
	return fast.String(), slow.String(), nil
}

// reference reads what follows \g or \k: a number or a name of a group, bare or
// in brackets. n is its length, 0 for none and for a relative or a recursive one.
func reference(s string) (ref string, n int) {
	m := groupReference.FindStringSubmatch(s)
	if m == nil {
		return "", 0
	}
	if number := m[1] + m[2]; number != "" {
		return `(?:\` + number + `)`, len(m[0])
	}
	return `\k<` + m[3] + m[4] + m[5] + `>`, len(m[0])
}

var groupReference = regexp.MustCompile(`^(?:([1-9][0-9]*)|\{([1-9][0-9]*)\}|\{([A-Za-z_]\w*)\}|<([A-Za-z_]\w*)>|'([A-Za-z_]\w*)')`)
