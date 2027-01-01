package mcpcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// jsonFormat is JSON as editors read it, with comments and a comma before a
// closing bracket, and its servers in the member of this name.
func jsonFormat(servers string) *format {
	f := &format{args: `"args": [`}
	f.parse = func(raw []byte) (*text, error) { return f.parseJSON(raw, servers) }
	return f
}

func (f *format) parseJSON(raw []byte, list string) (*text, error) {
	t := &text{format: f, raw: raw, servers: map[string]*textServer{}}
	plain := plainJSON(raw)
	if len(bytes.TrimSpace(plain)) == 0 {
		return t, nil
	}
	var any json.RawMessage
	if err := json.Unmarshal(plain, &any); err != nil {
		return nil, err
	}
	top, err := members(plain, span{0, len(plain)})
	if err != nil {
		return nil, err
	}
	for _, m := range top {
		if m.name != list || string(plain[m.value.from:m.value.to]) == "null" {
			continue
		}
		clear(t.servers) // of two with one name the last counts
		servers, err := members(plain, m.value)
		if err != nil {
			return nil, fmt.Errorf("its %s are not a list of servers by name: %w", list, err)
		}
		for _, s := range servers {
			fields, err := members(plain, s.value)
			if err != nil {
				return nil, fmt.Errorf("its server «%s»: %w", s.name, err)
			}
			srv := &textServer{entry: entry{}, at: map[string]place{}}
			for _, field := range fields {
				srv.entry[field.name] = json.RawMessage(plain[field.value.from:field.value.to])
				at := place{key: field.key, last: field.key, value: field.value, inline: true}
				if plain[field.value.from] == '[' {
					at.items = elements(plain, field.value)
				}
				srv.at[field.name] = at
			}
			t.servers[s.name] = srv
		}
	}
	return t, nil
}

// plainJSON puts spaces over comments and commas before a closing bracket, so
// that every place stays the same.
func plainJSON(raw []byte) []byte {
	out := bytes.Clone(raw)
	value := false // whether one stands before this place
	comma := -1    // the last one, with nothing but spaces after it
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(out); i++ {
		switch b := out[i]; {
		case b == '"':
			for i++; i < len(out) && out[i] != '"'; i++ {
				if out[i] == '\\' {
					i++
				}
			}
			comma, value = -1, true
		case b == '/' && i+1 < len(out) && (out[i+1] == '/' || out[i+1] == '*'):
			end, open := "\n", out[i+1] == '/'
			if !open {
				end = "*/"
			}
			n := bytes.Index(out[i+2:], []byte(end))
			switch {
			case n < 0 && !open:
				return out // no end: it is no JSON
			case n < 0:
				n = len(out)
			default:
				n += i + 2 + len(end)
			}
			blank(i, n)
			i = n - 1
		case b == ',':
			if comma = -1; value {
				comma = i
			}
			value = false
		case b == '}' || b == ']':
			if comma >= 0 {
				out[comma] = ' '
			}
			comma, value = -1, true
		case !strings.ContainsRune(" \t\r\n", rune(b)):
			comma, value = -1, b != '[' && b != '{'
		}
	}
	return out
}

// member is a field of an object: where its key begins, and its value.
type member struct {
	name  string
	key   int
	value span
}

func members(plain []byte, at span) ([]member, error) {
	d := json.NewDecoder(bytes.NewReader(plain[at.from:at.to]))
	if open, err := d.Token(); err != nil || open != json.Delim('{') {
		return nil, fmt.Errorf("it is no object")
	}
	var out []member
	for d.More() {
		from := at.from + int(d.InputOffset())
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		to := at.from + int(d.InputOffset())
		from += bytes.IndexByte(plain[from:], '"')
		out = append(out, member{key.(string), from, span{to - len(v), to}})
	}
	return out, nil
}

func elements(plain []byte, at span) (out []span) {
	d := json.NewDecoder(bytes.NewReader(plain[at.from:at.to]))
	_, _ = d.Token() // it was read before, as the rest
	for d.More() {
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil
		}
		to := at.from + int(d.InputOffset())
		out = append(out, span{to - len(v), to})
	}
	return out
}
