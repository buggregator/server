package luaplugins

import (
	"fmt"
	"math"
	"slices"
	"strings"

	lua "github.com/wippyai/go-lua"
)

// Caps of a card. Over one is an error: nothing is cut silently.
const (
	maxTitle   = 300
	maxLabels  = 20
	maxLabel   = 100
	maxBlocks  = 50
	maxRows    = 500
	maxColumns = 20
	maxCard    = 512 << 10
	maxSeries  = 100
	maxNumbers = 10
	maxNumber  = 40 // of its name
)

// Card is what a plugin's parse returns, checked. Every text is a string,
// never markup.
type Card struct {
	Title  string  `json:"title"`
	Labels []Label `json:"labels"`
	Blocks []Block `json:"blocks"`
	// A card of a series adds one point to its history: see runs.go.
	Series  string   `json:"series,omitempty"`
	Numbers []Number `json:"numbers,omitempty"`
}

// Number is one value of a run, in the order the plugin gave.
type Number struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
}

type Label struct {
	Text  string `json:"text"`
	Color string `json:"color"`
}

type Item struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Block is one ready-made part of a card; Type says which fields it has.
type Block struct {
	Type     string     `json:"type"`
	Title    string     `json:"title,omitempty"`
	Text     *string    `json:"text,omitempty"`
	Labels   []Label    `json:"labels,omitzero"`
	Items    []Item     `json:"items,omitzero"`
	Columns  []string   `json:"columns,omitzero"`
	Rows     [][]string `json:"rows,omitzero"`
	Language *string    `json:"language,omitempty"`
	Code     *string    `json:"code,omitempty"`
}

var blockFields = map[string][]string{
	"text": {"text"}, "labels": {"labels"}, "keyvalue": {"items"}, "table": {"columns", "rows"}, "code": {"code", "language"},
}

var colors = []string{"gray", "blue", "green", "yellow", "red"}

// cardReader turns Lua values into a Card and keeps the first error.
type cardReader struct {
	size     int
	err      error
	warnings []string
}

// known notes the fields of t that this version does not know.
func (r *cardReader) known(t *lua.LTable, at string, fields ...string) {
	if len(r.warnings) < 20 {
		r.warnings = append(r.warnings, unknownKeys(t, at, fields...)...)
	}
}

func (r *cardReader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("card: "+format, args...)
	}
}

// text reads a string, number or boolean; nil is "".
func (r *cardReader) text(v lua.LValue, at string) string {
	var s string
	switch v := v.(type) {
	case *lua.LNilType:
	case lua.LString:
		s = strings.ToValidUTF8(string(v), "\uFFFD")
	case lua.LNumber, lua.LInteger, lua.LBool:
		s = v.String()
	default:
		r.fail("%s must be text, got %s", at, v.Type())
	}
	if r.size += len(s); r.size > maxCard {
		r.fail("over %d KB of text", maxCard>>10)
	}
	return s
}

// list reads a list of at most limit values; nil is an empty one.
func (r *cardReader) list(v lua.LValue, at string, limit int) []lua.LValue {
	if v == lua.LNil {
		return nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		r.fail("%s must be a list, got %s", at, v.Type())
		return nil
	}
	n := t.Len()
	if n > limit {
		r.fail("%s has %d entries, at most %d", at, n, limit)
		return nil
	}
	out := make([]lua.LValue, n)
	for i := range out {
		out[i] = t.RawGetInt(i + 1)
	}
	return out
}

func (r *cardReader) labels(v lua.LValue, at string) []Label {
	out := []Label{}
	for i, v := range r.list(v, at, maxLabels) {
		at := fmt.Sprintf("%s[%d]", at, i+1)
		l := Label{Color: colors[0]}
		if t, ok := v.(*lua.LTable); ok {
			r.known(t, at+".", "text", "color")
			l.Text = r.text(t.RawGetString("text"), at+".text")
			if c := r.text(t.RawGetString("color"), at+".color"); c != "" {
				l.Color = c
			}
		} else {
			l.Text = r.text(v, at)
		}
		if len([]rune(l.Text)) > maxLabel {
			r.fail("%s is over %d characters", at, maxLabel)
		}
		if !slices.Contains(colors, l.Color) {
			r.fail("%s.color must be one of %s", at, strings.Join(colors, ", "))
		}
		out = append(out, l)
	}
	return out
}

func (r *cardReader) block(v lua.LValue, at string) Block {
	t, ok := v.(*lua.LTable)
	if !ok {
		r.fail("%s must be a table, got %s", at, v.Type())
		return Block{}
	}
	field := func(name string) lua.LValue { return t.RawGetString(name) }
	textField := func(name string) *string {
		s := r.text(field(name), at+"."+name)
		return &s
	}
	b := Block{Type: r.text(field("type"), at+".type"), Title: r.text(field("title"), at+".title")}
	if fields, ok := blockFields[b.Type]; ok {
		r.known(t, at+".", append(fields, "type", "title")...)
	}
	switch b.Type {
	case "text":
		b.Text = textField("text")
	case "labels":
		b.Labels = r.labels(field("labels"), at+".labels")
	case "keyvalue":
		b.Items = []Item{}
		for i, v := range r.list(field("items"), at+".items", maxRows) {
			at := fmt.Sprintf("%s.items[%d]", at, i+1)
			pair, ok := v.(*lua.LTable)
			if !ok {
				r.fail("%s must be {key, value}, got %s", at, v.Type())
				break
			}
			b.Items = append(b.Items, Item{Key: r.text(pair.RawGetInt(1), at+" key"), Value: r.text(pair.RawGetInt(2), at+" value")})
		}
	case "table":
		b.Columns, b.Rows = []string{}, [][]string{}
		for i, v := range r.list(field("columns"), at+".columns", maxColumns) {
			b.Columns = append(b.Columns, r.text(v, fmt.Sprintf("%s.columns[%d]", at, i+1)))
		}
		if len(b.Columns) == 0 {
			r.fail("%s.columns is empty", at)
		}
		for i, v := range r.list(field("rows"), at+".rows", maxRows) {
			at := fmt.Sprintf("%s.rows[%d]", at, i+1)
			row, ok := v.(*lua.LTable)
			if !ok {
				r.fail("%s must be a list, got %s", at, v.Type())
				break
			}
			// By the columns, not by the row's length: a nil cell is "".
			cells := make([]string, len(b.Columns))
			for c := range cells {
				cells[c] = r.text(row.RawGetInt(c+1), fmt.Sprintf("%s[%d]", at, c+1))
			}
			b.Rows = append(b.Rows, cells)
		}
	case "code":
		b.Language, b.Code = textField("language"), textField("code")
	default:
		r.fail("%s.type %q must be text, labels, keyvalue, table or code", at, b.Type)
	}
	return b
}

// readCard checks what parse returned. An empty title becomes the plugin's
// name; warnings name the fields that do nothing, besides those in others.
func readCard(t *lua.LTable, plugin string, others ...string) (card *Card, warnings []string, err error) {
	r := &cardReader{}
	r.known(t, "", append(others, "title", "labels", "blocks", "series", "numbers")...)
	c := &Card{Title: r.text(t.RawGetString("title"), "title"), Labels: r.labels(t.RawGetString("labels"), "labels"), Blocks: []Block{}}
	if c.Title == "" {
		c.Title = plugin
	}
	if len([]rune(c.Title)) > maxTitle {
		r.fail("title is over %d characters", maxTitle)
	}
	for i, v := range r.list(t.RawGetString("blocks"), "blocks", maxBlocks) {
		c.Blocks = append(c.Blocks, r.block(v, fmt.Sprintf("blocks[%d]", i+1)))
		if r.err != nil {
			break
		}
	}
	c.Series, c.Numbers = r.series(t.RawGetString("series"), t.RawGetString("numbers"))
	return c, r.warnings, r.err
}

// series reads the two fields that go together.
func (r *cardReader) series(name, numbers lua.LValue) (string, []Number) {
	s := strings.TrimSpace(r.text(name, "series"))
	if len([]rune(s)) > maxSeries {
		r.fail("series is over %d characters", maxSeries)
	}
	var out []Number
	seen := map[string]bool{}
	for i, v := range r.list(numbers, "numbers", maxNumbers) {
		at := fmt.Sprintf("numbers[%d]", i+1)
		pair, ok := v.(*lua.LTable)
		if !ok {
			r.fail("%s must be {name, number}, got %s", at, v.Type())
			break
		}
		n := Number{Name: r.text(pair.RawGetInt(1), at+" name")}
		switch v := pair.RawGetInt(2).(type) {
		case lua.LInteger:
			n.Value = float64(v)
		case lua.LNumber:
			n.Value = float64(v)
		default:
			r.fail("%s must have a number, got %s", at, v.Type())
		}
		switch {
		case math.IsNaN(n.Value) || math.IsInf(n.Value, 0):
			r.fail("%s must be a finite number", at)
		case n.Name == "" || len([]rune(n.Name)) > maxNumber:
			r.fail("%s must have a name of at most %d characters", at, maxNumber)
		case seen[n.Name]:
			r.fail("%s: the name %q is there twice", at, n.Name)
		}
		seen[n.Name] = true
		out = append(out, n)
	}
	if (s == "") != (len(out) == 0) {
		r.fail("series and numbers go together: a name, and at least one {name, number}")
	}
	return s, out
}
