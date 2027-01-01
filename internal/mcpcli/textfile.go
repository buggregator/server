package mcpcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// textAgent is what agents have in common whose settings are a file that a
// person writes, with comments and an order of their own. Only the bytes of
// command, args and url of an entry are changed, and only when undoing it gives
// the very same file.
type textAgent struct {
	c    *cli
	path string
}

// span is a piece of a file.
type span struct{ from, to int }

// place is where a field of a server stands in the file.
type place struct {
	key    int // where the line or member begins
	last   int // where the last part of its key begins: «args» of files.args
	value  span
	items  []span // of a list of words
	inline bool   // within { }
}

// textServer is a server with the places of its fields.
type textServer struct {
	entry entry
	at    map[string]place
}

// text is a settings file as it is on the disk.
type text struct {
	raw     []byte
	servers map[string]*textServer
}

// readText reads a file, empty when there is none.
func readText(path string) (*text, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &text{}, nil
	}
	var t *text
	if err == nil {
		t, err = parseTOML(raw)
	}
	if err != nil {
		return nil, leftAsIs(path, err)
	}
	return t, nil
}

const tomlServers = "mcp_servers"

func parseTOML(raw []byte) (*text, error) {
	t := &text{raw: raw, servers: map[string]*textServer{}}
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

// quote writes a word as JSON does, which TOML reads too.
func quote(s string) string {
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	_ = e.Encode(s) // a word
	return strings.TrimSpace(out.String())
}

// splice puts a text in the place of a piece.
type splice struct {
	span
	text string
}

func (t *text) with(changes ...splice) []byte {
	slices.SortStableFunc(changes, func(a, b splice) int { return a.from - b.from })
	var out []byte
	at := 0
	for _, c := range changes {
		out = append(append(out, t.raw[at:c.from]...), c.text...)
		at = c.to
	}
	return append(out, t.raw[at:]...)
}

var errNoWayBack = errors.New("its text cannot be changed so that it can be put back exactly")

// attach is the file with the planned entry. It fills in the record, by which
// detach gives the old file.
func (t *text) attach(ch *change, r *record) ([]byte, error) {
	srv := t.servers[ch.name]
	if srv == nil {
		return nil, errNoWayBack
	}
	var out []byte
	if ch.url != "" {
		at, ok := srv.at["url"]
		if !ok {
			return nil, errNoWayBack
		}
		r.URL = string(t.raw[at.value.from:at.value.to])
		out = t.with(splice{at.value, quote(ch.now.text("url"))})
	} else {
		at, ok := srv.at["command"]
		if !ok {
			return nil, errNoWayBack
		}
		// The old command goes into the list as it is written.
		var list strings.Builder
		for _, word := range ch.tap {
			list.WriteString(quote(word) + ", ")
		}
		list.Write(t.raw[at.value.from:at.value.to])
		r.Tap = len(ch.tap)
		words := splice{span{at.value.to, at.value.to}, ""}
		if args, ok := srv.at["args"]; ok {
			if len(args.items) > 0 {
				list.WriteString(", ")
			}
			words = splice{span{args.value.from + 1, args.value.from + 1}, list.String()}
		} else if srv.entry["args"] != nil {
			return nil, errNoWayBack
		} else {
			words.text = t.next(at) + string(t.raw[at.key:at.last]) + "args = [" + list.String() + "]"
		}
		out = t.with(splice{at.value, quote(ch.now.text("command"))}, words)
	}
	r.Wrote = mark(r, ch.now)

	// Nothing but this may have changed, and there must be a way back.
	now, err := parseTOML(out)
	if err != nil || !now.same(t, ch.name) {
		return nil, errNoWayBack
	}
	e := now.servers[ch.name].entry
	for _, field := range []string{"command", "args", "url"} {
		if string(e[field]) != "" && (entry{"": e[field]}).hash() != (entry{"": ch.now[field]}).hash() {
			return nil, errNoWayBack
		}
	}
	if len(srv.entry.with(map[string]any{"command": "", "args": "", "url": ""}).missing(e.with(map[string]any{"command": "", "args": "", "url": ""}))) > 0 {
		return nil, errNoWayBack
	}
	if back, err := now.detach(r); err != nil || !bytes.Equal(back, t.raw) {
		return nil, errNoWayBack
	}
	return out, nil
}

// next is what stands between a field and one added after it.
func (t *text) next(at place) string {
	if at.inline {
		return ", "
	}
	line := t.raw[bytes.LastIndexByte(t.raw[:at.key], '\n')+1 : at.key]
	if bytes.Contains(t.raw, []byte("\r\n")) {
		return "\r\n" + string(line)
	}
	return "\n" + string(line)
}

// same reports whether two files have the same servers, but for one.
func (t *text) same(other *text, but string) bool {
	if len(t.servers) != len(other.servers) || t.servers[but] == nil {
		return false
	}
	for name, srv := range t.servers {
		if name != but && (other.servers[name] == nil || other.servers[name].entry.hash() != srv.entry.hash()) {
			return false
		}
	}
	return true
}

// mark is the hash of what is ours in an entry, "" when there is no such thing.
func mark(r *record, e entry) string {
	if r.URL != "" {
		return entry{"url": e["url"]}.hash()
	}
	command, err := e.command()
	if err != nil || len(command) < r.Tap+2 {
		return ""
	}
	return entry{}.with(map[string]any{"command": command[:r.Tap+1]}).hash()
}

var errComment = errors.New("there is a comment among the words of Buggregator")

// onlyWords reports whether a piece of a list has nothing but these words and
// commas: what else is there, a person wrote.
func (t *text) onlyWords(piece span, words []span) bool {
	at := piece.from
	for _, w := range append(slices.Clone(words), span{piece.to, piece.to}) {
		if len(bytes.Trim(t.raw[at:w.from], ", \t\r\n")) > 0 {
			return false
		}
		at = w.to
	}
	return true
}

// ours is the name of the entry a record is of, "" for none. The person may have
// given it another one.
func (t *text) ours(r *record) string {
	if srv := t.servers[r.Name]; srv != nil {
		if mark(r, srv.entry) == r.Wrote {
			return r.Name
		}
		return ""
	}
	for name, srv := range t.servers {
		if mark(r, srv.entry) == r.Wrote {
			return name
		}
	}
	return ""
}

// detach is the file with the old entry, for an entry that is still ours.
func (t *text) detach(r *record) ([]byte, error) {
	srv := t.servers[r.Name]
	if srv == nil || mark(r, srv.entry) != r.Wrote {
		return nil, errNoWayBack
	}
	if r.URL != "" {
		at, ok := srv.at["url"]
		if !ok {
			return nil, errNoWayBack
		}
		return t.with(splice{at.value, r.URL}), nil
	}
	at, there := srv.at["command"]
	args, ok := srv.at["args"]
	if !there || !ok || len(args.items) < r.Tap+1 {
		return nil, errNoWayBack
	}
	command := args.items[r.Tap]
	out := span{args.value.from + 1, command.to}
	rest := t.raw[command.to:args.value.to]
	between := ""
	if at.value.to <= args.key {
		between = strings.TrimSpace(string(t.raw[at.value.to:args.key]))
	}
	whole := r.NoArgs && len(args.items) == r.Tap+1 && at.value.to <= args.key && (between == "" || between == ",") &&
		t.onlyWords(span{args.value.from + 1, args.value.to - 1}, args.items)
	next := bytes.TrimLeft(rest, " \t\r\n")
	switch {
	case whole:
		out = span{at.value.to, args.value.to}
	case !t.onlyWords(out, args.items[:r.Tap+1]):
		return nil, errComment
	case next[0] == ',':
		out.to += len(rest) - len(next) + 1
		if len(args.items) > r.Tap+1 && t.raw[out.to] == ' ' {
			out.to++
		}
	case len(args.items) > r.Tap+1:
		return nil, errComment
	}
	back := t.with(splice{at.value, string(t.raw[command.from:command.to])}, splice{out, ""})
	if was, err := parseTOML(back); err != nil || !was.same(t, r.Name) {
		return nil, errNoWayBack
	}
	return back, nil
}

func (a *textAgent) refuses(_ *settings, _ string, e entry, _ string) (why string) {
	if strings.Contains(e.text("url"), "${") {
		return "its address has a variable in it"
	}
	return ""
}

func (a *textAgent) fits(s *settings, ch *change) (why string) {
	r := *ch.rec
	if _, err := s.text.attach(ch, &r); err != nil {
		return err.Error()
	}
	return ""
}

func (a *textAgent) ours(r *record, now entry) bool { return mark(r, now) == r.Wrote }

// real is the file itself: settings are often a link to a folder in git.
func (a *textAgent) real() (string, error) { return filepath.EvalSymlinks(a.path) }

// mayWrite tries the file and its folder. Agents make both read-only for what
// they start.
func (a *textAgent) mayWrite() error {
	path, err := a.real()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err == nil {
		err = f.Close()
	}
	if err == nil {
		if f, err = os.CreateTemp(filepath.Dir(path), ".buggregator-*"); err == nil {
			_ = f.Close()
			err = os.Remove(f.Name())
		}
	}
	if err != nil {
		return fmt.Errorf("the settings cannot be written, so nothing is changed: %w.\nInside a session of an agent they are often read-only: run this command yourself in a terminal", err)
	}
	return nil
}

// replace writes the file, unless somebody else did since we read it.
func (a *textAgent) replace(was *text, out []byte) error {
	path, err := a.real()
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	now, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(now, was.raw) {
		return fmt.Errorf("another program has just changed %s, so it is left as it is: run this again", a.path)
	}
	return writeFile(path, out, info.Mode().Perm())
}

func (a *textAgent) put(s *settings, st *state, ch *change) (why string, err error) {
	out, err := s.text.attach(ch, ch.rec)
	if err != nil {
		ch.forget()
		return err.Error(), nil
	}
	st.Entries = append(st.Entries, ch.rec)
	if err = st.save(); err == nil {
		if err = a.replace(s.text, out); err == nil {
			return "", nil
		}
	}
	ch.forget()
	st.drop(ch.rec)
	return "", errors.Join(err, st.save())
}

func (a *textAgent) beforeBack(s *settings, mine []*record) error {
	if slices.ContainsFunc(mine, func(r *record) bool { return s.text.ours(r) != "" }) {
		return a.mayWrite()
	}
	return nil // there is nothing to write
}

func (a *textAgent) takeBack(st *state, r *record) (why string, err error) {
	t, err := readText(a.path)
	if err != nil {
		return "", err
	}
	if name := t.ours(r); name != "" && st.find(a.c.goos, &settings{path: r.Config, dir: r.Dir}, name) == nil {
		r.Name = name
	}
	srv := t.servers[r.Name]
	switch {
	case srv == nil:
		st.drop(r)
		return "you removed it from the settings", st.save()
	case mark(r, srv.entry) != r.Wrote:
		if !throughUs(r, srv.entry) {
			st.drop(r)
			return "it does not go through Buggregator any more", st.save()
		}
		return "you changed it since «attach»: take Buggregator out of it in " + a.path, nil
	}
	out, err := t.detach(r)
	if err != nil {
		return err.Error() + ": take Buggregator out of it in " + a.path, nil
	}
	if err := a.replace(t, out); err != nil {
		return "", err
	}
	st.drop(r)
	return "", st.save()
}

// throughUs reports whether an entry still leads to Buggregator, changed or not.
func throughUs(r *record, e entry) bool {
	if r.URL != "" {
		return strings.HasSuffix(e.text("url"), "/mcp/"+r.Server)
	}
	command, err := e.command()
	return err == nil && slices.Contains(command, "mcp-tap")
}

func sameFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}
