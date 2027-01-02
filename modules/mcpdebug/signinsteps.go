package mcpdebug

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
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
	signInsKept         = 20 // per server
	signInReadTogether  = time.Minute
	maxSaid             = 300
)

// signInRow is one sign-in.
type signInRow struct {
	id, server, project string
	kind, agent, client string
	browser             string // User-Agent of who read and registered
	started, last       time.Time
	steps               []signInMark
	stored              bool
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
	token   string // in memory only: to know the first call with it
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

// secretsOf are the secrets a request of a sign-in carries, to be found in what
// a server says of it.
func secretsOf(h http.Header, forms ...url.Values) *secrets.Keys {
	var all []string
	for _, form := range forms {
		for _, name := range []string{"code", "code_verifier", "code_challenge", "state", "refresh_token", "client_secret", "client_assertion", "assertion", "access_token", "id_token", "password", "subject_token"} {
			for _, v := range form[name] {
				if v != "" {
					all = append(all, v, url.QueryEscape(v))
				}
			}
		}
	}
	return secrets.NewKeys(all).With(keysIn(nil, http.Header{"Authorization": h["Authorization"]}))
}

// recordSignIn adds a step to its sign-in. It may fail, the sign-in goes on.
func (m *Module) recordSignIn(s *signInStep, step string, began time.Time, e *signInError) {
	n := &s.note
	if e != nil {
		n.fail(e.why, e.text)
	}
	if n.skip {
		return
	}
	n.client = start(n.client, startLen) // it is kept, also when nobody knows it
	// A server without a key needs no sign-in, and agents look for one all the same.
	asked, wasAsked := m.signs.askedOf(s.id)
	if n.why == stuckNoDescription && !wasAsked {
		return
	}
	now := time.Now()
	took := now.Sub(began).Milliseconds()
	mark := signInMark{Step: step, State: "ok", At: stamp(began), DurationMs: &took, Facts: n.facts, Times: 1}
	if mark.Facts == nil {
		mark.Facts = map[string]any{}
	}
	if n.status > 0 {
		mark.HTTPStatus = &n.status
	}
	if n.why != "" {
		mark.State, mark.Reason, mark.Text = "failed", &n.why, &n.text
	}
	if n.said != "" && s.keep {
		_ = s.r.ParseForm() // the query; the body is read already
		said := secrets.Text(secretsOf(s.r.Header, s.r.Form, s.form).Text(start(n.said, 10*maxSaid)))
		said = start(said, maxSaid)
		mark.Said = &said
	}

	if n.refresh && n.why == "" {
		m.saveRefresh(s, n.client)
		return
	}
	m.signs.rows.Lock()
	defer m.signs.rows.Unlock()
	row := m.signs.rowOf(s, step, now)
	if row == nil {
		row = &signInRow{id: newID(), server: s.id, project: s.project, kind: "sign_in", browser: start(s.r.UserAgent(), startLen), started: began}
		if step != stepBrowser && step != stepBack { // else it is the browser's
			row.agent = start(s.r.UserAgent(), startLen)
		}
		if n.refresh {
			row.kind = "refresh"
		} else if wasAsked && !asked.used && now.Sub(asked.at) < signInReadTogether {
			m.signs.useAsked(s.id)
			status := http.StatusUnauthorized
			row.started = asked.at
			row.steps = []signInMark{{Step: stepAsked, State: "ok", At: stamp(asked.at), HTTPStatus: &status, Facts: map[string]any{"hint": asked.hint}, Times: 1}}
		}
		m.signs.list = append(m.signs.list, row)
		m.signs.list = slices.Delete(m.signs.list, 0, max(0, len(m.signs.list)-maxSignIns))
	}
	row.client = cmp.Or(n.client, row.client)
	if name, _ := n.facts["client_name"].(string); name != "" {
		row.agent = name
	}
	if n.token != "" {
		m.signs.watch(n.token, row.id)
	}
	// Agents that only read, and go on with what they have, are not shown.
	m.addStep(row, mark, now, step != stepAboutServer && step != stepAboutSignIn || n.why != "")
}

// rowOf finds the sign-in a step belongs to: by the client id, before that by
// who reads. rows is held.
func (o *signIns) rowOf(s *signInStep, step string, now time.Time) *signInRow {
	o.list = slices.DeleteFunc(o.list, func(r *signInRow) bool { return now.Sub(r.last) > signInTime })
	kind := "sign_in"
	if s.note.refresh {
		kind = "refresh"
	}
	reads := step == stepAboutServer || step == stepAboutSignIn || step == stepRegister
	for _, r := range slices.Backward(o.list) {
		switch {
		case r.server != s.id || r.kind != kind:
		case !reads && r.client != "" && r.client == s.note.client:
			return r
		case r.client == "" && kind == "sign_in" && now.Sub(r.last) < signInReadTogether && (step == stepBrowser || reads && r.browser == start(s.r.UserAgent(), startLen)):
			return r
		}
	}
	return nil
}

// addStep puts a step at the end, the same one again in the place of the last.
// rows is held.
func (m *Module) addStep(r *signInRow, mark signInMark, now time.Time, store bool) {
	if i := slices.IndexFunc(r.steps, func(x signInMark) bool { return x.Step == mark.Step }); i >= 0 {
		mark.Times += r.steps[i].Times
		r.steps = slices.Delete(r.steps, i, i+1)
	}
	r.steps = append(r.steps, mark)
	r.last = now
	if r.stored = r.stored || store; !r.stored {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.saveSignIn(ctx, r); err != nil {
		slog.Warn("mcp-debug: a step of a sign-in is not stored", "err", err)
		return
	}
	m.tellSignIn(r.project, r.server)
}

func (m *Module) tellSignIn(project, server string) {
	if m.broadcaster != nil {
		m.broadcaster.Broadcast("events.project."+project, SignInEvent, map[string]string{"server_id": server})
	}
}

func (m *Module) saveSignIn(ctx context.Context, r *signInRow) error {
	if _, err := m.db.ExecContext(ctx, `INSERT INTO mcp_signins (id, server_id, kind, agent, client_id, started_at, last_at, steps)
		SELECT ?, ?2, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM mcp_servers WHERE id = ?2)
		ON CONFLICT (id) DO UPDATE SET agent = excluded.agent, client_id = excluded.client_id, last_at = excluded.last_at, steps = excluded.steps`,
		r.id, r.server, r.kind, r.agent, r.client, r.started.UnixMilli(), r.last.UnixMilli(), string(marshal(r.steps))); err != nil {
		return err
	}
	_, err := m.db.ExecContext(ctx, `DELETE FROM mcp_signins WHERE id IN (SELECT id FROM mcp_signins WHERE server_id = ? ORDER BY last_at DESC, id DESC LIMIT -1 OFFSET ?)`, r.server, signInsKept)
	return err
}

// saveRefresh counts a refresh that went well at the sign-in it goes on.
func (m *Module) saveRefresh(s *signInStep, client string) {
	res, err := m.db.ExecContext(s.r.Context(), `UPDATE mcp_signins SET refreshes = refreshes + 1, refreshed_at = ?1
		WHERE id = (SELECT id FROM mcp_signins WHERE server_id = ?2 AND client_id = ?3 AND kind = 'sign_in' ORDER BY started_at DESC, id DESC LIMIT 1)`,
		time.Now().UnixMilli(), s.id, client)
	if err != nil {
		slog.Warn("mcp-debug: a refresh of a token is not counted", "err", err)
		return
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		m.tellSignIn(s.project, s.id)
	}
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
	row   string
	until time.Time
}

// watch waits for the first call with a token.
func (o *signIns) watch(token, row string) {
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
	o.tokens[sha256.Sum256([]byte(token))] = watched{row, time.Now().Add(signInTime)}
}

func (o *signIns) watchedRow(h http.Header) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.tokens) == 0 {
		return ""
	}
	_, token, _ := strings.Cut(h.Get("Authorization"), " ")
	key := sha256.Sum256([]byte(strings.TrimSpace(token)))
	w := o.tokens[key]
	delete(o.tokens, key)
	return w.row
}

var (
	challengeError = regexp.MustCompile(`(?i)\berror\s*=\s*"([^"]*)"`)
	challengeText  = regexp.MustCompile(`(?i)\berror_description\s*=\s*"([^"]*)"`)
)

// signInCall ends a sign-in with the first answer to its token.
func (m *Module) signInCall(srv *server, h http.Header, began time.Time, resp *http.Response) {
	id := m.signs.watchedRow(h)
	if id == "" {
		return
	}
	took := time.Since(began).Milliseconds()
	mark := signInMark{Step: stepCall, State: "ok", At: stamp(began), DurationMs: &took, HTTPStatus: &resp.StatusCode, Facts: map[string]any{}, Times: 1}
	if resp.StatusCode == http.StatusUnauthorized {
		why, text := stuckTokenNotTaken, "the MCP server does not take the token it was just given, often because the token is for another address"
		mark.State, mark.Reason, mark.Text = "failed", &why, &text
		line := strings.Join(resp.Header["Www-Authenticate"], ", ")
		var said []string
		for _, re := range []*regexp.Regexp{challengeError, challengeText} {
			if found := re.FindStringSubmatch(line); found != nil {
				said = append(said, found[1])
			}
		}
		if v := joined(said...); v != "" && srv.keep {
			v = start(secrets.Text(secretsOf(h).Text(start(v, 10*maxSaid))), maxSaid)
			mark.Said = &v
		}
	}
	m.signs.rows.Lock()
	defer m.signs.rows.Unlock()
	if i := slices.IndexFunc(m.signs.list, func(r *signInRow) bool { return r.id == id }); i >= 0 {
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
	m.signs.mu.Unlock()
	switch {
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
