package mcptap

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
)

// addTrace writes a W3C trace context into the _meta of a tool call that has
// none. Any other line stays as it is.
func addTrace(line []byte) (out []byte, changed bool) {
	if !bytes.Contains(line, []byte("tools/call")) {
		return line, false
	}
	var m struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &m) != nil || m.Method != "tools/call" || m.Params.Meta["traceparent"] != nil {
		return line, false
	}
	var id [24]byte
	_, _ = rand.Read(id[:])
	parent := "00-" + hex.EncodeToString(id[:16]) + "-" + hex.EncodeToString(id[16:]) + "-01"
	text := bytes.TrimRight(line, "\r\n")
	end := line[len(text):]
	out = edit(text, "params", func(params json.RawMessage) json.RawMessage {
		return edit(params, "_meta", func(meta json.RawMessage) json.RawMessage {
			return edit(meta, "traceparent", func(json.RawMessage) json.RawMessage { return marshal(parent) })
		})
	})
	return append(out, end...), true
}

// edit replaces a field of a JSON object. The values of the others stay as they
// were written; a missing object is made.
func edit(raw json.RawMessage, field string, f func(json.RawMessage) json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &m) != nil {
		return raw
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	m[field] = f(m[field])
	return marshal(m)
}

// marshal is JSON with <, > and & as they are.
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return nil
	}
	return bytes.TrimSpace(b.Bytes())
}
