package mcpwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Modern is the first protocol version without sessions: every request says
// who sends it, and a closed exchange cancels the call.
const Modern = "2026-07-28"

// IsCall: what an agent does with a server, as against the talk around it.
func IsCall(method string) bool {
	return method == "tools/call" || method == "resources/read" || method == "prompts/get"
}

// IDKey is an id, a progress token or a state to compare: each side may write
// the same JSON its own way, "a/1" is "a\/1" and 1 is 1.0. "" stands for none.
func IDKey(raw json.RawMessage) string {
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
	key := Marshal(v)
	if len(key) > 200 {
		sum := sha256.Sum256(key)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return string(key)
}

// Marshal is JSON with <, > and & as they are.
func Marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// Begin is the beginning of s, at most n characters.
func Begin(s string, n int) string {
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
