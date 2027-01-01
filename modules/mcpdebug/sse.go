package mcpdebug

import "bytes"

// maxKept is how much of one message is kept to be read. A longer one passes
// on whole and is recorded by its beginning.
const maxKept = 32 << 20

// kept is a message on its way: its beginning and its true size.
type kept struct {
	body  []byte
	size  int
	whole bool // shorter only because its secrets are hidden already
}

func (k *kept) add(b []byte) {
	k.size += len(b)
	if room := maxKept - len(k.body); room > 0 {
		k.body = append(k.body, b[:min(len(b), room)]...)
	}
}

func (k *kept) cut() bool { return !k.whole && k.size > len(k.body) }

// sseReader reads the data of server-sent events from the chunks of a stream.
type sseReader struct {
	event   func(data kept)
	line    kept
	data    kept
	hasData bool
	afterCR bool
}

func (s *sseReader) write(chunk []byte) {
	for len(chunk) > 0 {
		if s.afterCR {
			s.afterCR = false
			if chunk[0] == '\n' {
				chunk = chunk[1:]
				continue
			}
		}
		end := bytes.IndexAny(chunk, "\r\n")
		if end < 0 {
			s.line.add(chunk)
			return
		}
		s.line.add(chunk[:end])
		s.afterCR = chunk[end] == '\r'
		chunk = chunk[end+1:]
		s.endLine()
	}
}

func (s *sseReader) endLine() {
	line := s.line
	s.line = kept{}
	if line.size == 0 {
		if s.hasData {
			s.event(s.data)
		}
		s.data, s.hasData = kept{}, false
		return
	}
	value, ok := bytes.CutPrefix(line.body, []byte("data"))
	if !ok || len(value) > 0 && value[0] != ':' {
		return
	}
	value = bytes.TrimPrefix(bytes.TrimPrefix(value, []byte(":")), []byte(" "))
	if s.hasData {
		s.data.add([]byte("\n"))
	}
	s.hasData = true
	if s.data.size == 0 {
		s.data.body = value // no copy: most events are one line
		s.data.size = len(value)
	} else {
		s.data.add(value)
	}
	s.data.size += line.size - len(line.body)
}
