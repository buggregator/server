package mcpdebug

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

const (
	// askAgent is the User-Agent of what Buggregator asks a server itself.
	askAgent = "Buggregator"
	// legacy is the version offered to a server of the older protocol.
	legacy   = "2025-11-25"
	maxPages = 500
	// endTime is how long a server may take to end a session.
	endTime = 2 * time.Second
	// minUnnamed is the length from which a value whose name does not tell is
	// taken for a key.
	minUnnamed = 8
)

// askTime is how long a refresh may take.
var askTime = 30 * time.Second

// tryTime is how long a server may take to answer in a protocol it may not
// know: some say nothing then.
var tryTime = 10 * time.Second

// Reasons why a server could not be asked: what a page branches on.
const (
	whyKey          = "key_needed"
	whyNotReached   = "not_reached"
	whyBadAnswer    = "bad_answer"
	whyProgram      = "program"
	whyNotConnected = "not_connected"
	whyForwardOff   = "forward_off"
	whyOldSSE       = "old_sse"
	// Of a call.
	whyRepeatOff  = "repeat_off"
	whyService    = "service"
	whyConfirm    = "confirm_required"
	whyArguments  = "arguments_needed"
	whyBusy       = "busy"
	whyNotRunning = "not_running"
)

// askError is an error with one of these reasons.
type askError struct {
	reason, text string
	code         int  // of JSON-RPC, 0: none
	versions     bool // the server named the versions it speaks, ours is not among them
}

func (e *askError) Error() string { return e.text }

func (e *askError) status() int {
	switch e.reason {
	case whyNotReached, whyBadAnswer:
		return http.StatusBadGateway
	case whyForwardOff, whyRepeatOff:
		return http.StatusForbidden
	case whyBusy:
		return http.StatusTooManyRequests
	}
	return http.StatusConflict
}

// asker talks to an HTTP server for the person, in the modern protocol or with
// a session. What it says is recorded like the talk of an agent: a call by the
// person who makes it, all else as service messages of the source «buggregator».
type asker struct {
	m       *Module
	srv     *server
	address *url.URL
	shown   string      // the address, secrets hidden
	key     http.Header // of the person, never stored
	secrets *secrets.Keys
	version string
	session string
	known   string // the version the server spoke before, "" when that is not known
	lastID  int
	name    string // stands for the session where there is none
	can     any    // capabilities, nil for none
	// hear is told what the server says before it is recorded; record does that.
	// It reports whether the exchange is over.
	hear func(said []*message, answer *message, record func()) bool
}

func (a *asker) isModern() bool { return a.version >= modern }

// newAsker asks srv with the key that was given, else with the remembered one.
func (m *Module) newAsker(srv *server, given http.Header) *asker {
	a := &asker{m: m, srv: srv, key: given, name: askAgent + " " + newID()}
	m.rec.mu.Lock()
	a.address, a.shown = srv.url, srv.row.Target
	if len(given) == 0 {
		a.key = srv.keyOf()
	}
	// An agent may speak an older version than the server could: that it does is
	// known only from a handshake of our own.
	if srv.row.Protocol >= modern {
		a.known = srv.row.Protocol
	} else if a.address != nil && srv.spoke.address == a.address.String() {
		a.known = srv.spoke.version
	}
	m.rec.mu.Unlock()
	a.secrets = keysIn(a.address, a.key)
	return a
}

// forgetKey drops the remembered key when the server did not take it.
func (a *asker) forgetKey(err error) {
	var e *askError
	if !errors.As(err, &e) || e.reason != whyKey {
		return
	}
	a.m.rec.mu.Lock()
	defer a.m.rec.mu.Unlock()
	// No agent brought another one meanwhile.
	if k := a.srv.key; k != nil && maps.EqualFunc(k.headers, a.key, slices.Equal) {
		a.srv.key = nil
	}
}

func (a *asker) link(h http.Header, source string) *link {
	l := a.m.rec.link(a.srv, h)
	l.target, l.source, l.agent = a.shown, source, a.name
	l.know(a.secrets)
	return l
}

// keysIn are the keys in the address and the headers of a request, as a server
// may repeat them.
func keysIn(address *url.URL, h http.Header) *secrets.Keys {
	var all []string
	add := func(least int, v string) {
		if v = strings.TrimSpace(v); len(v) >= max(least, 1) {
			all = append(all, v, url.QueryEscape(v), url.PathEscape(v))
		}
	}
	// named adds the secret ones of a list of names with values.
	named := func(list, sep string, least int) {
		for pair := range strings.SplitSeq(list, sep) {
			name, v, _ := strings.Cut(pair, "=")
			from := least
			if secrets.Field(strings.TrimSpace(name)) {
				from = 0
			}
			add(from, strings.Trim(strings.TrimSpace(v), `"`))
		}
	}
	for name, values := range h {
		if !secrets.Header(name) && (plainHeaders[name] || name == "Mcp-Session-Id") || name == "Idempotency-Key" || strings.HasPrefix(name, "Mcp-Param-") {
			continue
		}
		for _, v := range values {
			if !secrets.Header(name) { // nobody can tell: see plainHeaders
				add(minUnnamed, v)
				continue
			}
			add(0, v)
			if name == "Cookie" {
				named(v, ";", minUnnamed)
				continue
			}
			scheme, token, _ := strings.Cut(v, " ") // Bearer, Basic
			add(0, token)
			if strings.EqualFold(scheme, "Basic") {
				pair, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(token))
				_, password, _ := strings.Cut(string(pair), ":")
				add(0, string(pair))
				add(0, password)
			} else if strings.Contains(token, `="`) || strings.Contains(strings.TrimRight(token, "="), "=") { // Token token="…"
				named(token, ",", minUnnamed)
			}
		}
	}
	if address != nil {
		if password, ok := address.User.Password(); ok {
			add(0, password)
		}
		for name, values := range address.Query() {
			if secrets.Field(name) || strings.EqualFold(name, "key") {
				for _, v := range values {
					add(0, v)
				}
			}
		}
	}
	return secrets.NewKeys(all)
}

func (a *asker) headers(method string) http.Header {
	h := http.Header{}
	maps.Copy(h, a.key)
	h.Set("User-Agent", askAgent)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	if a.version != "" {
		h.Set("Mcp-Protocol-Version", a.version)
	}
	if a.isModern() {
		h.Set("Mcp-Method", method)
	}
	if a.session != "" {
		h.Set("Mcp-Session-Id", a.session)
	}
	return h
}

func (a *asker) send(ctx context.Context, httpMethod string, h http.Header, body []byte, trace traceContext) (*http.Response, error) {
	return a.m.send(ctx, &http.Request{Method: httpMethod, Header: h, URL: &url.URL{}}, a.address, "", body, trace)
}

// exchange is one request and its answer.
type exchange struct {
	method, id string
	link       *link
	headers    http.Header
	body       []byte
	trace      traceContext
	spoils     *spoil
}

// ask sends a request and waits for its answer, which may have the key in it.
func (a *asker) ask(ctx context.Context, method string, params map[string]any) (*result, http.Header, error) {
	return a.exchange(ctx, a.begin(method, params, nil, byUs, nil))
}

// begin makes a request and records it. more are headers beside the usual ones,
// resumes is the call it goes on with.
func (a *asker) begin(method string, params map[string]any, more http.Header, source string, resumes *call) *exchange {
	a.lastID++
	x := &exchange{method: method, id: fmt.Sprint(a.lastID)}
	sent, meta := maps.Clone(params), map[string]any{}
	if sent == nil {
		sent = map[string]any{}
	}
	if a.isModern() {
		can := a.can
		if can == nil {
			can = struct{}{}
		}
		meta["io.modelcontextprotocol/protocolVersion"] = a.version
		meta["io.modelcontextprotocol/clientInfo"], meta["io.modelcontextprotocol/clientCapabilities"] = askInfo, can
	}
	if isCall(method) {
		meta["progressToken"] = a.lastID
	}
	if len(meta) > 0 {
		sent["_meta"] = meta
	}
	x.body = marshal(map[string]any{"jsonrpc": "2.0", "id": a.lastID, "method": method, "params": sent})
	x.headers = a.headers(method)
	maps.Copy(x.headers, more)
	x.link = a.link(x.headers, source)
	x.link.resumes = resumes
	safely(func() {
		if isCall(method) {
			x.link.follow(x.body, !a.m.cfg.NoTrace)
			x.trace = x.link.trace
		}
		x.spoils = a.m.spoilOf(x.link, x.body)
		x.link.fromAgent(x.body, len(x.body))
		if x.trace.resumed {
			x.trace = x.link.resumedTrace()
		}
	})
	return x
}

// exchange sends a request, once, and reads until its answer is there.
func (a *asker) exchange(ctx context.Context, x *exchange) (*result, http.Header, error) {
	l, method := x.link, x.method
	by, why := byServer, ""
	defer func() { safely(func() { l.end(by, why) }) }()
	wait := askTime
	if deadline, ok := ctx.Deadline(); ok {
		wait = time.Until(deadline).Round(100 * time.Millisecond)
	}
	lost := func(err error) error { // the connection, or our patience
		switch {
		case a.m.stopped.Err() != nil:
			by, why = byStop, "Buggregator stops"
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			why = fmt.Sprintf("no answer within %s", wait)
		case ctx.Err() != nil:
			by, why = byAgent, "the page was closed"
		default:
			why = secrets.Text(a.secrets.Text(reason(err)))
		}
		return &askError{reason: whyNotReached, text: fmt.Sprintf("Buggregator got no answer from %s: %s", a.shown, why)}
	}

	resp, err := x.spoils.send(ctx, func() (*http.Response, error) { return a.send(ctx, http.MethodPost, x.headers, x.body, x.trace) })
	if err != nil {
		return nil, nil, lost(err)
	}
	defer resp.Body.Close()
	safely(func() { l.head(resp.StatusCode, resp.Header) })
	if resp.StatusCode == http.StatusUnauthorized {
		why = resp.Status
		return nil, nil, &askError{reason: whyKey, text: "the server wants a key: it answered 401"}
	}

	var answer *message
	over := false
	take := func(k kept) {
		var said []*message
		if !k.cut() {
			said = readMessages(k.body)
		}
		for _, m := range said {
			// An error about a request it could not read has no id.
			if key := idKey(m.ID); m.isAnswer() && (key == x.id || key == "" && m.Error != nil) {
				answer = m
			}
		}
		record := func() { safely(func() { l.fromServer(k) }) }
		if a.hear == nil {
			record()
		} else {
			over = a.hear(said, answer, record)
		}
	}
	events := &sseReader{event: take}
	isStream := strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	var whole kept
	buf := make([]byte, 32<<10)
	for answer == nil && !over && !whole.cut() {
		n, err := resp.Body.Read(buf)
		if isStream {
			events.write(buf[:n])
		} else {
			whole.add(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil && answer == nil {
			return nil, nil, lost(err)
		}
	}
	if !isStream && whole.size > 0 {
		whole = unpacked(whole, resp.Header.Get("Content-Encoding"))
		take(whole)
	}
	status := a.secrets.Text(resp.Status)
	switch {
	case answer == nil && resp.StatusCode >= 400:
		why = strings.TrimSpace(string(whole.body[:min(len(whole.body), maxBody)]))
		if why == "" {
			why = status
		}
		return nil, nil, &askError{reason: whyBadAnswer, text: fmt.Sprintf("the server at %s answered %s to %s", a.shown, status, method)}
	case answer == nil:
		why = "the server ended the connection without an answer"
		return nil, nil, &askError{reason: whyBadAnswer, text: fmt.Sprintf("what is at %s does not answer %s as an MCP server", a.shown, method)}
	case answer.Error != nil:
		text := start(l.text(answer.Error.Message), errorLen)
		if text == "" {
			text = "an error without a text"
		}
		return nil, nil, &askError{reason: whyBadAnswer, text: text, code: int(answer.Error.Code)}
	}
	res := &result{}
	if err := json.Unmarshal(answer.Result, res); err != nil {
		return nil, nil, &askError{reason: whyBadAnswer, text: fmt.Sprintf("the answer to %s cannot be read", method)}
	}
	return res, resp.Header, nil
}

var askInfo = map[string]string{"name": "buggregator", "title": "Buggregator", "version": "2"}

// connect finds the protocol the server speaks and returns its capabilities.
func (a *asker) connect(ctx context.Context) (map[string]json.RawMessage, error) {
	known := a.known
	ways := []func(context.Context) (*result, error){a.discover, a.initialize}
	if known != "" && known < modern {
		ways[0], ways[1] = ways[1], ways[0]
	}
	var first error
	wasSilent := false
	for i, way := range ways {
		try, cancel := ctx, context.CancelFunc(func() {})
		if i == 0 && known == "" {
			try, cancel = context.WithTimeout(ctx, tryTime)
		}
		res, err := way(try)
		silent := try.Err() != nil && ctx.Err() == nil
		cancel()
		if err == nil {
			a.m.rec.mu.Lock()
			a.srv.spoke = spoken{a.address.String(), a.version}
			a.m.rec.mu.Unlock()
			var has map[string]json.RawMessage
			_ = json.Unmarshal(res.Capabilities, &has)
			return has, nil
		}
		var e *askError
		isAsk := errors.As(err, &e)
		if i > 0 {
			// The more telling one of the two errors.
			spoke := isAsk && e.reason == whyBadAnswer && e.code != 0 && e.code != -32601
			if isAsk && (e.reason == whyKey || e.versions) || wasSilent && spoke {
				return nil, err
			}
			return nil, cmp.Or(first, err)
		}
		// The server was there: the other protocol may do. Not after a modern
		// error about a header or a capability.
		if !isAsk || e.reason != whyBadAnswer && !silent || e.code == -32020 || e.code == -32021 {
			return nil, err
		}
		if known != "" || e.versions || silent {
			first, wasSilent = err, silent
		}
	}
	return nil, first
}

func (a *asker) discover(ctx context.Context) (*result, error) {
	a.version, a.session = modern, ""
	res, _, err := a.ask(ctx, "server/discover", nil)
	if err != nil {
		return nil, err
	}
	for _, v := range res.Versions {
		if v == modern {
			return res, nil
		}
	}
	return nil, &askError{reason: whyBadAnswer, versions: true, text: fmt.Sprintf("the server speaks MCP %s, Buggregator %s and older", start(a.secrets.Text(strings.Join(res.Versions, ", ")), 200), modern)}
}

func (a *asker) initialize(ctx context.Context) (*result, error) {
	a.version, a.session = "", ""
	can := a.can
	if can == nil {
		can = struct{}{}
	}
	res, h, err := a.ask(ctx, "initialize", map[string]any{"protocolVersion": legacy, "capabilities": can, "clientInfo": askInfo})
	if err != nil {
		return nil, err
	}
	if res.Protocol == "" || res.Protocol >= modern {
		return nil, &askError{reason: whyBadAnswer, text: fmt.Sprintf("the server answered initialize with the protocol version «%s»", start(a.secrets.Text(res.Protocol), 40))}
	}
	a.version, a.session = res.Protocol, h.Get("Mcp-Session-Id")
	resp, err := a.send(ctx, http.MethodPost, a.headers(""), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), traceContext{})
	if err != nil {
		return nil, &askError{reason: whyNotReached, text: fmt.Sprintf("Buggregator got no answer from %s: %s", a.shown, secrets.Text(a.secrets.Text(reason(err))))}
	}
	resp.Body.Close()
	return res, nil
}

// close ends the session, if the server gave one.
func (a *asker) close() {
	if a.session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(a.m.stopped, endTime)
	defer cancel()
	if resp, err := a.send(ctx, http.MethodDelete, a.headers(""), nil, traceContext{}); err == nil {
		resp.Body.Close()
	}
}

// list asks for all pages of a list. The recorder puts them together and
// stores them, as it does with those an agent asks for.
func (a *asker) list(ctx context.Context, kind *listKind) error {
	params, seen := map[string]any{}, map[string]bool{}
	for range maxPages {
		res, _, err := a.ask(ctx, kind.method, params)
		if err != nil {
			return err
		}
		if kind.in(res) == nil {
			return &askError{reason: whyBadAnswer, text: fmt.Sprintf("the answer to %s has no list of %s", kind.method, kind.name)}
		}
		next := nextCursor(res.NextCursor, a.version)
		if next == "" {
			return nil
		}
		if seen[next] {
			break
		}
		seen[next] = true
		params = map[string]any{"cursor": res.NextCursor}
	}
	return &askError{reason: whyBadAnswer, text: fmt.Sprintf("the pages of %s do not end", kind.method)}
}

// credentials are the key headers of an agent's request and the address they
// were for.
type credentials struct {
	address string
	headers http.Header
}

// spoken is the version a server at an address took from Buggregator.
type spoken struct{ address, version string }

// remember keeps the key of a request the server took, in memory only, for
// what the person asks at the same address. Not with sign-in: one would act
// with the key of another.
func (m *Module) remember(s *server, address *url.URL, h http.Header) {
	if m.cfg.SignIn {
		return
	}
	keys := http.Header{}
	for name, v := range h {
		if secrets.Header(name) && headerRefused(name) == "" && name != "Idempotency-Key" {
			keys[name] = v
		}
	}
	if len(keys) == 0 {
		return
	}
	m.rec.mu.Lock()
	s.key = &credentials{address.String(), keys}
	m.rec.mu.Unlock()
}

// keyOf is the remembered key for the address the server has now. rec.mu is
// held.
func (s *server) keyOf() http.Header {
	if s.key == nil || s.url == nil || s.key.address != s.url.String() {
		return nil
	}
	return s.key.headers
}

var headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// headerRefused says why a header is not for the person to set, "" when it is.
func headerRefused(name string) string {
	n := http.CanonicalHeaderKey(name)
	switch {
	case !headerName.MatchString(name):
		return "is no name of a header"
	case strings.HasPrefix(n, "Content-"), strings.HasPrefix(n, "Accept"), strings.HasPrefix(n, "Mcp-"), strings.HasPrefix(n, "X-Buggregator-"), strings.HasPrefix(n, "Proxy-"),
		n == "Host", n == "User-Agent", n == "Connection", n == "Keep-Alive", n == "Te", n == "Trailer", n == "Transfer-Encoding", n == "Upgrade":
		return "is set by Buggregator"
	}
	return ""
}

// givenKey reads the headers of a request to the API. They are for that
// request only.
func givenKey(headers map[string]string) (http.Header, error) {
	h := http.Header{}
	for name, v := range headers {
		if why := headerRefused(name); why != "" {
			return nil, inputError(fmt.Sprintf("headers: %q %s", start(name, 100), why))
		}
		if strings.ContainsFunc(v, func(c rune) bool { return c < ' ' && c != '\t' || c == 0x7f }) {
			return nil, inputError(fmt.Sprintf("headers: the value of %s has a character a header cannot have", name))
		}
		h.Set(name, strings.TrimSpace(v))
	}
	return h, nil
}

// askable finds the server behind a row, or says why it cannot be asked.
func (m *Module) askable(row *serverRow) (s *server, why *askError) {
	m.rec.mu.Lock()
	defer m.rec.mu.Unlock()
	s = m.servers[row.Name]
	switch {
	case row.Transport == "stdio":
		return nil, &askError{reason: whyProgram, text: fmt.Sprintf("«%s» is a program: Buggregator never starts one, only an agent can ask it", row.Name)}
	case row.Transport == "sse":
		return nil, &askError{reason: whyOldSSE, text: fmt.Sprintf("«%s» speaks the old HTTP+SSE: Buggregator does not ask such a server itself, only an agent can", row.Name)}
	case s == nil || s.row.ID != row.ID:
		return nil, &askError{reason: whyNotConnected, text: fmt.Sprintf("«%s» has no address any more: add it again", row.Name)}
	case m.client == nil && s.mock == nil:
		return nil, &askError{reason: whyForwardOff, text: "asking MCP servers is off in Buggregator (mcp_debug.forward)"}
	}
	return s, nil
}

// refreshJSON tells a page whether it may offer a refresh.
func (m *Module) refreshJSON(row *serverRow) map[string]any {
	s, no := m.askable(row)
	if no != nil {
		return map[string]any{"can": false, "why_not": no.reason, "key": "none"}
	}
	key := "none"
	m.rec.mu.Lock()
	if s.keyOf() != nil {
		key = "in_memory"
	}
	m.rec.mu.Unlock()
	return map[string]any{"can": true, "why_not": nil, "key": key}
}

// refresh asks a server for its lists, as an agent would.
func (m *Module) refresh(r *http.Request) (any, error) {
	var in struct {
		Server  string            `json:"server"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&in); err != nil || in.Server == "" {
		return nil, inputError(`the body must be JSON: {"server": "<id>", "headers": {"Authorization": "Bearer …"}}, headers only when the server wants a key`)
	}
	key, err := givenKey(in.Headers)
	if err != nil {
		return nil, err
	}
	m.rec.queue.Flush()
	row, err := m.oneServer(r.Context(), in.Server)
	if err != nil {
		return nil, err
	}
	srv, no := m.askable(row)
	if no != nil {
		return nil, no
	}
	a := m.newAsker(srv, key)
	row.Target = a.shown

	before := map[*listKind]string{}
	for _, kind := range listKinds {
		if before[kind], err = m.currentHash(r.Context(), row, kind); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), askTime)
	defer cancel()
	defer context.AfterFunc(m.stopped, cancel)()
	failed, err := a.lists(ctx)
	m.rec.queue.Flush()
	if err != nil {
		a.forgetKey(err)
		return nil, err
	}

	lists := map[string]any{}
	for _, kind := range listKinds {
		if e := failed[kind]; e != nil {
			var code any
			if e.code != 0 {
				code = e.code
			}
			lists[kind.name] = map[string]any{"count": nil, "hash": nil, "changed": nil, "error": map[string]any{"code": code, "text": e.text}}
			continue
		}
		var hash string
		var count int
		if err := m.db.QueryRowContext(r.Context(), `SELECT hash, count FROM mcp_lists WHERE server_id = ? AND kind = ? AND target = ?
			ORDER BY last_seen DESC, rowid DESC LIMIT 1`, row.ID, kind.name, row.listTarget()).Scan(&hash, &count); err != nil {
			return nil, fmt.Errorf("the list of %s was read, but is not stored: %w", kind.name, err)
		}
		var changed any
		if before[kind] != "" {
			changed = before[kind] != hash
		}
		lists[kind.name] = map[string]any{"count": count, "hash": hash, "changed": changed, "error": nil}
	}
	card, err := m.server(r, row.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"server": card, "lists": lists}, nil
}

// lists reads all lists the server says it has. failed are those it has an
// error for; the others are read all the same.
func (a *asker) lists(ctx context.Context) (failed map[*listKind]*askError, err error) {
	defer a.close()
	has, err := a.connect(ctx)
	if err != nil {
		return nil, err
	}
	failed = map[*listKind]*askError{}
	for _, kind := range listKinds {
		if has[kind.name] == nil {
			a.link(http.Header{}, byUs).hasNone(kind)
			continue
		}
		err := a.list(ctx, kind)
		var e *askError
		if errors.As(err, &e) && e.reason == whyBadAnswer {
			failed[kind] = e
		} else if err != nil {
			return nil, err
		}
	}
	return failed, nil
}
