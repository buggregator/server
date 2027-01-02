package mcpdebug

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

// SignInEvent tells the pages that a sign-in went on.
const SignInEvent = "mcp.signin"

// Steps of a sign-in, in their order.
const (
	stepAsked       = "asked"         // the server answered 401
	stepAboutServer = "about_server"  // the agent read whom to ask for a token
	stepAboutSignIn = "about_sign_in" // and how
	stepRegister    = "register"
	stepBrowser     = "browser" // the browser went to the page of the sign-in server
	stepBack        = "back"    // and came back
	stepToken       = "token"
	stepCall        = "call" // the first request with the new token
)

var stepOrder = []string{stepAsked, stepAboutServer, stepAboutSignIn, stepRegister, stepBrowser, stepBack, stepToken, stepCall}

// Why a step failed. The text beside it says it in words.
const (
	stuckNotReached     = "not_reached"
	stuckNoDescription  = "no_description"   // the server says nothing of a sign-in
	stuckNoSignInServer = "no_sign_in"       // its sign-in server does not
	stuckWrongAddress   = "wrong_address"    // the server says it is somewhere else
	stuckWrongName      = "wrong_name"       // the sign-in server says it is another one
	stuckBadAddress     = "bad_address"      // an address that is none
	stuckNoRegistration = "no_registration"  // agents cannot register themselves
	stuckNoPKCE         = "no_pkce"          // the one-time code would not be protected
	stuckRefused        = "refused"          // the sign-in server said no, see its own error
	stuckDeclined       = "declined"         // the person said no
	stuckBackNotAllowed = "back_not_allowed" // the way back is no address of a program
	stuckBackNotKnown   = "back_not_known"   // or none the agent registered
	stuckClientNotKnown = "client_not_known" // the agent did not register through us
	stuckWrongRequest   = "wrong_request"    // of the agent
	stuckOtherServer    = "other_server"     // the answer came from another sign-in server
	stuckTooLate        = "too_late"
	stuckCodeNotKnown   = "code_not_known"
	stuckTokenNotTaken  = "token_not_taken" // the MCP server refuses the new token
	stuckOurFault       = "internal"
	stuckNotAllowed     = "not_allowed" // it takes the token, and refuses the call
	signInsKept         = 20            // per server
	signInTries         = 5             // to store one
	signInReadTogether  = time.Minute
	maxSaid             = 300
)

// signInRow is one sign-in.
type signInRow struct {
	id, server, project string
	kind, agent, client string
	browser             string   // User-Agent of who read and registered
	ways                []string // back, as it registered
	back                string   // the one it asked for
	nobody              bool     // of all agents that are not known here
	started, last       time.Time
	steps               []signInMark
	stored              bool
	waits, gone         bool // for the writer; cleared, it is not stored again
	tries               int  // that failed
}

func (r *signInRow) did(step string) bool {
	return slices.ContainsFunc(r.steps, func(x signInMark) bool { return x.Step == step })
}

// over: what comes next is another sign-in.
func (r *signInRow) over() bool {
	state := signInState(r.steps, r.last)
	return state == "done" || state == "failed"
}

// signInMark is a step as the API shows it.
type signInMark struct {
	Step       string         `json:"step"`
	State      string         `json:"state"` // ok or failed
	At         string         `json:"at"`
	DurationMs *int64         `json:"duration_ms"`
	HTTPStatus *int           `json:"http_status"` // of the real server
	Reason     *string        `json:"reason"`
	Text       *string        `json:"text"` // the reason in words
	Said       *string        `json:"said"` // the server's own error
	Facts      map[string]any `json:"facts"`
	Times      int            `json:"times"` // it was done, in a row
}

// signInNote is what a handler found out about its step.
type signInNote struct {
	client  string
	refresh bool
	status  int // of the real server, 0: it was not asked
	why     string
	text    string
	said    string
	scope   string
	token   string   // in memory only: to know the first call with it
	hide    []string // secrets beside those of the request
	state   string   // ours, of the sign-in that begins
	row     string   // id of the sign-in, when it is known
	back    string
	ways    []string // back, of a registration
	facts   map[string]any
	skip    bool
}

func (n *signInNote) fact(name string, v any) {
	if n.facts == nil {
		n.facts = map[string]any{}
	}
	n.facts[name] = v
}

func (n *signInNote) fail(why, text string) { n.why, n.text = why, text }

// refusedBy notes an error of the real sign-in server in its own words.
func (n *signInNote) refusedBy(a *signInAnswer, text string) {
	n.fail(stuckRefused, text)
	var e struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(a.body, &e) == nil {
		n.said = joined(e.Error, e.Description)
	}
	if n.said == "" {
		n.said = fmt.Sprintf("HTTP %d", a.status)
	}
}

func joined(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), ": ")
}

// heldAnswer keeps an answer until its step is recorded: the next one comes at
// once after it.
type heldAnswer struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (h *heldAnswer) WriteHeader(status int)      { h.status = status }
func (h *heldAnswer) Write(b []byte) (int, error) { return h.body.Write(b) }
func (h *heldAnswer) send() {
	h.ResponseWriter.WriteHeader(cmp.Or(h.status, http.StatusOK))
	_, _ = h.ResponseWriter.Write(h.body.Bytes())
}

// shownURL is an address a server gave, for a person.
func shownURL(address string) string { return start(secrets.URL(address), startLen) }

func shownName(name string) string {
	return start(secrets.Text(start(name, 10*startLen)), startLen)
}

// secretsOf are the secrets a request of a sign-in carries, to be found in what
// a server says of it.
func secretsOf(h http.Header, more []string, forms ...url.Values) []string {
	all := slices.Clone(more)
	for _, form := range forms {
		for _, name := range []string{"code", "code_verifier", "code_challenge", "state", "refresh_token", "client_secret", "client_assertion", "assertion", "access_token", "id_token", "password", "subject_token"} {
			all = append(all, form[name]...)
		}
	}
	for _, v := range h["Authorization"] {
		_, v, _ = strings.Cut(v, " ")
		v = strings.TrimSpace(v)
		all = append(all, v)
		if pair, err := base64.StdEncoding.DecodeString(v); err == nil { // of Basic, each part is encoded as in a form
			_, password, _ := strings.Cut(string(pair), ":")
			plain, _ := url.QueryUnescape(password)
			all = append(all, string(pair), password, plain)
		}
	}
	return slices.DeleteFunc(all, func(v string) bool { return v == "" })
}

var hexPairs = regexp.MustCompile(`%[0-9A-F]{2}`)

const leastBegin = 12 // characters by which a secret is known that the server cut

// unsaid is what a server says, without the secrets: the whole is searched
// before it is cut, else a half of one would stay.
func unsaid(said string, all []string) string {
	var ways []string
	for _, v := range all {
		for _, w := range []string{v, url.QueryEscape(v), url.PathEscape(v), html.EscapeString(v)} {
			ways = append(ways, w, hexPairs.ReplaceAllStringFunc(w, strings.ToLower))
		}
	}
	slices.SortFunc(ways, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	ways = slices.Compact(ways)
	said = secrets.NewKeys(ways).Text(said)
	for _, w := range ways {
		if len(w) < 2*leastBegin {
			continue
		}
		var out strings.Builder
		for {
			i := strings.Index(said, w[:leastBegin])
			if i < 0 {
				break
			}
			end := leastBegin
			for end < len(w) && i+end < len(said) && said[i+end] == w[end] {
				end++
			}
			out.WriteString(said[:i] + secrets.Mark)
			said = said[i+end:]
		}
		said = out.String() + said
	}
	return start(secrets.Text(start(said, 10*maxSaid)), maxSaid)
}

// recordSignIn adds a step to its sign-in. It waits for no database: the agent
// and the next step wait for it.
func (m *Module) recordSignIn(s *signInStep, step string, began time.Time, e *signInError) {
	n := &s.note
	if e != nil {
		n.fail(e.why, e.text)
	}
	if n.skip || n.why != "" && s.agent.Err() != nil { // it left: that is no fault of the server
		return
	}
	n.client = start(n.client, startLen) // it is kept
	reads := step == stepAboutServer || step == stepAboutSignIn
	// Any page can send the browser here with an id that is none.
	nobody := n.why == stuckClientNotKnown || n.client == "" && !reads && step != stepRegister
	if nobody {
		n.client = ""
	}
	// A server without a key needs no sign-in, and agents look for one all the same.
	asked, wasAsked := m.signs.askedOf(s.id)
	if n.why == stuckNoDescription && !wasAsked {
		return
	}
	now := time.Now()
	took := now.Sub(began).Milliseconds()
	mark := signInMark{Step: step, State: "ok", At: stamp(began), DurationMs: &took, Times: 1}
	if n.status > 0 {
		mark.HTTPStatus = &n.status
	}
	if n.why != "" {
		mark.State, mark.Reason, mark.Text = "failed", &n.why, &n.text
	}
	_ = s.r.ParseForm() // the query; the body is read already
	hide := secretsOf(s.r.Header, n.hide, s.r.Form, s.form)
	if n.said != "" && s.keep {
		said := unsaid(n.said, hide)
		mark.Said = &said
	}
	if step == stepBrowser && !nobody || step == stepToken && n.why == "" {
		n.fact("scope", nil)
		if n.scope != "" && s.keep {
			n.fact("scope", unsaid(n.scope, hide))
		}
	}
	if mark.Facts = n.facts; mark.Facts == nil {
		mark.Facts = map[string]any{}
	}

	if n.refresh && n.why == "" {
		m.rec.queue.Put(write{refreshed: &signInRefresh{s.id, s.project, n.client, now}}, 0, true)
		return
	}
	if !n.refresh {
		m.signs.went(s.address.String(), step, n.why)
	}
	m.signs.rows.Lock()
	defer m.signs.rows.Unlock()
	row := m.signs.rowOf(s, step, nobody, now)
	if row == nil {
		row = &signInRow{id: newID(), server: s.id, project: s.project, kind: "sign_in", nobody: nobody, browser: start(s.r.UserAgent(), startLen), started: began}
		if step != stepBrowser && step != stepBack { // else it is the browser's
			row.agent = shownName(s.r.UserAgent())
		}
		if n.refresh {
			row.kind = "refresh"
		} else if !nobody && wasAsked && !asked.used && now.Sub(asked.at) < signInReadTogether {
			m.signs.useAsked(s.id)
			status := http.StatusUnauthorized
			row.started = asked.at
			row.steps = []signInMark{{Step: stepAsked, State: "ok", At: stamp(asked.at), HTTPStatus: &status, Facts: map[string]any{"hint": asked.hint}, Times: 1}}
		}
		m.signs.list = append(m.signs.list, row)
		m.signs.list = slices.Delete(m.signs.list, 0, max(0, len(m.signs.list)-maxSignIns))
	}
	row.client, row.back = cmp.Or(n.client, row.client), cmp.Or(n.back, row.back)
	if n.ways != nil {
		row.ways = n.ways
	}
	if name, _ := n.facts["client_name"].(string); name != "" {
		row.agent = name
	}
	if n.state != "" {
		m.signs.belongs(n.state, row.id)
	}
	if n.token != "" {
		m.signs.watch(n.token, row.id, s.address.String())
	}
	// Agents that only read, and go on with what they have, are not shown.
	m.addStep(row, mark, now, !reads || n.why != "")
}

// rowOf finds the sign-in a step belongs to, nil for a new one. rows is held.
func (o *signIns) rowOf(s *signInStep, step string, nobody bool, now time.Time) *signInRow {
	o.list = slices.DeleteFunc(o.list, func(r *signInRow) bool { return now.Sub(r.last) > signInTime })
	kind := "sign_in"
	if s.note.refresh {
		kind = "refresh"
	}
	// newest is the newest of this server that fits.
	newest := func(fits func(*signInRow) bool) *signInRow {
		for _, r := range slices.Backward(o.list) {
			if r.server == s.id && r.kind == kind && r.nobody == nobody && fits(r) {
				return r
			}
		}
		return nil
	}
	mine := func(r *signInRow) bool { return r.client != "" && r.client == s.note.client }
	unowned := func(r *signInRow) bool { return r.client == "" && now.Sub(r.last) < signInReadTogether }
	switch {
	case nobody:
		return newest(func(*signInRow) bool { return true })
	case kind == "refresh":
		return newest(mine)
	case s.note.row != "":
		return newest(func(r *signInRow) bool { return r.id == s.note.row })
	case step == stepAboutServer || step == stepAboutSignIn || step == stepRegister:
		return newest(func(r *signInRow) bool { return unowned(r) && r.browser == start(s.r.UserAgent(), startLen) })
	case step != stepBrowser:
		return newest(func(r *signInRow) bool { return mine(r) && !r.over() })
	}
	// Two agents may have the same client id: the way back tells them apart.
	if r := newest(func(r *signInRow) bool {
		return mine(r) && !r.over() && !r.did(stepBrowser) && slices.ContainsFunc(r.ways, func(w string) bool { return sameBack(w, s.note.back) })
	}); r != nil {
		return r
	}
	if r := newest(func(r *signInRow) bool { // the page again
		return mine(r) && !r.over() && !r.did(stepBack) && r.back == s.note.back
	}); r != nil {
		return r
	}
	// An agent that registered long ago only read before. When several did,
	// nobody can tell which of them it is.
	var who []string
	for _, r := range o.list {
		if r.server == s.id && r.kind == kind && !r.nobody && unowned(r) && !r.over() && !slices.Contains(who, r.browser) {
			who = append(who, r.browser)
		}
	}
	if len(who) != 1 {
		return nil
	}
	return newest(func(r *signInRow) bool { return unowned(r) && !r.over() })
}

// belongs keeps with an open sign-in which one of the list it is.
func (o *signIns) belongs(state, row string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if v, ok := o.open[state]; ok {
		v.row = row
		o.open[state] = v
	}
}

// went notes how far sign-ins to a server get. A step that fails counts until
// it, or a later one, goes well.
func (o *signIns) went(address, step, why string) {
	at := slices.Index(stepOrder, step)
	o.mu.Lock()
	defer o.mu.Unlock()
	switch why {
	case "":
		if was, ok := o.broke[address]; ok && at >= was {
			delete(o.broke, address)
		}
	case stuckNotReached, stuckNoPKCE, stuckRefused, stuckOtherServer, stuckTokenNotTaken, stuckNotAllowed:
		if o.broke == nil {
			o.broke = map[string]int{}
		}
		o.broke[address] = at
	}
}

// addStep puts a step at the end, the same one again in the place of the last.
// rows is held.
func (m *Module) addStep(r *signInRow, mark signInMark, now time.Time, store bool) {
	if i := slices.IndexFunc(r.steps, func(x signInMark) bool { return x.Step == mark.Step }); i >= 0 {
		mark.Times += r.steps[i].Times
		r.steps = slices.Delete(r.steps, i, i+1)
	}
	r.steps = append(r.steps, mark)
	if now = now.Truncate(time.Millisecond); !now.After(m.signs.last) { // stored to the millisecond, and the order counts
		now = m.signs.last.Add(time.Millisecond)
	}
	r.last, m.signs.last = now, now
	if r.stored = r.stored || store; r.stored && !r.waits && !r.gone {
		r.waits = m.rec.queue.Put(write{signIn: r}, 0, true)
	}
}

// signInRefresh is a refresh that went well.
type signInRefresh struct {
	server, project, client string
	at                      time.Time
}

// storeSignIns writes the sign-ins of a batch as they are now. The writer calls it.
func (m *Module) storeSignIns(items []write) {
	type values struct {
		row   *signInRow
		marks []byte
		signInRow
	}
	var rows []values
	var refreshed []*signInRefresh
	m.signs.rows.Lock()
	for _, w := range items {
		if r := w.signIn; r != nil {
			if r.waits = false; !r.gone {
				rows = append(rows, values{r, marshal(r.steps), *r})
			}
		}
		if w.refreshed != nil {
			refreshed = append(refreshed, w.refreshed)
		}
	}
	m.signs.rows.Unlock()
	if len(rows)+len(refreshed) == 0 {
		return
	}
	ctx := context.Background()
	err := func() error {
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_signins (id, server_id, kind, agent, client_id, started_at, last_at, steps)
				SELECT ?, ?2, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM mcp_servers WHERE id = ?2)
				ON CONFLICT (id) DO UPDATE SET agent = excluded.agent, client_id = excluded.client_id, last_at = excluded.last_at, steps = excluded.steps`,
				r.id, r.server, r.kind, r.agent, r.client, r.started.UnixMilli(), r.last.UnixMilli(), string(r.marks)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_signins WHERE id IN (SELECT id FROM mcp_signins WHERE server_id = ? ORDER BY last_at DESC, id DESC LIMIT -1 OFFSET ?)`, r.server, signInsKept); err != nil {
				return err
			}
		}
		for _, r := range refreshed {
			if _, err := tx.ExecContext(ctx, `UPDATE mcp_signins SET refreshes = refreshes + 1, refreshed_at = ?1
				WHERE id = (SELECT id FROM mcp_signins WHERE server_id = ?2 AND client_id = ?3 AND kind = 'sign_in' ORDER BY started_at DESC, id DESC LIMIT 1)`,
				r.at.UnixMilli(), r.server, r.client); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	m.signs.rows.Lock()
	for _, r := range rows {
		if err == nil {
			r.row.tries = 0
		} else if r.row.tries++; r.row.tries < signInTries && !r.row.waits && !r.row.gone {
			r.row.waits = m.rec.queue.Put(write{signIn: r.row}, 0, true)
		}
	}
	m.signs.rows.Unlock()
	if err != nil {
		slog.Warn("mcp-debug: the steps of a sign-in are not stored", "err", err)
		return
	}
	type told struct{ project, server string }
	all := map[told]bool{}
	for _, r := range rows {
		all[told{r.project, r.server}] = true
	}
	for _, r := range refreshed {
		all[told{r.project, r.server}] = true
	}
	for t := range all {
		if m.broadcaster != nil {
			m.broadcaster.Broadcast("events.project."+t.project, SignInEvent, map[string]string{"server_id": t.server})
		}
	}
}

// forgetSignIns: what was cleared does not come back with the next step.
func (m *Module) forgetSignIns(project string) {
	m.signs.rows.Lock()
	defer m.signs.rows.Unlock()
	m.signs.list = slices.DeleteFunc(m.signs.list, func(r *signInRow) bool {
		r.gone = r.gone || project == "" || r.project == project
		return r.gone
	})
}

// signInAsked is the last 401 of a server.
type signInAsked struct {
	at   time.Time
	hint bool // it said where to read about the sign-in
	used bool // a sign-in began with it
}

func (o *signIns) useAsked(server string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a := o.asked[server]
	a.used = true
	o.asked[server] = a
}

func (o *signIns) askedOf(server string) (signInAsked, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a, ok := o.asked[server]
	return a, ok && time.Since(a.at) < signInTime
}

func (o *signIns) ask(server string, hint bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.asked == nil {
		o.asked = map[string]signInAsked{}
	}
	o.asked[server] = signInAsked{at: time.Now(), hint: hint}
}

type watched struct {
	row, address string // id of the sign-in, and of the server
	until        time.Time
}

// watch waits for the first call with a token.
func (o *signIns) watch(token, row, address string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, v := range o.tokens {
		if time.Now().After(v.until) {
			delete(o.tokens, k)
		}
	}
	if o.tokens == nil {
		o.tokens = map[[32]byte]watched{}
	}
	o.tokens[sha256.Sum256([]byte(token))] = watched{row, address, time.Now().Add(signInTime)}
}

func (o *signIns) watchedRow(h http.Header) watched {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.tokens) == 0 {
		return watched{}
	}
	_, token, _ := strings.Cut(h.Get("Authorization"), " ")
	key := sha256.Sum256([]byte(strings.TrimSpace(token)))
	w := o.tokens[key]
	delete(o.tokens, key)
	return w
}

var (
	challengeError = regexp.MustCompile(`(?i)\berror\s*=\s*"([^"]*)"`)
	challengeText  = regexp.MustCompile(`(?i)\berror_description\s*=\s*"([^"]*)"`)
)

// signInCall ends a sign-in with the first answer to its token. A server that
// fails says nothing of the token.
func (m *Module) signInCall(srv *server, h http.Header, began time.Time, resp *http.Response) {
	if resp.StatusCode >= http.StatusInternalServerError {
		return
	}
	w := m.signs.watchedRow(h)
	if w.row == "" {
		return
	}
	took := time.Since(began).Milliseconds()
	mark := signInMark{Step: stepCall, State: "ok", At: stamp(began), DurationMs: &took, HTTPStatus: &resp.StatusCode, Facts: map[string]any{}, Times: 1}
	var why, text string
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		why, text = stuckTokenNotTaken, "the MCP server does not take the token it was just given, often because the token is for another address"
	case http.StatusForbidden:
		why, text = stuckNotAllowed, "the MCP server refuses the call with this token, often because the sign-in gave it too few permissions (scope)"
	}
	m.signs.went(w.address, stepCall, why)
	if why != "" {
		mark.State, mark.Reason, mark.Text = "failed", &why, &text
		line := strings.Join(resp.Header["Www-Authenticate"], ", ")
		var said []string
		for _, re := range []*regexp.Regexp{challengeError, challengeText} {
			if found := re.FindStringSubmatch(line); found != nil {
				said = append(said, found[1])
			}
		}
		if v := joined(said...); v != "" && srv.keep {
			v = unsaid(v, secretsOf(h, nil))
			mark.Said = &v
		}
	}
	m.signs.rows.Lock()
	defer m.signs.rows.Unlock()
	if i := slices.IndexFunc(m.signs.list, func(r *signInRow) bool { return r.id == w.row }); i >= 0 {
		m.addStep(m.signs.list[i], mark, time.Now(), true)
	}
}

// listSignIns answers GET /api/mcp/servers/{id}/signins, the newest first.
func (m *Module) listSignIns(r *http.Request) (any, error) {
	id, err := m.serverID(r.Context(), r.PathValue("id"), strings.TrimSpace(r.URL.Query().Get("project")))
	if err != nil {
		return nil, err
	}
	rows, err := m.db.QueryContext(r.Context(), `SELECT id, kind, agent, started_at, last_at, steps, refreshes, refreshed_at FROM mcp_signins
		WHERE server_id = ? ORDER BY last_at DESC, id DESC LIMIT ?`, id, signInsKept)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []any{}
	for rows.Next() {
		var id, kind, agent, steps string
		var started, last, refreshes int64
		var refreshed sql.NullInt64
		if err := rows.Scan(&id, &kind, &agent, &started, &last, &steps, &refreshes, &refreshed); err != nil {
			return nil, err
		}
		var list []signInMark
		if err := json.Unmarshal([]byte(steps), &list); err != nil {
			return nil, err
		}
		var at any
		if refreshed.Valid {
			at = stamp(time.UnixMilli(refreshed.Int64))
		}
		data = append(data, map[string]any{"id": id, "kind": kind, "agent": orNull(agent), "state": signInState(list, time.UnixMilli(last)), "started_at": stamp(time.UnixMilli(started)),
			"last_at": stamp(time.UnixMilli(last)), "steps": list, "refreshes": refreshes, "refreshed_at": at})
	}
	return map[string]any{"data": data}, rows.Err()
}

// signInState is what the last step says.
func signInState(steps []signInMark, last time.Time) string {
	if len(steps) == 0 {
		return "stopped"
	}
	switch end := steps[len(steps)-1]; {
	case end.State == "failed":
		return "failed"
	case end.Step == stepToken || end.Step == stepCall:
		return "done"
	case time.Since(last) > signInTime:
		return "stopped"
	}
	return "open"
}

// signInWay is whether an agent can sign in to a server through us, as far as
// it is known since the start, and what the person can do about its 401.
func (m *Module) signInWay(name string) (way any, advice string) {
	const header = "give the agent a token as a header: Authorization: Bearer …"
	_, address, _ := m.find(name)
	if address == nil {
		return nil, "Get a key for it and " + header
	}
	m.signs.mu.Lock()
	why, known := m.signs.ways[address.String()]
	_, broke := m.signs.broke[address.String()]
	m.signs.mu.Unlock()
	switch {
	case broke && (!known || why == ""): // the descriptions are good, a sign-in was not
	case !known:
		return nil, "Sign in from the agent, through the browser, or " + header
	case why == "":
		return "works", "Sign in from the agent, through the browser, or " + header
	case why == stuckNoRegistration:
		return why, "A sign-in through the browser does not work through Buggregator here: the sign-in server does not let agents register themselves (GitHub is such a one). Get a token from the service and " + header
	case why == stuckNoDescription:
		return why, "It says nothing of a sign-in through the browser. Get a key for it and " + header
	}
	return "fails", "A sign-in through the browser fails, its steps say why. Until then " + header
}
