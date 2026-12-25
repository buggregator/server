package smtp

import (
	"bytes"
	"encoding/json"
	"html"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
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
	text := bodyStart(f["text"], limit, plainText)
	// A mail that is only text/calendar has its source in text.
	if text != "" && !strings.HasPrefix(text, "BEGIN:VCALENDAR") {
		return text
	}
	if text := bodyStart(f["html"], limit, htmlText); text != "" {
		return text
	}
	if invite != nil {
		return plainText(invite.Description, limit)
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

// textWriter collects words with single spaces, line breaks and at most one
// empty line between them, until it holds limit bytes.
type textWriter struct {
	b     strings.Builder
	limit int
	brk   int // line breaks before the next word
	space bool
}

func (w *textWriter) full() bool { return w.b.Len() >= w.limit }

func (w *textWriter) lineBreak(n int) { w.brk = max(w.brk, n) }

func (w *textWriter) write(s string) {
	for s != "" && !w.full() {
		i := strings.IndexFunc(s, func(r rune) bool { return !unicode.IsSpace(r) })
		if i != 0 {
			w.space = true
		}
		if i < 0 {
			return
		}
		s = s[i:]
		end := strings.IndexFunc(s, unicode.IsSpace)
		if end < 0 {
			end = len(s)
		}
		word := s[:end]
		s = s[end:]
		// The padding of a preheader: joiners and soft hyphens alone.
		if strings.TrimFunc(word, invisible) == "" {
			w.space = true
			continue
		}
		if w.b.Len() > 0 {
			if w.brk > 0 {
				w.b.WriteString("\n\n"[:min(w.brk, 2)])
			} else if w.space {
				w.b.WriteByte(' ')
			}
		}
		w.brk, w.space = 0, false
		w.b.WriteString(word[:min(len(word), 4*w.limit)])
	}
}

func invisible(r rune) bool {
	switch r {
	case '\u00ad', '\u034f', '\u061c', '\u180e', '\u2060', '\ufeff', '\ufffc':
		return true
	}
	return r >= '\u200b' && r <= '\u200f'
}

// plainText is the beginning of a text body, its lines kept.
func plainText(s string, limit int) string {
	w := textWriter{limit: limit}
	for s != "" && !w.full() {
		line, rest, more := strings.Cut(s, "\n")
		w.write(line)
		if more {
			// An empty line adds up to a paragraph.
			w.brk++
		}
		s = rest
	}
	return strings.ToValidUTF8(w.b.String(), "")
}

var (
	// Elements whose content is never text to read.
	skippedElements = map[string]bool{"style": true, "script": true, "title": true, "template": true, "xml": true}
	voidElements    = map[string]bool{"area": true, "base": true, "br": true, "col": true, "hr": true, "img": true, "input": true, "link": true, "meta": true, "source": true, "wbr": true}
	// Line breaks around an element: a line, or a paragraph.
	blockElements = map[string]int{
		"br": 1, "div": 1, "tr": 1, "li": 1, "table": 1, "section": 1, "article": 1, "header": 1, "footer": 1, "center": 1, "address": 1, "main": 1, "aside": 1, "nav": 1, "figure": 1, "figcaption": 1, "dt": 1, "dd": 1, "pre": 1,
		"p": 2, "h1": 2, "h2": 2, "h3": 2, "h4": 2, "h5": 2, "h6": 2, "ul": 2, "ol": 2, "blockquote": 2, "hr": 2,
	}

	styleAttr  = regexp.MustCompile(`(?is)\sstyle\s*=\s*("[^"]*"|'[^']*')`)
	classAttr  = regexp.MustCompile(`(?is)\sclass\s*=\s*("[^"]*"|'[^']*')`)
	hiddenAttr = regexp.MustCompile(`(?is)\shidden(\s|=|/|$)`)
	quoted     = regexp.MustCompile(`(?s)"[^"]*"|'[^']*'`)
	// font-size:0 is no sign: mail builders set it on wrappers of real text.
	hiddenStyle = regexp.MustCompile(`(?i)(^|[;\s"'])(display\s*:\s*none|visibility\s*:\s*hidden|opacity\s*:\s*0(\.0+)?\s*(!|;|$|["'])|max-height\s*:\s*0(px)?\s*(!|;|$|["']))`)
	// Templates that hide the preheader by a rule of their stylesheet.
	preheaderRule = regexp.MustCompile(`(?i)\.preheader\s*\{[^}]*display\s*:\s*none`)
	preheader     = regexp.MustCompile(`(?i)["'\s]preheader["'\s]`)
)

// htmlText is the beginning of an HTML body as a reader sees it: no styles,
// scripts, comments and hidden elements, entities decoded, a line per block.
func htmlText(s string, limit int) string {
	w := textWriter{limit: limit}
	hidesPreheader := false
	hidden, depth := "", 0 // the hidden element we are in, and its nesting
	for s != "" && !w.full() {
		lt := strings.IndexByte(s, '<')
		if lt < 0 {
			lt = len(s)
		}
		if lt > 0 {
			if hidden == "" {
				w.write(html.UnescapeString(s[:lt]))
			}
			s = s[lt:]
			continue
		}
		if strings.HasPrefix(s, "<!--") {
			_, s, _ = strings.Cut(s[4:], "-->")
			continue
		}
		name, closing, end := readTag(s)
		if end == 0 { // a "<" of the text
			if hidden == "" {
				w.write("<")
			}
			s = s[1:]
			continue
		}
		tag := s[:end]
		s = s[end:]
		if !closing && skippedElements[name] && !strings.HasSuffix(tag, "/>") {
			content, rest := cutElement(s, name)
			hidesPreheader = hidesPreheader || name == "style" && preheaderRule.MatchString(content)
			s = rest
			continue
		}
		if hidden != "" {
			if name == hidden {
				if closing {
					depth--
				} else {
					depth++
				}
				if depth == 0 {
					hidden = ""
				}
			}
			continue
		}
		if !closing && !voidElements[name] && isHidden(tag, hidesPreheader) {
			hidden, depth = name, 1
			continue
		}
		if n := blockElements[name]; n > 0 {
			if name == "br" { // two of them are an empty line
				w.brk++
			} else {
				w.lineBreak(n)
			}
		} else if name == "td" || name == "th" {
			w.space = true
		}
	}
	return strings.ToValidUTF8(w.b.String(), "")
}

// readTag reads the tag at the start of s: its lower-case name ("" for a
// declaration) and its length, 0 when "<" opens no tag. A tag that never
// ends takes the rest.
func readTag(s string) (name string, closing bool, end int) {
	i := 1
	if i < len(s) && s[i] == '/' {
		closing = true
		i++
	}
	if i >= len(s) {
		return "", false, 0
	}
	c := s[i] | 0x20
	if (c < 'a' || c > 'z') && s[i] != '!' && s[i] != '?' {
		return "", false, 0
	}
	start := i
	for i < len(s) && nameByte(s[i]) {
		i++
	}
	name = strings.ToLower(s[start:i])
	for quote := byte(0); i < len(s); i++ {
		switch {
		case quote != 0:
			if s[i] == quote {
				quote = 0
			}
		case s[i] == '>':
			return name, closing, i + 1
		case (s[i] == '"' || s[i] == '\'') && s[i-1] == '=':
			quote = s[i]
		}
	}
	return name, closing, len(s)
}

func nameByte(c byte) bool {
	return c|0x20 >= 'a' && c|0x20 <= 'z' || c >= '0' && c <= '9'
}

// cutElement splits s after an opening tag into the element's content and
// what follows its closing tag.
func cutElement(s, name string) (content, rest string) {
	for from := 0; ; {
		i := strings.Index(s[from:], "</")
		if i < 0 {
			return s, ""
		}
		at := from + i
		// The whole name first: readTag looks for the end of the tag, which may
		// be far away, and must not do so for every "</" of a script.
		n := at + 2 + len(name)
		if n <= len(s) && strings.EqualFold(s[at+2:n], name) && (n == len(s) || !nameByte(s[n])) {
			_, _, end := readTag(s[at:])
			return s[:at], s[at+end:]
		}
		from = at + 2
	}
}

// hiddenHint is in every tag that isHidden can find hidden; most have none.
var hiddenHint = []string{"none", "hidden", "opacity", "max-height", "preheader"}

func isHidden(tag string, hidesPreheader bool) bool {
	lower := strings.ToLower(tag)
	if !slices.ContainsFunc(hiddenHint, func(h string) bool { return strings.Contains(lower, h) }) {
		return false
	}
	if hiddenStyle.MatchString(html.UnescapeString(styleAttr.FindString(tag))) {
		return true
	}
	if hidesPreheader && preheader.MatchString(classAttr.FindString(tag)) {
		return true
	}
	return hiddenAttr.MatchString(quoted.ReplaceAllString(strings.TrimSuffix(tag, ">"), `""`))
}
