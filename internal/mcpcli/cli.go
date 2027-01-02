// Package mcpcli is what a person types in a terminal beside their agent:
// «buggregator mcp attach», «mcp detach» and «mcp repeat».
//
// The server does not import this package: it starts programs, those of the
// agent's own settings.
package mcpcli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const usage = `Usage: buggregator mcp                      bridge an MCP client to the running Buggregator
       buggregator mcp attach               say which programs with MCP servers are here
       buggregator mcp attach claude        show the MCP servers of Claude Code in Buggregator
       buggregator mcp attach codex         the same for Codex
       buggregator mcp attach cursor        the same for Cursor
       buggregator mcp attach vscode        the same for VS Code
       buggregator mcp attach copilot       the same for GitHub Copilot
       buggregator mcp detach               put their settings back
       buggregator mcp repeat <call id>
       buggregator mcp repeat <server> <tool>   make a caught call again
`

const attachUsage = `Usage: buggregator mcp attach [claude|codex|cursor|vscode|copilot] [options]

Puts Buggregator between the program and its MCP servers. Shows what it will
change and asks first. Without a name it says which programs are here.

  claude    Claude Code, for this folder only. .mcp.json is not touched
  codex     Codex, for all folders, as it has no settings of your own for one.
            .codex/config.toml of a project is not touched
  cursor    Cursor, for all folders too. .cursor/mcp.json of a project is not
            touched
  vscode    VS Code, for all folders too: your own mcp.json of the default
            profile. .vscode/mcp.json of a workspace is not touched
  copilot   GitHub Copilot, for all folders too. VS Code reads this file as
            well. .mcp.json and .github/mcp.json are not touched

  -only     names of servers, with commas between them (default: all but those
            with what looks like a key in their address, which Buggregator stores)
  -yes      do not ask
  -to       address of Buggregator (BUGGREGATOR_URL, default http://127.0.0.1:8000)
  -project  project key in Buggregator (default: default)
`

const detachUsage = `Usage: buggregator mcp detach [claude|codex|cursor|vscode|copilot] [options]

Puts back what «buggregator mcp attach» changed: of this program, or of all. Of
Claude Code it is what was changed for this folder. What you changed since then
stays as it is.

  -only     names of servers, with commas between them (default: all)
`

const repeatUsage = `Usage: buggregator mcp repeat [options] <call id>
       buggregator mcp repeat [options] <server> <tool>

Makes a caught call again, once: that call, or the newest one of this tool. A
server that is a program is started here, with the command from the settings of
Claude Code.

Asks before a tool that may destroy something or has no mark. A tool is called
without a question when its server says that it only reads (readOnlyHint true) or
only adds (destructiveHint false).

  -args     other arguments, a JSON object
  -yes      do not ask before such a tool either; whether to start
            a program of .mcp.json is asked all the same
  -to       address of Buggregator (BUGGREGATOR_URL, default http://127.0.0.1:8000)
  -project  project key in Buggregator (default: default)
`

// cli is one run, with all it takes from outside.
type cli struct {
	stdin          *bufio.Reader
	stdout, stderr io.Writer
	version        string
	getenv         func(string) string
	environ        []string
	goos           string
	home, cwd, exe string
	claude         string // the program
	etc            string // the folder of Codex settings for the whole machine

	only    []string
	yes     bool
	args    string
	project string
	api     *api
}

// Command runs «buggregator mcp <args>» and returns the exit code. args is not
// empty: «buggregator mcp» alone is the bridge.
func Command(args []string, stdin io.Reader, stdout, stderr io.Writer, version string) int {
	c := &cli{stdin: bufio.NewReader(stdin), stdout: stdout, stderr: stderr, version: version,
		getenv: os.Getenv, environ: os.Environ(), goos: runtime.GOOS, claude: "claude"}
	err := c.run(args)
	var wrong usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &wrong):
		fmt.Fprint(stderr, string(wrong))
		return 2
	case errors.Is(err, errSaid):
	default:
		fmt.Fprintf(stderr, "Error: %v\n", err)
	}
	return 1
}

// usageError is a command that cannot be read: what to say.
type usageError string

func (e usageError) Error() string { return string(e) }

// errSaid is a failure the person was told of already.
var errSaid = errors.New("failed")

func (c *cli) run(args []string) error {
	switch args[0] {
	case "help", "-h", "-help", "--help":
		fmt.Fprint(c.stdout, usage)
		return nil
	case "attach":
		rest, err := c.parse(args[1:], attachUsage)
		if err != nil || rest == nil {
			return err
		}
		if len(rest) == 0 {
			return c.found()
		}
		a := c.agent(rest[0])
		if len(rest) != 1 || a == nil {
			return usageError("The program to attach to is one of: claude, codex, cursor, vscode, copilot.\n\n" + attachUsage)
		}
		return c.attach(a)
	case "detach":
		rest, err := c.parse(args[1:], detachUsage)
		if err != nil || rest == nil {
			return err
		}
		if len(rest) > 1 || len(rest) == 1 && c.agent(rest[0]) == nil {
			return usageError(detachUsage)
		}
		return c.detach(strings.Join(rest, ""))
	case "repeat":
		rest, err := c.parse(args[1:], repeatUsage)
		if err != nil || rest == nil {
			return err
		}
		if len(rest) < 1 || len(rest) > 2 {
			return usageError(repeatUsage)
		}
		return c.repeat(rest)
	}
	return usageError(fmt.Sprintf("Unknown command: buggregator mcp %q\n\n%s", args[0], usage))
}

// parse reads the options, before and after the words; rest is nil when help
// was asked for.
func (c *cli) parse(args []string, help string) (rest []string, err error) {
	var only, to string
	said := &strings.Builder{}
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(said)
	fs.Usage = func() {}
	if help != repeatUsage {
		fs.StringVar(&only, "only", "", "")
	} else {
		fs.StringVar(&c.args, "args", "", "")
	}
	if help != detachUsage {
		fs.BoolVar(&c.yes, "yes", false, "")
		fs.StringVar(&to, "to", "", "")
		fs.StringVar(&c.project, "project", "default", "")
	}
	rest = []string{}
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(c.stdout, help)
				return nil, nil
			}
			return nil, usageError(said.String() + "\n" + help)
		}
		if fs.NArg() == 0 {
			break
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
	for _, name := range strings.Split(only, ",") {
		if name = strings.TrimSpace(name); name != "" {
			c.only = append(c.only, name)
		}
	}
	if c.home == "" {
		if c.home, err = os.UserHomeDir(); err != nil {
			return nil, err
		}
	}
	if c.cwd == "" {
		if c.cwd, err = os.Getwd(); err != nil {
			return nil, err
		}
	}
	// Claude Code knows a folder by its real place.
	if c.cwd, err = filepath.EvalSymlinks(c.cwd); err != nil {
		return nil, err
	}
	if help != detachUsage {
		c.api, err = newAPI(firstOf(to, c.getenv("BUGGREGATOR_URL"), "http://127.0.0.1:8000"), c.getenv("BUGGREGATOR_TOKEN"))
	}
	return rest, err
}

func (c *cli) say(format string, args ...any) { fmt.Fprintf(c.stdout, format+"\n", args...) }

// agrees asks the person. No answer is no.
func (c *cli) agrees(ctx context.Context, question string) bool {
	return c.yes || c.ask(ctx, question)
}

// ask is agrees for what -yes does not answer.
func (c *cli) ask(ctx context.Context, question string) bool {
	fmt.Fprintf(c.stdout, "%s [y/N] ", question)
	said := make(chan string, 1)
	go func() {
		line, err := c.stdin.ReadString('\n')
		if err != nil {
			fmt.Fprintln(c.stdout)
		}
		said <- line
	}()
	var line string
	select {
	case line = <-said:
	case <-ctx.Done(): // Ctrl-C
		fmt.Fprintln(c.stdout)
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// wants reports whether a server is among those of -only.
func (c *cli) wants(name string) bool { return len(c.only) == 0 || slices.Contains(c.only, name) }

// self is how the settings name this program: by its place in PATH when it has
// one, for that stays over an update.
func (c *cli) self() (string, error) {
	if c.exe != "" {
		return c.exe, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	here, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	if found, err := exec.LookPath("buggregator"); err == nil && filepath.IsAbs(found) {
		if there, err := os.Stat(found); err == nil && os.SameFile(here, there) {
			return found, nil
		}
	}
	return exe, nil
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
