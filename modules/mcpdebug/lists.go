package mcpdebug

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
)

const (
	maxVersions     = 20      // kept of one list
	maxVersionBytes = 8 << 20 // and of their contents, the newest is always kept
	maxListBytes    = 2 << 20 // of one list; the entries after that keep their names
	maxNameBytes    = 1 << 20 // and of those names; the entries after that are only counted
	maxListItems    = 10_000  // as are those after so many
	maxOpenPages    = 20      // lists that are being read page by page
	maxOpenBytes    = 16 << 20
)

// pagesFor is how long a list waits for its next page.
var pagesFor = 5 * time.Minute

// listKind is a list a server has.
type listKind struct {
	name   string // of it in the API, in the answer and in the capabilities
	method string
	use    string // the method that uses an entry
	place  int    // in face.Lists
}

var (
	tools     = &listKind{"tools", "tools/list", "tools/call", 0}
	resources = &listKind{"resources", "resources/list", "resources/read", 1}
	prompts   = &listKind{"prompts", "prompts/list", "prompts/get", 2}
	listKinds = []*listKind{tools, resources, prompts}
)

func listKindOf(method string) *listKind {
	for _, k := range listKinds {
		if k.method == method {
			return k
		}
	}
	return nil
}

// in is the page of the list in an answer, nil when there is none.
func (k *listKind) in(r *result) []json.RawMessage {
	return [...][]json.RawMessage{r.Tools, r.Resources, r.Prompts}[k.place]
}

// count is where a server keeps how many it has.
func (k *listKind) count(f *face) *sql.NullInt64 {
	return [...]*sql.NullInt64{&f.Tools, &f.Resources, &f.Prompts}[k.place]
}

// listItem is one entry as it is stored.
type listItem struct {
	Size int             `json:"size"` // as sent, 0: not known
	Item json.RawMessage `json:"item"`
	name json.RawMessage // the entry without its contents
	hash [sha256.Size]byte
}

// readItems reads a page of a list. In a list of tools «password» is the name
// of a field, so nothing is hidden there.
func (k *listKind) readItems(page []json.RawMessage, content, sized bool, keys *secrets.Keys) []listItem {
	items := make([]listItem, len(page))
	for i, raw := range page {
		clean := keys.JSON(raw)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(clean, &fields)
		names := map[string]string{}
		for _, field := range []string{"name", "uri"} {
			var v string
			if json.Unmarshal(fields[field], &v) == nil && v != "" {
				names[field] = v
			}
		}
		if uri := names["uri"]; uri != "" {
			names["uri"] = secrets.URL(uri)
			fields["uri"] = marshal(names["uri"])
			clean = marshal(fields)
		}
		if k.name != "tools" {
			clean, _ = secrets.JSON(clean)
		}
		it := listItem{name: marshal(names)}
		it.Item = it.name
		var compact bytes.Buffer
		if content && json.Compact(&compact, clean) == nil {
			it.Item = compact.Bytes()
		}
		if sized {
			compact = bytes.Buffer{}
			_ = json.Compact(&compact, raw)
			it.Size = compact.Len()
		}
		it.hash = sha256.Sum256(canonical(it.Item))
		items[i] = it
	}
	return items
}

// canonical is the same for the same JSON with its fields in another order.
func canonical(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return raw
	}
	return marshal(v)
}

// nextCursor is the key of the next page, "" when this was the last. Before
// 2026-07-28 servers said so with an empty cursor as well.
func nextCursor(raw json.RawMessage, protocol string) string {
	key := idKey(raw)
	if key == `""` && protocol < modern {
		return ""
	}
	return key
}

// pages is a list as far as it was read.
type pages struct {
	items []listItem
	count int
	size  int // as sent
	bytes int // of what is kept
	cut   bool
	at    time.Time
	over  *time.Timer // nobody asked for the next page
}

func (p *pages) add(items []listItem) {
	for _, it := range items {
		p.count++
		p.size += it.Size
		if p.bytes+len(it.Item) > maxListBytes && len(it.Item) > len(it.name) {
			it.Item, p.cut = it.name, true
		}
		if p.count > maxListItems || p.bytes+len(it.Item) > maxListBytes+maxNameBytes {
			p.cut = true
			continue
		}
		p.bytes += len(it.Item)
		it.name = nil
		p.items = append(p.items, it)
	}
}

// hash is that of the entries in any order: some servers shuffle them. Of
// those only counted it knows their number.
func (p *pages) hash() string {
	all := make([][sha256.Size]byte, len(p.items))
	for i, it := range p.items {
		all[i] = it.hash
	}
	slices.SortFunc(all, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
	h := sha256.New()
	for _, one := range all {
		h.Write(one[:])
	}
	if p.count > len(p.items) {
		fmt.Fprint(h, p.count)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// listRow is a list for the writer.
type listRow struct {
	ServerID, Kind, Target, Hash, By, Client, Version string
	Seen                                              time.Time
	Count                                             int
	Size                                              sql.NullInt64
	Content, Cut                                      bool
	Items                                             string
}

// listed takes a page of a list, and stores the list when it was the last.
// r.mu is held.
func (l *link) listed(c *call, kind *listKind, items []listItem, next string) {
	r := l.rec
	key := c.session + "\n" + c.Method + "\n"
	p := &pages{}
	if c.cursor != "" {
		if p = r.pages[key+c.cursor]; p == nil {
			return // the beginning was not seen
		}
		p.over.Stop()
		delete(r.pages, key+c.cursor)
	}
	p.add(items)
	if next == "" {
		l.putList(kind, p, c.Client, c.Content)
		return
	}
	p.at = r.now()
	if r.pages == nil {
		r.pages = map[string]*pages{}
	}
	if old := r.pages[key+next]; old != nil {
		old.over.Stop()
	}
	r.pages[key+next] = p
	p.over = time.AfterFunc(pagesFor, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.pages[key+next] == p {
			delete(r.pages, key+next)
		}
	})
	for {
		oldest, total := "", 0
		for k, one := range r.pages {
			total += one.bytes
			if k != key+next && (oldest == "" || one.at.Before(r.pages[oldest].at)) {
				oldest = k
			}
		}
		if oldest == "" || len(r.pages) <= maxOpenPages && total <= maxOpenBytes {
			return
		}
		r.pages[oldest].over.Stop()
		delete(r.pages, oldest)
	}
}

// putList hands a whole list to the writer. r.mu is held.
func (l *link) putList(kind *listKind, p *pages, client string, content bool) {
	if l.srv.gone {
		return
	}
	stored := p.items
	if stored == nil {
		stored = []listItem{}
	}
	row := &listRow{ServerID: l.srv.row.ID, Kind: kind.name, Target: l.target, Hash: p.hash(), By: l.by(true), Client: client, Version: l.srv.row.Version, Seen: l.now(),
		Count: p.count, Size: sql.NullInt64{Int64: int64(p.size), Valid: !l.stripped}, Content: content, Cut: p.cut, Items: string(marshal(stored))}
	if l.target == "" || l.target == l.srv.row.Target { // the address may be another by now
		*kind.count(&l.srv.row.face) = sql.NullInt64{Int64: int64(p.count), Valid: true}
		l.srv.row.Lists[kind.place] = row.Hash
	}
	w := l.srv.written()
	w.list = row
	l.rec.queue.Put(w, len(row.Items), true)
}

// hasNone records that the server says it has no such list.
func (l *link) hasNone(kind *listKind) {
	l.rec.mu.Lock()
	defer l.rec.mu.Unlock()
	l.putList(kind, &pages{}, "", l.keep)
}

// saveList stores a list, or that it was seen again, and lets go of the oldest
// ones. The same entries may come with other sizes, or now with their contents.
func saveList(ctx context.Context, tx *sql.Tx, l *listRow) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_lists (server_id, kind, target, hash, by, client, version, first_seen, last_seen, count, size, content, truncated, items)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (server_id, kind, target, hash) DO UPDATE SET by = excluded.by, client = excluded.client, version = excluded.version, last_seen = excluded.last_seen,
			count = excluded.count, size = excluded.size, content = excluded.content, truncated = excluded.truncated, items = excluded.items`,
		l.ServerID, l.Kind, l.Target, l.Hash, l.By, l.Client, l.Version, millis(l.Seen), millis(l.Seen), l.Count, l.Size, l.Content, l.Cut, l.Items); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM mcp_lists WHERE rowid IN (SELECT id FROM (
		SELECT rowid AS id, ROW_NUMBER() OVER w AS n, SUM(octet_length(items)) OVER w AS total FROM mcp_lists WHERE server_id = ? AND kind = ?
		WINDOW w AS (ORDER BY last_seen DESC, rowid DESC ROWS UNBOUNDED PRECEDING)) WHERE n > ? OR n > 1 AND total > ?)`,
		l.ServerID, l.Kind, maxVersions, maxVersionBytes)
	return err
}

// pruneLists deletes the lists last seen before cutoff that a newer one has
// replaced.
func (m *Module) pruneLists(ctx context.Context, cutoff time.Time) error {
	_, err := m.db.ExecContext(ctx, `DELETE FROM mcp_lists WHERE last_seen < ? AND EXISTS (SELECT 1 FROM mcp_lists n
		WHERE n.server_id = mcp_lists.server_id AND n.kind = mcp_lists.kind AND n.target = mcp_lists.target AND n.last_seen > mcp_lists.last_seen)`, cutoff.UnixMilli())
	return err
}

// listTarget is the address the lists of a server are stored with.
func (s *serverRow) listTarget() string {
	if s.Transport == "stdio" {
		return "" // its command may name a version
	}
	return s.Target
}

// currentHash is the hash of the newest list, "" when there is none.
func (m *Module) currentHash(ctx context.Context, s *serverRow, kind *listKind) (hash string, err error) {
	err = m.db.QueryRowContext(ctx, `SELECT hash FROM mcp_lists WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC LIMIT 1`,
		s.ID, kind.name, s.listTarget()).Scan(&hash)
	if err == sql.ErrNoRows {
		err = nil
	}
	return hash, err
}

func (m *Module) oneServer(ctx context.Context, id string) (*serverRow, error) {
	rows, err := m.serverRows(ctx, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, notFoundError("no such server")
	}
	return &rows[0], nil
}

// getList is the newest list of a kind with the use of its entries.
func (m *Module) getList(kind *listKind) func(r *http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		ctx := r.Context()
		srv, err := m.oneServer(ctx, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		out := map[string]any{"hash": nil, "seen_at": nil, "first_seen_at": nil, "by": nil, "client": nil, "count": nil, "size": nil, "tokens_about": nil,
			"versions": 0, "content": true, "truncated": false, "refresh": m.refreshJSON(srv), "data": []any{}}
		if kind == tools {
			out["call"] = m.callable(srv)
		}
		var l listRow
		var first, last int64
		var versions int
		err = m.db.QueryRowContext(ctx, `SELECT hash, by, client, first_seen, last_seen, count, size, content, truncated, items,
			(SELECT COUNT(*) FROM mcp_lists n WHERE n.server_id = l.server_id AND n.kind = l.kind AND n.target = l.target)
			FROM mcp_lists l WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC LIMIT 1`, srv.ID, kind.name, srv.listTarget()).
			Scan(&l.Hash, &l.By, &l.Client, &first, &last, &l.Count, &l.Size, &l.Content, &l.Cut, &l.Items, &versions)
		if err == sql.ErrNoRows {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var items []listItem
		if err := json.Unmarshal([]byte(l.Items), &items); err != nil {
			return nil, err
		}
		used, err := m.usage(ctx, srv.ID, kind.use)
		if err != nil {
			return nil, err
		}
		data := make([]map[string]any, len(items))
		for i, it := range items {
			data[i] = kind.itemJSON(it, used)
		}
		out["hash"], out["by"], out["client"], out["count"], out["versions"] = l.Hash, l.By, orNull(l.Client), l.Count, versions
		out["first_seen_at"], out["seen_at"] = stamp(time.UnixMilli(first)), stamp(time.UnixMilli(last))
		if l.Size.Valid {
			out["size"], out["tokens_about"] = l.Size.Int64, tokensAbout(int(l.Size.Int64))
		}
		if kind == tools {
			for i, it := range items {
				data[i]["confirm"] = mcpwire.Destructive(it.Item) != false && srv.Transport != mockTransport
			}
		}
		out["content"], out["truncated"], out["data"] = l.Content, l.Cut, data
		return out, nil
	}
}

// tokensAbout is a guess: no two models count alike.
func tokensAbout(size int) int { return (size + 3) / 4 }

func (k *listKind) itemJSON(it listItem, used map[string]*usage) map[string]any {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(it.Item, &fields)
	text := func(name string) string {
		var s string
		_ = json.Unmarshal(fields[name], &s)
		return s
	}
	value := func(name string) any {
		if v := fields[name]; v != nil {
			return v
		}
		return nil
	}
	out := map[string]any{"name": orNull(text("name")), "title": orNull(text("title")), "description": orNull(text("description")), "size": nil, "tokens_about": nil}
	if it.Size > 0 {
		out["size"], out["tokens_about"] = it.Size, tokensAbout(it.Size)
	}
	key := text("name")
	switch k.name {
	case "tools":
		out["input_schema"], out["output_schema"], out["annotations"] = value("inputSchema"), value("outputSchema"), value("annotations")
	case "resources":
		key = text("uri")
		out["uri"], out["mime_type"], out["annotations"] = orNull(key), orNull(text("mimeType")), value("annotations")
	case "prompts":
		out["arguments"] = value("arguments")
	}
	u := used[start(key, startLen)]
	if u == nil {
		u = &usage{}
	}
	out["calls"], out["failed"], out["median_ms"] = u.calls, u.failed, u.median()
	return out
}

// usage is how agents used an entry, as far as its calls are still kept.
type usage struct {
	calls, failed int
	took          []int64 // of the answered calls, sorted
}

func (u *usage) median() any {
	n := len(u.took)
	if n == 0 {
		return nil
	}
	return (u.took[(n-1)/2] + u.took[n/2]) / 2
}

func (m *Module) usage(ctx context.Context, server, method string) (map[string]*usage, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT name, state, duration_ms, changed != '' FROM mcp_calls
		WHERE server_id = ? AND service = 0 AND method = ? AND source = 'agent' ORDER BY name, duration_ms`, server, method)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string]*usage{}
	for rows.Next() {
		var name, state string
		var took sql.NullInt64
		var changed bool
		if err := rows.Scan(&name, &state, &took, &changed); err != nil {
			return nil, err
		}
		u := all[name]
		if u == nil {
			u = &usage{}
			all[name] = u
		}
		if u.calls++; changed {
			continue // the fault and the time are those of a rule
		}
		if isFailed(state) {
			u.failed++
		}
		if took.Valid && (state == stateOK || state == stateTool || state == stateProtocol) {
			u.took = append(u.took, took.Int64)
		}
	}
	return all, rows.Err()
}
