package mcptap

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// copier passes one direction of the talk on: each chunk goes on first, then
// to the record.
type copier struct {
	dst    io.Writer
	src    io.Reader
	seen   *lines
	change func(line []byte) (out []byte, changed bool) // nil: bytes pass as they come

	writing atomic.Bool
	last    atomic.Int64 // when something passed, unix nanoseconds
	done    chan struct{}
}

func newCopier(dst io.Writer, src io.Reader, seen *lines) *copier {
	return &copier{dst: dst, src: src, seen: seen, done: make(chan struct{})}
}

// run copies until the source ends, nil, or a side breaks. With the reader gone
// the source is closed: the writer must learn of it as it would without us.
func (c *copier) run() error {
	defer close(c.done)
	defer c.seen.flush()
	if c.change != nil {
		return c.runLines()
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := c.src.Read(buf)
		if n > 0 {
			if err := c.pass(buf[:n]); err != nil {
				return err
			}
			c.seen.write(buf[:n], false)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (c *copier) runLines() error {
	r := bufio.NewReader(c.src)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			line, changed := c.change(line)
			if err := c.pass(line); err != nil {
				return err
			}
			c.seen.write(line, changed)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (c *copier) pass(b []byte) error {
	c.writing.Store(true)
	_, err := c.dst.Write(b)
	c.last.Store(time.Now().UnixNano())
	c.writing.Store(false)
	if err != nil {
		if src, ok := c.src.(io.Closer); ok {
			_ = src.Close()
		}
	}
	return err
}

// settle waits until all the output of a program that ended just now is passed
// on. A child it left behind may hold the pipes open: then until nothing came
// for a while. A child that goes on writing is heard as long as the agent likes:
// once it told us to stop, all of them together have lastQuiet.
func settle(stop <-chan struct{}, quiet func() time.Duration, copiers ...*copier) {
	ended := time.Now()
	var enough <-chan time.Time
	for _, c := range copiers {
		for !c.settled(ended, quiet()) {
			select {
			case <-c.done:
			case <-stop:
				stop, enough = nil, time.After(lastQuiet)
			case <-enough:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

func (c *copier) settled(ended time.Time, quiet time.Duration) bool {
	select {
	case <-c.done:
		return true
	default:
	}
	since := time.Unix(0, c.last.Load())
	if since.Before(ended) {
		since = ended
	}
	return !c.writing.Load() && time.Since(since) >= quiet
}

// lines cuts what passes into lines for the record.
type lines struct {
	each func(line []byte, size int, traced bool)
	most int // bytes kept of a line

	line []byte
	size int
}

func (l *lines) write(chunk []byte, traced bool) {
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			l.add(chunk)
			return
		}
		l.add(chunk[:end])
		chunk = chunk[end+1:]
		l.over(traced)
	}
}

func (l *lines) add(b []byte) {
	l.size += len(b)
	if room := l.most - len(l.line); room > 0 {
		l.line = append(l.line, b[:min(len(b), room)]...)
	}
}

func (l *lines) over(traced bool) {
	line, size := l.line, l.size
	l.line, l.size = nil, 0
	l.each(line, size, traced)
}

// flush takes what came without a line end for a line.
func (l *lines) flush() {
	if l.size > 0 {
		l.over(false)
	}
}

func (r *recorder) lines(kind string) *lines {
	most := mcpwire.MaxLine
	if kind == mcpwire.Stderr {
		most = maxStderr
	}
	return &lines{most: most, each: func(line []byte, size int, traced bool) {
		if kind == mcpwire.Stderr && size > len(line) { // half a key at the cut would not be known for one
			line = fmt.Appendf(nil, "(a line of %d bytes, too long to be kept)", size)
		}
		r.add(item{kind: kind, at: time.Now(), line: line, size: size, traced: traced})
	}}
}
