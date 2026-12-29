package luaplugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

const (
	eventTimeout = 500 * time.Millisecond // of one plugin call, and of the wait for it
	startTimeout = 3 * time.Second
	startRetry   = 10 * time.Second // after a worker could not start
	sleepAfter   = 5 * time.Minute  // without an event a plugin's process ends
	maxQueue     = 100              // events that wait for one plugin
)

// result is the answer of one plugin call.
type result struct {
	frame
	parsing bool // match let the request through
	capped  bool // Error is about the time or memory cap, or the worker died
	noTry   bool // Error is not the plugin's: it is paused, its queue is full or no process started
}

func notRun(format string, args ...any) result {
	return result{frame: frame{Error: fmt.Sprintf(format, args...)}, noTry: true}
}

// workers starts and ends the helper processes, one per plugin at work.
type workers struct {
	command func() (*exec.Cmd, error)
	limit   time.Duration
	sleep   time.Duration

	mu       sync.Mutex
	all      map[*process]bool
	startErr string
	failedAt time.Time
	closed   bool
}

func newWorkers() *workers {
	return &workers{
		limit: eventTimeout, sleep: sleepAfter, all: map[*process]bool{},
		command: func() (*exec.Cmd, error) {
			self, err := os.Executable()
			if err != nil {
				return nil, err
			}
			return exec.Command(self, WorkerArg), nil
		},
	}
}

func (p *workers) start() (*process, error) {
	w, err := p.launch()
	if err == nil {
		err = w.ready()
	}
	if err != nil && w != nil {
		p.end(w)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		p.startErr = ""
		return w, nil
	}
	if w != nil || p.startErr == "" {
		p.startErr, p.failedAt = err.Error(), time.Now()
	}
	return nil, err
}

// launch starts a process and lists it, so close ends it whatever it does.
func (p *workers) launch() (*process, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.closed:
		return nil, errors.New("the server is stopping")
	case p.startErr != "" && time.Since(p.failedAt) < startRetry:
		return nil, errors.New(p.startErr)
	}
	p.startErr = ""
	cmd, err := p.command()
	if err != nil {
		return nil, err
	}
	w, err := startProcess(cmd)
	if err == nil {
		p.all[w] = true
	}
	return w, err
}

func (p *workers) end(w *process) {
	p.mu.Lock()
	delete(p.all, w)
	p.mu.Unlock()
	w.stop()
}

// close ends every worker, busy ones too, and starts no more.
func (p *workers) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for w := range p.all {
		w.stop()
	}
}

// once runs f with a process of its own, for text that is no plugin yet.
func (p *workers) once(f func(w *process)) error {
	w, err := p.start()
	if err != nil {
		return fmt.Errorf("the plugin process did not start: %w", err)
	}
	defer p.end(w)
	f(w)
	return nil
}

// What the process of a plugin does.
const (
	asleep  = "asleep"
	idle    = "idle"
	running = "running"
)

// lane is one plugin's process and the queue before it.
type lane struct {
	*workers
	waiting atomic.Int32
	turn    chan struct{} // holds one: whose event runs; it guards w and timer
	w       *process
	timer   *time.Timer
	doing   atomic.Value // asleep, idle or running
}

func newLane(p *workers) *lane {
	l := &lane{workers: p, turn: make(chan struct{}, 1)}
	l.doing.Store(asleep)
	return l
}

// run gives j to the plugin's process when its turn comes, within wait. ready is asked
// then: while the event waited the plugin may have been paused. killed hears of
// a failure that ended the process before the next event has its turn.
func (l *lane) run(j job, wait time.Duration, ready func() string, killed func(result)) result {
	if l.waiting.Add(1) > maxQueue+1 {
		l.waiting.Add(-1)
		return notRun("not run: %d events already wait for the plugin", maxQueue)
	}
	defer l.waiting.Add(-1)
	select {
	case l.turn <- struct{}{}:
	case <-time.After(wait):
		return notRun("not run: the plugin was busy with other events for %s", wait)
	}
	defer func() { <-l.turn }()
	if why := ready(); why != "" {
		return notRun("%s", why)
	}

	if l.timer != nil {
		l.timer.Stop()
	}
	if l.w != nil && l.w.dead() {
		l.drop()
	}
	if l.w == nil {
		w, err := l.start()
		if err != nil {
			return notRun("the plugin process did not start: %v", err)
		}
		l.w = w
	}
	l.doing.Store(running)
	res := l.w.do(j, l.limit)
	if res.capped {
		l.drop()
		killed(res)
		return res
	}
	l.doing.Store(idle)
	var timer *time.Timer
	timer = time.AfterFunc(l.sleep, func() {
		l.turn <- struct{}{}
		defer func() { <-l.turn }()
		if l.timer == timer { // else an event came meanwhile and set its own
			l.drop()
		}
	})
	l.timer = timer
	return res
}

func (l *lane) drop() {
	if l.w != nil {
		l.end(l.w)
		l.w = nil
	}
	l.doing.Store(asleep)
}

// process is one worker.
type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	frames chan frame    // closed when the process is gone
	exit   error         // set before frames is closed
	gone   chan struct{} // closed with frames
}

func startProcess(cmd *exec.Cmd) (*process, error) {
	// Nothing of the server's environment (tokens, passwords) goes there.
	cmd.Env = append([]string{"GOTRACEBACK=none"}, cmd.Env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// The worker sends at most two frames per job, both are read or the
	// process is dropped: the buffer never fills up.
	w := &process{cmd: cmd, stdin: stdin, frames: make(chan frame, 8), gone: make(chan struct{})}
	go func() {
		dec := json.NewDecoder(stdout)
		dec.UseNumber() // takes keeps its numbers exact
		for {
			var f frame
			if dec.Decode(&f) != nil {
				break
			}
			w.frames <- f
		}
		_ = cmd.Process.Kill()
		w.exit = cmd.Wait()
		close(w.frames)
		close(w.gone)
	}()
	return w, nil
}

func (w *process) dead() bool {
	select {
	case <-w.gone:
		return true
	default:
		return false
	}
}

func (w *process) ready() error {
	select {
	case _, ok := <-w.frames:
		if !ok {
			return fmt.Errorf("it ended at once (%v)", w.exit)
		}
		return nil
	case <-time.After(startTimeout):
		return fmt.Errorf("no answer within %s", startTimeout)
	}
}

// do runs one job. After a capped result the process is of no more use.
func (w *process) do(j job, limit time.Duration) result {
	j.Limit = limit
	deadline := time.After(limit)
	go func() { _ = json.NewEncoder(w.stdin).Encode(j) }() // stop frees it from a stuck worker
	var res result
	for {
		select {
		case f, ok := <-w.frames:
			switch {
			case !ok:
				res.capped = true
				res.Error = "the plugin process ended unexpectedly"
				var exit *exec.ExitError
				if errors.As(w.exit, &exit) && exit.ExitCode() == exitHeap {
					res.Error = fmt.Sprintf("used more than %d MB of memory", maxHeap>>20)
				}
				return res
			case f.Done:
				res.frame = f
				return res
			}
			res.parsing = true
		case <-deadline:
			res.capped = true
			res.Error = fmt.Sprintf("ran longer than %s", limit)
			return res
		}
	}
}

// stop kills the process and waits until it is gone.
func (w *process) stop() {
	_ = w.cmd.Process.Kill()
	_ = w.stdin.Close()
	<-w.gone
}
