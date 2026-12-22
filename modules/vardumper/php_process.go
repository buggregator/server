package vardumper

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

const (
	// parseTimeout is how long one dump may take before the parser counts as
	// hung. A 5 MB payload takes about a second.
	parseTimeout = 30 * time.Second
	// restartInterval is the least time between two starts of the parser, so a
	// parser that dies on every dump does not restart in a tight loop.
	restartInterval = time.Second
	// stopGrace is how long Stop waits for the parser to exit by itself.
	stopGrace = 2 * time.Second
)

var errStopped = errors.New("PHP parser is stopped")

// PHPProcess manages a long-running PHP subprocess for deserializing VarDumper
// data. A subprocess that hangs or dies is replaced on the next dump.
type PHPProcess struct {
	timeout  time.Duration
	interval time.Duration

	stopOnce sync.Once
	stopped  chan struct{} // closed by Stop; interrupts a running Parse

	mu        sync.Mutex // guards the fields below; held for a whole Parse
	binPath   string
	child     *phpChild // nil when the parser has to be started again
	startedAt time.Time
}

// phpChild is one run of the parser.
type phpChild struct {
	proc   *os.Process
	stdin  io.WriteCloser
	out    io.Closer
	stdout *bufio.Reader
	exited chan struct{} // closed once the process has exited
}

// ParseResult is the JSON response from the PHP parser.
type ParseResult struct {
	Type     string          `json:"type"`              // "string", "array", "object", "code", etc.
	Value    string          `json:"value"`             // Rendered value (primitive string or HTML)
	Label    *string         `json:"label,omitempty"`   // Optional label
	Language *string         `json:"language,omitempty"`
	Context  json.RawMessage `json:"context"`
	Project  *string         `json:"project,omitempty"`
	Error    string          `json:"error,omitempty"`   // Set on parse failure
}

// StartPHPProcess extracts the embedded PHP binary and starts it.
func StartPHPProcess() (*PHPProcess, error) {
	p := &PHPProcess{
		timeout:  parseTimeout,
		interval: restartInterval,
		stopped:  make(chan struct{}),
	}
	if err := p.spawn(); err != nil {
		p.removeBinary()
		return nil, err
	}
	return p, nil
}

// extractParser writes the embedded PHP binary to an executable temp file.
func extractParser() (string, error) {
	tmpFile, err := os.CreateTemp("", "vardumper-parser-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}

	err = writeParser(tmpFile, phpBinary)
	if closeErr := tmpFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("write PHP binary: %w", err)
	}

	if err := os.Chmod(tmpFile.Name(), 0755); err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("chmod PHP binary: %w", err)
	}
	return tmpFile.Name(), nil
}

// spawn starts the parser, extracting its binary first when it is not on disk
// (the first start, or a cleaner emptied the temp dir since).
func (p *PHPProcess) spawn() error {
	if _, err := os.Stat(p.binPath); p.binPath == "" || err != nil {
		path, err := extractParser()
		if err != nil {
			return err
		}
		p.binPath = path
	}

	slog.Info("starting PHP VarDumper parser", "path", p.binPath)
	p.startedAt = time.Now()

	cmd := exec.Command(p.binPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start PHP process: %w", err)
	}

	c := &phpChild{
		proc:   cmd.Process,
		stdin:  stdin,
		out:    stdout,
		stdout: bufio.NewReaderSize(stdout, 1024*1024), // 1MB buffer for large HTML dumps
		exited: make(chan struct{}),
	}
	go func() {
		// Not cmd.Wait: it closes stdout, which may still hold an unread answer.
		_, _ = c.proc.Wait()
		close(c.exited)
	}()
	p.child = c
	return nil
}

// ensureChild makes sure a live parser is running, starting a new one when the
// last one was killed or died.
func (p *PHPProcess) ensureChild() error {
	select {
	case <-p.stopped:
		return errStopped
	default:
	}

	if p.child != nil {
		select {
		case <-p.child.exited:
			slog.Warn("PHP VarDumper parser exited, restarting it")
			p.dropChild()
		default:
			return nil
		}
	}

	if wait := time.Until(p.startedAt.Add(p.interval)); wait > 0 {
		select {
		case <-time.After(wait):
		case <-p.stopped:
			return errStopped
		}
	}
	return p.spawn()
}

// dropChild kills the parser; the next Parse starts a new one.
func (p *PHPProcess) dropChild() {
	p.child.kill()
	<-p.child.exited
	p.child = nil
}

// kill ends the process and closes its pipes, which unblocks a pending read or
// write.
func (c *phpChild) kill() {
	_ = c.proc.Kill()
	c.stdin.Close()
	c.out.Close()
}

// Parse sends a base64 payload to the PHP process and reads the JSON result.
func (p *PHPProcess) Parse(base64Payload string) (*ParseResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureChild(); err != nil {
		return nil, err
	}

	line, err := p.exchange(base64Payload)
	if err != nil {
		p.dropChild()
		return nil, err
	}

	var result ParseResult
	if err := json.Unmarshal([]byte(line), &result); err != nil {
		// Not an answer but, say, a PHP fatal error printed to stdout. What
		// follows it would be read as the answer to the next dump.
		p.dropChild()
		return nil, fmt.Errorf("unmarshal PHP response: %w", err)
	}

	if result.Error != "" {
		return nil, fmt.Errorf("PHP parser error: %s", result.Error)
	}

	return &result, nil
}

// exchange writes one payload line and reads one response line. On a timeout or
// Stop it kills the parser. After an error the parser must be dropped.
func (p *PHPProcess) exchange(payload string) (string, error) {
	c := p.child
	done := make(chan struct{})
	interrupted := make(chan error, 1)
	go func() {
		timer := time.NewTimer(p.timeout)
		defer timer.Stop()
		var err error
		select {
		case <-done:
		case <-timer.C:
			err = fmt.Errorf("PHP parser gave no answer in %s", p.timeout)
			c.kill()
		case <-p.stopped:
			err = errStopped
			c.kill()
		}
		interrupted <- err
	}()

	var line string
	_, err := fmt.Fprintf(c.stdin, "%s\n", payload)
	if err != nil {
		err = fmt.Errorf("write to PHP: %w", err)
	} else if line, err = c.stdout.ReadString('\n'); err != nil {
		err = fmt.Errorf("read from PHP: %w", err)
	}

	close(done)
	if cause := <-interrupted; cause != nil {
		return "", cause
	}
	return line, err
}

// Stop terminates the PHP process and removes its binary from the temp dir.
func (p *PHPProcess) Stop() {
	p.stopOnce.Do(func() { close(p.stopped) })

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.child != nil {
		p.child.stdin.Close()
		select {
		case <-p.child.exited:
		case <-time.After(stopGrace):
		}
		p.dropChild()
	}
	p.removeBinary()
}

func (p *PHPProcess) removeBinary() {
	if p.binPath == "" {
		return
	}
	if err := os.Remove(p.binPath); err != nil && !os.IsNotExist(err) {
		slog.Warn("failed to remove PHP VarDumper parser", "path", p.binPath, "err", err)
	}
	p.binPath = ""
}

// writeParser writes the embedded parser to w. Release builds embed it gzipped
// (the macOS PHP runtime is not packed and would double the binary); plain
// bytes from local builds are written as they are.
func writeParser(w io.Writer, data []byte) error {
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		_, err := w.Write(data)
		return err
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, zr); err != nil { //nolint:gosec // G110: our own embedded file
		return err
	}
	return zr.Close()
}
