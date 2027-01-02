package mcpdebug

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// modern is the first protocol version without sessions: every request says
// who sends it, and a closed exchange cancels the call.
const modern = "2026-07-28"

// message is one JSON-RPC message.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    errorCode       `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
	size int
}

// errorCode is 0 when the server gives something else than a whole number: its
// answer ends the call all the same.
type errorCode int

func (c *errorCode) UnmarshalJSON(raw []byte) error {
	var n int
	if json.Unmarshal(raw, &n) == nil {
		*c = errorCode(n)
	}
	return nil
}

func (m *message) hasID() bool     { return len(m.ID) > 0 && string(m.ID) != "null" }
func (m *message) isRequest() bool { return m.Method != "" && m.hasID() }
func (m *message) isAnswer() bool  { return m.Method == "" && (m.Result != nil || m.Error != nil) }

// idKey is an id, a progress token or a state to compare: each side may write
// the same JSON its own way, "a/1" is "a\/1" and 1 is 1.0. "" stands for none.
func idKey(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || v == nil {
		return ""
	}
	if n, ok := v.(json.Number); ok {
		if f, err := n.Float64(); err == nil && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
			return strconv.FormatInt(int64(f), 10)
		}
	}
	key := marshal(v)
	if len(key) > 200 {
		sum := sha256.Sum256(key)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return string(key)
}

// readMessages reads a message or, up to 2025-03-26, a batch of them.
func readMessages(raw []byte) []*message {
	raw = bytes.TrimSpace(raw)
	var parts []json.RawMessage // not one with raw in it: Unmarshal would write into raw
	if len(raw) > 0 && raw[0] == '[' {
		if json.Unmarshal(raw, &parts) != nil {
			return nil
		}
	} else {
		parts = append(parts, raw)
	}
	var out []*message
	for _, part := range parts {
		m := &message{size: len(part)}
		if json.Unmarshal(part, m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// params are the parts of a request's params that are read here.
type params struct {
	Name           string          `json:"name"`
	URI            string          `json:"uri"`
	Arguments      json.RawMessage `json:"arguments"`
	InputResponses json.RawMessage `json:"inputResponses"`
	RequestState   json.RawMessage `json:"requestState"`
	ProtocolVer    string          `json:"protocolVersion"` // initialize
	ClientInfo     *clientInfo     `json:"clientInfo"`      // initialize
	RequestID      json.RawMessage `json:"requestId"`       // notifications/cancelled
	Cursor         json.RawMessage `json:"cursor"`          // the next page of a list
	Meta           struct {
		Version       string          `json:"io.modelcontextprotocol/protocolVersion"`
		Client        *clientInfo     `json:"io.modelcontextprotocol/clientInfo"`
		ProgressToken json.RawMessage `json:"progressToken"`
		ToolUseID     string          `json:"claudecode/toolUseId"`
		TraceParent   string          `json:"traceparent"`
	} `json:"_meta"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

// result are the parts of an answer that are read here.
type result struct {
	Type          string                     `json:"resultType"`
	IsError       bool                       `json:"isError"`
	Content       []block                    `json:"content"`
	Structured    json.RawMessage            `json:"structuredContent"`
	Contents      []block                    `json:"contents"` // resources/read
	Messages      []struct{ Content block }  `json:"messages"` // prompts/get
	InputRequests map[string]json.RawMessage `json:"inputRequests"`
	RequestState  json.RawMessage            `json:"requestState"`
	// Lists of what the server has.
	Tools      []json.RawMessage `json:"tools"`
	Resources  []json.RawMessage `json:"resources"`
	Prompts    []json.RawMessage `json:"prompts"`
	NextCursor json.RawMessage   `json:"nextCursor"`
	Versions   []string          `json:"supportedVersions"` // server/discover
	// What the server says about itself.
	Protocol     string          `json:"protocolVersion"`
	ServerInfo   *clientInfo     `json:"serverInfo"`
	Instructions string          `json:"instructions"`
	Capabilities json.RawMessage `json:"capabilities"`
	Meta         struct {
		ServerInfo *clientInfo `json:"io.modelcontextprotocol/serverInfo"`
	} `json:"_meta"`
}

// block is a piece of an answer: a text, a picture, a resource.
type block struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"` // image, audio
	Blob     string `json:"blob"` // a resource that is no text
	URI      string `json:"uri"`
	Resource *block `json:"resource"`
}

// UnmarshalJSON takes a block that is no object for an empty one: one odd
// block must not make the whole answer unreadable.
func (b *block) UnmarshalJSON(raw []byte) error {
	type plain block
	var p plain
	_ = json.Unmarshal(raw, &p)
	*b = block(p)
	return nil
}

func (b *block) kind() string {
	switch {
	case b.Type != "":
		return b.Type
	case b.Blob != "":
		return "blob"
	}
	return "text"
}

func (b *block) text() string {
	if b.Text == "" && b.Resource != nil {
		return b.Resource.Text
	}
	return b.Text
}

func (b *block) size() int {
	n := len(b.Text) + len(b.Data) + len(b.Blob)
	if b.Resource != nil {
		n += b.Resource.size()
	}
	if n == 0 {
		n = len(b.URI)
	}
	return n
}

func (r *result) blocks() []block {
	switch {
	case r.Contents != nil:
		return r.Contents
	case r.Messages != nil:
		out := make([]block, len(r.Messages))
		for i, m := range r.Messages {
			out[i] = m.Content
		}
		return out
	}
	return r.Content
}

// text is what the model reads: the texts of the answer.
func (r *result) text() string {
	var texts []string
	for _, b := range r.blocks() {
		if t := b.text(); t != "" {
			texts = append(texts, t)
		}
	}
	return strings.Join(texts, "\n")
}

// chars is how many characters a model reads: those of the texts, else of the
// structure.
func (r *result) chars() int {
	if n := utf8.RuneCountInString(r.text()); n > 0 || string(r.Structured) == "null" {
		return n
	}
	return utf8.RuneCount(r.Structured)
}

// failed: the message says that a request went wrong.
func (m *message) failed() bool {
	if !m.isAnswer() || m.Error != nil {
		return m.isAnswer()
	}
	var res struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(m.Result, &res) == nil && res.IsError
}

// readTraceparent takes the ids out of a W3C traceparent.
func readTraceparent(v string) (trace, span string) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(v)), "-")
	if len(parts) < 4 || len(parts[1]) != 32 || len(parts[2]) != 16 || strings.Trim(parts[1]+parts[2], "0123456789abcdef") != "" ||
		strings.Trim(parts[1], "0") == "" {
		return "", ""
	}
	return strings.Clone(parts[1]), strings.Clone(parts[2])
}

// start is the beginning of s, at most n characters.
func start(s string, n int) string {
	if len(s) <= n {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return strings.Clone(s[:i]) // or it holds all of s in memory
		}
		count++
	}
	return s
}

// cutBytes is the beginning of s, at most n bytes and whole characters.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

// fit makes a JSON value fit into room bytes, about: texts are cut, what comes
// after them left out. It stays readable JSON.
func fit(raw []byte, room int) (out []byte, cut bool) {
	if len(raw) <= room {
		return raw, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return []byte(cutBytes(string(raw), room)), true
	}
	left := room - 64
	var shrink func(v any) any
	shrink = func(v any) any {
		switch v := v.(type) {
		case string:
			s := cutBytes(v, max(left, 0))
			left -= len(s) + 2
			return s
		case []any:
			list := []any{}
			for _, item := range v {
				if left <= 0 {
					break
				}
				list = append(list, shrink(item))
				left--
			}
			return list
		case map[string]any:
			obj := map[string]any{}
			for _, name := range sortedKeys(v) {
				if left <= 0 {
					break
				}
				left -= len(name) + 4
				obj[name] = shrink(v[name])
			}
			return obj
		}
		left -= 8
		return v
	}
	return marshal(shrink(v)), true
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// marshal is JSON with <, > and & as they are.
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}
