package mcptap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
	"github.com/google/uuid"
)

const (
	maxItems  = 2000 // waiting to be sent
	maxBytes  = 16 << 20
	gather    = 100 * time.Millisecond
	gatherLog = 500 * time.Millisecond // stderr alone
	batchMost = 64
	batchSize = 4 << 20 // about: one message may be longer
	maxStderr = 64 << 10
	maxStray  = 20              // lines sent with their text, the rest is counted
	sendLimit = 5 * time.Second // and a second more for each slowest bytes
	slowest   = 100 << 10
)

// Times to try again a Buggregator that does not answer. Variables for tests.
var retryFirst, retryMost = time.Second, 30 * time.Second

// item is a line that passed, before its secrets are hidden.
type item struct {
	kind string // mcpwire.In, Out or Stderr
	at   time.Time
	line []byte
	size int
	passed
}

// recorder sends what passed to Buggregator. add never waits: with Buggregator
// away the newest items are dropped and counted.
type recorder struct {
	o      *options
	hide   *hider
	stderr io.Writer
	client *http.Client
	ctx    context.Context // done: no more sending
	cancel context.CancelFunc
	head   mcpwire.Frame // begins every batch
	first  time.Duration // retryFirst and retryMost as this one began
	most   time.Duration

	mu      sync.Mutex
	off     bool // nobody takes the record
	items   []item
	bytes   int
	dropped int
	log     tail // stderr: only its end is kept, so a flood of it takes no room from the messages
	last    *mcpwire.Frame

	ruled atomic.Pointer[mcpwire.Rules] // see watchRules
	there chan struct{}                 // a Buggregator that knows of rules took a batch

	wake    chan struct{}
	closing chan struct{}
	done    chan struct{}

	// Of the sending goroutine.
	seq   int
	stray int
	said  map[string]bool
}

func newRecorder(o *options, started time.Time, environ []string, stderr io.Writer) *recorder {
	r := &recorder{o: o, hide: newHider(environ, o.names), stderr: stderr, off: o.to == "", seq: 1, said: map[string]bool{}, first: retryFirst, most: retryMost,
		wake: make(chan struct{}, 1), there: make(chan struct{}, 1), closing: make(chan struct{}), done: make(chan struct{}),
		client: &http.Client{
			Transport:     &http.Transport{}, // no proxy: that may be Buggregator itself
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.head = mcpwire.Frame{V: mcpwire.Version, Start: uuid.Must(uuid.NewV7()).String(), Seq: 1, At: started, Kind: mcpwire.Start,
		Server: o.name, Project: o.project, PPID: os.Getppid(), Tap: o.version, Source: o.source}
	if o.names {
		r.head.Content = "names"
	}
	go func() {
		defer close(r.done)
		r.safely(func() {
			r.head.Command = r.hide.command(o.command)
			r.run()
		})
	}()
	go r.watchRules()
	return r
}

// safely keeps a fault of the record away from the talk.
func (r *recorder) safely(f func()) {
	defer func() {
		if p := recover(); p != nil {
			r.stop()
			r.say("fault", "a fault in the record, the talk goes on without it: %v", p)
		}
	}()
	f()
}

// say writes a line to the person, once for each state.
func (r *recorder) say(state, format string, args ...any) {
	if !r.said[state] {
		r.said[state] = true
		fmt.Fprintf(r.stderr, "mcp-tap: "+format+"\n", args...)
	}
}

func (r *recorder) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.off, r.items, r.bytes, r.log = true, nil, 0, tail{}
	r.ruled.Store(nil)
}

func (r *recorder) add(i item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.off || r.last != nil:
		return
	case i.kind == mcpwire.Stderr:
		r.log.add(i)
	case i.size == 0:
		return
	case len(r.items) >= maxItems || r.bytes+len(i.line) > maxBytes && r.bytes > 0:
		r.dropped++
		return
	default:
		r.items = append(r.items, i)
		r.bytes += len(i.line)
	}
	r.signal()
}

func (r *recorder) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// end sends what is left and the end of the program, as far as that is
// possible within limit.
func (r *recorder) end(last mcpwire.Frame, limit time.Duration) {
	last.Kind, last.At = mcpwire.End, time.Now()
	r.mu.Lock()
	r.last = &last
	r.mu.Unlock()
	timer := time.AfterFunc(limit, r.cancel)
	defer timer.Stop()
	close(r.closing)
	select {
	case <-r.done:
	case <-r.ctx.Done(): // hiding may still be at work
	}
	r.cancel()
}

func (r *recorder) isClosing() bool {
	select {
	case <-r.closing:
		return true
	default:
		return false
	}
}

// run is the sending goroutine.
func (r *recorder) run() {
	if !r.deliver(nil, 0) { // the program is there, before it says a word
		return
	}
	for {
		select {
		case <-r.closing:
		case <-r.wake:
			r.wait(r.pause())
		case <-time.After(mcpwire.Beat):
		}
		// Asked before the batch is made: what comes before the end is in it.
		closing := r.isClosing()
		for {
			batch, n, more := r.batch(closing)
			if (n > 0 || !closing) && !r.deliver(batch, n) {
				return
			}
			if !more {
				break
			}
		}
		if closing {
			return
		}
	}
}

func (r *recorder) wait(d time.Duration) {
	select {
	case <-time.After(d):
	case <-r.closing:
	}
}

// pause is how long to gather more.
func (r *recorder) pause() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case len(r.items) >= batchMost:
		return 0
	case len(r.items) == 0:
		return gatherLog
	}
	return gather
}

// batch makes the lines of the next batch: n frames. more: call it again.
func (r *recorder) batch(closing bool) (body []byte, n int, more bool) {
	r.mu.Lock()
	taken, size := 0, 0
	for taken < min(len(r.items), batchMost) && (taken == 0 || size+len(r.items[taken].line) <= batchSize) {
		size += len(r.items[taken].line)
		taken++
	}
	items := r.items[:taken:taken]
	r.items = r.items[taken:]
	r.bytes -= size
	more = len(r.items) > 0
	log := r.log
	r.log = tail{}
	var last *mcpwire.Frame
	if closing && !more {
		last = r.last
	}
	r.mu.Unlock()

	var frames []mcpwire.Frame
	var strays *mcpwire.Frame
	for _, i := range items {
		f := r.hide.message(i)
		switch {
		case f == nil:
		case f.Kind != mcpwire.Stray:
			frames = append(frames, *f)
		case r.stray < maxStray:
			r.stray++
			frames = append(frames, *f)
		case strays == nil:
			f.Text, f.Count = "", 1
			strays = f
		default:
			strays.Size += f.Size
			strays.Count++
		}
	}
	if strays != nil {
		frames = append(frames, *strays)
	}
	if log.size > 0 {
		frames = append(frames, mcpwire.Frame{At: log.at, Kind: mcpwire.Stderr, Size: log.size, Text: r.hide.stderr(log.text())})
	}
	if last != nil {
		last.Error = r.hide.reason(last.Error)
		frames = append(frames, *last)
	}
	for i := range frames {
		f := &frames[i]
		r.seq++
		f.V, f.Start, f.Seq = mcpwire.Version, r.head.Start, r.seq
		body = append(append(body, marshal(f)...), '\n')
	}
	return body, len(frames), more
}

// deliver sends a batch until it is taken. It reports false when there is
// nobody to send to, or no time.
func (r *recorder) deliver(batch []byte, n int) bool {
	for pause := r.first; ; pause = min(2*pause, r.most) {
		err := r.send(batch)
		if err == nil {
			if r.said["away"] {
				r.say("back", "Buggregator is there, the record goes on")
			}
			return true
		}
		switch e := err.(type) {
		case refusedError: // it would be refused again
			r.say("refused", "Buggregator refused a part of the record: %s", string(e))
			r.mu.Lock()
			r.dropped += n
			r.mu.Unlock()
			return true
		case strangerError:
			r.say("stranger", "%s does not take the talk of MCP servers: is it Buggregator 2.25 or newer with the module mcp-debug on? The talk goes on without a record", secrets.URL(r.o.to))
			r.stop()
			return false
		}
		if r.ctx.Err() != nil {
			return false
		}
		r.say("away", "no answer from Buggregator at %s, the talk goes on without it", secrets.URL(r.o.to))
		if r.isClosing() {
			return false
		}
		r.wait(pause)
	}
}

type (
	refusedError  string   // of this batch
	strangerError struct{} // something else answers there
)

func (e refusedError) Error() string { return string(e) }
func (strangerError) Error() string  { return "no Buggregator with an MCP debugger" }

func (r *recorder) send(batch []byte) error {
	now := time.Now()
	head := r.head
	head.Now = &now
	r.mu.Lock()
	head.Dropped = r.dropped
	r.mu.Unlock()
	body := append(append(marshal(head), '\n'), batch...)
	ctx, cancel := context.WithTimeout(r.ctx, sendLimit+time.Duration(len(body))*time.Second/slowest)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.o.to+mcpwire.Path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("User-Agent", "buggregator-mcp-tap/"+r.o.version)
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	var answer struct {
		OK      bool   `json:"ok"`
		Rules   bool   `json:"rules"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &answer)
	switch {
	case resp.StatusCode == http.StatusOK && answer.OK:
		if answer.Rules {
			select {
			case r.there <- struct{}{}:
			default:
			}
		}
		return nil
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge:
		return refusedError(resp.Status + " " + answer.Message)
	case resp.StatusCode < 300: // an older one keeps it as an HTTP dump
		return strangerError{}
	}
	return fmt.Errorf("it answered %s", resp.Status)
}

// tail is the end of what the program wrote to stderr since the last batch.
type tail struct {
	lines [][]byte
	bytes int
	size  int // of all
	at    time.Time
}

func (t *tail) add(i item) {
	t.at = i.at
	t.size += i.size + 1
	t.lines = append(t.lines, i.line)
	t.bytes += len(i.line) + 1
	for t.bytes > maxStderr && len(t.lines) > 1 {
		t.bytes -= len(t.lines[0]) + 1
		t.lines[0] = nil
		t.lines = t.lines[1:]
	}
}

func (t *tail) text() string {
	if t.size == 0 {
		return ""
	}
	return string(bytes.Join(t.lines, []byte("\n"))) + "\n"
}
