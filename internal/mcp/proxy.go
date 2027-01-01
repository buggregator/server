package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	// answerLimit is how long after the end of the input the bridge waits for
	// answers. The tools that wait for something take up to 60 s.
	answerLimit = 90 * time.Second
	// inputLimit is how long the bridge reads on after the server has gone, to
	// see what stays without an answer.
	inputLimit = 200 * time.Millisecond
)

// RunProxy connects stdin/stdout to a running Buggregator's MCP Unix socket.
// This is the "buggregator mcp" subcommand — a thin bridge for MCP clients.
func RunProxy(socketPath string) error {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return fmt.Errorf("cannot connect to buggregator at %s: %w (is the main process running?)", socketPath, err)
	}
	defer conn.Close()
	return bridge(conn, os.Stdin, os.Stdout, answerLimit)
}

// bridge passes messages both ways, unchanged, until the server closes the
// connection, or the input ends and every request in it has its answer. A
// request that stays without one is an error.
//
// The end of the input is not passed on: the server refuses what it has not
// begun by then.
func bridge(conn io.ReadWriter, in io.Reader, out io.Writer, limit time.Duration) error {
	o := &owed{ids: map[any]int{}, changed: make(chan struct{}, 1)}
	sent, received := make(chan error, 1), make(chan error, 1)
	go func() { sent <- o.send(conn, in) }()
	go func() { received <- o.receive(out, conn) }()

	var failed error
	select {
	case failed = <-sent:
		timeout := time.After(limit)
		for waiting := true; waiting && o.count() > 0; {
			select {
			case <-o.changed:
			case err := <-received:
				failed, waiting = errors.Join(failed, err), false
			case <-timeout:
				waiting = false
			}
		}
	case failed = <-received:
		select {
		case err := <-sent:
			failed = errors.Join(failed, err)
		case <-time.After(inputLimit):
		}
	}
	if n := o.count(); n > 0 {
		failed = errors.Join(failed, fmt.Errorf("no answer from buggregator to %d of the requests", n))
	}
	return failed
}

// owed are the requests without an answer yet: how many there are of each id. An
// id is not to be used twice, but a script may do it, and is owed two answers.
type owed struct {
	mu      sync.Mutex
	ids     map[any]int
	changed chan struct{} // an answer came
}

func (o *owed) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, of := range o.ids {
		n += of
	}
	return n
}

// settle takes one request with the id off. The caller holds the lock.
func (o *owed) settle(id any) {
	if o.ids[id]--; o.ids[id] <= 0 {
		delete(o.ids, id)
	}
}

// send passes the input on. A request is noted before it is sent, so that its
// answer cannot come first.
func (o *owed) send(conn io.Writer, in io.Reader) error {
	var read bytes.Buffer // and not sent yet
	dec := json.NewDecoder(io.TeeReader(in, &read))
	var offset int64
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			_, failed := read.WriteTo(conn)     // writes nothing when empty
			if failed == nil && err != io.EOF { // no JSON: the server is to judge
				_, failed = io.Copy(conn, in)
			}
			if err == io.EOF {
				err = nil
			} else {
				err = fmt.Errorf("the input is not JSON: %w", err)
			}
			return errors.Join(err, failed)
		}
		o.note(raw, true)
		n := int(dec.InputOffset() - offset)
		rest := read.Bytes()[n:]
		n += len(rest) - len(bytes.TrimLeft(rest, " \t\r\n")) // the end of its line
		offset += int64(n)
		if _, err := conn.Write(read.Next(n)); err != nil {
			return err
		}
	}
}

// receive passes the lines of the server on. An answer counts once it is out.
func (o *owed) receive(out io.Writer, conn io.Reader) error {
	lines := bufio.NewReader(conn)
	for {
		line, err := lines.ReadBytes('\n')
		if _, failed := out.Write(line); failed != nil {
			return failed
		}
		o.note(line, false)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// note reads a message, or a batch of them, of the client or of the server.
func (o *owed) note(raw []byte, client bool) {
	var batch []json.RawMessage
	if json.Unmarshal(raw, &batch) != nil {
		batch = []json.RawMessage{raw}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, raw := range batch {
		var m struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch m.ID.(type) {
		case nil, string, float64:
		default: // no id, and no key of a map
			continue
		}
		switch {
		case client && m.Method == "notifications/cancelled": // needs no answer any more
			var p struct {
				RequestID any `json:"requestId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			switch p.RequestID.(type) {
			case string, float64:
				o.settle(p.RequestID)
			}
		case client && m.Method != "" && m.ID != nil:
			o.ids[m.ID]++
		case !client && m.Method == "" && m.ID != nil:
			o.settle(m.ID)
		}
	}
	if !client {
		select {
		case o.changed <- struct{}{}:
		default:
		}
	}
}
