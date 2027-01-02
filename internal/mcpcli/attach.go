package mcpcli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	shown  string   // for the person
	url    string   // of an HTTP server, "" for a program
	server string   // its name in Buggregator
	known  bool     // Buggregator has it already
	there  bool     // it answered us
	signIn bool     // it wants a sign-in through the browser
	tap    []string // what stands before the command of a program, its own name left out
	forget func()   // takes an HTTP server out of Buggregator again
}

// left is an entry that stays, and why.
type left struct{ name, why string }

func (c *cli) attach(a agent) error {
	s, err := a.settings()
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
	changes, stay, err := c.plan(a, s, st)
	if err != nil {
		return err
	}
	for _, l := range stay {
		c.say("  %s: left as it is, %s", l.name, l.why)
	}
	if len(changes) == 0 {
		c.say("Nothing to change in %s.", s.where())
		return nil
	}
	c.say("%s%s will reach these servers through Buggregator:", a.title(), s.inDir(" in "+s.dir))
	places := map[string]string{fromLocal: "your settings for this folder", fromProject: ".mcp.json", fromUser: "your settings for all folders"}
	for _, ch := range changes {
		c.say("  %s (%s)\n    %s", ch.name, places[ch.from], ch.shown)
	}
	if err := a.tell(s, changes); err != nil {
		return err
	}
	if !c.agrees(context.Background(), "Change the settings?") {
		c.say("Nothing is changed.")
		return errSaid
	}
	if err := a.mayWrite(); err != nil {
		return err
	}
	done := 0
	for _, ch := range changes {
		switch why, err := c.apply(a, st, ch); {
		case err != nil:
			c.say("%d of %d changed.", done, len(changes))
			return fmt.Errorf("%s: %w", ch.name, err)
		case why != "":
			c.say("  %s: left as it is, %s", ch.name, why)
		default:
			done++
		}
	}
	c.say("%d of %d changed. Start %s again%s to use them.", done, len(changes), a.title(), s.inDir(" in this folder"))
	c.say("To put everything back: buggregator mcp detach %s", a.word())
	if done == 0 {
		return errSaid
	}
	return nil
}

func (c *cli) plan(a agent, s *settings, st *state) (changes []*change, stay []left, err error) {
	known, err := c.api.servers()
	if err != nil {
		return nil, nil, err
	}
	self, err := c.self()
	if err != nil {
		return nil, nil, err
	}
	for _, r := range st.Entries {
		if s.text != nil && r.in(c.goos, s) {
			s.text.follow(c.goos, st, r) // else its record goes with a new entry of the old name
		}
	}
	for _, name := range c.only {
		r := st.find(c.goos, s, name) // one taken out is named below
		if e, _ := s.find(name); e == nil && (r == nil || r.Before == nil) {
			return nil, nil, fmt.Errorf("there is no server «%s» in the settings of %s: %s", name, a.title(), s.where())
		}
	}
	for _, name := range s.names() {
		if !c.wants(name) {
			continue
		}
		e, from := s.find(name)
		ch := &change{name: name, from: from, was: e, rec: &record{Agent: a.word(), Config: s.path, Dir: s.dir, Name: name, From: from}, forget: func() {}}
		r := st.find(c.goos, s, name)
		why := ""
		switch {
		case r != nil && r.Before != nil:
			why = "the last change of it was not finished: run «buggregator mcp detach» first"
		case r != nil && a.ours(r, e):
			why = "it goes through Buggregator already"
		default:
			if why = a.refuses(s, name, e, from); why == "" {
				why = c.planOne(ch, self, &known)
			}
			if why == "" {
				why = a.fits(s, ch)
			}
		}
		if why != "" {
			stay = append(stay, left{name, why})
			continue
		}
		ch.rec.Server = ch.server
		changes = append(changes, ch)
	}
	for _, r := range st.Entries {
		if e, _ := s.find(r.Name); e == nil && r.Before != nil && r.in(c.goos, s) && c.wants(r.Name) {
			stay = append(stay, left{r.Name, "it was taken out and not put back: run «buggregator mcp detach» first"})
		}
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
	ch.tap = []string{"mcp-tap", "-name", ch.server, "-to", c.api.base}
	if c.project != "default" {
		ch.tap = append(ch.tap, "-project", c.project)
	}
	ch.tap = append(ch.tap, "--")
	ch.now = ch.was.with(map[string]any{"command": self, "args": slices.Concat(ch.tap, command)})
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
	case c.api.at(address) == "/mcp":
		return "it is Buggregator itself"
	case strings.HasPrefix(c.api.at(address), "/mcp/"):
		return "it goes through Buggregator already"
	case likeKey(address) && !slices.Contains(c.only, ch.name):
		return "its address seems to have a key in it, which Buggregator would store. If it is none: -only " + ch.name
	case ch.was["oauth"] != nil:
		return "it wants a sign-in set up by hand (a client id or scopes of its own), which does not work through Buggregator"
	}
	ch.url = address
	// Whoever wrote .mcp.json chose the address and the variables in it: nothing
	// is sent there before the yes.
	if ch.from != fromProject {
		ch.look()
	}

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
	if ch.signIn {
		ch.shown += "\n    " + signInAgain
	}
	if likeKey(address) {
		ch.shown += "\n    Buggregator and " + statePath(c.home) + " store this address whole"
	}
	return ""
}

var (
	uuid = regexp.MustCompile(`(?i)[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}`)
	word = regexp.MustCompile(`[A-Za-z0-9]+`)
)

// likeKey reports whether a part of the path or of the query looks random, as
// hosted servers have their key there: a UUID, a long word of letters and
// digits, or one in both cases with dashes.
func likeKey(address string) bool {
	const small, big, digits = "abcdefghijklmnopqrstuvwxyz", "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "0123456789"
	u, err := url.Parse(address)
	if err != nil {
		return true
	}
	parts := strings.Split(u.Path, "/")
	// Not u.Query(): it leaves out what it cannot read.
	for _, part := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return strings.ContainsRune("&;=", r) }) {
		if plain, err := url.QueryUnescape(part); err == nil {
			part = plain
		}
		parts = append(parts, part)
	}
	for _, part := range append(parts, u.Fragment) {
		if uuid.MatchString(part) || len(part) >= 20 && strings.ContainsAny(part, small) && strings.ContainsAny(part, big) && strings.ContainsAny(part, digits) {
			return true
		}
		for _, w := range word.FindAllString(part, -1) {
			if len(w) >= 32 || len(w) >= 16 && strings.ContainsAny(w, digits) && strings.ContainsAny(w, small+big) {
				return true
			}
		}
	}
	return false
}

// look asks the server whether it is there and wants a sign-in.
func (ch *change) look() {
	status := look(ch.url, ch.was.text("type"))
	ch.signIn = status == http.StatusUnauthorized && len(ch.was.strings("headers")) == 0 && ch.was["headersHelper"] == nil
	ch.there = status != 0
}

// signsIn asks Buggregator whether an agent can sign in to the server through
// it, else why not.
func (c *cli) signsIn(ch *change) (why string) {
	var about struct {
		Register string `json:"registration_endpoint"`
	}
	path := "/mcp/" + ch.server
	err := c.api.do(context.Background(), "GET", "/.well-known/oauth-protected-resource"+path, nil, nil)
	if err == nil {
		err = c.api.do(context.Background(), "GET", "/.well-known/oauth-authorization-server"+path+"/_auth", nil, &about)
	}
	const does = "it wants a sign-in through the browser, which does not work through Buggregator: "
	switch {
	case err != nil:
		return does + err.Error()
	case about.Register == "":
		return does + "its sign-in server does not let agents register themselves"
	}
	return ""
}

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

const signInAgain = "it wants a sign-in through the browser: sign in once more in the agent after this, for the new address"

// apply makes one change. why tells that it was not made, for a reason of the
// server; an error ends the command.
func (c *cli) apply(a agent, st *state, ch *change) (why string, err error) {
	if ch.url != "" && ch.from == fromProject {
		ch.look()
	}
	if ch.url != "" && !ch.known {
		if why, err = c.introduce(ch); why != "" || err != nil {
			return why, err
		}
	}
	if ch.signIn {
		if why := c.signsIn(ch); why != "" {
			ch.forget()
			return why, nil
		}
	}
	s, err := a.settings() // after all that takes time
	if err != nil {
		ch.forget()
		return "", err
	}
	if e, from := s.find(ch.name); from != ch.from || e.hash() != ch.was.hash() {
		ch.forget()
		return "it was changed meanwhile", nil
	}
	if old := st.find(c.goos, s, ch.name); old != nil { // of an entry that is no more
		st.drop(old)
	}
	why, err = a.put(s, st, ch)
	if why == "" && err == nil && ch.signIn && ch.from == fromProject { // the others were told before the yes
		c.say("  %s: %s", ch.name, signInAgain)
	}
	return why, err
}

// introduce adds an HTTP server to Buggregator and looks whether it reaches it:
// Buggregator in Docker has another 127.0.0.1.
func (c *cli) introduce(ch *change) (why string, err error) {
	ctx := context.Background()
	var s apiServer
	err = c.api.do(ctx, "PUT", "/api/mcp/servers/"+ch.server, map[string]string{"url": ch.url, "project": c.project}, &s)
	forget := func() { _ = c.api.do(ctx, "DELETE", "/api/mcp/servers/"+s.ID, nil, nil) }
	if status := statusOf(err); status == http.StatusBadRequest || status == http.StatusConflict {
		return "Buggregator does not take it: " + err.Error(), nil
	}
	if err == nil {
		ch.forget = forget
	}
	if err != nil || !ch.there {
		return "", err
	}
	err = c.api.do(ctx, "POST", "/api/mcp/refresh", map[string]string{"server": s.ID}, nil)
	if err != nil && strings.Contains(err.Error(), "leads back to Buggregator") {
		forget()
		return "it goes through Buggregator already", nil
	}
	if reasonOf(err) == "not_reached" {
		forget()
		return "Buggregator does not reach " + ch.url + " while this terminal does (for a Buggregator in Docker write host.docker.internal): " + err.Error(), nil
	}
	return "", nil // what else is wrong, the agent would see too
}

// detach puts back what attach changed: of the agent of this word, or of all.
func (c *cli) detach(word string) error {
	st, err := c.readState()
	if err != nil {
		return err
	}
	var agents []agent
	for _, a := range c.agents() {
		if word == a.word() || word == "" && slices.ContainsFunc(st.Entries, func(r *record) bool { return r.Agent == a.word() }) {
			agents = append(agents, a)
		}
	}
	if len(agents) == 0 {
		agents = []agent{&claude{c}}
	}
	var failed []error
	for _, a := range agents { // one that fails does not keep the others
		failed = append(failed, c.detachFrom(a, st))
	}
	return errors.Join(failed...)
}

func (c *cli) detachFrom(a agent, st *state) error {
	s, err := a.settings()
	if err != nil {
		return err
	}
	var mine []*record
	others := map[string]bool{}
	for _, r := range st.Entries {
		switch {
		case r.Agent != a.word():
		case !r.in(c.goos, s):
			others[firstOf(r.Dir, r.Config)] = true
		case c.wants(r.Name):
			mine = append(mine, r)
		}
	}
	if len(mine) == 0 {
		c.say("Nothing to put back in %s.", s.where())
	}
	if err := a.beforeBack(s, mine); err != nil {
		return err
	}
	done := 0
	for _, r := range mine {
		switch why, err := a.takeBack(st, r); {
		case err != nil:
			return fmt.Errorf("%s: %w", r.Name, err)
		case why != "":
			c.say("  %s: left as it is, %s", r.Name, why)
		default:
			done++
		}
	}
	if done > 0 {
		c.say("Put back: %d. Start %s again%s.", done, a.title(), s.inDir(" in this folder"))
		c.say("The servers and their calls stay in Buggregator.")
	}
	for place := range others {
		if s.dir == "" {
			c.say("There are changed entries in %s too: run «buggregator mcp detach» with the environment of that %s.", place, a.title())
			continue
		}
		c.say("There are changed entries in %s too: run «buggregator mcp detach» there.", filepath.FromSlash(place))
	}
	return nil
}
