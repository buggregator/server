package mcpcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/buggregator/server/v2/internal/mcptap"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
)

// pollTime is how often we look whether a call is over.
var pollTime = 300 * time.Millisecond

// caught is a call as Buggregator has it.
type caught struct {
	ID      string
	Project string
	Server  struct{ ID, Name, Transport string }
	Method  string
	Name    string
	State   string
	Error   struct{ Text string }
	Ms      float64 `json:"duration_ms"`
}

type details struct {
	Call    caught
	Request struct{ Arguments json.RawMessage }
	Answer  *struct {
		Text       string
		Structured json.RawMessage
	}
	Questions []struct {
		Text   string
		Action *string
	}
	Repeat struct{ Arguments string }
}

func (c *cli) repeat(words []string) error {
	var args json.RawMessage
	if c.args != "" {
		args = json.RawMessage(strings.TrimSpace(c.args))
		if !json.Valid(args) || args[0] != '{' {
			return usageError("-args must be a JSON object: -args '{\"id\": 1}'\n\n" + repeatUsage)
		}
	}
	if err := c.api.check(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var d details
	id := words[0]
	if len(words) == 2 {
		srv, newest, err := c.newest(ctx, words[0], words[1])
		if err != nil {
			return err
		}
		if newest == "" {
			if args == nil {
				return fmt.Errorf("no call of «%s» on «%s» is kept: give its arguments with -args", words[1], words[0])
			}
			d.Call = caught{Method: "tools/call", Name: words[1], Project: srv.Project}
			d.Call.Server.ID, d.Call.Server.Name, d.Call.Server.Transport = srv.ID, srv.Name, srv.Transport
			return c.again(ctx, &d, args)
		}
		id = newest
	}
	if err := c.api.do(ctx, "GET", "/api/mcp/calls/"+url.PathEscape(id), nil, &d); err != nil {
		return err
	}
	return c.again(ctx, &d, args)
}

// newest finds a server by name, and its newest call of a tool, "" for none.
func (c *cli) newest(ctx context.Context, server, tool string) (srv apiServer, id string, err error) {
	all, err := c.api.servers()
	if err != nil {
		return srv, "", err
	}
	i := slices.IndexFunc(all, func(s apiServer) bool { return s.Name == server && s.Project == c.project })
	if i < 0 {
		return srv, "", fmt.Errorf("Buggregator knows no server «%s» in the project %s", server, c.project) //nolint:staticcheck // it begins with a name
	}
	var list struct{ Data []caught }
	q := url.Values{"server": {all[i].ID}, "tool": {tool}, "project": {c.project}, "limit": {"1"}}
	if err := c.api.do(ctx, "GET", "/api/mcp/calls?"+q.Encode(), nil, &list); err != nil || len(list.Data) == 0 {
		return all[i], "", err
	}
	return all[i], list.Data[0].ID, nil
}

// again makes the call of d, with args when they are given.
func (c *cli) again(ctx context.Context, d *details, args json.RawMessage) error {
	if d.Call.Server.Transport == "stdio" {
		return c.againProgram(ctx, d, args)
	}
	path, body := "/api/mcp/repeat", map[string]any{"call_id": d.Call.ID}
	if d.Call.ID == "" {
		path, body = "/api/mcp/call", map[string]any{"server": d.Call.Server.ID, "tool": d.Call.Name}
	}
	if args != nil {
		body["arguments"] = args
	}
	var made struct{ Call caught }
	// Until Buggregator takes it, the tool is not called: so it may be asked
	// twice. It is not asked again after anything else.
	err := c.api.do(ctx, "POST", path, body, &made)
	if reasonOf(err) == "confirm_required" {
		c.say("%s", err)
		if !c.agrees(ctx, c.question(d)) {
			return c.notCalled()
		}
		body["confirm"] = true
		err = c.api.do(ctx, "POST", path, body, &made)
	}
	switch reasonOf(err) {
	case "":
	case "arguments_needed":
		return fmt.Errorf("%w: -args '{…}'", err)
	case "key_needed":
		return errors.New("the server wants a key, and Buggregator remembers none: let the agent call this server once, then repeat")
	}
	if err != nil {
		return err
	}
	return c.follow(ctx, made.Call.ID)
}

func (c *cli) question(d *details) string {
	return fmt.Sprintf("Call «%s» on «%s»?", d.Call.Name, d.Call.Server.Name)
}

func (c *cli) notCalled() error {
	c.say("The tool was not called.")
	return errSaid
}

// follow waits for the end of a call Buggregator makes. Ctrl-C stops it.
func (c *cli) follow(ctx context.Context, id string) error {
	c.say("Called. In Buggregator it is the call %s", id)
	asked := false
	for {
		var d details
		err := c.api.do(ctx, "GET", "/api/mcp/calls/"+id, nil, &d)
		if ctx.Err() == nil && err != nil {
			return err
		}
		switch d.Call.State {
		case "waiting":
			if !asked {
				asked = true
				for _, q := range d.Questions {
					if q.Action == nil {
						c.say("The server asks: %s", q.Text)
					}
				}
				c.say("Answer it on the page of this call in Buggregator, or stop with Ctrl-C.")
			}
		case "running", "":
			asked = false
		default:
			return c.show(&d)
		}
		select {
		case <-time.After(pollTime):
		case <-ctx.Done():
			err := c.api.do(context.Background(), "POST", "/api/mcp/repeat/stop", map[string]string{"call_id": id}, nil)
			if err != nil && reasonOf(err) != "not_running" {
				return fmt.Errorf("the call was not stopped: %w", err)
			}
			c.say("Stopped.")
			return errSaid
		}
	}
}

func (c *cli) show(d *details) error {
	if d.Answer != nil {
		text := d.Answer.Text
		if text == "" {
			text = string(d.Answer.Structured)
		}
		c.say("%s", text)
	}
	if d.Call.State == "ok" {
		c.say("ok, %.0f ms", d.Call.Ms)
		return nil
	}
	if d.Answer == nil && d.Call.Error.Text != "" {
		c.say("%s", d.Call.Error.Text)
	}
	c.say("%s, %.0f ms", d.Call.State, d.Call.Ms)
	return errSaid
}

// againProgram starts the program as Claude Code would: Buggregator keeps no
// command that could be run. With mcp-tap before it the call is recorded.
func (c *cli) againProgram(ctx context.Context, d *details, args json.RawMessage) error {
	if d.Call.Method != "tools/call" {
		return fmt.Errorf("%s on a program cannot be repeated here, only the call of a tool", d.Call.Method)
	}
	if args == nil {
		if d.Repeat.Arguments != "whole" {
			return errors.New("the arguments of this call are not kept whole, or a secret is hidden in them: give all of them with -args '{…}'")
		}
		args = d.Request.Arguments
	}
	s, err := c.settings()
	if err != nil {
		return err
	}
	e, name, from := c.program(s, d.Call.Server.Name)
	if e == nil {
		return fmt.Errorf("no server in the settings of Claude Code for %s is recorded as «%s»: run this in the folder of the agent", s.dir, d.Call.Server.Name)
	}
	cmd, environ, unset, err := c.start(e)
	if err != nil {
		return err
	}
	if len(unset) > 0 {
		return fmt.Errorf("«%s» needs %s, not set in this terminal", name, strings.Join(unset, ", "))
	}
	hidden := func(s string) string { return secrets.Text(mcptap.Shown([]string{s}, environ)[0]) }

	c.say("Starts the server: %s", strings.Join(mcptap.Shown(cmd.Args, environ), " "))
	// Whoever wrote .mcp.json chose this program, and only Claude Code knows
	// whether the person trusted it.
	if from == fromProject && !c.ask(ctx, "It stands in .mcp.json of this folder. Start it?") {
		return c.notCalled()
	}
	cmd.Env = append(cmd.Env, mcptap.SourceEnv+"="+mcpwire.ByRepeat)
	client := mcp.NewClient(&mcp.Implementation{Name: "buggregator-repeat", Title: "Buggregator, repeat in a terminal", Version: c.version}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return fmt.Errorf("the server «%s» did not start as it should, its own words are in Buggregator: %s", name, hidden(err.Error()))
	}
	defer session.Close()
	var tool *mcp.Tool
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("the server «%s» does not tell its tools: %s", name, hidden(err.Error()))
		}
		if t.Name == d.Call.Name {
			tool = t
			break
		}
	}
	if tool == nil {
		return fmt.Errorf("the server «%s» has no tool «%s»", name, d.Call.Name)
	}
	if changes := mayChange(tool); changes != "" {
		c.say("%s", changes)
		if !c.agrees(ctx, c.question(d)) {
			return c.notCalled()
		}
	}
	began := time.Now()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: args})
	if err != nil {
		if ctx.Err() != nil {
			c.say("Stopped.")
			return errSaid
		}
		return errors.New(hidden(err.Error()))
	}
	for _, block := range res.Content {
		if t, ok := block.(*mcp.TextContent); ok {
			c.say("%s", hidden(t.Text))
			continue
		}
		raw, _ := json.Marshal(block)
		c.say("(no text: %d bytes)", len(raw))
	}
	if len(res.Content) == 0 && res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		c.say("%s", hidden(string(raw)))
	}
	ms := time.Since(began).Milliseconds()
	if res.IsError {
		c.say("tool_error, %d ms", ms)
		return errSaid
	}
	c.say("ok, %d ms", ms)
	return nil
}

// mayChange is what to tell a person before a tool is called, "" when the
// server says that it changes nothing or only adds.
func mayChange(t *mcp.Tool) string {
	raw, _ := json.Marshal(t)
	switch mcpwire.Destructive(raw) {
	case false:
		return ""
	case true:
		return fmt.Sprintf("the server says «%s» may destroy something", t.Name)
	}
	return fmt.Sprintf("the server does not say whether «%s» changes something", t.Name)
}

// program finds the server that mcp-tap records under a name in this project.
func (c *cli) program(s *settings, recorded string) (e entry, name, from string) {
	for _, name := range s.names() {
		e, from := s.find(name)
		command, err := e.command()
		if err != nil || from == fromProject && slices.Contains(s.rejected, name) {
			continue
		}
		if as, project, ok := mcptap.Recorded(command); ok && as == recorded && project == c.project {
			return e, name, from
		}
	}
	return nil, "", ""
}

// start is the command of a server with its variables put in.
func (c *cli) start(e entry) (cmd *exec.Cmd, environ, unset []string, err error) {
	command, err := e.command()
	if err != nil {
		return nil, nil, nil, err
	}
	put := func(s string) string {
		out, without := expand(s, c.getenv)
		unset = append(unset, without...)
		return out
	}
	for i := range command {
		command[i] = put(command[i])
	}
	environ = slices.Clone(c.environ)
	for name, v := range e.strings("env") {
		environ = append(environ, name+"="+put(v))
	}
	cmd = exec.Command(command[0], command[1:]...) //nolint:gosec // of the person's own settings
	cmd.Dir, cmd.Env, cmd.Stderr = c.cwd, environ, &bytes.Buffer{}
	return cmd, environ, unset, nil
}
