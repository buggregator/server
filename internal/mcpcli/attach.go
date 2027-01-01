package mcpcli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mcptap"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
)

// lookTime is how long a server has to answer when we look whether it is there.
var lookTime = 5 * time.Second

// change is one entry to be written.
type change struct {
	name   string
	from   string
	was    entry
	now    entry
	rec    *record
	shown  string // for the person
	url    string // of an HTTP server, "" for a program
	server string // its name in Buggregator
	known  bool   // Buggregator has it already
	there  bool   // it answered us
}

// left is an entry that stays, and why.
type left struct{ name, why string }

func (c *cli) attach() error {
	s, err := c.settings()
	if err != nil {
		return err
	}
	st, err := c.readState()
	if err != nil {
		return err
	}
	if err := c.api.check(); err != nil {
		return err
	}
	changes, stay, err := c.plan(s, st)
	if err != nil {
		return err
	}
	for _, l := range stay {
		c.say("  %s: left as it is, %s", l.name, l.why)
	}
	if len(changes) == 0 {
		c.say("Nothing to change in %s.", s.dir)
		return nil
	}
	c.say("Claude Code in %s will reach these servers through Buggregator:", s.dir)
	places := map[string]string{fromLocal: "your settings for this folder", fromProject: ".mcp.json", fromUser: "your settings for all folders"}
	copied := false
	for _, ch := range changes {
		c.say("  %s (%s)\n    %s", ch.name, places[ch.from], ch.shown)
		copied = copied || ch.from == fromProject && (ch.was["env"] != nil || ch.was["headers"] != nil)
	}
	c.say("Only your own settings for this folder in %s change, .mcp.json stays as it is.", s.path)
	c.say("Servers of plugins and connectors of claude.ai are not touched.")
	if slices.ContainsFunc(changes, func(ch *change) bool { return ch.from == fromProject }) {
		c.say("Claude Code will not ask you again whether to trust the servers of .mcp.json listed here.")
	}
	if copied {
		c.say("Keys written out in .mcp.json are copied into that file and nowhere else; ${VARIABLES} stay as they are.")
	}
	if c.inSession() {
		return errInSession
	}
	if !c.agrees(context.Background(), "Change the settings?") {
		c.say("Nothing is changed.")
		return errSaid
	}
	if err := c.mayWrite(); err != nil {
		return err
	}
	done := 0
	for _, ch := range changes {
		switch why, err := c.apply(st, ch); {
		case err != nil:
			c.say("%d of %d changed.", done, len(changes))
			return fmt.Errorf("%s: %w", ch.name, err)
		case why != "":
			c.say("  %s: left as it is, %s", ch.name, why)
		default:
			done++
		}
	}
	c.say("%d of %d changed. Start Claude Code again in this folder to use them.", done, len(changes))
	c.say("To put everything back: buggregator mcp detach")
	if done == 0 {
		return errSaid
	}
	return nil
}

// A name Claude Code takes, and no option of its command line.
var goodName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

func (c *cli) plan(s *settings, st *state) (changes []*change, stay []left, err error) {
	known, err := c.api.servers()
	if err != nil {
		return nil, nil, err
	}
	self, err := c.self()
	if err != nil {
		return nil, nil, err
	}
	for _, name := range c.only {
		if e, _ := s.find(name); e == nil {
			return nil, nil, fmt.Errorf("there is no server «%s» in the settings of Claude Code for %s", name, s.dir)
		}
	}
	for _, name := range s.names() {
		if !c.wants(name) {
			continue
		}
		e, from := s.find(name)
		ch := &change{name: name, from: from, was: e, rec: &record{Config: s.path, Dir: s.dir, Name: name, From: from}}
		r := st.find(c.goos, s, name)
		why := ""
		switch {
		case r != nil && r.Before != nil:
			why = "the last change of it was not finished: run «buggregator mcp detach» first"
		case r != nil && r.Wrote == e.hash():
			why = "it goes through Buggregator already"
		case !goodName.MatchString(name):
			why = "Claude Code takes no such name for a server of your own"
		case from == fromProject && slices.Contains(s.rejected, name):
			why = "you told Claude Code not to use it"
		default:
			why = c.planOne(ch, self, &known)
		}
		if why != "" {
			stay = append(stay, left{name, why})
			continue
		}
		ch.rec.Server = ch.server
		changes = append(changes, ch)
	}
	// Entries of our own first: they take nothing out.
	slices.SortStableFunc(changes, func(a, b *change) int { return cmp.Compare(btoi(a.from == fromLocal), btoi(b.from == fromLocal)) })
	return changes, stay, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// planOne fills in the new entry, or says why there is none.
func (c *cli) planOne(ch *change, self string, known *[]apiServer) (why string) {
	switch kind := ch.was.text("type"); {
	case kind == "stdio" || kind == "" && ch.was["command"] != nil:
		return c.planProgram(ch, self)
	case kind == "http" || kind == "streamable-http" || kind == "sse":
		return c.planHTTP(ch, known)
	case kind == "":
		return "it has neither a command nor a type"
	default:
		return fmt.Sprintf("its type %q is none that Buggregator can stand before", kind)
	}
}

func (c *cli) planProgram(ch *change, self string) (why string) {
	command, err := ch.was.command()
	if err != nil {
		return err.Error()
	}
	if len(command) > 1 && strings.Contains(mcptap.Program(command[0]), "buggregator") {
		switch command[1] {
		case "mcp-tap":
			return "it goes through Buggregator already"
		case "mcp":
			return "it is Buggregator itself"
		}
	}
	environ := slices.Clone(c.environ)
	for name, v := range ch.was.strings("env") {
		v, _ = expand(v, c.getenv)
		environ = append(environ, name+"="+v)
	}
	if ch.server = mcpwire.Name(ch.name); ch.server == "" {
		ch.server = mcptap.NameOf(command, environ)
	}
	args := []string{"mcp-tap", "-name", ch.server, "-to", c.api.base}
	if c.project != "default" {
		args = append(args, "-project", c.project)
	}
	ch.now = ch.was.with(map[string]any{"command": self, "args": append(append(args, "--"), command...)})
	ch.rec.NoArgs = ch.was["args"] == nil
	ch.shown = "buggregator mcp-tap will stand before the command: " + strings.Join(mcptap.Shown(command, environ), " ")
	return ""
}

func (c *cli) planHTTP(ch *change, known *[]apiServer) (why string) {
	written := ch.was.text("url")
	address, unset := expand(written, c.getenv)
	for _, m := range variable.FindAllStringSubmatch(written, -1) {
		if secrets.Field(m[1]) {
			return "its address has a key in it, which Buggregator would have to store"
		}
	}
	switch {
	case written == "":
		return "it has no url"
	case len(unset) > 0:
		return "its address needs " + strings.Join(unset, ", ") + ", not set in this terminal"
	case secrets.URL(address) != address || secrets.Text(address) != address:
		return "its address has a key in it, which Buggregator would have to store"
	case strings.HasPrefix(address, c.api.base+"/mcp/"):
		return "it goes through Buggregator already"
	case strings.TrimRight(address, "/") == c.api.base+"/mcp":
		return "it is Buggregator itself"
	case ch.was["oauth"] != nil:
		return signIn
	}
	status := look(address, ch.was.text("type"))
	if status == http.StatusUnauthorized && len(ch.was.strings("headers")) == 0 && ch.was["headersHelper"] == nil {
		return signIn
	}
	ch.url, ch.there = address, status != 0

	// The name in Buggregator: that of this address, else the first free one.
	// Writing to a taken one would move that server. Two entries never share one:
	// they may have different keys.
	i := slices.IndexFunc(*known, func(s apiServer) bool {
		return s.ID != "" && s.Transport != "stdio" && s.Target == address && s.Project == c.project
	})
	if i >= 0 {
		ch.server, ch.known = (*known)[i].Name, true
		(*known)[i].ID = "" // taken
	} else {
		name := firstOf(mcpwire.Name(ch.name), "server")
		ch.server = name
		for n := 2; ch.server == "mock" || slices.ContainsFunc(*known, func(s apiServer) bool { return s.Name == ch.server }); n++ {
			end := "-" + strconv.Itoa(n)
			ch.server = strings.TrimRight(name[:min(len(name), 40-len(end))], "-") + end
		}
		*known = append(*known, apiServer{Name: ch.server, Project: c.project, Target: address})
	}
	through := c.api.base + "/mcp/" + ch.server
	ch.now = ch.was.with(map[string]any{"url": through})
	ch.rec.URL = written
	ch.shown = address + " will be reached as " + through
	return ""
}

const signIn = "it wants a sign-in through the browser, which does not work through Buggregator"

// look asks a server whether it is there, without the keys: the status of its
// answer, 0 for none.
func look(address, kind string) int {
	method, body := http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"buggregator","version":"1"}}}`
	if kind == "sse" {
		method, body = http.MethodGet, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookTime)
	defer cancel()
	send := func(method, body, session string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
		if err != nil {
			return 0, ""
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, ""
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Mcp-Session-Id")
	}
	status, session := send(method, body, "")
	if session != "" {
		send(http.MethodDelete, "", session)
	}
	return status
}

// apply makes one change. why tells that it was not made, for a reason of the
// server; an error ends the command.
func (c *cli) apply(st *state, ch *change) (why string, err error) {
	s, err := c.settings()
	if err != nil {
		return "", err
	}
	if e, from := s.find(ch.name); from != ch.from || e.hash() != ch.was.hash() {
		return "it was changed meanwhile", nil
	}
	forget := func() {}
	if ch.url != "" && !ch.known {
		if why, forget, err = c.introduce(ch); why != "" || err != nil {
			return why, err
		}
	}
	old := st.find(c.goos, s, ch.name) // of an entry that is no more
	if old != nil {
		st.drop(old)
	}
	ch.rec.Wrote = ch.now.hash()
	if ch.from == fromLocal {
		ch.rec.Before = ch.was
	}
	st.Entries = append(st.Entries, ch.rec)
	undo := func(err error) (string, error) {
		forget()
		st.drop(ch.rec)
		return "", errors.Join(err, st.save())
	}
	if err := st.save(); err != nil {
		return undo(err)
	}
	if err := c.write(ch.name, ch.from == fromLocal, ch.was, ch.now, st); err != nil {
		if errors.Is(err, errTakenOut) {
			return "", err
		}
		return undo(err)
	}
	return "", c.finish(st, ch.rec, ch.now)
}

// finish remembers the entry as Claude Code wrote it: it may leave out fields
// it does not know.
func (c *cli) finish(st *state, r *record, wanted entry) error {
	s, err := c.settings()
	if err != nil {
		return err
	}
	now := s.local[r.Name]
	if now == nil {
		return fmt.Errorf("Claude Code did not write it for %s", s.dir) //nolint:staticcheck // it begins with a name
	}
	c.tellMissing(r.Name, wanted, now)
	r.Wrote, r.Before = now.hash(), nil
	return st.save()
}

func (c *cli) tellMissing(name string, wanted, now entry) {
	if lost := wanted.missing(now); len(lost) > 0 {
		c.say("  %s: Claude Code did not keep as it was: %s", name, strings.Join(lost, ", "))
	}
}

// errTakenOut: the old entry is out of the settings and only in our file.
var errTakenOut = errors.New("the entry is out of the settings of Claude Code")

// write puts an entry in, in place of the old one when there is one.
func (c *cli) write(name string, replace bool, was, now entry, st *state) error {
	if replace {
		if err := c.removeLocal(name); err != nil {
			return err
		}
	}
	err := c.addLocal(name, now)
	if err != nil && replace {
		if again := c.addLocal(name, was); again != nil {
			return fmt.Errorf("%w and could not be written again (%w). It is kept in %s: «buggregator mcp detach» puts it back", errTakenOut, err, st.path)
		}
	}
	return err
}

// introduce adds an HTTP server to Buggregator and looks whether it reaches it:
// Buggregator in Docker has another 127.0.0.1.
func (c *cli) introduce(ch *change) (why string, forget func(), err error) {
	ctx := context.Background()
	var s apiServer
	err = c.api.do(ctx, "PUT", "/api/mcp/servers/"+ch.server, map[string]string{"url": ch.url, "project": c.project}, &s)
	forget = func() { _ = c.api.do(ctx, "DELETE", "/api/mcp/servers/"+s.ID, nil, nil) }
	if status := statusOf(err); status == http.StatusBadRequest || status == http.StatusConflict {
		return "Buggregator does not take it: " + err.Error(), nil, nil
	}
	if err != nil || !ch.there {
		return "", forget, err
	}
	err = c.api.do(ctx, "POST", "/api/mcp/refresh", map[string]string{"server": s.ID}, nil)
	if reasonOf(err) == "not_reached" {
		forget()
		return "Buggregator does not reach " + ch.url + " while this terminal does (for a Buggregator in Docker write host.docker.internal): " + err.Error(), nil, nil
	}
	return "", forget, nil // what else is wrong, the agent would see too
}

func (c *cli) detach() error {
	st, err := c.readState()
	if err != nil {
		return err
	}
	s, err := c.settings()
	if err != nil {
		return err
	}
	var mine []*record
	others := map[string]bool{}
	for _, r := range st.Entries {
		switch {
		case !r.in(c.goos, s):
			others[r.Dir] = true
		case c.wants(r.Name):
			mine = append(mine, r)
		}
	}
	if len(mine) == 0 {
		c.say("Nothing to put back in %s.", s.dir)
	}
	asked := false
	done := 0
	for _, r := range mine {
		old, why, err := r.undo(s.local[r.Name])
		if err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		if old != nil && !asked {
			asked = true
			if err := c.mayWrite(); err != nil {
				return err
			}
		}
		if why != "" {
			c.say("  %s: left as it is, %s", r.Name, why)
			if s.local[r.Name] == nil { // nothing of ours is left
				st.drop(r)
				if err := st.save(); err != nil {
					return err
				}
			}
			continue
		}
		if err := c.putBack(st, r, s.local[r.Name], old); err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		done++
	}
	if done > 0 {
		c.say("Put back: %d. Start Claude Code again in this folder.", done)
		c.say("The servers and their calls stay in Buggregator.")
	}
	for dir := range others {
		c.say("There are changed entries in %s too: run «buggregator mcp detach» there.", filepath.FromSlash(dir))
	}
	return nil
}

// undo is the entry to put back in place of now, nil for none; why tells that
// now is to stay.
func (r *record) undo(now entry) (old entry, why string, err error) {
	switch {
	case now == nil && r.Before != nil:
		return r.Before, "", nil
	case now == nil:
		return nil, "you removed it from the settings of this folder", nil
	case r.Before != nil && now.hash() == r.Before.hash():
		return nil, "", nil // the change was never made
	case now.hash() != r.Wrote:
		return nil, "you changed it since «attach». To be rid of it: claude mcp remove -s local " + r.Name, nil
	case r.From != fromLocal:
		return nil, "", nil
	}
	old, err = r.old(now)
	return old, "", err
}

func (c *cli) putBack(st *state, r *record, now, old entry) error {
	switch {
	case old != nil:
		r.Before = old
		if err := st.save(); err != nil {
			return err
		}
		if err := c.write(r.Name, now != nil, now, old, st); err != nil {
			return err
		}
		s, err := c.settings()
		if err != nil {
			return err
		}
		c.tellMissing(r.Name, old, s.local[r.Name])
	case r.Before == nil:
		if err := c.removeLocal(r.Name); err != nil {
			return err
		}
	}
	st.drop(r)
	return st.save()
}
