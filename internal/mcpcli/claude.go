package mcpcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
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

// A name Claude Code takes, and no option of its command line.
var goodName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

// claude is Claude Code as an agent. It has settings for one folder, and they
// are changed by its own command.
type claude struct{ *cli }

func (c *claude) word() string  { return "claude" }
func (c *claude) title() string { return "Claude Code" }

func (c *claude) there() bool {
	_, err := os.Stat(c.claudeFile())
	return err == nil
}

func (c *claude) refuses(s *settings, name string, _ entry, from string) (why string) {
	switch {
	case !goodName.MatchString(name):
		return "Claude Code takes no such name for a server of your own"
	case from == fromProject && slices.Contains(s.rejected, name):
		return "you told Claude Code not to use it"
	}
	return ""
}

func (c *claude) fits(*settings, *change) (why string) { return "" }

func (c *claude) ours(r *record, now entry) bool { return r.Wrote == now.hash() }

func (c *claude) tell(s *settings, changes []*change) error {
	ofProject, copied := false, false
	for _, ch := range changes {
		ofProject = ofProject || ch.from == fromProject
		copied = copied || ch.from == fromProject && (ch.was["env"] != nil || ch.was["headers"] != nil)
	}
	c.say("Only your own settings for this folder in %s change, .mcp.json stays as it is.", s.path)
	c.say("Servers of plugins and connectors of claude.ai are not touched.")
	if ofProject {
		c.say("Claude Code will not ask you again whether to trust the servers of .mcp.json listed here.")
	}
	if copied {
		c.say("Keys written out in .mcp.json are copied into that file and nowhere else; ${VARIABLES} stay as they are.")
	}
	if c.inSession() {
		return errInSession
	}
	return nil
}

func (c *claude) put(_ *settings, st *state, ch *change) (why string, err error) {
	ch.rec.Wrote = ch.now.hash()
	var out entry // what is taken out for the new one
	if ch.from == fromLocal {
		out = ch.was
		ch.rec.Before = out
	}
	st.Entries = append(st.Entries, ch.rec)
	if err := st.save(); err != nil {
		ch.forget()
		return "", err
	}
	now, err := c.write(ch.name, out, ch.now, st)
	if err != nil {
		if !errors.Is(err, errUnsure) { // all is as it was
			ch.forget()
			st.drop(ch.rec)
			err = errors.Join(err, st.save())
		}
		return "", err
	}
	c.tellMissing(ch.name, ch.now, now)
	ch.rec.Wrote, ch.rec.Before = now.hash(), nil
	return "", st.save()
}

func (c *cli) tellMissing(name string, wanted, now entry) {
	if lost := wanted.missing(now); len(lost) > 0 {
		c.say("  %s: Claude Code did not keep as it was: %s", name, strings.Join(lost, ", "))
	}
}

// errUnsure: the settings are not as they were, or cannot be read. What we know
// stays in our file, for detach.
var errUnsure = errors.New("the settings of Claude Code may be half changed")

// write puts an entry in, in place of out when that is not nil, and gives it as
// it stands there then. Claude Code may fail after it has written, so what
// stands in the settings decides, not its exit code. After an error that is not
// errUnsure they are as they were.
func (c *cli) write(name string, out, in entry, st *state) (now entry, err error) {
	unsure := func(err error) error {
		return fmt.Errorf("%w (%w). What was there is kept in %s: run «buggregator mcp detach»", errUnsure, err, st.path)
	}
	if out != nil {
		failed := c.removeLocal(name)
		if now, err = c.localNow(name); err != nil {
			return nil, unsure(err)
		}
		if now != nil {
			if failed == nil {
				failed = errors.New("claude mcp remove left it there")
			}
			if now.hash() != out.hash() {
				return nil, unsure(failed)
			}
			return nil, failed
		}
	}
	failed := c.addLocal(name, in)
	if now, err = c.localNow(name); err != nil {
		return nil, unsure(err)
	}
	if now != nil {
		return now, nil
	}
	if failed == nil {
		failed = errors.New("claude mcp add-json did not write it")
	}
	if out == nil {
		return nil, failed
	}
	_ = c.addLocal(name, out)
	if now, err = c.localNow(name); err != nil || now.hash() != out.hash() {
		return nil, unsure(failed)
	}
	return nil, failed
}

func (c *claude) beforeBack(s *settings, mine []*record) error {
	for _, r := range mine {
		if old, _ := r.undo(s.local[r.Name]); old != nil {
			return c.mayWrite()
		}
	}
	return nil
}

func (c *claude) takeBack(st *state, r *record) (why string, err error) {
	now, err := c.localNow(r.Name) // the person may have changed it meanwhile
	if err != nil {
		return "", err
	}
	old, why := r.undo(now)
	if why == "" {
		return "", c.putBack(st, r, now, old)
	}
	r.Before = nil // the person has an entry of their own, or wants none
	if now == nil {
		st.drop(r)
	}
	return why, st.save()
}

// undo is the entry to put back in place of now, nil for none; why tells that
// now is to stay.
func (r *record) undo(now entry) (old entry, why string) {
	switch {
	case now == nil && r.Before != nil:
		return r.Before, ""
	case now == nil:
		return nil, "you removed it from the settings of this folder"
	case r.Before != nil && len(now.missing(r.Before)) == 0:
		return nil, "" // the change was never made, or is undone already
	}
	old, ours := r.old(now)
	switch {
	case ours && now.hash() == r.Wrote:
	case ours && r.Before != nil && len(old.missing(r.Before)) == 0:
		// We did not come to note how Claude Code wrote it.
		old = r.Before
	default:
		return nil, "you changed it since «attach». To be rid of it: claude mcp remove -s local " + r.Name
	}
	if r.From != fromLocal {
		return nil, ""
	}
	return old, ""
}

// putBack undoes one change. now is what stands there.
func (c *cli) putBack(st *state, r *record, now, old entry) error {
	switch {
	case old != nil:
		r.Before = old
		if err := st.save(); err != nil {
			return err
		}
		got, err := c.write(r.Name, now, old, st)
		if err != nil {
			if !errors.Is(err, errUnsure) && now != nil { // ours stands there still
				r.Before = nil
				err = errors.Join(err, st.save())
			}
			return err
		}
		c.tellMissing(r.Name, old, got)
	case r.Before == nil:
		failed := c.removeLocal(r.Name)
		left, err := c.localNow(r.Name)
		if err != nil {
			return err
		}
		if left != nil {
			return errors.Join(errors.New("it is still in the settings"), failed)
		}
	}
	st.drop(r)
	return st.save()
}
