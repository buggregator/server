// Package mcptap is «buggregator mcp-tap»: it stands between an agent and an MCP
// server that is a program, passes their bytes on as they are, and tells a
// Buggregator what it saw. The talk goes on whatever happens to the record.
//
// The server does not import this package: nothing in it starts programs.
package mcptap

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
)

const usage = `Usage: buggregator mcp-tap [options] -- <command> [arguments]

Runs an MCP server that is a program and shows its talk with the agent in
Buggregator. Put it before the command in the agent's settings:
  buggregator mcp-tap -name files -- npx -y @modelcontextprotocol/server-filesystem .

  -name     name of the server in Buggregator (default: the program or package)
  -to       address of Buggregator (BUGGREGATOR_URL, default http://127.0.0.1:8000)
  -project  project key (default: default)
  -content  keep, or names: arguments, answers and texts stay here (MCP_TAP_CONTENT)
  -trace    give each tool call a trace id in _meta.traceparent when it has none
`

// Variables for tests.
var (
	// lastWord is how long the end may be on its way when the agent is
	// stopping us: it kills us 400 ms after its SIGTERM.
	lastWord = 250 * time.Millisecond
	// lastWordCalm is that when the program ended by itself.
	lastWordCalm = time.Second
)

// lastQuiet is the part of lastWord to wait for a child of the program that
// holds its pipes.
const lastQuiet = 100 * time.Millisecond

// cutGrace is how long a program may take to end when a rule cut its
// connection, as with Claude Code.
const cutGrace = 400 * time.Millisecond

// notStarted is the exit code of a program that could not be started, as in a
// shell.
const notStarted = 127

// SourceEnv tells mcp-tap who calls: mcpwire.ByRepeat, set by «mcp repeat». It is
// no option: an older mcp-tap in the person's settings would not start with it.
const SourceEnv = "MCP_TAP_SOURCE"

type options struct {
	name, to, project string
	source            string // mcpwire.ByRepeat, "" for an agent
	names             bool   // without contents
	trace             bool
	version           string
	command           []string
}

// Command runs «buggregator mcp-tap …» and returns the exit code: that of the
// program.
func Command(args []string, stdin io.Reader, stdout, stderr io.Writer, version string) int {
	o, code := parse(args, stderr)
	if o == nil {
		return code
	}
	o.version = version
	if os.Getenv(SourceEnv) == mcpwire.ByRepeat {
		o.source = mcpwire.ByRepeat
	}
	return run(o, stdin, stdout, stderr)
}

func parse(args []string, stderr io.Writer) (*options, int) {
	o := &options{}
	var content string
	fs := flag.NewFlagSet("mcp-tap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	fs.StringVar(&o.name, "name", "", "")
	fs.StringVar(&o.to, "to", "", "")
	fs.StringVar(&o.project, "project", "default", "")
	fs.StringVar(&content, "content", "", "")
	fs.BoolVar(&o.trace, "trace", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, 0
		}
		return nil, 2
	}
	if o.command = fs.Args(); len(o.command) == 0 {
		fmt.Fprint(stderr, usage)
		return nil, 2
	}
	switch content {
	case "":
		switch env := os.Getenv("MCP_TAP_CONTENT"); env {
		case "", "keep":
		case "names":
			o.names = true
		default: // in doubt nothing leaves
			o.names = true
			fmt.Fprintf(stderr, "mcp-tap: MCP_TAP_CONTENT is keep or names, not %q: taken for names\n", env)
		}
	case "keep":
	case "names":
		o.names = true
	default:
		fmt.Fprintf(stderr, "mcp-tap: -content is keep or names, not %q\n", content)
		return nil, 2
	}
	if o.name = mcpwire.Name(o.name); o.name == "" {
		o.name = NameOf(o.command, os.Environ())
	}
	if o.to == "" {
		o.to = os.Getenv("BUGGREGATOR_URL")
	}
	if o.to == "" {
		o.to = "http://127.0.0.1:8000"
	}
	if u, err := url.Parse(o.to); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		fmt.Fprintf(stderr, "mcp-tap: %q is no address of a Buggregator (http://127.0.0.1:8000): the talk goes on without a record\n", secrets.URL(o.to))
		o.to = ""
	}
	o.to = strings.TrimRight(o.to, "/")
	return o, 0
}

// passedOn are the signals the program gets from us. SIGPIPE is caught so that a
// write to an agent that left is an error, not our end.
var passedOn = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE}

func run(o *options, stdin io.Reader, stdout, stderr io.Writer) int {
	// The kernel ends the program with the thread that started it, see tie.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cmd := exec.Command(o.command[0], o.command[1:]...) //nolint:gosec // that is what it is for
	if _, set := os.LookupEnv(SourceEnv); set {         // of this program only: it may start agents
		cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, SourceEnv+"=") })
	}
	release := tie(cmd)
	defer release()

	signals := make(chan os.Signal, 8)
	signal.Notify(signals, passedOn...)
	defer signal.Stop(signals)

	started := time.Now()
	rec := newRecorder(o, started, os.Environ(), stderr)
	in, outR, errR, err := start(cmd)
	if err != nil {
		fmt.Fprintf(stderr, "mcp-tap: cannot start the MCP server: %v\n", err)
		code := notStarted
		rec.end(mcpwire.Frame{ExitCode: &code, Error: plainReason(err)}, lastWordCalm)
		return notStarted
	}

	var hurry atomic.Bool       // the agent is stopping us
	stop := make(chan struct{}) // it told us so by a signal: the next one kills
	stopOnce := sync.OnceFunc(func() { close(stop) })
	over := make(chan struct{})
	defer close(over)
	go func() {
		for {
			select {
			case s := <-signals:
				if s != syscall.SIGPIPE {
					hurry.Store(true)
					stopOnce()
					_ = cmd.Process.Signal(s) // on Windows the console tells it
				}
			case <-over:
				return
			}
		}
	}()

	t := &talk{rec: rec, trace: o.trace, toProgram: &outlet{w: in}, toAgent: &outlet{w: stdout}, seen: rec.lines(mcpwire.In),
		waiting: map[string]*mcpwire.Spoil{}, held: map[string]*time.Timer{}}
	t.cut = func() {
		t.toAgent.close()
		t.agentLeft()
		t.toProgram.close()                             // what the agent still says does not pass
		if cmd.Process.Signal(syscall.SIGTERM) != nil { // there is none on Windows
			_ = cmd.Process.Kill()
		}
		time.AfterFunc(cutGrace, func() { _ = cmd.Process.Kill() })
	}
	toProgram := newCopier(t.toProgram, stdin, t.seen)
	toProgram.wants, toProgram.line = t.agentLines, t.fromAgent
	go func() {
		if toProgram.run() == nil {
			hurry.Store(true) // the agent closed our stdin, on Windows its word to stop
		}
		t.agentLeft()
		_ = in.Close()
	}()
	fromProgram := newCopier(t.toAgent, outR, rec.lines(mcpwire.Out))
	fromProgram.wants, fromProgram.line = t.programLines, t.fromProgram
	log := newCopier(stderr, errR, rec.lines(mcpwire.Stderr))
	go func() { _ = fromProgram.run() }()
	go func() { _ = log.run() }()

	_ = cmd.Wait() // the state says it all
	settle(stop, func() time.Duration {
		if hurry.Load() {
			return lastQuiet
		}
		return time.Second
	}, fromProgram, log)
	limit := lastWordCalm
	if hurry.Load() { // the wait for a child and the last send share the time
		limit = lastWord - lastQuiet
	}

	last := mcpwire.Frame{LivedMs: time.Since(started).Milliseconds()}
	code := cmd.ProcessState.ExitCode()
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		code = 128 + int(status.Signal())
		last.Signal = signalName(status.Signal())
	} else {
		last.ExitCode = &code
	}
	rec.end(last, limit)
	return code
}

// start starts the program with pipes of our own: those of os/exec are closed
// as soon as it ends, with its last words still in them.
func start(cmd *exec.Cmd) (in io.WriteCloser, out, errs *os.File, err error) {
	if in, err = cmd.StdinPipe(); err != nil {
		return nil, nil, nil, err
	}
	out, outW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	errs, errW, err := os.Pipe()
	if err != nil {
		out.Close()
		outW.Close()
		return nil, nil, nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		out.Close()
		errs.Close()
	}
	return in, out, errs, err
}

// plainReason is why a program did not start, without its name and arguments.
func plainReason(err error) string {
	var notFound *exec.Error
	var path *os.PathError
	switch {
	case errors.As(err, &notFound):
		err = notFound.Err
	case errors.As(err, &path):
		err = path.Err
	}
	return err.Error()
}

var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT", syscall.SIGILL: "SIGILL", syscall.SIGABRT: "SIGABRT",
	syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE", syscall.SIGKILL: "SIGKILL", syscall.SIGSEGV: "SIGSEGV", syscall.SIGPIPE: "SIGPIPE",
	syscall.SIGTERM: "SIGTERM",
}

func signalName(s syscall.Signal) string {
	if name := signalNames[s]; name != "" {
		return name
	}
	return "signal " + strconv.Itoa(int(s))
}
