package smtp

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/htmltext"
)

// The feed reads the beginning of a mail, and a stored mail can be 10 MB with
// its attachments in raw. So the payload is split into its fields without
// decoding them, and only the start of a body is decoded.

// payloadFields splits a JSON object into its top-level values, undecoded.
func payloadFields(payload []byte) (map[string]json.RawMessage, error) {
	if f, ok := scanFields(payload); ok {
		return f, nil
	}
	var f map[string]json.RawMessage
	err := json.Unmarshal(payload, &f)
	return f, err
}

// scanFields is payloadFields for a well-formed object; ok is false for
// anything it does not understand.
func scanFields(b []byte) (map[string]json.RawMessage, bool) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, false
	}
	f := make(map[string]json.RawMessage, 16)
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return f, true
	}
	for i < len(b) && b[i] == '"' {
		end := stringEnd(b, i)
		if end < 0 {
			return nil, false
		}
		key := string(b[i+1 : end-1])
		if i = skipSpace(b, end); i >= len(b) || b[i] != ':' {
			return nil, false
		}
		i = skipSpace(b, i+1)
		if end = valueEnd(b, i); end < 0 {
			return nil, false
		}
		f[key] = json.RawMessage(b[i:end])
		if i = skipSpace(b, end); i >= len(b) {
			return nil, false
		}
		if b[i] == '}' {
			return f, true
		}
		if b[i] != ',' {
			return nil, false
		}
		i = skipSpace(b, i+1)
	}
	return nil, false
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	return i
}

// stringEnd is the index after the string that opens at b[i], or -1.
func stringEnd(b []byte, i int) int {
	for j := i + 1; ; {
		k := bytes.IndexByte(b[j:], '"')
		if k < 0 {
			return -1
		}
		q := j + k
		slashes := 0
		for p := q - 1; p > i && b[p] == '\\'; p-- {
			slashes++
		}
		if slashes%2 == 0 {
			return q + 1
		}
		j = q + 1
	}
}

// valueEnd is the index after the JSON value at b[i], or -1.
func valueEnd(b []byte, i int) int {
	depth := 0
	for start := i; i < len(b); {
		switch b[i] {
		case '"':
			if i = stringEnd(b, i); i < 0 || depth == 0 {
				return i
			}
			continue
		case '{', '[':
			depth++
		case '}', ']':
			if depth == 0 { // the end of the object around a number or a word
				if i == start {
					return -1
				}
				return i
			}
			if depth--; depth == 0 {
				return i + 1
			}
		case ',', ' ', '\n', '\r', '\t':
			if depth == 0 {
				if i == start {
					return -1
				}
				return i
			}
		}
		i++
	}
	return -1
}

// stringStart decodes about the first n bytes of a JSON string; whole tells
// that this is all of it.
func stringStart(v json.RawMessage, n int) (s string, whole bool) {
	if len(v) < 2 || v[0] != '"' {
		return "", true
	}
	if len(v) <= n+2 {
		_ = json.Unmarshal(v, &s)
		return s, true
	}
	i := 1
	for i <= n { // never cut inside an escape
		if v[i] != '\\' {
			i++
		} else if v[i+1] == 'u' {
			i += 6
		} else {
			i += 2
		}
	}
	if i >= len(v)-1 {
		_ = json.Unmarshal(v, &s)
		return s, true
	}
	for !utf8.RuneStart(v[i]) {
		i--
	}
	_ = json.Unmarshal(append(append(make([]byte, 0, i+1), v[:i]...), '"'), &s)
	return s, false
}

// bodyStart is the readable beginning of a stored body, at least limit bytes
// of it when it has them. It decodes a few times the limit first, and more
// only when that gave too little text (a long stylesheet, inline pictures).
func bodyStart(v json.RawMessage, limit int, read func(s string, limit int) string) string {
	for n := max(512, 8*limit); ; n *= 8 {
		s, whole := stringStart(v, n)
		if text := read(s, limit); whole || len(text) >= limit {
			return text
		}
	}
}

// mailText is the beginning of what a person reads in the mail, about limit
// bytes: the text part, without one the HTML as text, for a bare invitation
// its description. Lines and paragraphs are kept.
func mailText(f map[string]json.RawMessage, invite *CalendarInvite, limit int) string {
	text := bodyStart(f["text"], limit, htmltext.Plain)
	// A mail that is only text/calendar has its source in text.
	if text != "" && !strings.HasPrefix(text, "BEGIN:VCALENDAR") {
		return text
	}
	if text := bodyStart(f["html"], limit, htmltext.FromHTML); text != "" {
		return text
	}
	if invite != nil {
		return htmltext.Plain(invite.Description, limit)
	}
	return ""
}

// excerpt cuts text to about n characters at a word, with "…" when cut.
func excerpt(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	r := []rune(text)[:n]
	for i := len(r) - 1; i > n-40; i-- {
		if unicode.IsSpace(r[i]) {
			r = r[:i]
			break
		}
	}
	return strings.TrimRightFunc(string(r), unicode.IsSpace) + "…"
}
