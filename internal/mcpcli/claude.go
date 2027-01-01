package mcpcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

// claudeTime is how long one call of Claude Code may take.
const claudeTime = time.Minute

// probeName is a server that is added and removed at once, to see that Claude
// Code lets us.
const probeName = "buggregator-check"

var errInSession = errors.New(`Claude Code does not let its settings be changed from inside one of its sessions, so nothing is changed.
Run this command yourself in a terminal, outside Claude Code`) //nolint:staticcheck // it begins with a name

// runClaude calls «claude mcp …» in this folder. The settings go in by stdin: an
// argument would show keys in the list of processes.
func (c *cli) runClaude(stdin []byte, args ...string) error {
	path, err := exec.LookPath(c.claude)
	if err != nil {
		return errors.New("the program claude is not found in PATH: is Claude Code installed?")
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, append([]string{"mcp"}, args...)...) //nolint:gosec // the agent's own program
	cmd.Dir, cmd.Env, cmd.Stdin = c.cwd, c.environ, bytes.NewReader(stdin)
	cmd.WaitDelay = time.Second
	said, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	text := strings.TrimSpace(string(said))
	if strings.Contains(text, "inside a Claude Code session") || strings.Contains(text, "outside the session") {
		return errInSession
	}
	return fmt.Errorf("claude mcp %s: %w: %s", args[0], err, secrets.Text(text))
}

func (c *cli) addLocal(name string, e entry) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return c.runClaude(raw, "add-json", "-s", fromLocal, name, "-")
}

func (c *cli) removeLocal(name string) error {
	return c.runClaude(nil, "remove", "-s", fromLocal, name)
}

// inSession: Claude Code marks what it starts.
func (c *cli) inSession() bool { return c.getenv("CLAUDECODE") != "" }

// mayWrite makes sure that an entry can be added, before one is removed to be
// added anew.
func (c *cli) mayWrite() error {
	if c.inSession() {
		return errInSession
	}
	failed := c.addLocal(probeName, entry{"command": json.RawMessage(`"buggregator"`)})
	if errors.Is(failed, errInSession) {
		return failed
	}
	there, err := c.localNow(probeName)
	if failed != nil && !strings.Contains(failed.Error(), "already exists") {
		// It may have failed after the write.
		if there != nil || err != nil {
			_ = c.removeLocal(probeName)
		}
		return failed
	}
	if gone := c.removeLocal(probeName); err == nil {
		err = gone
	}
	if err == nil && there == nil {
		err = errors.New("this version of Claude Code keeps the settings of a folder in another place, so nothing is changed")
	}
	return err
}

// localNow reads an entry of this folder anew. A running Claude Code may be
// writing the file just now, so it is tried a few times.
func (c *cli) localNow(name string) (e entry, err error) {
	for range 5 {
		var s *settings
		if s, err = c.settings(); err == nil {
			return s.local[name], nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, err
}
