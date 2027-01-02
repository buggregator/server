package mcpdebug

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sign-in through the browser (OAuth 2.1, as MCP has it). A token is for one
// address, and the agent knows ours instead of the server's. So Buggregator
// answers the agent as the sign-in server of /mcp/{name} and passes each step on
// to the real one, with the real addresses in it; the browser comes back through
// us too. Codes, tokens and client secrets are in memory for that long only:
// never write them to a table, a log or an error.

const (
	signInPath = "/_auth"
	// What agents read before they sign in (RFC 9728, RFC 8414, OpenID).
	aboutServerPath = "/.well-known/oauth-protected-resource"
	aboutSignInPath = "/.well-known/oauth-authorization-server"
	openIDPath      = "/.well-known/openid-configuration"

	signInTime    = 10 * time.Minute // for the person in the browser, and for the code after
	signInKept    = time.Minute      // what a server says of its sign-in
	signInWait    = 30 * time.Second // for an answer of the real sign-in server
	maxSignInBody = 1 << 20
	maxSignIns    = 1000 // open at a time, with the codes that wait
	maxClients    = 500  // kept of a sign-in server, the newest
	maxWaysBack   = 100  // of one client id, the newest
	maxSignInText = 8 << 10
)

// signIns is what is known of sign-ins that go on.
type signIns struct {
	mu    sync.Mutex
	hints map[string]string       // by address of the server: where its last 401 says to read about it
	known map[string]*realSignIn  // by address of the server
	open  map[string]signInOpen   // by the state we gave the real sign-in server
	codes map[[32]byte]signInOpen // by hash of the code

	asked  map[string]signInAsked // by id of the server
	ways   map[string]string      // by address of the server: why a sign-in cannot work, "" when it can
	tokens map[[32]byte]watched   // by hash of a token nobody has used yet
	broke  map[string]int         // by address of the server: the step where the last sign-in failed, see stepOrder
	rows   sync.Mutex             // of list; before mu
	list   []*signInRow           // that go on
	last   time.Time              // step of all

	registering sync.Mutex // one client is stored at a time
}

// signInOpen is a sign-in the person has open in the browser, then its code.
type signInOpen struct {
	server, client, issuer string
	callback               string // ours, as it is registered
	back                   string // address of the agent
	state                  string // of the agent
	as                     string // our name as a sign-in server, for the agent
	row                    string // id of its signInRow
	until                  time.Time
}

// realSignIn is the sign-in of an MCP server, as it and its sign-in server say.
type realSignIn struct {
	resource string // what tokens are for, "" when the server does not say
	about    map[string]json.RawMessage
	signInServer
	all  map[string]json.RawMessage
	read time.Time
}

type signInServer struct {
	Issuer    string `json:"issuer"`
	Authorize string `json:"authorization_endpoint"`
	Token     string `json:"token_endpoint"`
	Register  string `json:"registration_endpoint"`
	SaysIss   bool   `json:"authorization_response_iss_parameter_supported"`
}

// signInError is an answer of our own to an agent or a browser. The text has no
// code, token or secret.
type signInError struct {
	status     int
	code, text string
	why        string // as in the steps
}

func (e *signInError) Error() string { return e.text }

// signInStep is one request of a sign-in.
type signInStep struct {
	r       *http.Request
	id      string          // of the server
	agent   context.Context // done: nobody waits for the answer
	project string          // of the server
	keep    bool            // what servers say, not only the names
	address *url.URL        // of the server
	own     string          // address of the server at Buggregator
	form    url.Values
	note    signInNote
}

func (m *Module) registerSignIn(mux *http.ServeMux) {
	about := "/mcp/{name}"
	mux.HandleFunc("GET "+aboutServerPath+about, m.signInStep(stepAboutServer, m.aboutServer))
	for _, path := range []string{aboutSignInPath + about + signInPath, openIDPath + about + signInPath, about + signInPath + openIDPath} {
		mux.HandleFunc("GET "+path, m.signInStep(stepAboutSignIn, m.aboutSignIn))
	}
	mux.HandleFunc("POST "+about+signInPath+"/register", m.signInStep(stepRegister, m.signInRegister))
	mux.HandleFunc("GET "+about+signInPath+"/authorize", m.signInPage(stepBrowser, m.signInAuthorize))
	mux.HandleFunc("GET "+about+signInPath+"/callback", m.signInPage(stepBack, m.signInCallback))
	mux.HandleFunc("POST "+about+signInPath+"/token", m.signInStep(stepToken, m.signInToken))
}

// signInStep answers an agent.
func (m *Module) signInStep(name string, step func(http.ResponseWriter, *signInStep) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if e := m.signIn(w, r, name, step); e != nil {
			signInJSON(w, e.status, map[string]any{"error": e.code, "error_description": e.text})
		}
	}
}

// signInPage answers the browser of the person.
func (m *Module) signInPage(name string, step func(http.ResponseWriter, *signInStep) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if e := m.signIn(w, r, name, step); e != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(e.status)
			_, _ = io.WriteString(w, "Buggregator cannot go on with this sign-in: "+e.text+"\n")
		}
	}
}

func (m *Module) signIn(w http.ResponseWriter, r *http.Request, kind string, step func(http.ResponseWriter, *signInStep) error) *signInError {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer") // the address has the code
	h.Set("X-Content-Type-Options", "nosniff")
	name := r.PathValue("name")
	srv, address, _ := m.find(name)
	switch {
	case srv == nil:
		return &signInError{http.StatusNotFound, "not_found", fmt.Sprintf("Buggregator knows no MCP server «%s»", name), stuckOurFault}
	case m.client == nil:
		return &signInError{http.StatusForbidden, "access_denied", "passing on to MCP servers is off in Buggregator (mcp_debug.forward)", stuckOurFault}
	case len(r.Host) > 300:
		return &signInError{http.StatusBadRequest, "invalid_request", "the name of this host is too long", stuckWrongRequest}
	case strings.Contains(strings.Join(r.Header.Values(loopHeader), ","), m.instance):
		return &signInError{http.StatusLoopDetected, "server_error", fmt.Sprintf("the address of the MCP server «%s» leads back to Buggregator", name), stuckOurFault}
	}
	agent := r.Context()
	ctx, cancel := context.WithTimeout(agent, signInWait)
	defer cancel()
	defer context.AfterFunc(m.stopped, cancel)()
	r = r.WithContext(ctx)
	r.Body = http.MaxBytesReader(w, r.Body, maxSignInBody)

	m.rec.mu.Lock()
	s := &signInStep{r: r, agent: agent, id: srv.row.ID, project: srv.row.Project, keep: srv.keep, address: address, own: baseURL(r) + name}
	m.rec.mu.Unlock()
	began, held := time.Now(), &heldAnswer{ResponseWriter: w}
	err := step(held, s)
	var e *signInError
	if err != nil && !errors.As(err, &e) {
		e = &signInError{http.StatusInternalServerError, "server_error", reason(err), stuckOurFault}
	}
	safely(func() { m.recordSignIn(s, kind, began, e) })
	if e == nil {
		held.send()
	}
	return e
}

func signInJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(marshal(v))
}

// aboutServer says whom the agent asks for a token: us.
func (m *Module) aboutServer(w http.ResponseWriter, s *signInStep) error {
	real, err := m.realSignIn(s, true)
	if err != nil {
		return err
	}
	out := only(real.about, "scopes_supported", "bearer_methods_supported", "resource_name", "resource_documentation", "resource_policy_uri", "resource_tos_uri")
	s.note.fact("resource", orNull(shownURL(real.resource)))
	s.note.fact("sign_in_server", shownURL(real.Issuer))
	out["resource"], out["authorization_servers"] = s.own, []string{s.own + signInPath}
	signInJSON(w, http.StatusOK, out)
	return nil
}

// aboutSignIn is what the real sign-in server says of itself, as far as it is
// true for us. Left out are other ways in, which would go around the callback,
// and client ids that are addresses: for those the agent does not register.
func (m *Module) aboutSignIn(w http.ResponseWriter, s *signInStep) error {
	real, err := m.realSignIn(s, false)
	if err != nil {
		return err
	}
	own := s.own + signInPath
	out := only(real.all, "scopes_supported", "response_types_supported", "grant_types_supported", "code_challenge_methods_supported",
		"revocation_endpoint", "revocation_endpoint_auth_methods_supported", "service_documentation", "op_policy_uri", "op_tos_uri")
	out["issuer"], out["authorization_endpoint"], out["token_endpoint"] = own, own+"/authorize", own+"/token"
	out["authorization_response_iss_parameter_supported"] = true
	if real.Register != "" {
		out["registration_endpoint"] = own + "/register"
	}
	s.note.fact("sign_in_server", shownURL(real.Issuer))
	var codes []string
	_ = json.Unmarshal(real.all["code_challenge_methods_supported"], &codes)
	switch { // the agent reads it and goes no further
	case real.Register == "":
		s.note.fail(stuckNoRegistration, noRegistration)
	case !slices.Contains(codes, "S256"):
		s.note.fail(stuckNoPKCE, "the sign-in server does not say that it protects one-time codes (code_challenge_methods_supported with S256): agents refuse to go on")
	}
	// The others sign the address of the token endpoint, which is ours here.
	var methods []string
	if json.Unmarshal(real.all["token_endpoint_auth_methods_supported"], &methods) == nil {
		out["token_endpoint_auth_methods_supported"] = slices.DeleteFunc(methods, func(s string) bool {
			return s != "none" && s != "client_secret_basic" && s != "client_secret_post"
		})
	}
	signInJSON(w, http.StatusOK, out)
	return nil
}

func only(all map[string]json.RawMessage, names ...string) map[string]any {
	out := map[string]any{}
	for _, name := range names {
		if v := all[name]; v != nil {
			out[name] = v
		}
	}
	return out
}

// signInRegister registers the agent at the real sign-in server, with our
// callback as the way back.
func (m *Module) signInRegister(w http.ResponseWriter, s *signInStep) error {
	body, err := s.body()
	if err != nil {
		return err
	}
	var in map[string]json.RawMessage
	var back []string
	if json.Unmarshal(body, &in) != nil || json.Unmarshal(in["redirect_uris"], &back) != nil || len(back) == 0 {
		return &signInError{http.StatusBadRequest, "invalid_client_metadata", "the registration must be JSON with redirect_uris, the addresses the browser comes back to", stuckWrongRequest}
	}
	var name string
	_ = json.Unmarshal(in["client_name"], &name)
	s.note.fact("client_name", shownName(name))
	if len(in["redirect_uris"]) > maxSignInText {
		return &signInError{http.StatusBadRequest, "invalid_redirect_uri", "the addresses the browser comes back to are too long", stuckWrongRequest}
	}
	for _, address := range back {
		if m.atUs(s.r, address) {
			return &signInError{http.StatusBadRequest, "invalid_redirect_uri", backAtUs, stuckBackNotAllowed}
		}
		if !backAllowed(address) {
			return &signInError{http.StatusBadRequest, "invalid_redirect_uri", "Buggregator sends a browser back only to this machine (http://127.0.0.1, http://localhost) or to an app (cursor://…), and the agent asks for another address", stuckBackNotAllowed}
		}
	}
	real, err := m.realSignIn(s, false)
	if err != nil {
		return err
	}
	if real.Register == "" {
		return &signInError{http.StatusBadRequest, "invalid_client_metadata", noRegistration, stuckNoRegistration}
	}
	callback := s.own + signInPath + "/callback"
	in["redirect_uris"] = marshal([]string{callback})
	got, err := m.askSignIn(s, http.MethodPost, real.Register, "application/json", marshal(in), s.r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	var out map[string]json.RawMessage
	var id string
	if got.status/100 != 2 || json.Unmarshal(got.body, &out) != nil || json.Unmarshal(out["client_id"], &id) != nil || id == "" {
		s.note.status = got.status
		s.note.refusedBy(got, "the sign-in server did not register the agent")
		got.pass(w)
		return nil
	}
	s.note.status, s.note.client, s.note.ways = got.status, id, back
	if err := m.keepSignInClient(s, id, real.Issuer, callback, back); err != nil {
		return err
	}
	out["redirect_uris"] = marshal(back)
	// With these the agent would change its registration behind our back.
	delete(out, "registration_access_token")
	delete(out, "registration_client_uri")
	signInJSON(w, got.status, out)
	return nil
}

// keepSignInClient stores where the codes of a client may go. A sign-in server
// may give all agents the same id: then each keeps its way back.
func (m *Module) keepSignInClient(s *signInStep, id, issuer, callback string, back []string) error {
	m.signs.registering.Lock()
	defer m.signs.registering.Unlock()
	old, err := m.signInClient(s, id, issuer)
	var e *signInError
	if err != nil && !errors.As(err, &e) {
		return err
	}
	all := append(slices.DeleteFunc(old.back, func(b string) bool { return slices.Contains(back, b) }), back...)
	all = all[max(0, len(all)-maxWaysBack):]
	if _, err := m.db.ExecContext(s.r.Context(), `INSERT OR REPLACE INTO mcp_signin_clients (server_id, client_id, issuer, redirect_uris, callback, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		s.id, id, issuer, string(marshal(all)), callback, time.Now().UnixMilli()); err != nil {
		return err
	}
	// Each sign-in server has its own: a new one cannot push out the clients of
	// the old one, which say that its refresh tokens are not for the new one.
	_, err = m.db.ExecContext(s.r.Context(), `DELETE FROM mcp_signin_clients WHERE server_id = ?1 AND issuer = ?2 AND rowid NOT IN
		(SELECT rowid FROM mcp_signin_clients WHERE server_id = ?1 AND issuer = ?2 ORDER BY created_at DESC, rowid DESC LIMIT ?3)`, s.id, issuer, maxClients)
	return err
}

const noRegistration = "the sign-in server of this MCP server does not let agents register themselves, so a sign-in does not work through Buggregator: give the agent a token as a header (Authorization: Bearer …)"

// appSchemes open a program. Others can be taken by a site (mailto, web+…) or
// are the browser's own; the name of a domain turned round (com.example.app) is
// neither.
var appSchemes = []string{"cursor", "cursor-nightly", "vscode", "vscode-insiders", "vscodium", "windsurf", "zed", "claude", "raycast", "warp"}

// backAllowed: a code goes to a program of the person only. The consent page
// names our callback, so the person would not see that it goes on to a site.
func backAllowed(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme == "" || strings.Contains(address, "#") || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "http", "https":
		// The page of VS Code that opens the editor.
		if u.Scheme == "https" && u.Path == "/redirect" && (u.Host == "vscode.dev" || u.Host == "insiders.vscode.dev") {
			return true
		}
		return loopback(u.Hostname())
	}
	return slices.Contains(appSchemes, u.Scheme) || strings.Contains(u.Scheme, ".")
}

const backAtUs = "the agent asks for an address of Buggregator itself as the way back: the one-time code would be stored there"

// atUs reports whether an address of this machine is one where Buggregator
// listens: a code would come into an event, or go on to another MCP server. A
// port that Docker gives another number outside is known only for the page itself.
func (m *Module) atUs(r *http.Request, address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || !loopback(u.Hostname()) {
		return false
	}
	port, err := strconv.Atoi(cmp.Or(u.Port(), map[string]string{"http": "80", "https": "443"}[u.Scheme]))
	if err != nil {
		return true
	}
	if at, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && at.Port == port {
		return true
	}
	if _, own, err := net.SplitHostPort(r.Host); err != nil {
		if port == 80 || port == 443 {
			return true
		}
	} else if n, err := strconv.Atoi(own); err != nil || n == port {
		return true
	}
	return m.ownPort != nil && m.ownPort(port)
}

// SetOwnPort tells which ports Buggregator listens on besides the main one.
func (m *Module) SetOwnPort(own func(port int) bool) { m.ownPort = own }

// repeated is a parameter that is there more than once: the real server might take
// another one than the one that was checked. OAuth allows none but resource.
func repeated(q url.Values) error {
	for name, values := range q {
		if len(values) > 1 && name != "resource" {
			return &signInError{http.StatusBadRequest, "invalid_request", "a parameter is there twice", stuckWrongRequest}
		}
	}
	return nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// sameBack: a program takes any free port of this machine (RFC 8252), all else
// must be as it is registered.
func sameBack(registered, asked string) bool {
	if registered == asked {
		return true
	}
	a, errA := url.Parse(registered)
	b, errB := url.Parse(asked)
	if errA != nil || errB != nil || a.Scheme != "http" || !loopback(a.Hostname()) || !backAllowed(asked) {
		return false
	}
	a.Host, b.Host = a.Hostname(), b.Hostname()
	return a.String() == b.String()
}

// signInAuthorize sends the browser on to the page where the person agrees.
func (m *Module) signInAuthorize(w http.ResponseWriter, s *signInStep) error {
	q, err := url.ParseQuery(s.r.URL.RawQuery)
	if err != nil {
		return &signInError{http.StatusBadRequest, "invalid_request", "the address cannot be read", stuckWrongRequest}
	}
	client, back := q.Get("client_id"), q.Get("redirect_uri")
	s.note.scope, s.note.back = q.Get("scope"), back
	if err := m.noteClient(s, client); err != nil {
		return err
	}
	if err := repeated(q); err != nil {
		return err
	}
	real, err := m.realSignIn(s, false)
	if err != nil {
		return err
	}
	known, err := m.signInClient(s, client, real.Issuer)
	switch {
	case err != nil:
		return err
	case m.atUs(s.r, back):
		return &signInError{http.StatusBadRequest, "invalid_request", backAtUs, stuckBackNotAllowed}
	case len(client)+len(back)+len(q.Get("state")) > maxSignInText:
		return &signInError{http.StatusBadRequest, "invalid_request", "the address is too long", stuckWrongRequest}
	case !slices.ContainsFunc(known.back, func(r string) bool { return sameBack(r, back) }):
		return &signInError{http.StatusBadRequest, "invalid_request", "the agent asks to be sent back to an address it did not register", stuckBackNotKnown}
	case q.Get("response_type") != "code":
		return &signInError{http.StatusBadRequest, "unsupported_response_type", "the agent asks for something else than a one-time code (response_type=code)", stuckWrongRequest}
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		return &signInError{http.StatusBadRequest, "invalid_request", "the agent does not protect the one-time code (PKCE with S256), which MCP wants", stuckNoPKCE}
	}
	to, err := url.Parse(real.Authorize)
	if err != nil {
		return err
	}
	state := rand.Text()
	s.note.state = state
	if !m.signs.begin(state, signInOpen{server: s.id, client: client, issuer: real.Issuer, callback: known.callback, back: back, state: q.Get("state"), as: s.own + signInPath}) {
		return &signInError{http.StatusServiceUnavailable, "temporarily_unavailable", "too many sign-ins are open: try again in ten minutes", stuckOurFault}
	}
	for _, name := range []string{"response_mode", "request", "request_uri"} { // they would go around the callback
		q.Del(name)
	}
	q.Set("client_id", client)
	q.Set("response_type", "code")
	q.Set("redirect_uri", known.callback)
	q.Set("state", state)
	real.setResource(q)
	all := to.Query()
	for name, values := range q {
		all[name] = values
	}
	to.RawQuery = all.Encode()
	redirect(w, to.String())
	return nil
}

// signInCallback gives the one-time code to the agent that began the sign-in,
// once.
func (m *Module) signInCallback(w http.ResponseWriter, s *signInStep) error {
	q := s.r.URL.Query()
	o, ok := m.signs.finish(q.Get("state"), s.id)
	s.note.client, s.note.row, s.note.skip, s.note.hide = o.client, o.row, o.client == "", []string{o.state}
	if !ok {
		return &signInError{http.StatusBadRequest, "invalid_request", "it is not known here, was used already or is older than ten minutes. Start it again in the agent", stuckTooLate}
	}
	// Again: only here it is certainly the browser that says how it reaches us.
	if m.atUs(s.r, o.back) {
		return &signInError{http.StatusBadRequest, "invalid_request", backAtUs, stuckBackNotAllowed}
	}
	real, err := m.realSignIn(s, false)
	if err != nil {
		return err
	}
	out := url.Values{"iss": {o.as}}
	if o.state != "" {
		out.Set("state", o.state)
	}
	iss, code := q.Get("iss"), q.Get("code")
	switch {
	case real.Issuer != o.issuer || q.Has("iss") && iss != real.Issuer || real.SaysIss && !q.Has("iss"):
		// An answer of another sign-in server than the one that was asked.
		s.note.fail(stuckOtherServer, "the answer came from another sign-in server than "+shownURL(o.issuer))
		out.Set("error", "server_error")
		out.Set("error_description", s.note.text)
	case q.Get("error") != "":
		s.note.fail(stuckRefused, "the sign-in server sent the browser back with an error")
		if q.Get("error") == "access_denied" {
			s.note.fail(stuckDeclined, "the person, or the sign-in server for them, said no")
		}
		s.note.said = joined(q.Get("error"), q.Get("error_description"))
		for _, name := range []string{"error", "error_description", "error_uri"} {
			if v := q.Get(name); v != "" {
				out.Set(name, v)
			}
		}
	case code == "":
		s.note.fail(stuckRefused, "the sign-in server sent neither a code nor an error")
		out.Set("error", "server_error")
		out.Set("error_description", s.note.text)
	default:
		out.Set("code", code)
		m.signs.keepCode(code, o)
	}
	to, err := url.Parse(o.back)
	if err != nil {
		return err
	}
	to.RawQuery = strings.TrimPrefix(to.RawQuery+"&"+out.Encode(), "&")
	redirect(w, to.String())
	return nil
}

// redirect has no page with the address in it, as http.Redirect has.
func redirect(w http.ResponseWriter, to string) {
	w.Header().Set("Location", to)
	w.WriteHeader(http.StatusFound)
}

// signInToken changes a code or a refresh token for a token.
func (m *Module) signInToken(w http.ResponseWriter, s *signInStep) error {
	body, err := s.body()
	if err != nil {
		return err
	}
	q, err := url.ParseQuery(string(body))
	if err != nil {
		return &signInError{http.StatusBadRequest, "invalid_request", "the request is no form", stuckWrongRequest}
	}
	client := q.Get("client_id")
	if user, _, ok := s.r.BasicAuth(); ok && client == "" {
		if client, err = url.QueryUnescape(user); err != nil {
			client = user
		}
	}
	s.form, s.note.refresh = q, q.Get("grant_type") == "refresh_token"
	if err := m.noteClient(s, client); err != nil {
		return err
	}
	if err := repeated(q); err != nil {
		return err
	}
	real, err := m.realSignIn(s, false)
	if err != nil {
		return err
	}
	// Also for a refresh token: it goes only to the sign-in server it is from.
	known, err := m.signInClient(s, client, real.Issuer)
	if err != nil {
		return err
	}
	if q.Get("grant_type") != "authorization_code" {
		if known.elsewhere {
			return errClientNotKnown // nobody can tell which of the two gave the token
		}
		q.Del("code")
	} else {
		o, ok := m.signs.takeCode(q.Get("code"))
		if !ok || o.server != s.id || o.client != client || o.issuer != real.Issuer || q.Has("redirect_uri") && q.Get("redirect_uri") != o.back {
			return &signInError{http.StatusBadRequest, "invalid_grant", "this one-time code did not come through Buggregator for this agent and address, was used already or is older than ten minutes: sign in again", stuckCodeNotKnown}
		}
		s.note.row = o.row
		q.Set("redirect_uri", o.callback)
	}
	real.setResource(q)
	got, err := m.askSignIn(s, http.MethodPost, real.Token, "application/x-www-form-urlencoded", []byte(q.Encode()), s.r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	s.note.status = got.status
	var token struct {
		Access  string `json:"access_token"`
		Type    string `json:"token_type"`
		Scope   string `json:"scope"`
		Refresh string `json:"refresh_token"`
		Expires any    `json:"expires_in"`
	}
	if err := json.Unmarshal(got.body, &token); got.status/100 != 2 || err != nil || token.Access == "" {
		s.note.refusedBy(got, "the sign-in server gave no token")
	} else {
		if !s.note.refresh {
			s.note.token = token.Access
		}
		expires, _ := token.Expires.(float64)
		s.note.fact("expires_in", expires)
		if expires == 0 {
			s.note.fact("expires_in", nil)
		}
		s.note.scope, s.note.hide = token.Scope, []string{token.Access, token.Refresh}
		s.note.fact("refresh_token", token.Refresh != "") // whether there is one
	}
	got.pass(w)
	return nil
}

// signInClient is what is stored of an agent.
type signInClient struct {
	back      []string // where it may be sent back
	callback  string   // ours, as it is registered
	elsewhere bool     // another sign-in server of this server gave out the same id
}

var errClientNotKnown = &signInError{http.StatusBadRequest, "invalid_client", "the agent did not register through Buggregator: let it forget this sign-in and sign in again. A client id of your own does not work here", stuckClientNotKnown}

// noteClient says whose step it is before anything can fail: an id that is not
// registered here, with any sign-in server, is a stranger's and is not noted.
func (m *Module) noteClient(s *signInStep, client string) error {
	var known bool
	err := m.db.QueryRowContext(s.r.Context(), `SELECT EXISTS (SELECT 1 FROM mcp_signin_clients WHERE server_id = ? AND client_id = ?)`, s.id, client).Scan(&known)
	if known {
		s.note.client = client
	}
	return err
}

func (m *Module) signInClient(s *signInStep, client, issuer string) (c signInClient, err error) {
	var list string
	err = m.db.QueryRowContext(s.r.Context(), `SELECT redirect_uris, callback, EXISTS (SELECT 1 FROM mcp_signin_clients WHERE server_id = ?1 AND client_id = ?2 AND issuer != ?3)
		FROM mcp_signin_clients WHERE server_id = ?1 AND client_id = ?2 AND issuer = ?3`, s.id, client, issuer).Scan(&list, &c.callback, &c.elsewhere)
	if errors.Is(err, sql.ErrNoRows) {
		return c, errClientNotKnown
	}
	if err == nil {
		err = json.Unmarshal([]byte(list), &c.back)
	}
	return c, err
}

// setResource puts the real address in the place of ours.
func (real *realSignIn) setResource(q url.Values) {
	switch {
	case !q.Has("resource"):
	case real.resource == "":
		q.Del("resource")
	default:
		q.Set("resource", real.resource)
	}
}

func (o *signIns) begin(state string, s signInOpen) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, v := range o.open {
		if time.Now().After(v.until) {
			delete(o.open, k)
		}
	}
	for k, v := range o.codes {
		if time.Now().After(v.until) {
			delete(o.codes, k)
		}
	}
	if len(o.open)+len(o.codes) >= maxSignIns {
		return false
	}
	if o.open == nil {
		o.open = map[string]signInOpen{}
	}
	s.until = time.Now().Add(signInTime)
	o.open[state] = s
	return true
}

func (o *signIns) finish(state, server string) (signInOpen, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s, ok := o.open[state]
	if !ok || s.server != server {
		return signInOpen{}, false
	}
	delete(o.open, state)
	return s, time.Now().Before(s.until)
}

func (o *signIns) keepCode(code string, s signInOpen) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.codes == nil {
		o.codes = map[[32]byte]signInOpen{}
	}
	s.until = time.Now().Add(signInTime)
	o.codes[sha256.Sum256([]byte(code))] = s
}

func (o *signIns) takeCode(code string) (signInOpen, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := sha256.Sum256([]byte(code))
	s, ok := o.codes[key]
	delete(o.codes, key)
	return s, ok && time.Now().Before(s.until)
}

var hintAddress = regexp.MustCompile(`(?i)(\bresource_metadata\s*=\s*)("[^"]*"|[^\s,"]+)`)

// ownHint changes where a 401 says to read about the sign-in: to our address.
// The real one is kept for the steps that come.
func (m *Module) ownHint(h http.Header, address *url.URL, own string) {
	u, err := url.Parse(own)
	if err != nil {
		return
	}
	lines := slices.Clone(h["Www-Authenticate"])
	m.keepHint(lines, address)
	ours := u.Scheme + "://" + u.Host + aboutServerPath + u.Path
	for i, line := range lines {
		found := hintAddress.FindStringSubmatch(line)
		if found == nil {
			continue
		}
		lines[i] = hintAddress.ReplaceAllLiteralString(line, found[1]+`"`+ours+`"`)
	}
	if lines != nil {
		h["Www-Authenticate"] = lines
	}
}

// keepHint keeps where a 401 says to read about the sign-in, "" when nowhere.
func (m *Module) keepHint(lines []string, address *url.URL) string {
	for _, line := range lines {
		found := hintAddress.FindStringSubmatch(line)
		if found == nil {
			continue
		}
		real, err := address.Parse(strings.Trim(found[2], `"`))
		if err != nil || !isWeb(real) {
			continue
		}
		m.signs.mu.Lock()
		defer m.signs.mu.Unlock()
		if m.signs.hints == nil {
			m.signs.hints = map[string]string{}
		}
		m.signs.hints[address.String()] = real.String()
		return real.String()
	}
	return ""
}

// askHint asks the server without a key, for its 401: after a restart no agent
// may have got one yet. A ping opens no session.
func (m *Module) askHint(s *signInStep) string {
	got, err := m.askSignIn(s, http.MethodPost, s.address.String(), "application/json", []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), "")
	if err != nil || got.status != http.StatusUnauthorized {
		return ""
	}
	return m.keepHint(got.header["Www-Authenticate"], s.address)
}

func isWeb(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// realSignIn is what the server and its sign-in server say, read again when
// fresh or after a while.
func (m *Module) realSignIn(s *signInStep, fresh bool) (*realSignIn, error) {
	key := s.address.String()
	m.signs.mu.Lock()
	known, hint := m.signs.known[key], m.signs.hints[key]
	m.signs.mu.Unlock()
	if known != nil && !fresh && time.Since(known.read) < signInKept {
		return known, nil
	}
	real, err := m.readSignIn(s, hint)
	m.signs.mu.Lock()
	defer m.signs.mu.Unlock()
	if m.signs.ways == nil {
		m.signs.ways = map[string]string{}
	}
	var e *signInError
	switch {
	case s.agent.Err() != nil: // it did not wait for the answer
	case errors.As(err, &e):
		m.signs.ways[key] = e.why
	case err == nil && real.Register == "":
		m.signs.ways[key] = stuckNoRegistration
	case err == nil:
		m.signs.ways[key] = ""
	}
	if err != nil {
		return nil, err
	}
	if m.signs.known == nil {
		m.signs.known = map[string]*realSignIn{}
	}
	m.signs.known[key] = real
	return real, nil
}

func (m *Module) readSignIn(s *signInStep, hint string) (*realSignIn, error) {
	real := &realSignIn{read: time.Now()}
	origin := s.address.Scheme + "://" + s.address.Host
	path := strings.TrimRight(s.address.EscapedPath(), "/")
	places := []string{origin + aboutServerPath + path, origin + aboutServerPath}
	if hint != "" {
		places = append([]string{hint}, places...)
	}
	var about struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	issuer := origin // an older server: it signs people in itself
	found, lastErr := false, error(nil)
	places = append(slices.Compact(places), "")
	for _, place := range places {
		if place == "" { // the last: it may say where only when it is asked
			if found || hint != "" {
				break
			}
			if place = m.askHint(s); place == "" {
				break
			}
		}
		raw, err := m.readJSON(s, place)
		if err != nil {
			lastErr = cmp.Or(lastErr, err)
			continue
		}
		var all map[string]json.RawMessage
		if json.Unmarshal(raw, &all) != nil || json.Unmarshal(raw, &about) != nil || about.Resource == "" {
			continue
		}
		real.about = all
		// Else a server could ask for tokens that are for another one.
		if !covers(about.Resource, s.address) {
			return nil, &signInError{http.StatusBadGateway, "invalid_target", fmt.Sprintf("the MCP server says that its address is %s, and Buggregator reaches it at another one (%s): tokens would not be for it", shownURL(about.Resource), origin+shownURL(path)), stuckWrongAddress}
		}
		found, real.resource = true, about.Resource
		if len(about.Servers) > 0 {
			issuer = about.Servers[0]
		}
		break
	}
	u, err := url.Parse(issuer)
	if err != nil || !isWeb(u) {
		return nil, &signInError{http.StatusBadGateway, "server_error", "the MCP server names a sign-in server that is no http address", stuckBadAddress}
	}
	at := strings.TrimRight(u.EscapedPath(), "/")
	origin = u.Scheme + "://" + u.Host
	for _, place := range slices.Compact([]string{origin + aboutSignInPath + at, origin + openIDPath + at, origin + at + openIDPath}) {
		raw, err := m.readJSON(s, place)
		if err != nil {
			lastErr = cmp.Or(lastErr, err)
			continue
		}
		var is signInServer
		var all map[string]json.RawMessage
		if json.Unmarshal(raw, &all) != nil || json.Unmarshal(raw, &is) != nil || is.Token == "" || is.Authorize == "" {
			continue
		}
		if strings.TrimRight(is.Issuer, "/") != strings.TrimRight(issuer, "/") {
			return nil, &signInError{http.StatusBadGateway, "server_error", fmt.Sprintf("the sign-in server at %s says that it is %s", shownURL(issuer), cmp.Or(shownURL(is.Issuer), "nobody (no issuer)")), stuckWrongName}
		}
		for _, address := range []string{is.Authorize, is.Token, is.Register} {
			if u, err := url.Parse(address); address != "" && (err != nil || !isWeb(u)) {
				return nil, &signInError{http.StatusBadGateway, "server_error", "the sign-in server names an address of its own that is no http address", stuckBadAddress}
			}
		}
		real.signInServer, real.all = is, all
		return real, nil
	}
	switch {
	case lastErr != nil:
		return nil, lastErr
	case found:
		return nil, &signInError{http.StatusBadGateway, "server_error", "the sign-in server " + shownURL(issuer) + " says nothing of how to sign in", stuckNoSignInServer}
	}
	return nil, &signInError{http.StatusNotFound, "not_found", "the MCP server says nothing of a sign-in through the browser", stuckNoDescription}
}

// covers reports whether a token for resource is for the server at address, as
// agents compare them. In Docker this machine has another name.
func covers(resource string, address *url.URL) bool {
	r, err := url.Parse(resource)
	if err != nil {
		return false
	}
	place := func(u *url.URL) string {
		host := strings.ToLower(u.Hostname())
		if loopback(host) || host == "host.docker.internal" {
			host = "localhost"
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		return u.Scheme + " " + host + " " + port
	}
	return place(r) == place(address) && strings.HasPrefix(strings.TrimRight(address.Path, "/")+"/", strings.TrimRight(r.Path, "/")+"/")
}

// readJSON is a document, nil when there is none.
func (m *Module) readJSON(s *signInStep, address string) ([]byte, error) {
	got, err := m.askSignIn(s, http.MethodGet, address, "", nil, "")
	if err != nil || got.status != http.StatusOK {
		return nil, err
	}
	return got.body, nil
}

// signInAnswer is an answer of the real sign-in server.
type signInAnswer struct {
	status int
	header http.Header
	body   []byte
}

// pass gives it to the agent as it is. It is no page of ours: not as HTML.
func (a *signInAnswer) pass(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if json.Valid(a.body) {
		w.Header().Set("Content-Type", "application/json")
	}
	for _, name := range []string{"Www-Authenticate", "Retry-After"} {
		if v := a.header[name]; v != nil {
			w.Header()[name] = v
		}
	}
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// askSignIn sends one request of a sign-in. A document may have moved, a form
// with a code or a token goes nowhere else. key is the
// Authorization of the agent, for its sign-in server only.
func (m *Module) askSignIn(s *signInStep, method, address, kind string, body []byte, key string) (*signInAnswer, error) {
	req, err := http.NewRequestWithContext(s.r.Context(), method, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(loopHeader, strings.Join(append(s.r.Header.Values(loopHeader), m.instance), ", "))
	if agent := s.r.UserAgent(); agent != "" {
		req.Header.Set("User-Agent", agent)
	}
	client := *m.client
	if method == http.MethodGet {
		client.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errors.New("it redirects in a circle")
			}
			return nil
		}
	} else {
		req.GetBody = nil // else Go may send a code twice
		req.Header.Set("Content-Type", kind)
		if key != "" {
			req.Header.Set("Authorization", key)
		}
	}
	origin := req.URL.Scheme + "://" + req.URL.Host
	resp, err := client.Do(req)
	if err != nil {
		return nil, &signInError{http.StatusBadGateway, "server_error", fmt.Sprintf("Buggregator got no answer from %s: %s", origin, reason(err)), stuckNotReached}
	}
	defer resp.Body.Close()
	out := &signInAnswer{status: resp.StatusCode, header: resp.Header}
	if out.body, err = io.ReadAll(io.LimitReader(resp.Body, maxSignInBody+1)); err != nil || len(out.body) > maxSignInBody {
		return nil, &signInError{http.StatusBadGateway, "server_error", "the answer of " + origin + " broke off or is longer than 1 MB", stuckNotReached}
	}
	if resp.StatusCode/100 == 3 {
		return nil, &signInError{http.StatusBadGateway, "server_error", origin + " redirects a request that has secrets in it: Buggregator does not follow", stuckRefused}
	}
	return out, nil
}

func (s *signInStep) body() ([]byte, error) {
	body, err := io.ReadAll(s.r.Body)
	if err != nil {
		return nil, &signInError{http.StatusBadRequest, "invalid_request", "the request cannot be read or is longer than 1 MB", stuckWrongRequest}
	}
	return body, nil
}
