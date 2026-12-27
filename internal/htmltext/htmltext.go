// Package htmltext reads HTML as the text a person sees: the one reader for
// mails, HTML dumps and what the agents get of them.
package htmltext

import (
	"html"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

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

// Plain is the beginning of a plain text, about limit bytes, its lines kept.
func Plain(s string, limit int) string {
	w := textWriter{limit: limit}
	w.writeLines(s)
	return strings.ToValidUTF8(w.b.String(), "")
}

// writeLines is write with the line breaks of s kept.
func (w *textWriter) writeLines(s string) {
	for s != "" && !w.full() {
		line, rest, more := strings.Cut(s, "\n")
		w.write(line)
		if more {
			// An empty line adds up to a paragraph.
			w.brk++
		}
		s = rest
	}
}

var (
	// Elements whose content is never text to read.
	skippedElements = map[string]bool{"style": true, "script": true, "title": true, "template": true, "xml": true}
	voidElements    = map[string]bool{"area": true, "base": true, "br": true, "col": true, "hr": true, "img": true, "input": true, "link": true, "meta": true, "source": true, "wbr": true}
	// Line breaks around an element: a line, or a paragraph.
	blockElements = map[string]int{
		"br": 1, "div": 1, "tr": 1, "li": 1, "table": 1, "section": 1, "article": 1, "header": 1, "footer": 1, "center": 1, "address": 1, "main": 1, "aside": 1, "nav": 1, "figure": 1, "figcaption": 1, "dt": 1, "dd": 1, "pre": 1,
		"dl": 1, "form": 1, "fieldset": 1, "details": 1, "summary": 1, "dialog": 1,
		"p": 2, "h1": 2, "h2": 2, "h3": 2, "h4": 2, "h5": 2, "h6": 2, "ul": 2, "ol": 2, "blockquote": 2, "hr": 2,
	}
	// Elements of one line that stand apart without a space in the source.
	apartElements = map[string]bool{"td": true, "th": true, "legend": true, "button": true, "option": true, "select": true, "textarea": true}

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

// FromHTML is the beginning of an HTML text as a reader sees it, about limit
// bytes: no styles, scripts, comments and hidden elements, entities decoded, a
// line per block, the lines of <pre> kept.
func FromHTML(s string, limit int) string {
	w := textWriter{limit: limit}
	hidesPreheader := false
	var hidden hiddenElement
	pre := 0 // open <pre>
	for s != "" && !w.full() {
		lt := strings.IndexByte(s, '<')
		if lt < 0 {
			lt = len(s)
		}
		if lt > 0 {
			if hidden.name == "" {
				if text := html.UnescapeString(s[:lt]); pre > 0 {
					w.writeLines(text)
				} else {
					w.write(text)
				}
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
			if hidden.name == "" {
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
		if hidden.name != "" && !hidden.endsBefore(name, closing) {
			continue
		}
		// A page is not hidden as a whole: its script shows it.
		if !closing && !voidElements[name] && name != "body" && name != "html" && isHidden(tag, hidesPreheader) {
			hidden = hiddenElement{name: name, depth: 1}
			continue
		}
		if name == "pre" {
			if closing {
				pre = max(0, pre-1)
			} else {
				pre++
				// The line break right after the tag is not shown.
				s = strings.TrimPrefix(strings.TrimPrefix(s, "\r"), "\n")
			}
		}
		if n := blockElements[name]; n > 0 {
			if name == "br" { // two of them are an empty line
				w.brk++
			} else {
				w.lineBreak(n)
			}
		} else if apartElements[name] {
			w.space = true
		}
	}
	return strings.ToValidUTF8(w.b.String(), "")
}

// hiddenElement is the hidden element the reader is in; no name, none.
type hiddenElement struct {
	name  string
	depth int // elements of the same name open, or of scopes for an optionalEnd
}

// optionalEnd is an element HTML lets stand without its closing tag: another
// tag ends it, unless that tag is inside a scope of its own (a table in a cell).
type optionalEnd struct {
	scopes, opening, closing map[string]bool
}

var optionalEnds = func() map[string]optionalEnd {
	set := func(names string) map[string]bool {
		m := map[string]bool{}
		for _, n := range strings.Fields(names) {
			m[n] = true
		}
		return m
	}
	const groups = " tbody thead tfoot"
	table, list := set("table"), set("ul ol")
	cell := optionalEnd{table, set("td th tr" + groups), set("tr table" + groups)}
	term := optionalEnd{set("dl"), set("dt dd"), set("dl")}
	// A paragraph ends at any block, and with the block around it.
	p := optionalEnd{opening: set("td th"), closing: set("td th body html")}
	for n := range blockElements {
		if n != "br" {
			p.opening[n], p.closing[n] = true, true
		}
	}
	return map[string]optionalEnd{
		"p": p, "td": cell, "th": cell, "dt": term, "dd": term,
		"tr": {table, set("tr" + groups), set("table" + groups)},
		"li": {list, set("li"), list},
	}
}()

// endsBefore follows a tag inside the hidden element. It tells whether the
// element ended before that tag, which is then to be read as usual; the
// element's own closing tag belongs to it.
func (h *hiddenElement) endsBefore(name string, closing bool) bool {
	end, optional := optionalEnds[h.name]
	nests := name == h.name
	if optional {
		nests = end.scopes[name]
	}
	switch {
	case optional && h.depth == 1 && name == h.name && closing:
		h.name = ""
		return false
	case optional && h.depth == 1 && (closing && end.closing[name] || !closing && end.opening[name]):
		h.name = ""
		return true
	case nests && closing:
		if h.depth--; h.depth == 0 {
			h.name = ""
		}
	case nests:
		h.depth++
	}
	return false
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
