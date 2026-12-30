package event

import (
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"
	"unicode/utf8"
)

// Viewer is implemented by a PreviewMapper whose events have a summary, fields
// and a text of their own: what the API lists them with and searches them by.
// The names of the fields are those of Buggregator Trap's MCP tools.
type Viewer interface {
	// FieldNames are the fields View may give.
	FieldNames() []string
	// View is one line about the event and its fields: strings, numbers or
	// lists of strings. An empty value is no field.
	View(payload json.RawMessage) (summary string, fields map[string]any)
	// Text is the event as a reader sees it.
	Text(payload json.RawMessage) string
}

// FieldTrace is the field of the types whose events carry a trace id; its
// value is the trace facet unless View gives one.
const FieldTrace = "trace_id"

// Fields returns the names of the fields the events of any registered type
// have, with the types that have them.
func (r *PreviewRegistry) Fields() map[string][]string {
	fields := map[string][]string{}
	for eventType, mapper := range r.mappers {
		if v, ok := mapper.(Viewer); ok {
			for _, name := range v.FieldNames() {
				fields[name] = append(fields[name], eventType)
			}
		}
	}
	return fields
}

// Describe returns the summary and the fields of an event. An event of no
// Viewer, or of a shape it cannot read, still has a summary: its type at least.
func (r *PreviewRegistry) Describe(ev Event) (summary string, fields map[string]any) {
	mapper := r.Get(ev.Type)
	if v, ok := mapper.(Viewer); ok {
		summary, fields = v.View(ev.Payload)
		if _, has := fields[FieldTrace]; !has && slices.Contains(v.FieldNames(), FieldTrace) {
			if trace := FacetMap(r.Facets(ev.Type, ev.Payload))[FacetTrace]; len(trace) > 0 {
				if fields == nil {
					fields = map[string]any{}
				}
				fields[FieldTrace] = trace[0]
			}
		}
	} else if mapper != nil {
		summary = Plain(TruncateText(mapper.ToSearchableText(ev.Payload), 4*summaryLen))
	}
	for name, value := range fields {
		if value == "" || value == nil {
			delete(fields, name)
		} else if list, ok := value.([]string); ok {
			if list = slices.DeleteFunc(list, func(s string) bool { return s == "" }); len(list) == 0 {
				delete(fields, name)
			} else {
				fields[name] = list
			}
		}
	}
	if fields == nil {
		fields = map[string]any{}
	}
	if summary = Shorten(summary); summary == "" {
		summary = ev.Type
	}
	return summary, fields
}

// Text returns the event as a reader sees it, else its payload as JSON.
func (r *PreviewRegistry) Text(ev Event) string {
	if v, ok := r.Get(ev.Type).(Viewer); ok {
		if text := strings.TrimSpace(v.Text(ev.Payload)); text != "" {
			return text
		}
	}
	return PrettyJSON(ev.Payload)
}

// Described is an event with its summary and fields.
type Described struct {
	Event
	Summary string         `json:"summary"`
	Fields  map[string]any `json:"fields"`
}

// Described adds the summary and the fields to an event.
func (r *PreviewRegistry) Described(ev Event) Described {
	d := Described{Event: ev}
	d.Summary, d.Fields = r.Describe(ev)
	return d
}

const summaryLen = 160

// Shorten makes a summary: one line of at most 160 characters.
func Shorten(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }), " ")
	s = strings.TrimSpace(strings.ToValidUTF8(s, "\uFFFD"))
	if utf8.RuneCountInString(s) > summaryLen {
		return string([]rune(s)[:summaryLen]) + "…"
	}
	return s
}

// StripTags is HTML without its tags, scripts and styles, with the line breaks
// it has. A text that is no HTML stays as it is, but for its entities. It takes
// one pass for each: a message may have any number of tags that never close.
func StripTags(s string) string {
	if strings.Contains(s, "<") {
		s = withoutTags(withoutCode(s))
	}
	return html.UnescapeString(s)
}

// withoutCode cuts out <script …>…</script> and <style …>…</style>.
func withoutCode(s string) string {
	low := lowerASCII(s)
	var b strings.Builder
	kept := 0
	open := map[string]bool{"script": true, "style": true} // false: none closes any more
	for i := 0; ; {
		at := strings.Index(low[i:], "<s")
		if at < 0 {
			break
		}
		at += i
		i = at + 1
		for name, closes := range open {
			after := at + 1 + len(name)
			if !closes || !strings.HasPrefix(low[at+1:], name) || (after < len(low) && isWordByte(low[after])) {
				continue
			}
			end := strings.Index(low[after:], "</"+name+">")
			if end < 0 {
				open[name] = false
				continue
			}
			b.WriteString(s[kept:at])
			kept = after + end + len(name) + 3
			i = kept
			break
		}
	}
	return b.String() + s[kept:]
}

// withoutTags cuts out the comments and the tags.
func withoutTags(s string) string {
	var b strings.Builder
	comments := true // false: none closes any more
	for {
		at := strings.IndexByte(s, '<')
		if at < 0 {
			return b.String() + s
		}
		b.WriteString(s[:at])
		s = s[at:]
		if comments && strings.HasPrefix(s, "<!--") {
			if end := strings.Index(s[4:], "-->"); end >= 0 {
				s = s[4+end+3:]
				continue
			}
			comments = false
		}
		name := strings.TrimPrefix(s[1:], "/")
		if name == "" || !(name[0] == '!' || 'a' <= name[0]|0x20 && name[0]|0x20 <= 'z') {
			b.WriteByte('<')
			s = s[1:]
			continue
		}
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return b.String() + s // no tag closes any more
		}
		s = s[end+1:]
	}
}

func isWordByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// lowerASCII keeps the length of s, unlike strings.ToLower.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// Plain is a value of a payload on one line: a string without HTML tags, else
// its JSON; "" for null.
func Plain(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return strings.Join(strings.Fields(StripTags(v)), " ")
	case bool, float64, json.Number, int:
		return fmt.Sprint(JSONText(v))
	}
	return strings.Join(strings.Fields(JSONText(v)), " ")
}

// Labeled is "label: text", or the one of them that is not empty.
func Labeled(label, text string) string {
	if label == "" || text == "" {
		return label + text
	}
	return label + ": " + text
}

// JSONText is a value as JSON on one line, with < > & as they are.
func JSONText(v any) string { return encodeJSON(v, "") }

// PrettyJSON is a JSON document with indents; what is no JSON stays as it is.
func PrettyJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	return encodeJSON(v, "  ")
}

func encodeJSON(v any, indent string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// TextLines builds a text of "Name: value" lines and sections.
type TextLines struct{ b strings.Builder }

// Line adds "name: value", nothing for an empty value.
func (t *TextLines) Line(name, value string) {
	if value != "" {
		t.b.WriteString(name + ": " + value + "\n")
	}
}

// Section adds a value under its name after an empty line: a string as it is,
// another as JSON; nothing for an empty one.
func (t *TextLines) Section(name string, value any) {
	var text string
	switch v := value.(type) {
	case nil:
	case string:
		text = v
	case []any:
		if len(v) > 0 {
			text = encodeJSON(v, "  ")
		}
	case map[string]any:
		if len(v) > 0 {
			text = encodeJSON(v, "  ")
		}
	default:
		text = encodeJSON(v, "  ")
	}
	if text = strings.TrimRight(text, "\n"); strings.TrimSpace(text) == "" {
		return
	}
	if t.b.Len() > 0 {
		t.b.WriteByte('\n')
	}
	if name != "" {
		t.b.WriteString(name + ":\n")
	}
	t.b.WriteString(text + "\n")
}

func (t *TextLines) String() string { return t.b.String() }

// SearchTerms splits a search into words; text in double quotes stays one
// phrase. An unclosed quote runs to the end.
func SearchTerms(search string) []string {
	var terms []string
	for i, part := range strings.Split(search, `"`) {
		if i%2 == 1 {
			if p := strings.TrimSpace(part); p != "" {
				terms = append(terms, p)
			}
			continue
		}
		terms = append(terms, strings.Fields(part)...)
	}
	return terms
}
