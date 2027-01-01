package mcptap

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
)

// hider makes frames of what passed, without the secrets: nothing else leaves
// this process. It is used by one goroutine.
type hider struct {
	values []string // of variables that hold a secret, the longest first
	names  bool     // leave out all contents
	lists  map[string]bool
	inKey  bool // stderr stands inside a private key
}

// maxLists bounds the open requests for a list of tools that are remembered.
const maxLists = 100

func newHider(environ []string, names bool) *hider {
	h := &hider{names: names, lists: map[string]bool{}}
	for _, e := range environ {
		name, value, _ := strings.Cut(e, "=")
		if value = strings.TrimSpace(value); len(value) >= 8 && secretVariable(name) {
			h.values = append(h.values, value)
			h.values = append(h.values, escaped(value)...)
		}
	}
	slices.SortFunc(h.values, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	h.values = slices.Compact(h.values)
	return h
}

// escaped are the ways a value stands in JSON that is itself a text: as most
// write it, with <, > and & escaped (Go), without characters beyond ASCII
// (Python), and with \/ besides (PHP).
func escaped(value string) []string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	plain := strings.TrimSpace(b.String())
	plain = plain[1 : len(plain)-1]
	html := strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(plain)
	b.Reset()
	for _, r := range plain {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	ascii := b.String()
	slashes := func(s string) string { return strings.ReplaceAll(s, "/", `\/`) }
	return []string{plain, html, ascii, slashes(plain), slashes(ascii)}
}

// secretVariable: PWD is the folder one is in. STRIPE_KEY and DB_PASS say less
// than a field of that name would, but in doubt it is a secret.
func secretVariable(name string) bool {
	n := strings.ToUpper(name)
	if n == "PWD" || n == "OLDPWD" {
		return false
	}
	return secrets.Field(n) || strings.HasSuffix(n, "KEY") || strings.HasSuffix(n, "PASS") || strings.HasSuffix(n, "_AUTH")
}

// text hides the secrets of a plain text.
func (h *hider) text(s string) string { return secrets.Text(h.known(s)) }

// known hides the values of the environment.
func (h *hider) known(s string) string {
	for _, v := range h.values {
		s = strings.ReplaceAll(s, v, secrets.Mark)
	}
	return s
}

// command is the command as it may be shown, the program alone without contents.
func (h *hider) command(command []string) []string {
	if h.names {
		command = []string{programOf(command)}
	}
	out := make([]string, len(command))
	secret := false // the argument before was --token
	for i, a := range command {
		name, value, pair := strings.Cut(a, "=")
		inner, _, innerPair := strings.Cut(value, "=")
		option := strings.HasPrefix(a, "-")
		switch {
		case secret && (!option || len(a) > 2 && a[1] != '-'): // a secret may begin with -
			a = secrets.Mark
		case pair && value != "" && secretVariable(strings.TrimLeft(name, "-")):
			a = name + "=" + secrets.Mark
		case pair && innerPair && secretVariable(inner): // --env=NAME=value
			a = name + "=" + inner + "=" + secrets.Mark
		default:
			a = h.text(a)
		}
		secret = option && !pair && secretVariable(strings.TrimLeft(name, "-"))
		out[i] = a
	}
	return out
}

func (h *hider) reason(s string) string { return h.text(s) }

const keyEnd = "PRIVATE KEY-----"

// stderr hides the secrets of the next piece of stderr. A private key may begin
// in one piece and end in another.
func (h *hider) stderr(s string) string {
	if h.names {
		return ""
	}
	begin, end := strings.Index(s, "-----BEGIN "), strings.Index(s, "-----END ")
	if end >= 0 && (begin < 0 || end < begin) { // of a key that began before
		if n := strings.Index(s[end:], keyEnd); n >= 0 {
			s, h.inKey = secrets.Mark+s[end+n+len(keyEnd):], false
		}
	}
	if h.inKey {
		return ""
	}
	if last := strings.LastIndex(s, "-----BEGIN "); last >= 0 && strings.Contains(s[last:], keyEnd) && !strings.Contains(s[last:], "-----END ") {
		h.inKey = true
	}
	return h.text(s)
}

// line is what is read here of a message.
type line struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// message is the frame of a line of stdin or stdout, nil for one that is not
// recorded.
func (h *hider) message(i item) *mcpwire.Frame {
	f := &mcpwire.Frame{At: i.at, Kind: mcpwire.Message, Dir: i.kind, Size: i.size, Traced: i.traced}
	if i.size > len(i.line) {
		return f
	}
	raw := bytes.TrimSpace(i.line)
	batch, isBatch := batchOf(raw)
	if !isBatch && !isMessage(raw) {
		if i.kind == mcpwire.In || len(raw) == 0 {
			return nil
		}
		f.Kind, f.Dir = mcpwire.Stray, ""
		if !h.names {
			f.Text = h.text(strings.ToValidUTF8(string(raw), "\uFFFD"))
		}
		return f
	}
	if isBatch {
		out := []json.RawMessage{}
		for _, one := range batch {
			if m := h.one(one, i.kind); m != nil {
				out = append(out, m)
			}
		}
		f.Msg = marshal(out)
	} else if f.Msg = h.one(raw, i.kind); f.Msg == nil {
		return nil
	}
	return f
}

// batchOf reads a batch of messages, which the protocol had up to 2025-03-26.
func batchOf(raw []byte) (list []json.RawMessage, ok bool) {
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &list) != nil || len(list) == 0 {
		return nil, false
	}
	return list, !slices.ContainsFunc(list, func(one json.RawMessage) bool { return !isMessage(one) })
}

// isMessage: a JSON log line on stdout is an object, too, and breaks an agent
// like any other text.
func isMessage(raw []byte) bool {
	var m line
	return len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &m) == nil && (m.Method != "" || m.Result != nil || m.Error != nil)
}

// one hides the secrets of a message, nil when there is nothing to tell of it.
func (h *hider) one(raw json.RawMessage, dir string) json.RawMessage {
	var m line
	_ = json.Unmarshal(raw, &m)
	isList := false // in a list of tools «password» is the name of a field
	id := string(m.ID)
	switch {
	case dir == mcpwire.In && m.Method == "tools/list" && len(h.lists) < maxLists:
		h.lists[id] = true
	case dir == mcpwire.Out && m.Method == "" && h.lists[id]:
		delete(h.lists, id)
		isList = m.Result != nil
	}
	if h.names {
		if raw = skeleton(raw); raw == nil {
			return nil
		}
	}
	if bytes.Contains(raw, []byte(`"requestState"`)) {
		for _, field := range []string{"params", "result"} {
			raw = inside(raw, field, func(v json.RawMessage) json.RawMessage { return inside(v, "requestState", hashed) })
		}
	}
	raw = h.knownIn(raw)
	if isList {
		return raw
	}
	out, _ := secrets.JSON(raw)
	return out
}

// inside edits a field that is there.
func inside(raw json.RawMessage, field string, f func(json.RawMessage) json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m[field] == nil {
		return raw
	}
	return edit(raw, field, f)
}

// hashed stands for the state a server gives the agent to bring back: it may be
// a secret, and only whether two are the same is asked.
func hashed(v json.RawMessage) json.RawMessage {
	var state any
	if json.Unmarshal(v, &state) != nil || state == nil {
		return v
	}
	sum := sha256.Sum256(marshal(state)) // each side writes the same JSON its own way
	return marshal("sha256:" + hex.EncodeToString(sum[:]))
}

// knownIn hides the values of the environment in a JSON document: in its
// strings, however they are escaped, and as a number.
func (h *hider) knownIn(raw []byte) []byte {
	if len(h.values) == 0 {
		return raw
	}
	var out []byte
	copied := 0
	put := func(from, to int, value []byte) {
		out = append(append(out, raw[copied:from]...), value...)
		copied = to
	}
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			if strings.IndexByte("-0123456789", raw[i]) < 0 {
				i++
				continue
			}
			end := i + 1
			for end < len(raw) && strings.IndexByte("0123456789.eE+-", raw[end]) >= 0 {
				end++
			}
			if slices.Contains(h.values, string(raw[i:end])) {
				put(i, end, marshal(secrets.Mark))
			}
			i = end
			continue
		}
		end := i + 1
		for end < len(raw) && raw[end] != '"' {
			if raw[end] == '\\' {
				end++
			}
			end++
		}
		end = min(end+1, len(raw))
		text := string(raw[i+1 : max(end-1, i+1)])
		if strings.IndexByte(text, '\\') >= 0 {
			_ = json.Unmarshal(raw[i:end], &text)
		}
		if clean := h.known(text); clean != text {
			put(i, end, marshal(clean))
		}
		i = end
	}
	if copied == 0 {
		return raw
	}
	return append(out, raw[copied:]...)
}

// skeleton is a message without its contents: what was called, by whom, and how
// it ended. nil when nothing is left to tell.
func skeleton(raw json.RawMessage) json.RawMessage {
	var m struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params fields          `json:"params,omitempty"`
		Result fields          `json:"result,omitempty"`
		Error  fields          `json:"error,omitempty"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Method == "notifications/message" {
		return nil
	}
	if m.Method == "" && m.Result == nil && m.Error == nil { // "result": null is an answer, too
		var l line
		if _ = json.Unmarshal(raw, &l); l.Result != nil {
			m.Result = fields{}
		}
	}
	if m.Error != nil {
		var code int // any other is a text of the server, or no code
		_ = json.Unmarshal(m.Error["code"], &code)
		m.Error = fields{"code": marshal(code), "message": marshal("")}
	}
	hasReplies := len(m.Params["inputResponses"]) > len("{}")
	m.Params = only(m.Params, "name", "uri", "protocolVersion", "clientInfo", "requestId", "requestState", "progressToken", "progress", "total", "cursor", "_meta")
	hashCursor(m.Params, "cursor")
	if hasReplies {
		m.Params["inputResponses"] = json.RawMessage(`{"_":null}`) // that there are some
	}
	if m.Result != nil {
		lists := fields{}
		for _, name := range []string{"tools", "resources", "prompts"} {
			if list := namesOf(m.Result[name]); list != nil {
				lists[name] = list
			}
		}
		m.Result = only(m.Result, "resultType", "isError", "protocolVersion", "serverInfo", "capabilities", "requestState", "nextCursor", "_meta")
		hashCursor(m.Result, "nextCursor")
		maps.Copy(m.Result, lists)
		if len(m.Result) == 0 {
			return marshal(map[string]any{"id": m.ID, "result": struct{}{}}) // it is an answer still
		}
	}
	return marshal(m)
}

// namesOf is a list of what a server has by its names alone, nil for no list.
func namesOf(raw json.RawMessage) json.RawMessage {
	var list []fields
	if json.Unmarshal(raw, &list) != nil || list == nil {
		return nil
	}
	for i := range list {
		list[i] = only(list[i], "name", "uri")
	}
	return marshal(list)
}

// hashCursor hides what a cursor says: only whether a page follows another one
// is asked. An empty one ends the list in the older protocol.
func hashCursor(f fields, name string) {
	if v := f[name]; v != nil && string(v) != `""` {
		f[name] = hashed(v)
	}
}

// fields are those of an object. Anything else in its place has none: that a
// server breaks the rules must not lose its answer.
type fields map[string]json.RawMessage

func (f *fields) UnmarshalJSON(raw []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		m = map[string]json.RawMessage{}
	}
	*f = m
	return nil
}

func only(from map[string]json.RawMessage, fields ...string) map[string]json.RawMessage {
	to := map[string]json.RawMessage{}
	for _, name := range fields {
		if v := from[name]; v != nil {
			to[name] = v
		}
	}
	if meta := to["_meta"]; meta != nil {
		var all map[string]json.RawMessage
		_ = json.Unmarshal(meta, &all)
		to["_meta"] = marshal(only(all, "io.modelcontextprotocol/protocolVersion", "io.modelcontextprotocol/clientInfo", "io.modelcontextprotocol/serverInfo",
			"progressToken", "claudecode/toolUseId", "traceparent"))
	}
	return to
}
