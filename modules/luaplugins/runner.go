package luaplugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	eventTimeout = 500 * time.Millisecond
	startTimeout = 3 * time.Second
	// After a failed start the next try waits, unless a file changed.
	startRetry = 10 * time.Second
)

// runner keeps the helper process: started with the first request, again
// after it died or a plugin file changed. Requests go through one at a time.
type runner struct {
	dir     string
	command func() (*exec.Cmd, error)
	timeout time.Duration

	mu       sync.Mutex
	proc     *process
	stamp    string // of the files proc (or the failed start) has seen
	startErr frame
	failedAt time.Time
}

type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	frames chan frame // closed when the process is gone
	exit   error      // set before frames is closed
}

func newRunner(dir string) *runner {
	return &runner{dir: dir, timeout: eventTimeout, command: func() (*exec.Cmd, error) {
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		return exec.Command(self, WorkerArg, dir), nil
	}}
}

// run gives req to the plugins. The answer has a Card, an Error, or neither
// when no plugin took it.
func (r *runner) run(req request) frame {
	r.mu.Lock()
	defer r.mu.Unlock()

	stamp := r.filesStamp()
	if stamp != r.stamp {
		r.stop()
		r.stamp, r.startErr = stamp, frame{}
	}
	if stamp == "" {
		return frame{}
	}
	if r.startErr.Error != "" && time.Since(r.failedAt) < startRetry {
		return r.startErr
	}
	if r.proc == nil {
		if r.startErr = r.start(); r.startErr.Error != "" {
			r.failedAt = time.Now()
			return r.startErr
		}
	}

	deadline := time.After(r.timeout)
	sent := make(chan struct{})
	go func(p *process) { // a stuck worker does not read
		defer close(sent)
		_ = json.NewEncoder(p.stdin).Encode(req)
	}(r.proc)
	res := r.wait(deadline, r.timeout)
	<-sent // done, or freed by the kill in wait
	return res
}

// filesStamp changes with every edited, added or removed plugin; "" = none.
func (r *runner) filesStamp() string {
	files, _ := filepath.Glob(filepath.Join(r.dir, "*.lua"))
	var b strings.Builder
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			fmt.Fprintf(&b, "%s %d %d\n", f, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

func (r *runner) start() frame {
	fail := func(err error) frame { return frame{Error: "the plugin process did not start: " + err.Error()} }
	cmd, err := r.command()
	if err != nil {
		return fail(err)
	}
	// Nothing of the server's environment (tokens, passwords) goes there.
	cmd.Env = append([]string{"GOTRACEBACK=none"}, cmd.Env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	p := &process{cmd: cmd, stdin: stdin, frames: make(chan frame, 16)}
	go func() {
		dec := json.NewDecoder(stdout)
		for {
			var f frame
			if dec.Decode(&f) != nil {
				break
			}
			p.frames <- f
		}
		_ = cmd.Process.Kill()
		p.exit = cmd.Wait()
		close(p.frames)
	}()
	r.proc = p
	return r.wait(time.After(startTimeout), startTimeout)
}

// wait reads frames up to the final one. A worker that hangs or dies is
// dropped, and the plugin that ran last gets the blame.
func (r *runner) wait(deadline <-chan time.Time, limit time.Duration) frame {
	running := ""
	for {
		select {
		case f, ok := <-r.proc.frames:
			if !ok {
				msg := "the plugin process ended unexpectedly"
				var exit *exec.ExitError
				if errors.As(r.proc.exit, &exit) && exit.ExitCode() == exitHeap {
					msg = fmt.Sprintf("used more than %d MB of memory", maxHeap>>20)
				}
				r.stop()
				return frame{Plugin: running, Error: msg}
			}
			if f.Done {
				return f
			}
			running = f.Running
		case <-deadline:
			r.stop()
			return frame{Plugin: running, Error: fmt.Sprintf("ran longer than %s", limit)}
		}
	}
}

// stop kills the worker and waits until it is gone.
func (r *runner) stop() {
	if r.proc == nil {
		return
	}
	_ = r.proc.cmd.Process.Kill()
	_ = r.proc.stdin.Close()
	for range r.proc.frames {
	}
	r.proc = nil
}

func (r *runner) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stop()
}
