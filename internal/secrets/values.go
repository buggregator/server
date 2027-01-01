package secrets

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	// The longest first: one may be a part of another.
	slices.SortFunc(all, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(all)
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
			if slices.Contains(v, string(raw[i:end])) {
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
		text := string(raw[i+1 : max(end-1, i+1)])
		if strings.IndexByte(text, '\\') >= 0 {
			_ = json.Unmarshal(raw[i:end], &text)
		}
		if clean := v.Text(text); clean != text {
			put(i, end, []byte(quote(clean)))
		}
		i = end
	}
	if copied == 0 {
		return raw
	}
	return append(out, raw[copied:]...)
}
