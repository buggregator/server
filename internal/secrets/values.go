package secrets

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Values are secrets known by their value: no shape and no name beside them
// is needed to find them.
type Values []string

// NewValues also knows the ways these values are written in JSON.
func NewValues(values []string) Values {
	var all Values
	for _, v := range values {
		if v != "" {
			all = append(append(all, v), escaped(v)...)
		}
	}
	all.sort()
	return slices.Compact(all)
}

// sort puts the longest first: one may be a part of another.
func (v Values) sort() {
	slices.SortFunc(v, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
}

// escaped are the ways a value stands in JSON that is itself a text: as most
// write it, with <, > and & escaped (Go), without characters beyond ASCII
// (Python), and with \/ besides (PHP).
func escaped(value string) []string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	plain := strings.TrimSpace(b.String())
	plain = plain[1 : len(plain)-1]
	html := strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(plain)
	b.Reset()
	for _, r := range plain {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	ascii := b.String()
	slashes := func(s string) string { return strings.ReplaceAll(s, "/", `\/`) }
	return []string{plain, html, ascii, slashes(plain), slashes(ascii)}
}

// Text hides the values in a plain text.
func (v Values) Text(s string) string {
	for _, one := range v {
		s = strings.ReplaceAll(s, one, Mark)
	}
	return s
}

// JSON hides the values in a JSON document: in its strings, however they are
// escaped, and as a number.
func (v Values) JSON(raw []byte) []byte {
	if len(v) == 0 {
		return raw
	}
	return replaceIn(raw, func(s string, _ bool) string { return v.Text(s) }, func(n string) bool { return slices.Contains(v, n) })
}

// replaceIn puts other texts into a JSON document: text gives that of a string,
// isName for the name of a field; a number that secret knows becomes Mark.
func replaceIn(raw []byte, text func(s string, isName bool) string, secret func(number string) bool) []byte {
	var out []byte
	copied := 0
	put := func(from, to int, value []byte) {
		out = append(append(out, raw[copied:from]...), value...)
		copied = to
	}
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			if strings.IndexByte("-0123456789", raw[i]) < 0 {
				i++
				continue
			}
			end := i + 1
			for end < len(raw) && strings.IndexByte("0123456789.eE+-", raw[end]) >= 0 {
				end++
			}
			if secret(string(raw[i:end])) {
				put(i, end, []byte(quote(Mark)))
			}
			i = end
			continue
		}
		end := i + 1
		for end < len(raw) && raw[end] != '"' {
			if raw[end] == '\\' {
				end++
			}
			end++
		}
		end = min(end+1, len(raw))
		plain := string(raw[i+1 : max(end-1, i+1)])
		if strings.IndexByte(plain, '\\') >= 0 {
			_ = json.Unmarshal(raw[i:end], &plain)
		}
		after := end
		for after < len(raw) && strings.IndexByte(" \t\r\n", raw[after]) >= 0 {
			after++
		}
		if clean := text(plain, after < len(raw) && raw[after] == ':'); clean != plain {
			put(i, end, []byte(quote(clean)))
		}
		i = end
	}
	if copied == 0 {
		return raw
	}
	return append(out, raw[copied:]...)
}

// Keys are the keys a person gave for a server, to be found in what it says,
// whatever they look like. One that may be a word of its own («test», «4417»)
// is hidden where it stands as a word, and not as the name of a field: the rest
// of the text has to stay readable.
type Keys struct {
	values, words Values
}

// NewKeys takes the keys apart.
func NewKeys(keys []string) *Keys {
	var values, words []string
	for _, k := range keys {
		if mayBeWord(k) {
			words = append(words, k)
		} else {
			values = append(values, k)
		}
	}
	return &Keys{values: NewValues(values), words: NewValues(words)}
}

func mayBeWord(k string) bool {
	return len(k) < 8 || len(k) < 16 && !strings.ContainsFunc(k, func(r rune) bool { return !unicode.IsLetter(r) })
}

// With are these keys and those.
func (k *Keys) With(more *Keys) *Keys {
	switch {
	case k.none():
		return more
	case more.none():
		return k
	}
	union := func(a, b Values) Values {
		all := slices.Concat(a, b)
		all.sort()
		return slices.Compact(all)
	}
	return &Keys{union(k.values, more.values), union(k.words, more.words)}
}

func (k *Keys) none() bool { return k == nil || len(k.values)+len(k.words) == 0 }

// Text hides the keys in a plain text.
func (k *Keys) Text(s string) string {
	if k.none() {
		return s
	}
	s = k.values.Text(s)
	for _, w := range k.words {
		s = hideWord(s, w)
	}
	return s
}

// JSON hides the keys in a JSON document, in what is none as in a text.
func (k *Keys) JSON(raw []byte) []byte {
	if k.none() {
		return raw
	}
	if !json.Valid(raw) {
		return []byte(k.Text(string(raw)))
	}
	return replaceIn(raw, func(s string, isName bool) string {
		if isName {
			return k.values.Text(s)
		}
		return k.Text(s)
	}, func(n string) bool { return slices.Contains(k.values, n) || slices.Contains(k.words, n) })
}

// hideWord hides w where no other letter, digit, _ or - goes on with it.
func hideWord(s, w string) string {
	inWord := func(r rune) bool { return r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	first, _ := utf8.DecodeRuneInString(w)
	last, _ := utf8.DecodeLastRuneInString(w)
	var b strings.Builder
	copied := 0
	for from := 0; ; {
		i := strings.Index(s[from:], w)
		if i < 0 {
			break
		}
		at := from + i
		end := at + len(w)
		before, _ := utf8.DecodeLastRuneInString(s[:at])
		after, _ := utf8.DecodeRuneInString(s[end:])
		if inWord(first) && inWord(before) || inWord(last) && inWord(after) {
			_, n := utf8.DecodeRuneInString(s[at:])
			from = at + n
			continue
		}
		b.WriteString(s[copied:at] + Mark)
		copied, from = end, end
	}
	if copied == 0 {
		return s
	}
	return b.String() + s[copied:]
}
