package mcptap

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// copier passes one direction of the talk on. Each chunk goes to the record just
// before it passes: whoever gets a question may answer at once, and the answer
// must not stand before it. The record never waits, see recorder.add.
type copier struct {
	dst  io.Writer
	src  io.Reader
	seen *lines
	// wants: the next line is to be read whole, by line, before it passes. nil:
	// never, bytes pass as they come.
	wants func() bool
	line  func(line []byte) (out []byte, how passed) // out nil: nothing passes, and line has recorded it
	held  []byte                                     // the beginning of such a line
	mid   bool                                       // what passed last was no whole line

	writing atomic.Bool
	last    atomic.Int64 // when something passed, unix nanoseconds
	done    chan struct{}
}

// passed is how a line passed, when not as it came.
type passed struct {
	traced bool
	did    *mcpwire.Change // by a rule
	hidden []string        // tools a rule took off this list
	line   []byte          // for the record, when that is not what passed
	size   int             // of what passed then
	own    bool            // the answer is ours
}

func newCopier(dst io.Writer, src io.Reader, seen *lines) *copier {
	return &copier{dst: dst, src: src, seen: seen, done: make(chan struct{})}
}

// run copies until the source ends, nil, or a side breaks. With the reader gone
// the source is closed: the writer must learn of it as it would without us.
func (c *copier) run() error {
	defer close(c.done)
	defer c.seen.flush()
	buf := make([]byte, 64<<10)
	for {
		n, err := c.src.Read(buf)
		if err := c.take(buf[:n]); err != nil {
			return err
		}
		if err == nil {
			continue
		}
		if len(c.held) > 0 { // no end of line came
			if err := c.one(c.held); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		return err
	}
}

func (c *copier) take(chunk []byte) error {
	for len(chunk) > 0 {
		wanted := len(c.held) > 0 || c.wants != nil && c.wants()
		end := bytes.IndexByte(chunk, '\n') + 1
		now := chunk
		switch {
		case !wanted || c.mid && end == 0:
		case c.mid: // the rest of a line that began to pass before
			now = chunk[:end]
		case end > 0:
			line := append(c.held, chunk[:end]...)
			c.held, chunk = nil, chunk[end:]
			if len(line) > mcpwire.MaxLine {
				if err := c.pass(line, line, passed{}); err != nil {
					return err
				}
				continue
			}
			if err := c.one(line); err != nil {
				return err
			}
			continue
		default:
			c.held = append(c.held, chunk...)
			if len(c.held) <= mcpwire.MaxLine {
				return nil
			}
			now, chunk, c.held = c.held, c.held, nil // too long to be held
		}
		if err := c.pass(now, now, passed{}); err != nil {
			return err
		}
		c.mid, chunk = now[len(now)-1] != '\n', chunk[len(now):]
	}
	return nil
}

func (c *copier) one(line []byte) error {
	out, how := c.line(line)
	if out == nil {
		return nil
	}
	kept := out
	if how.line != nil {
		kept = how.line
	}
	if !bytes.HasSuffix(kept, []byte("\n")) { // no end of line came
		kept = append(slices.Clip(kept), '\n')
	}
	return c.pass(out, kept, how)
}

// pass records kept and passes b on. Once a rule cut the connection neither
// happens.
func (c *copier) pass(b, kept []byte, how passed) error {
	c.writing.Store(true)
	err := io.ErrClosedPipe
	if o, ok := c.dst.(*outlet); !ok || !o.shut.Load() {
		c.seen.write(kept, how)
		_, err = c.dst.Write(b)
	}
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
	each func(line []byte, size int, how passed)
	most int // bytes kept of a line

	line []byte
	size int
}

func (l *lines) write(chunk []byte, how passed) {
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			l.add(chunk)
			return
		}
		l.add(chunk[:end])
		chunk = chunk[end+1:]
		l.over(how)
	}
}

func (l *lines) add(b []byte) {
	l.size += len(b)
	if room := l.most - len(l.line); room > 0 {
		l.line = append(l.line, b[:min(len(b), room)]...)
	}
}

func (l *lines) over(how passed) {
	line, size := l.line, l.size
	l.line, l.size = nil, 0
	l.each(line, size, how)
}

// flush takes what came without a line end for a line.
func (l *lines) flush() {
	if l.size > 0 {
		l.over(passed{})
	}
}

func (r *recorder) lines(kind string) *lines {
	most := mcpwire.MaxLine
	if kind == mcpwire.Stderr {
		most = maxStderr
	}
	return &lines{most: most, each: func(line []byte, size int, how passed) {
		if how.size > 0 {
			size = how.size
		}
		if kind == mcpwire.Stderr && size > len(line) { // half a key at the cut would not be known for one
			line = fmt.Appendf(nil, "(a line of %d bytes, too long to be kept)", size)
		}
		r.add(item{kind: kind, at: time.Now(), line: line, size: size, passed: how})
	}}
}
