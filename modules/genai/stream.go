package genai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// readEvents reads an answer and calls fn for each JSON object in it: the
// events of a text/event-stream, JSON lines (Ollama), the elements of a JSON
// list (Gemini without alt=sse), or the one object of a plain answer, with
// more false. It reports whether it was that one object.
func readEvents(r io.Reader, contentType string, fn func(name string, data object, more bool)) (single bool) {
	br := bufio.NewReaderSize(r, 4<<10)
	if strings.Contains(contentType, "event-stream") || startsLikeSSE(br) {
		readSSE(br, fn)
		return false
	}
	return readJSON(br, fn)
}

// startsLikeSSE catches event streams sent under another content type.
func startsLikeSSE(br *bufio.Reader) bool {
	head, _ := br.Peek(6)
	return bytes.HasPrefix(head, []byte("data:")) || bytes.HasPrefix(head, []byte("event:"))
}

func readSSE(br *bufio.Reader, fn func(string, object, bool)) {
	var name string
	var data []byte
	flush := func() {
		if o := decodeObject(data); o != nil { // "[DONE]" is not an object
			fn(name, o, true)
		}
		name, data = "", nil
	}
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch {
		case len(line) == 0:
			flush()
		case string(field) == "event":
			name = string(value)
		case string(field) == "data":
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, value...)
		}
		if err != nil {
			flush()
			return
		}
	}
}

func readJSON(br *bufio.Reader, fn func(string, object, bool)) (single bool) {
	for {
		b, err := br.Peek(1)
		if err != nil {
			return false
		}
		if strings.ContainsRune(" \t\r\n", rune(b[0])) {
			_, _ = br.Discard(1)
			continue
		}
		dec := json.NewDecoder(br)
		dec.UseNumber()
		if b[0] == '[' {
			_, _ = dec.Token()
			for dec.More() {
				var o object
				if dec.Decode(&o) != nil {
					return false
				}
				fn("", o, true)
			}
			return false
		}
		// The first object waits for a second one: alone, it is the whole
		// answer. Only Ollama streams this way, and it writes a line at a
		// time, so its time is taken before the next read.
		var o object
		if dec.Decode(&o) != nil {
			return false
		}
		if boolean(o["done"]) || o["done"] == nil {
			if !dec.More() {
				fn("", o, false)
				return true
			}
		}
		fn("", o, true)
		for {
			var next object
			if dec.Decode(&next) != nil {
				return false
			}
			fn("", next, true)
		}
	}
}
