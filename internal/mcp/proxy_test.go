package mcp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

const ask = `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"

// startBridge runs the bridge against a server that is the given function.
func startBridge(t *testing.T, in io.Reader, limit time.Duration, server func(net.Conn)) (out *bytes.Buffer, done chan error) {
	t.Helper()
	ours, theirs := net.Pipe()
	t.Cleanup(func() { ours.Close(); theirs.Close() })
	out, done = &bytes.Buffer{}, make(chan error, 1)
	go server(theirs)
	go func() { done <- bridge(ours, in, out, limit) }()
	return out, done
}

func ended(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge did not end")
		return nil
	}
}

// The input ends right after the requests, long before the answers.
func TestBridge_WaitsForTheAnswers(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ in, answers string }{
		"one":               {ask, `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"},
		"no end of line":    {strings.TrimSpace(ask), `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"},
		"over lines":        {"{\n \"id\": \"a\",\n \"method\": \"ping\"\n}\n", `{"id":"a","result":{}}` + "\n"},
		"an error":          {ask, `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"x"}}` + "\n"},
		"two, turned round": {ask + `{"id":"1","method":"ping"}` + "\n", `{"id":"1","result":{}}` + "\n" + `{"method":"notifications/progress"}` + "\n" + `{"id":1,"method":"roots/list"}` + "\n" + `{"id":1,"result":{}}` + "\n"},
		"a batch":           {`[{"id":1,"method":"ping"},{"id":2,"method":"ping"}]` + "\n", `[{"id":2,"result":{}},{"id":1,"result":{}}]` + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := make(chan string, 1)
			out, done := startBridge(t, strings.NewReader(c.in), time.Minute, func(conn net.Conn) {
				b := make([]byte, len(c.in))
				_, _ = io.ReadFull(conn, b)
				got <- string(b)
				for _, line := range strings.SplitAfter(c.answers, "\n") {
					time.Sleep(30 * time.Millisecond)
					_, _ = io.WriteString(conn, line)
				}
			})
			if err := ended(t, done); err != nil || out.String() != c.answers {
				t.Errorf("%v, out = %q", err, out)
			}
			if sent := <-got; sent != c.in {
				t.Errorf("sent = %q", sent)
			}
		})
	}
}

func TestBridge_NothingToWaitFor(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"", `{"method":"notifications/initialized"}` + "\n", `{"id":5,"result":{}}` + "\n",
		ask + `{"method":"notifications/cancelled","params":{"requestId":1}}` + "\n"} {
		_, done := startBridge(t, strings.NewReader(in), time.Minute, func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) })
		if err := ended(t, done); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestBridge_AnswerMissing(t *testing.T) {
	t.Parallel()
	silent := func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) }
	gone := func(conn net.Conn) { _, _ = bufio.NewReader(conn).ReadString('\n'); conn.Close() }
	open, _ := io.Pipe()
	for name, c := range map[string]struct {
		in     io.Reader
		server func(net.Conn)
		want   string
	}{
		"the limit":                   {strings.NewReader(ask), silent, "no answer"},
		"the server went":             {strings.NewReader(ask), gone, "no answer"},
		"the server went, open input": {io.MultiReader(strings.NewReader(ask), open), gone, "no answer"},
		"the server was gone":         {strings.NewReader(ask), func(conn net.Conn) { conn.Close() }, "no answer"},
		"no JSON":                     {strings.NewReader("hello\n"), silent, "not JSON"},
		"cut off":                     {strings.NewReader(ask[:20]), silent, "not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, done := startBridge(t, c.in, 100*time.Millisecond, c.server)
			if err := ended(t, done); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// A session: the input stays open, the limit does not touch it, and the end of
// the server ends it without an error.
func TestBridge_OpenInput(t *testing.T) {
	t.Parallel()
	in, client := io.Pipe()
	stop := make(chan struct{})
	out, done := startBridge(t, in, time.Millisecond, func(conn net.Conn) {
		lines := bufio.NewReader(conn)
		for range 2 {
			_, _ = lines.ReadString('\n')
			time.Sleep(50 * time.Millisecond)
			_, _ = io.WriteString(conn, `{"id":1,"result":{}}`+"\n")
		}
		<-stop
		conn.Close()
	})
	for range 2 {
		_, _ = io.WriteString(client, ask)
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("ended with the input open: %v", err)
	default:
	}
	close(stop)
	if err := ended(t, done); err != nil || strings.Count(out.String(), "result") != 2 {
		t.Errorf("%v, out = %q", err, out)
	}
}

// Two requests with the same id: each has an answer of its own.
func TestBridge_SameID(t *testing.T) {
	t.Parallel()
	in := ask + ask
	answer := `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	for name, c := range map[string]struct {
		answers int
		fails   bool
	}{"both answered": {2, false}, "one answered": {1, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, done := startBridge(t, strings.NewReader(in), 300*time.Millisecond, func(conn net.Conn) {
				_, _ = io.ReadFull(conn, make([]byte, len(in)))
				for range c.answers {
					time.Sleep(30 * time.Millisecond)
					_, _ = io.WriteString(conn, answer)
				}
			})
			if err := ended(t, done); (err != nil) != c.fails || strings.Count(out.String(), "result") != c.answers {
				t.Errorf("%v, out = %q", err, out)
			}
		})
	}
}
