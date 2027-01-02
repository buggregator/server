package mcpdebug

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// A version of a server is a list of its tools that differs from its others, see
// saveList: servers often change them and keep the number.

// versionsOf are the versions of the tools at the address the server has now, the
// last seen first. items says whether their entries are read too.
func (m *Module) versionsOf(ctx context.Context, srv *serverRow, items bool) ([]*toolVersion, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT hash, by, client, version, first_seen, last_seen, count, size, content, truncated, IIF(?, items, '[]')
		FROM mcp_lists WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC`, items, srv.ID, tools.name, srv.listTarget())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*toolVersion
	for rows.Next() {
		v := &toolVersion{}
		var first, last int64
		if err := rows.Scan(&v.Hash, &v.By, &v.Client, &v.Version, &first, &last, &v.Count, &v.Size, &v.Content, &v.Cut, &v.Items); err != nil {
			return nil, err
		}
		v.first, v.Seen = time.UnixMilli(first), time.UnixMilli(last)
		list = append(list, v)
	}
	return list, rows.Err()
}

type toolVersion struct {
	listRow
	first time.Time
	more  bool // it had tools that were only counted, see byName
}

func (v *toolVersion) json() map[string]any {
	out := map[string]any{"hash": v.Hash, "version": orNull(v.Version), "by": v.By, "client": orNull(v.Client), "first_seen_at": stamp(v.first), "seen_at": stamp(v.Seen),
		"count": v.Count, "size": nil, "tokens_about": nil, "content": v.Content, "truncated": v.Cut}
	if v.Size.Valid {
		out["size"], out["tokens_about"] = v.Size.Int64, tokensAbout(int(v.Size.Int64))
	}
	return out
}

func (m *Module) listVersions(r *http.Request) (any, error) {
	m.rec.queue.Flush()
	srv, err := m.oneServer(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	list, err := m.versionsOf(r.Context(), srv, false)
	if err != nil {
		return nil, err
	}
	data := make([]any, len(list))
	for i, v := range list {
		data[i] = v.json()
	}
	return map[string]any{"data": data}, nil
}

// fieldChange is one field of a tool that differs. Without was it is new,
// without now it is gone.
type fieldChange struct {
	Path []string        `json:"path"`
	Was  json.RawMessage `json:"was,omitempty"`
	Now  json.RawMessage `json:"now,omitempty"`
}

// compareVersions says what changed in the tools from one version to another: by
// default from the last but one to the last.
func (m *Module) compareVersions(r *http.Request) (any, error) {
	m.rec.queue.Flush()
	srv, err := m.oneServer(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	list, err := m.versionsOf(r.Context(), srv, true)
	if err != nil {
		return nil, err
	}
	// pick finds the version of a parameter; without one it is the newest before
	// the place from.
	pick := func(name string, from int) (int, error) {
		hash := r.URL.Query().Get(name)
		if hash == "" {
			if from >= len(list) && len(list) > 1 {
				return 0, conflictError(fmt.Sprintf("no version of the tools of «%s» was seen before this one: there is nothing to compare", srv.Name))
			}
			if from >= len(list) {
				return 0, conflictError(fmt.Sprintf("of the tools of «%s» %d versions were seen: there is nothing to compare", srv.Name, len(list)))
			}
			return from, nil
		}
		i := slices.IndexFunc(list, func(v *toolVersion) bool { return v.Hash == hash })
		if i < 0 {
			return 0, notFoundError(name + ": no such version of the tools, GET …/versions has those there are")
		}
		return i, nil
	}
	to, err := pick("to", 0)
	if err != nil {
		return nil, err
	}
	from, err := pick("from", to+1)
	if err != nil {
		return nil, err
	}
	was, wasTwice, err := list[from].byName()
	if err != nil {
		return nil, err
	}
	now, nowTwice, err := list[to].byName()
	if err != nil {
		return nil, err
	}
	added, removed, changed, same, unknown := []any{}, []any{}, []any{}, 0, 0
	for _, name := range sortedKeys(was) {
		switch {
		case now[name] != nil:
		case list[to].more:
			unknown++
		default:
			removed = append(removed, map[string]any{"name": name, "was": was[name]})
		}
	}
	for _, name := range sortedKeys(now) {
		old, tool := was[name], now[name]
		if old == nil {
			if list[from].more {
				unknown++
			} else {
				added = append(added, map[string]any{"name": name, "now": tool})
			}
			continue
		}
		fields := changesOf(nil, old, tool)
		switch {
		case wasTwice[name] || nowTwice[name] || list[from].onlyName(old) || list[to].onlyName(tool):
			unknown++
		case len(fields) == 0:
			same++
		default:
			changed = append(changed, map[string]any{"name": name, "was": old, "now": tool, "fields": fields})
		}
	}
	return map[string]any{"from": list[from].json(), "to": list[to].json(), "added": added, "removed": removed, "changed": changed,
		"same": same, "not_compared": unknown}, nil
}

// byName are the tools of a version as the server described them. twice: names
// that more than one of them has, so nobody can say which became which.
func (v *toolVersion) byName() (all map[string]json.RawMessage, twice map[string]bool, err error) {
	var items []listItem
	if err := json.Unmarshal([]byte(v.Items), &items); err != nil {
		return nil, nil, err
	}
	v.more = v.Count > len(items)
	all, twice = make(map[string]json.RawMessage, len(items)), map[string]bool{}
	for _, it := range items {
		var tool struct{ Name string }
		if json.Unmarshal(it.Item, &tool) == nil && tool.Name != "" {
			twice[tool.Name] = twice[tool.Name] || all[tool.Name] != nil
			all[tool.Name] = it.Item
		}
	}
	return all, twice, nil
}

// onlyName: nothing but its name is kept of the tool.
func (v *toolVersion) onlyName(tool json.RawMessage) bool {
	var fields map[string]json.RawMessage
	return (!v.Content || v.Cut) && json.Unmarshal(tool, &fields) == nil && len(fields) == 1
}

// maxDepth: each level is decoded again, so what is deeper is one value.
const maxDepth = 32

// changesOf goes down into objects as long as both sides are one. A list is
// compared as a whole.
func changesOf(path []string, was, now json.RawMessage) []fieldChange {
	if bytes.Equal(canonical(was), canonical(now)) {
		return nil
	}
	var a, b map[string]json.RawMessage
	if len(path) == maxDepth || !isObject(was) || !isObject(now) || json.Unmarshal(was, &a) != nil || json.Unmarshal(now, &b) != nil {
		return []fieldChange{{slices.Clone(path), was, now}}
	}
	names := sortedKeys(a)
	for _, name := range sortedKeys(b) {
		if a[name] == nil {
			names = append(names, name)
		}
	}
	var all []fieldChange
	for _, name := range names {
		at := append(slices.Clone(path), name)
		if a[name] == nil || b[name] == nil {
			all = append(all, fieldChange{at, a[name], b[name]})
		} else {
			all = append(all, changesOf(at, a[name], b[name])...)
		}
	}
	return all
}
