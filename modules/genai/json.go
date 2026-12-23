package genai

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// Provider payloads are read loosely: a field that is missing or of another
// type is empty, never an error, so a new field or model breaks nothing.

type object = map[string]any

func decodeJSON(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func decodeObject(b []byte) object {
	v, _ := decodeJSON(b)
	return obj(v)
}

func obj(v any) object {
	o, _ := v.(object)
	return o
}

func arr(v any) []any {
	a, _ := v.([]any)
	return a
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func boolean(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true"
	}
	return false
}

// float reads a number, also one written as a string (span attributes).
func float(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case int64:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

// count reads a token count or an index; nil when it is absent or absurd.
func count(v any) *int64 {
	f, ok := float(v)
	if !ok || !(f >= 0 && f < 1e15) {
		return nil
	}
	n := int64(f)
	return &n
}

// sum adds counts; nil when none is known.
func sum(counts ...*int64) *int64 {
	var total *int64
	for _, c := range counts {
		if c == nil {
			continue
		}
		if total == nil {
			total = new(int64)
		}
		*total += *c
	}
	return total
}

func val(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// jsonValue parses a JSON text (a tool call's arguments); text that is not
// JSON, as in a cut stream, stays text.
func jsonValue(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if dec.Decode(&v) != nil || dec.More() {
		return s
	}
	return v
}

func first(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// base64Size is the decoded size of a base64 text.
func base64Size(s string) int { return len(strings.TrimRight(s, "=")) * 3 / 4 }

// mediaPart describes media given as a URL or a data: URL, without the bytes.
func mediaPart(modality, url string) Part {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		head, data, _ := strings.Cut(rest, ",")
		mime, _, _ := strings.Cut(head, ";")
		return Part{Type: PartBlob, Modality: modality, MimeType: mime, Size: base64Size(data)}
	}
	return Part{Type: PartURI, Modality: modality, URI: url}
}

func blobPart(mime, data string) Part {
	return Part{Type: PartBlob, Modality: modalityOf(mime), MimeType: mime, Size: base64Size(data)}
}

func modalityOf(mime string) string {
	kind, _, _ := strings.Cut(mime, "/")
	switch kind {
	case "image", "audio", "video":
		return kind
	case "":
		return ""
	}
	return "document"
}

// errorText finds the message of a provider's error body.
func errorText(v any) string {
	if a := arr(v); len(a) > 0 { // Gemini wraps a streamed call's error in a list
		v = a[0]
	}
	o := obj(v)
	switch e := o["error"].(type) {
	case string:
		return e
	case object:
		return first(str(e["message"]), str(e["type"]), str(e["code"]))
	}
	return first(str(o["message"]), str(o["detail"]))
}

// params copies the listed settings of a request.
func params(o object, keys ...string) object {
	out := object{}
	for _, k := range keys {
		if v, ok := o[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}
