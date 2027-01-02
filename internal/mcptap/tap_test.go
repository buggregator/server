package mcptap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// helper makes this test binary play a program: see TestMain.
const helper = "MCPTAP_HELPER"

// hurried and calm are the real limits of the last send. The tests have more
// time: a busy machine with the race detector is slow to hide secrets.
var hurried, calm = lastWord, lastWordCalm

func TestMain(m *testing.M) {
	lastWord, lastWordCalm = 20*time.Second, 20*time.Second
	mode := os.Getenv(helper)
	args := os.Args[1:]
	switch mode {
	case "":
		os.Exit(m.Run())
	case "tap": // buggregator mcp-tap; the program after it plays MCPTAP_PROGRAM
		os.Setenv(helper, os.Getenv("MCPTAP_PROGRAM"))
		os.Exit(Command(args, os.Stdin, os.Stdout, os.Stderr, "test"))
	case "cat":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "server": // an MCP server; on stderr what it was asked
		for in := bufio.NewScanner(os.Stdin); in.Scan(); {
			var m line
			_ = json.Unmarshal(in.Bytes(), &m)
			fmt.Fprintln(os.Stderr, "asked", m.Method, string(m.ID))
			switch {
			case m.ID == nil:
			case m.Method == "tools/list":
				fmt.Printf("{\"id\":%s, \"jsonrpc\":\"2.0\",\"result\":{\"tools\":[{\"name\":\"pay\"},{\"name\":\"find\"}]}}\n", m.ID)
			default:
				fmt.Printf("{\"id\":%s, \"jsonrpc\":\"2.0\",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"abcd\"}]}}\n", m.ID)
			}
		}
	case "loud":
		_, _ = io.Copy(os.Stderr, os.Stdin)
	case "args":
		_ = json.NewEncoder(os.Stdout).Encode(args)
	case "source":
		fmt.Printf("%q\n", os.Getenv(SourceEnv))
	case "broken": // as a real one: a log line on stdout, then no database
		fmt.Println("Connecting to database…")
		fmt.Fprintln(os.Stderr, "Error: connect ECONNREFUSED 127.0.0.1:5432 password=hunter22")
		os.Exit(3)
	case "waits": // until a signal comes
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt)
		fmt.Println("ready")
		<-c
		os.Exit(7)
	case "stubborn": // ends for nobody; its connection tells that it is there
		signal.Ignore(os.Interrupt, syscall.SIGTERM)
		c, err := net.Dial("tcp", os.Getenv("MCPTAP_ALIVE"))
		if err != nil {
			os.Exit(1)
		}
		_, _ = c.Write([]byte("x"))
		time.Sleep(5 * time.Minute)
	}
	os.Exit(0)
}

func self(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// buggregator takes frames; answer decides what it says to a batch.
type buggregator struct {
	url    string
	mu     sync.Mutex
	bodies [][]byte
	frames []mcpwire.Frame
	seen   map[int]bool
}

func newBuggregator(t *testing.T, answer http.HandlerFunc) *buggregator {
	t.Helper()
	b := &buggregator{seen: map[int]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != mcpwire.Path {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		b.mu.Lock()
		b.bodies = append(b.bodies, body)
		b.mu.Unlock()
		if answer != nil {
			answer(w, r)
			return
		}
		b.take(t, body)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	b.url = srv.URL
	return b
}

func (b *buggregator) take(t *testing.T, body []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, line := range bytes.Split(bytes.TrimSpace(body), []byte("\n")) {
		var f mcpwire.Frame
		if err := json.Unmarshal(line, &f); err != nil {
			t.Errorf("a line that is no frame: %v", err)
		}
		if (f.Kind == mcpwire.Start) != (i == 0) {
			t.Errorf("line %d is %s", i, f.Kind)
		}
		if !b.seen[f.Seq] {
			b.seen[f.Seq] = true
			b.frames = append(b.frames, f)
		}
	}
}

func (b *buggregator) of(kind string) []mcpwire.Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []mcpwire.Frame
	for _, f := range b.frames {
		if f.Kind == kind {
			out = append(out, f)
		}
	}
	return out
}

// through runs Command with a program that plays mode.
func through(t *testing.T, mode, stdin string, options ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv(helper, mode)
	var out, errs safeBuffer
	code = Command(append(options, "--", self(t), "some", "arguments"), strings.NewReader(stdin), &out, &errs, "test")
	return code, out.String(), errs.String()
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const callOne = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay","arguments":{"id":77}}}`

func TestTap_SameBytes(t *testing.T) {
	long := `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"` + strings.Repeat("длинно ", 100_000) + `"}]}}`
	talk := callOne + "\r\n" + long + "\n\n  not JSON \x00\xff\n" + `{ "id" : 1.0 , "result":{} }` + "\nno end of line"
	b := newBuggregator(t, nil)
	code, out, errs := through(t, "cat", talk, "-to", b.url, "-name", "Files & more")
	if code != 0 || errs != "" {
		t.Errorf("code %d, stderr %q", code, errs)
	}
	if out != talk {
		t.Errorf("%d bytes came out of %d, or others", len(out), len(talk))
	}
	head := b.of(mcpwire.Start)
	if len(head) != 1 || head[0].Server != "files-more" || head[0].Project != "default" || head[0].Tap != "test" || head[0].PPID != os.Getppid() || len(head[0].Command) != 3 {
		t.Errorf("start: %+v", head)
	}
	var in, back int
	for _, f := range b.of(mcpwire.Message) {
		if f.Dir == mcpwire.In {
			in++
		} else {
			back++
		}
	}
	if stray := b.of(mcpwire.Stray); in != 3 || back != 3 || len(stray) != 2 {
		t.Errorf("%d messages in, %d back, stray %+v; want 3, 3 and 2", in, back, stray)
	}
	if end := b.of(mcpwire.End); len(end) != 1 || end[0].ExitCode == nil || *end[0].ExitCode != 0 || end[0].Signal != "" {
		t.Errorf("end: %+v", end)
	}
}

// The talk must not wait for a line, nor for its end.
func TestTap_AsItComes(t *testing.T) {
	t.Setenv(helper, "cat")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- Command([]string{"-to", "http://127.0.0.1:1", "--", self(t)}, inR, outW, io.Discard, "test")
	}()
	buf := make([]byte, 10)
	for _, piece := range []string{"half", " a ", "line"} {
		_, _ = io.WriteString(inW, piece)
		if n, err := outR.Read(buf); err != nil || string(buf[:n]) != piece {
			t.Fatalf("%q %v, want %q", buf[:n], err, piece)
		}
	}
	inW.Close()
	if code := <-done; code != 0 {
		t.Errorf("code %d", code)
	}
}

func TestTap_BuggregatorIsNoHelp(t *testing.T) {
	defer func(a, b time.Duration) { lastWord, lastWordCalm = a, b }(lastWord, lastWordCalm)
	lastWord, lastWordCalm = hurried, calm
	hang := make(chan struct{})
	defer close(hang)
	tests := []struct {
		name   string
		answer http.HandlerFunc
		says   string
		posts  int // at most, 0: any
	}{
		{"away", nil, "no answer from Buggregator", 0},
		{"slow", func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		}, "", 0},
		{"broken", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", 500) }, "no answer from Buggregator", 0},
		{"refuses", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"message":"too much"}`, 413) }, "too much", 0},
		// An older one keeps what it does not know as HTTP dumps.
		{"older", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }, "does not take the talk", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBuggregator(t, tt.answer)
			to := b.url
			if tt.answer == nil {
				to = "http://127.0.0.1:1"
			}
			talk := strings.Repeat(callOne+"\n", 3000)
			began := time.Now()
			code, out, errs := through(t, "cat", talk, "-to", to)
			if code != 0 || out != talk {
				t.Errorf("code %d, %d bytes of %d", code, len(out), len(talk))
			}
			if d := time.Since(began); d > 15*time.Second {
				t.Errorf("it took %v", d)
			}
			if !strings.Contains(errs, tt.says) || strings.Count(errs, "\n") > 1 {
				t.Errorf("stderr %q", errs)
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if tt.posts > 0 && len(b.bodies) > tt.posts {
				t.Errorf("%d posts", len(b.bodies))
			}
		})
	}
}

// Buggregator comes back: the record goes on, and what was sent twice has the
// same number.
func TestTap_BuggregatorReturns(t *testing.T) {
	first, most := retryFirst, retryMost
	retryFirst, retryMost = 5*time.Millisecond, 20*time.Millisecond
	defer func() { retryFirst, retryMost = first, most }()

	var b *buggregator
	var mu sync.Mutex
	posts := 0
	back := make(chan struct{})
	b = newBuggregator(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		posts++
		if posts <= 5 {
			w.WriteHeader(503)
			return
		}
		b.mu.Lock()
		body := b.bodies[len(b.bodies)-1]
		b.mu.Unlock()
		b.take(t, body)
		_, _ = io.WriteString(w, `{"ok":true}`)
		if posts == 6 {
			close(back)
		}
	})
	t.Setenv(helper, "cat")
	inR, inW := io.Pipe()
	var errs safeBuffer
	done := make(chan int, 1)
	go func() { done <- Command([]string{"-to", b.url, "--", self(t)}, inR, io.Discard, &errs, "test") }()
	_, _ = io.WriteString(inW, callOne+"\n")
	<-back
	_, _ = io.WriteString(inW, callOne+"\n")
	inW.Close()
	<-done
	if n := len(b.of(mcpwire.Message)); n != 4 {
		t.Errorf("%d messages, want 4", n)
	}
	if s := errs.String(); strings.Count(s, "no answer") != 1 || strings.Count(s, "goes on") < 1 || strings.Count(s, "\n") != 2 {
		t.Errorf("stderr %q", s)
	}
}

// Only «mcp repeat» is told from an agent, and the program does not inherit it.
func TestTap_Source(t *testing.T) {
	for set, want := range map[string]string{"": "", "repeat": "repeat", "form": "", "Repeat": ""} {
		t.Setenv(SourceEnv, set)
		b := newBuggregator(t, nil)
		code, out, _ := through(t, "source", "", "-to", b.url)
		if code != 0 || out != "\"\"\n" {
			t.Errorf("%q: code %d, the program sees %s", set, code, out)
		}
		if got := b.of(mcpwire.Start)[0].Source; got != want {
			t.Errorf("%q: source %q, want %q", set, got, want)
		}
	}
}

func TestTap_DidNotStart(t *testing.T) {
	b := newBuggregator(t, nil)
	code, out, errs := through(t, "broken", "", "-to", b.url)
	if code != 3 || out != "Connecting to database…\n" || !strings.Contains(errs, "password=hunter22") {
		t.Errorf("code %d, stdout %q, stderr %q", code, out, errs)
	}
	stray, log, end := b.of(mcpwire.Stray), b.of(mcpwire.Stderr), b.of(mcpwire.End)
	if len(stray) != 1 || stray[0].Text != "Connecting to database…" {
		t.Errorf("stray: %+v", stray)
	}
	if len(log) != 1 || log[0].Text != "Error: connect ECONNREFUSED 127.0.0.1:5432 password=***\n" {
		t.Errorf("stderr: %+v", log)
	}
	if len(end) != 1 || *end[0].ExitCode != 3 {
		t.Errorf("end: %+v", end)
	}

	b = newBuggregator(t, nil)
	var said safeBuffer
	code = Command([]string{"-to", b.url, "--", "no-such-program-here", "--token", "abc"}, strings.NewReader(""), io.Discard, &said, "test")
	end = b.of(mcpwire.End)
	if code != 127 || !strings.HasPrefix(said.String(), "mcp-tap: cannot start") || len(end) != 1 || *end[0].ExitCode != 127 || !strings.Contains(end[0].Error, "not found") {
		t.Errorf("code %d, stderr %q, end %+v", code, said.String(), end)
	}
	if cmd := b.of(mcpwire.Start)[0].Command; !slices.Equal(cmd, []string{"no-such-program-here", "--token", "***"}) {
		t.Errorf("command %q", cmd)
	}
}

// tapProcess is the tap as a process of its own, with a program that plays mode.
func tapProcess(t *testing.T, mode, to string, env ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(self(t), "-to", to, "--", self(t))
	cmd.Env = append(append(os.Environ(), helper+"=tap", "MCPTAP_PROGRAM="+mode), env...)
	return cmd
}

func TestTap_Signals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no signals there: the console tells every process itself")
	}
	b := newBuggregator(t, nil)
	run := func(s os.Signal) (int, mcpwire.Frame) {
		cmd := tapProcess(t, "waits", b.url)
		stdin, _ := cmd.StdinPipe() // stays open
		defer stdin.Close()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
			t.Fatalf("%q", line)
		}
		_ = cmd.Process.Signal(s)
		_ = cmd.Wait()
		end := b.of(mcpwire.End)
		if len(end) == 0 {
			t.Fatal("the end did not come")
		}
		b.mu.Lock()
		b.frames, b.seen = nil, map[int]bool{}
		b.mu.Unlock()
		return cmd.ProcessState.ExitCode(), end[0]
	}
	if code, end := run(os.Interrupt); code != 7 || end.ExitCode == nil || *end.ExitCode != 7 {
		t.Errorf("SIGINT, which the program takes: code %d, end %+v", code, end)
	}
	if code, end := run(syscall.SIGTERM); code != 128+15 || end.ExitCode != nil || end.Signal != "SIGTERM" {
		t.Errorf("SIGTERM, which ends it: code %d, end %+v", code, end)
	}
}

// A program leaves a child that goes on writing. The agent still can stop us.
func TestTap_ChildWrites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no signals there, and no sh")
	}
	child := `(while echo log >&2; do sleep 0.02; done) & `
	for name, script := range map[string]string{
		"ended by the signal": child + `trap 'exit 5' TERM; echo ready; while :; do sleep 0.02; done`,
		"ended before it":     child + `echo ready; exit 5`,
	} {
		b := newBuggregator(t, nil)
		cmd := exec.Command(self(t), "-to", b.url, "--", "sh", "-c", script)
		cmd.Env = append(os.Environ(), helper+"=tap")
		stdin, _ := cmd.StdinPipe() // stays open
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
			t.Fatalf("%s: %q", name, line)
		}
		time.Sleep(200 * time.Millisecond) // into the wait for the child
		_ = cmd.Process.Signal(syscall.SIGTERM)
		kill := time.AfterFunc(15*time.Second, func() { _ = cmd.Process.Kill() })
		_ = cmd.Wait()
		if !kill.Stop() {
			t.Errorf("%s: the tap did not end", name)
		}
		stdin.Close()
		if code, end := cmd.ProcessState.ExitCode(), b.of(mcpwire.End); code != 5 || len(end) != 1 {
			t.Errorf("%s: code %d, end %+v", name, code, end)
		}
	}
}

// A kill leaves the tap no last word, yet the program must end.
func TestTap_KilledTakesTheProgramAlong(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("here only the closed stdin tells the program")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cmd := tapProcess(t, "stubborn", "http://127.0.0.1:1", "MCPTAP_ALIVE="+l.Addr().String())
	stdin, _ := cmd.StdinPipe()
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(time.Minute))
	alive, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer alive.Close()
	if _, err := alive.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	// Threads come and go: the program must not end with one of them.
	time.Sleep(300 * time.Millisecond)
	_ = alive.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := alive.Read(make([]byte, 1)); err == nil || !os.IsTimeout(err) {
		t.Fatalf("the program ended by itself: %v", err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	_ = alive.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := alive.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Errorf("the program outlives the tap: %v", err)
	}
}

func TestTap_Arguments(t *testing.T) {
	args := []string{"two words", `say "hi"`, `C:\Program Files\x\`, "", "-to", "*", "$HOME", "ключ"}
	t.Setenv(helper, "args")
	var out bytes.Buffer
	if code := Command(append([]string{"-to", "http://127.0.0.1:1", "--", self(t)}, args...), strings.NewReader(""), &out, io.Discard, "test"); code != 0 {
		t.Fatalf("code %d", code)
	}
	var got []string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || !slices.Equal(got, args) {
		t.Errorf("%q, want %q", got, args)
	}
}

// npm's programs are .cmd files on Windows: npx.cmd and all it installs.
func TestTap_ArgumentsOfABatchFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("for Windows")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shim.cmd"), []byte("@ECHO off\r\n\""+self(t)+"\" %*\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+";"+os.Getenv("PATH"))
	t.Setenv(helper, "args")
	args := []string{"two words", `say "hi"`, `a & b`, "ключ"}
	var out bytes.Buffer
	if code := Command(append([]string{"-to", "http://127.0.0.1:1", "--", "shim"}, args...), strings.NewReader(""), &out, io.Discard, "test"); code != 0 {
		t.Fatalf("code %d", code)
	}
	var got []string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || !slices.Equal(got, args) {
		t.Errorf("%q, want %q", got, args)
	}
}

// A real server through npx, from the network: CI asks for it on Windows.
func TestTap_Npx(t *testing.T) {
	if os.Getenv("MCP_TAP_NPX") == "" {
		t.Skip("MCP_TAP_NPX is not set")
	}
	dir := filepath.Join(t.TempDir(), `with a space`)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from the file"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := newBuggregator(t, nil)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errs safeBuffer
	done := make(chan int, 1)
	go func() {
		done <- Command([]string{"-to", b.url, "--", "npx", "-y", "@modelcontextprotocol/server-filesystem@2.6.0", dir}, inR, outW, &errs, "test")
	}()
	out := bufio.NewReader(outR)
	ask := func(line string) string {
		_, _ = io.WriteString(inW, line+"\n")
		answer := make(chan string, 1)
		go func() { s, _ := out.ReadString('\n'); answer <- s }()
		select {
		case s := <-answer:
			return s
		case code := <-done:
			t.Fatalf("it ended with %d: %s", code, errs.String())
		case <-time.After(3 * time.Minute):
			t.Fatalf("no answer: %s", errs.String())
		}
		return ""
	}
	ask(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}`)
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	call := marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "read_text_file", "arguments": map[string]string{"path": filepath.Join(dir, "hello.txt")}}})
	if got := ask(string(call)); !strings.Contains(got, "hello from the file") {
		t.Errorf("answer %q", got)
	}
	inW.Close()
	select {
	case code := <-done:
		t.Logf("exit code %d, stderr %q", code, errs.String())
	case <-time.After(time.Minute):
		t.Error("it does not end when the agent closes stdin")
	}
	if n := len(b.of(mcpwire.End)); n != 1 || b.of(mcpwire.Start)[0].Server != "server-filesystem" {
		t.Errorf("%d ends, start %+v", n, b.of(mcpwire.Start))
	}
}

func TestTap_AgentLeaves(t *testing.T) {
	t.Setenv(helper, "cat")
	outR, outW := io.Pipe()
	outR.Close() // the agent reads no more
	inR, inW := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- Command([]string{"-to", "http://127.0.0.1:1", "--", self(t)}, inR, outW, io.Discard, "test")
	}()
	_, _ = io.WriteString(inW, callOne+"\n")
	go func() { // cat learns of it by its next write, which fails
		for {
			if _, err := io.WriteString(inW, callOne+"\n"); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	select {
	case code := <-done:
		if code == 0 && runtime.GOOS != "windows" {
			t.Logf("code %d", code)
		}
	case <-time.After(30 * time.Second):
		t.Error("the program does not learn that the agent is gone")
	}
	inW.Close()
}

func TestTap_Flags(t *testing.T) {
	t.Setenv("MCP_TAP_CONTENT", "")
	t.Setenv("BUGGREGATOR_URL", "http://box:9000/")
	var errs bytes.Buffer
	o, _ := parse([]string{"npx", "-y", "@modelcontextprotocol/server-files@1.2", "/tmp"}, &errs)
	if o == nil || o.name != "server-files" || o.to != "http://box:9000" || o.names || len(o.command) != 4 {
		t.Errorf("%+v %s", o, errs.String())
	}
	t.Setenv("MCP_TAP_CONTENT", "none")
	if o, _ = parse([]string{"-to", "http://a:b@c", "--", "x"}, &errs); o == nil || !o.names {
		t.Errorf("an unknown MCP_TAP_CONTENT must not send contents: %+v", o)
	}
	for _, args := range [][]string{nil, {"-name", "x"}, {"-content", "name", "--", "x"}, {"-unknown", "--", "x"}} {
		if o, code := parse(args, &errs); o != nil || code != 2 {
			t.Errorf("%q: %+v, code %d", args, o, code)
		}
	}
	if o, _ = parse([]string{"-to", "box:9000", "--", "x"}, &errs); o == nil || o.to != "" {
		t.Errorf("a bad address must not stop the talk: %+v", o)
	}
}

func TestNameOf(t *testing.T) {
	for command, want := range map[string]string{
		"npx -y @modelcontextprotocol/server-filesystem@1.0 /tmp":        "server-filesystem",
		"npx -y --package @a/tools stock-mcp":                            "stock-mcp",
		`cmd /c npx -y some-server`:                                      "some-server",
		`C:\Program_Files\nodejs\npx.cmd -y some-server`:                 "some-server",
		"node /home/me/stock/dist/index.js --port 1":                     "stock",
		"node broken.mjs":                                                "broken",
		"node index.js":                                                  "index",
		"python -m mcp_server_git --repository x":                        "mcp-server-git",
		"uv --directory /srv/weather run weather.py":                     "weather",
		"uvx mcp-server-fetch==1.2":                                      "mcp-server-fetch",
		"env TOKEN=abc npx some-server":                                  "some-server",
		"docker run -i --rm mcp/time":                                    "docker",
		"/usr/local/bin/github-mcp-server stdio":                         "github-mcp-server",
		"пример":                                                         "server",
		"./a-very-long-name-of-a-program-that-goes-on-and-on-without-an": "a-very-long-name-of-a-program-that-goes",
	} {
		if got := nameOf(strings.Fields(command), newHider(nil, false).text); got != want {
			t.Errorf("%s: %q, want %q", command, got, want)
		}
	}
}

// The name leaves the process with -content names, too.
func TestNameOf_NoSecret(t *testing.T) {
	hide := newHider([]string{"SHOP_KEY=s3cr3tpass"}, false).text
	// A space in the path of a file is none between arguments.
	spaced := filepath.Join(t.TempDir(), "my stock", "index.js")
	program := filepath.Join(filepath.Dir(spaced), "my tool.exe")
	if err := os.MkdirAll(filepath.Dir(spaced), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{spaced, program} {
		if err := os.WriteFile(file, nil, 0o755); err != nil { //nolint:gosec // a program
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		want    string
		command []string
	}{
		{"some-tool", []string{"uvx", "--index-url", "https://bob:s3cr3tpass@pypi.corp", "some-tool"}},
		{"some-tool", []string{"uvx", "--default-index", "https://__token__:glpat-abcdef123456@gitlab.corp/", "some-tool"}},
		{"pkg", []string{"npx", "--registry", "https://bob:s3cr3tpass@npm.corp/", "-y", "pkg"}},
		{"npx", []string{"npx", "-y", "git+https://hunter22@github.com/org/repo"}},
		{"npx", []string{"npx", "--token", "hunter22", "pkg"}},
		{"npx", []string{"npx", "-y", "s3cr3tpass"}},
		{"python3", []string{"python3", "-c", "import x; x.run('hunter22')"}},
		{"node", []string{"node", "-e", "run('hunter22')"}},
		{"node", []string{"node", "-p", "run('hunter22')"}},
		{"cmd", []string{"cmd", "/c", "set A=hunter22&& npx pkg"}},
		{"npx", []string{"npx -y pkg --pin hunter22"}},
		{"env", []string{"env", "node x.js --pin hunter22"}},
		{"uvx", []string{"uvx", "--allow-insecure-host", "hunter22", "tool"}},
		{"my-stock", []string{"node", spaced}},
		{"my-tool", []string{program}},
		{"server", []string{"PIN=hunter22", "npx", "-y", "pkg"}},
		{"server", []string{"PIN=hunter22 npx -y pkg"}},
	} {
		if got := nameOf(tt.command, hide); got != tt.want {
			t.Errorf("%v: %q, want %q", tt.command, got, tt.want)
		}
	}
}

func TestHide_CommandInOneString(t *testing.T) {
	line := []string{"npx -y pkg --pin hunter22"}
	if got := newHider(nil, true).command(line); !slices.Equal(got, []string{"npx"}) {
		t.Errorf("without contents: %q", got)
	}
	if got := newHider(nil, false).command(line); !slices.Equal(got, line) {
		t.Errorf("with contents: %q", got)
	}
}

// Of a line that is cut nothing is told: half a key may stand at the cut.
func TestTap_LongStderr(t *testing.T) {
	const key = "Zq8vR2nL5tY7wB3kD9sF4gH6jM1pX0cV"
	b := newBuggregator(t, nil)
	t.Setenv("SHOP_API_KEY", key)
	t.Setenv(helper, "loud")
	line := strings.Repeat("x", maxStderr-20) + key + "\nshort\n"
	var errs safeBuffer
	Command([]string{"-to", b.url, "--", self(t)}, strings.NewReader(line), io.Discard, &errs, "test")
	if errs.String() != line {
		t.Errorf("%d bytes on stderr, want %d", len(errs.String()), len(line))
	}
	var got string
	for _, f := range b.of(mcpwire.Stderr) {
		got += f.Text
	}
	if want := fmt.Sprintf("(a line of %d bytes, too long to be kept)\nshort\n", maxStderr+12); got != want {
		t.Errorf("%.200q, want %q", got, want)
	}
}

func TestAddTrace(t *testing.T) {
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pay","arguments":{"n":1.0,"big":12345678901234567890,"html":"<b>"},"_meta":{"progressToken":3}}}` + "\r\n"
	out, changed := addTrace([]byte(line))
	var was, is map[string]any
	_ = json.Unmarshal([]byte(line), &was)
	if err := json.Unmarshal(out, &is); err != nil || !changed || !bytes.HasSuffix(out, []byte("}\r\n")) {
		t.Fatalf("%s %v %v", out, changed, err)
	}
	meta := is["params"].(map[string]any)["_meta"].(map[string]any)
	if parent, _ := meta["traceparent"].(string); len(parent) != 55 {
		t.Errorf("traceparent %q", parent)
	}
	delete(meta, "traceparent")
	if !reflect.DeepEqual(was, is) || !bytes.Contains(out, []byte(`{"n":1.0,"big":12345678901234567890,"html":"<b>"}`)) {
		t.Errorf("more was changed: %s", out)
	}
	for _, same := range []string{string(out), `{"id":1,"method":"tools/list"}` + "\n", "tools/call\n", `[{"method":"tools/call"}]`} {
		if got, changed := addTrace([]byte(same)); changed != (same == "") || string(got) != same {
			t.Errorf("%s became %s", same, got)
		}
	}
}

func TestRecorder_FullQueue(t *testing.T) {

	r := &recorder{wake: make(chan struct{}, 1)}
	for range maxItems + 5 {
		r.add(item{kind: mcpwire.In, line: []byte("x"), size: 1})
	}
	if len(r.items) != maxItems || r.dropped != 5 {
		t.Errorf("%d items, %d dropped", len(r.items), r.dropped)
	}
	r = &recorder{wake: make(chan struct{}, 1)}
	big := make([]byte, maxBytes+1)
	r.add(item{kind: mcpwire.In, line: big, size: len(big)}) // a long one alone may pass
	r.add(item{kind: mcpwire.In, line: []byte("x"), size: 1})
	if len(r.items) != 1 || r.dropped != 1 {
		t.Errorf("%d items, %d dropped", len(r.items), r.dropped)
	}
	// A flood on stderr takes no room from the messages.
	for range 10_000 {
		r.add(item{kind: mcpwire.Stderr, line: make([]byte, 100), size: 100})
	}
	if r.dropped != 1 || r.log.bytes > maxStderr || r.log.size != 1_010_000 {
		t.Errorf("%d dropped, %d bytes of %d", r.dropped, r.log.bytes, r.log.size)
	}
}

// A variable before the program is a slip: without contents its name alone is sent.
func TestCommand_Variable(t *testing.T) {
	for _, command := range [][]string{{"PIN=hunter22", "npx"}, {" PIN=hunter22 npx -y pkg"}} {
		if got := newHider(nil, true).command(command); len(got) != 1 || got[0] != "PIN" {
			t.Errorf("%q: %q", command, got)
		}
	}
}

// A request with "result": null is a request still.
func TestSkeleton_RequestWithNullResult(t *testing.T) {
	got := string(skeleton([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x"},"result":null}`)))
	if !strings.Contains(got, `"method":"tools/call"`) || strings.Contains(got, "result") {
		t.Error(got)
	}
}
