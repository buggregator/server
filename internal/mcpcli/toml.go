package mcpcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

var tomlFormat = &format{args: "args = ["}

func init() { tomlFormat.parse = parseTOML } // it names its format itself

const tomlServers = "mcp_servers"

func parseTOML(raw []byte) (*text, error) {
	t := &text{format: tomlFormat, raw: raw, servers: map[string]*textServer{}}
	var doc map[string]any
	if err := toml.Unmarshal(raw, &doc); err != nil {
		var wrong *toml.DecodeError
		if errors.As(err, &wrong) { // its words may have a value in them
			line, _ := wrong.Position()
			return nil, fmt.Errorf("line %d is no valid TOML", line)
		}
		return nil, errors.New("it is no valid TOML")
	}
	servers, ok := doc[tomlServers].(map[string]any)
	if !ok && doc[tomlServers] != nil {
		return nil, errors.New("its mcp_servers are not a list of servers by name")
	}
	for name, v := range servers {
		fields, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("its server «%s» is no table", name)
		}
		srv := &textServer{entry: entry{}, at: map[string]place{}}
		for field, v := range fields {
			value, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("%s of its server «%s»: %w", field, name, err)
			}
			srv.entry[field] = value
		}
		t.servers[name] = srv
	}

	p := &unstable.Parser{}
	p.Reset(raw)
	var table []string
	for p.NextExpression() {
		switch e := p.Expression(); e.Kind {
		case unstable.Table, unstable.ArrayTable:
			table, _ = tomlKey(e)
		case unstable.KeyValue:
			t.note(table, e, false)
		}
	}
	return t, p.Error()
}

func tomlKey(n *unstable.Node) (words []string, last unstable.Range) {
	for it := n.Key(); it.Next(); {
		words, last = append(words, string(it.Node().Data)), it.Node().Raw
	}
	return words, last
}

func rangeOf(r unstable.Range) span { return span{int(r.Offset), int(r.Offset + r.Length)} }

// note keeps the place of a field when it is one of a server.
func (t *text) note(table []string, kv *unstable.Node, inline bool) {
	words, last := tomlKey(kv)
	path := slices.Concat(table, words)
	value := kv.Value()
	if path[0] != tomlServers || len(path) > 3 {
		return
	}
	if len(path) < 3 {
		if value.Kind == unstable.InlineTable {
			for it := value.Children(); it.Next(); {
				if it.Node().Kind == unstable.KeyValue {
					t.note(path, it.Node(), true)
				}
			}
		}
		return
	}
	srv := t.servers[path[1]]
	if srv == nil {
		return
	}
	whole := rangeOf(kv.Raw)
	at := place{key: whole.from, last: rangeOf(last).from, inline: inline}
	from := rangeOf(last).to
	from += bytes.IndexByte(t.raw[from:], '=') + 1
	from += len(t.raw[from:]) - len(bytes.TrimLeft(t.raw[from:], " \t"))
	at.value = span{from, whole.to}
	if value.Kind == unstable.Array {
		for it := value.Children(); it.Next(); {
			at.items = append(at.items, rangeOf(it.Node().Raw))
		}
	}
	srv.at[path[2]] = at
}
