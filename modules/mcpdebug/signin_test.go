package mcpdebug

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// signShop is a strict MCP server and the sign-in server it names: tokens are
// for its exact address, a code is for one client, one way back and one use.
type signShop struct {
	t         *testing.T
	mu        sync.Mutex
	as, mcp   string // addresses
	resource  string // as the server gives it
	signInAt  string // the sign-in server it names
	noAbout   bool   // an older server, without a word about itself
	noClients bool   // agents cannot register
	iss       string // in the way back, "-" for none
	refuse    string // an error instead of a code
	repeats   bool   // no token, and what it was sent in the error
	clients   map[string]string
	codes     map[string]url.Values
	asked     []string // paths at the sign-in server
	secrets   []string // all it gave out
}

func (g *signShop) secret(kind string) string {
	v := fmt.Sprintf("%s-zebra%dquartz", kind, len(g.secrets))
	g.secrets = append(g.secrets, v)
	return v
}

func newSignShop(t *testing.T) *signShop {
	g := &signShop{t: t, clients: map[string]string{}, codes: map[string]url.Values{}}
	g.as = upstream(t, func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.asked = append(g.asked, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case aboutSignInPath:
			about := map[string]any{"issuer": g.as, "authorization_endpoint": g.as + "/authorize?tenant=7", "token_endpoint": g.as + "/token", "registration_endpoint": g.as + "/register",
				"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "private_key_jwt"},
				"authorization_response_iss_parameter_supported": true, "client_id_metadata_document_supported": true, "pushed_authorization_request_endpoint": g.as + "/par"}
			if g.noClients {
				delete(about, "registration_endpoint")
			}
			signInJSON(w, 200, about)
		case "/register":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			id := fmt.Sprintf("client-%d", len(g.clients))
			g.clients[id] = at(in, "redirect_uris", 0).(string)
			in["client_id"], in["client_secret"], in["registration_access_token"] = id, g.secret("clientsecret"), g.secret("manage")
			signInJSON(w, 201, in)
		case "/authorize":
			q := r.URL.Query()
			to, _ := url.Parse(q.Get("redirect_uri"))
			if g.clients[q.Get("client_id")] != to.String() || q.Get("tenant") != "7" || q.Has("response_mode") {
				signInJSON(w, 400, map[string]any{"error": "invalid_request"})
				return
			}
			back := url.Values{"state": {q.Get("state")}, "iss": {firstOfTwo(g.iss, g.as)}}
			if g.iss == "-" {
				back.Del("iss")
			}
			switch {
			case g.refuse != "":
				back.Set("error", g.refuse)
			case !g.noAbout && q.Get("resource") != g.resource || g.noAbout && q.Has("resource"):
				back.Set("error", "invalid_target")
			default:
				code := g.secret("code")
				g.codes[code] = q
				back.Set("code", code)
			}
			to.RawQuery = back.Encode()
			w.Header().Set("Location", to.String())
			w.WriteHeader(302)
		case "/token":
			_ = r.ParseForm()
			fail := func(why string) { signInJSON(w, 400, map[string]any{"error": why}) }
			if g.repeats {
				signInJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "bad " + r.Form.Get("code") + ", " + r.Form.Get("client_secret") + " " + r.Form.Get("code_verifier") + " " + r.Form.Encode()})
				return
			}
			if r.Form.Get("client_secret") == "" || g.clients[r.Form.Get("client_id")] == "" {
				fail("invalid_client")
				return
			}
			if r.Form.Get("grant_type") == "authorization_code" {
				q := g.codes[r.Form.Get("code")]
				delete(g.codes, r.Form.Get("code"))
				sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				if q == nil || q.Get("redirect_uri") != r.Form.Get("redirect_uri") || q.Get("client_id") != r.Form.Get("client_id") || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
					fail("invalid_grant")
					return
				}
			} else if !slices.Contains(g.secrets, r.Form.Get("refresh_token")) {
				fail("invalid_grant")
				return
			}
			if !g.noAbout && r.Form.Get("resource") != g.resource {
				fail("invalid_target")
				return
			}
			signInJSON(w, 200, map[string]any{"access_token": g.secret("access"), "refresh_token": g.secret("refresh"), "token_type": "Bearer", "expires_in": 60})
		default:
			w.WriteHeader(404)
		}
	})
	g.mcp = upstream(t, func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.URL.Path == "/about" && !g.noAbout:
			signInJSON(w, 200, map[string]any{"resource": g.resource, "authorization_servers": []string{g.signInAt}, "scopes_supported": []string{"shop"}})
		case g.noAbout && r.URL.Path == aboutSignInPath:
			signInJSON(w, 200, map[string]any{"issuer": g.mcp, "authorization_endpoint": g.as + "/authorize?tenant=7", "token_endpoint": g.as + "/token", "registration_endpoint": g.as + "/register"})
		case r.URL.Path != "/mcp":
			w.WriteHeader(404)
		case !strings.HasPrefix(token, "access-") || !slices.Contains(g.secrets, token):
			if !g.noAbout {
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="`+g.mcp+`/about", scope="shop"`)
			}
			signInJSON(w, 401, map[string]any{"error": "invalid_token"})
		default:
			answerJSONBody(w, 200, okAnswer)
		}
	})
	g.resource, g.signInAt = g.mcp+"/mcp", g.as
	return g
}

func firstOfTwo(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (g *signShop) config() Config {
	return Config{Servers: []ServerConfig{{Name: "shop", URL: g.mcp + "/mcp"}}}
}

// visit is one request that follows no redirect.
func (s *stand) visit(method, address, kind, body string) (*http.Response, map[string]any) {
	s.t.Helper()
	req, _ := http.NewRequest(method, address, strings.NewReader(body))
	req.Header.Set("Content-Type", kind)
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		v = map[string]any{"text": string(raw)}
	}
	return resp, v
}

// signAgent signs in as the agents do.
type signAgent struct {
	s                     *stand
	about, server, client map[string]any
	back                  string
}

const verifier = "verifier-zebra-quartz-verifier-zebra-quartz-44"

func (s *stand) signAgent() *signAgent {
	s.t.Helper()
	// A port the system gives to no test server by chance: that would be ours.
	a := &signAgent{s: s, back: "http://127.0.0.1:21999/callback?a=1"}
	_, a.about = s.visit("GET", s.url+aboutServerPath+"/mcp/shop", "", "")
	check(s.t, a.about, s.url+"/mcp/shop", "resource")
	issuer, _ := at(a.about, "authorization_servers", 0).(string)
	u, err := url.Parse(issuer)
	if err != nil || issuer == "" {
		s.t.Fatalf("about the server: %v", a.about)
	}
	_, a.server = s.visit("GET", s.url+aboutSignInPath+u.Path, "", "")
	check(s.t, a.server, issuer, "issuer")
	return a
}

func (a *signAgent) register(back ...string) (*http.Response, map[string]any) {
	a.s.t.Helper()
	resp, got := a.s.visit("POST", a.server["registration_endpoint"].(string), "application/json", string(marshal(map[string]any{"client_name": "Claude Code", "redirect_uris": back})))
	a.client = got
	return resp, got
}

func (a *signAgent) address() string {
	sum := sha256.Sum256([]byte(verifier))
	return a.server["authorization_endpoint"].(string) + "?" + url.Values{"response_type": {"code"}, "client_id": {fmt.Sprint(a.client["client_id"])}, "redirect_uri": {a.back}, "state": {"its own"},
		"resource": {a.s.url + "/mcp/shop"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "response_mode": {"form_post"}}.Encode()
}

// browse goes from page to page until the browser is at the agent, or stays
// at an answer that is no redirect.
func (a *signAgent) browse(address string) (path []string, last *http.Response) {
	a.s.t.Helper()
	for range 5 {
		path = append(path, address)
		if strings.HasPrefix(address, "http://127.0.0.1:21999/") {
			return path, nil
		}
		last, _ = a.s.visit("GET", address, "", "")
		if address = last.Header.Get("Location"); address == "" {
			return path, last
		}
	}
	a.s.t.Fatalf("the browser goes in a circle: %q", path)
	return nil, nil
}

func (a *signAgent) arrive() url.Values {
	a.s.t.Helper()
	path, last := a.browse(a.address())
	if last != nil {
		a.s.t.Fatalf("the browser stays at %d: %q", last.StatusCode, path)
	}
	u, _ := url.Parse(path[len(path)-1])
	return u.Query()
}

func (a *signAgent) token(form url.Values) (*http.Response, map[string]any) {
	a.s.t.Helper()
	form.Set("client_id", fmt.Sprint(a.client["client_id"]))
	form.Set("client_secret", fmt.Sprint(a.client["client_secret"]))
	form.Set("resource", a.s.url+"/mcp/shop")
	return a.s.visit("POST", a.server["token_endpoint"].(string), "application/x-www-form-urlencoded", form.Encode())
}

func (a *signAgent) change(code string) (*http.Response, map[string]any) {
	a.s.t.Helper()
	return a.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {a.back}})
}

// inDatabase looks for a text in all there is in the database.
func (s *stand) inDatabase(text string) (where []string) {
	s.t.Helper()
	s.m.rec.queue.Flush()
	tables, err := s.m.texts(s.t.Context(), `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil || len(tables) < 10 {
		s.t.Fatal(tables, err)
	}
	for _, table := range tables {
		columns, err := s.m.texts(s.t.Context(), `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			s.t.Fatal(err)
		}
		for _, c := range columns {
			var n int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM "`+table+`" WHERE instr(CAST("`+c+`" AS BLOB), CAST(? AS BLOB)) > 0`, text).Scan(&n); err == nil && n > 0 {
				where = append(where, table+"."+c)
			}
		}
	}
	return where
}

// The whole sign-in to a strict server: the real addresses reach it, the agent
// sees only ours, and no secret is stored or logged.
func TestSignIn(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	g := newSignShop(t)
	s := newStand(t, g.config())

	resp, _ := s.post(callOrders)
	if got, want := resp.Header.Get("WWW-Authenticate"), `Bearer error="invalid_token", resource_metadata="`+s.url+aboutServerPath+`/mcp/shop", scope="shop"`; resp.StatusCode != 401 || got != want {
		t.Errorf("%d %s, want %s", resp.StatusCode, got, want)
	}
	a := s.signAgent()
	check(t, a.about, []string{"shop"}, "scopes_supported")
	check(t, a.server, []string{"none", "client_secret_post"}, "token_endpoint_auth_methods_supported")
	for _, hidden := range []string{"client_id_metadata_document_supported", "pushed_authorization_request_endpoint"} {
		check(t, a.server, nil, hidden)
	}
	resp, got := a.register("http://127.0.0.1:5/callback?a=1")
	if resp.StatusCode != 201 {
		t.Fatalf("registration: %d %v", resp.StatusCode, got)
	}
	check(t, got, []string{"http://127.0.0.1:5/callback?a=1"}, "redirect_uris")
	check(t, got, nil, "registration_access_token")

	q := a.arrive()
	if q.Get("state") != "its own" || q.Get("iss") != a.server["issuer"] || q.Get("a") != "1" || !strings.HasPrefix(q.Get("code"), "code-") {
		t.Fatalf("the agent got %v", q)
	}
	resp, got = a.change(q.Get("code"))
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("token: %d %v", resp.StatusCode, got)
	}
	if resp, body := s.post(callOrders, "Authorization", "Bearer "+got["access_token"].(string)); resp.StatusCode != 200 || body != okAnswer {
		t.Errorf("the call: %d %s", resp.StatusCode, body)
	}
	if resp, _ := a.change(q.Get("code")); resp.StatusCode != 400 {
		t.Errorf("the code works twice: %d", resp.StatusCode)
	}

	// After a restart the agent goes on with what it has.
	s.m.rec.queue.Flush()
	s = standOn(t, s.db, g.config())
	b := s.signAgent()
	b.client = a.client
	resp, got = b.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {got["refresh_token"].(string)}})
	if resp.StatusCode != 200 {
		t.Errorf("refresh: %d %v", resp.StatusCode, got)
	}

	if s.inDatabase("client-0") == nil || s.inDatabase("find_orders") == nil {
		t.Error("the search finds nothing at all")
	}
	for _, secret := range append(g.secrets, verifier) {
		if where := s.inDatabase(secret); where != nil {
			t.Errorf("%s is in %v", secret, where)
		}
		if strings.Contains(log.String(), secret) {
			t.Errorf("%s is in the log", secret)
		}
	}
}

// A code goes to the address the agent registered, once, and for a short time.
func TestSignIn_TheCode(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	a := s.signAgent()
	for _, back := range []string{"https://evil.example/callback", "http://127.0.0.1.evil.example/", "http://localhost@evil.example/", "javascript:alert(1)", "web+x://a", "mailto:a@b", "http://localhost:1/#x", "https://vscode.dev.evil.example/redirect", "", "/x"} {
		if resp, got := a.register("http://127.0.0.1:1/", back); resp.StatusCode != 400 || got["error"] != "invalid_redirect_uri" {
			t.Errorf("%q: %d %v", back, resp.StatusCode, got)
		}
	}
	if len(g.clients) != 0 {
		t.Errorf("registered: %v", g.clients)
	}
	for _, back := range []string{"cursor://anysphere.cursor-mcp/oauth/callback", "https://vscode.dev/redirect", "http://[::1]:7/x", "com.example.app:/back"} {
		if resp, got := a.register(back); resp.StatusCode != 201 {
			t.Errorf("%q: %d %v", back, resp.StatusCode, got)
		}
	}

	a.register("http://127.0.0.1:5/callback?a=1")
	stays := func(what, address string) {
		t.Helper()
		if path, last := a.browse(address); last == nil || last.StatusCode != 400 || len(path) != 1 || !strings.HasPrefix(last.Header.Get("Content-Type"), "text/plain") {
			t.Errorf("%s: %q", what, path)
		}
	}
	good := a.address()
	for what, change := range map[string][2]string{
		"another path": {"%2Fcallback", "%2Fother"}, "another host": {"127.0.0.1%3A21999", "evil.example"}, "localhost for 127.0.0.1": {"redirect_uri=http%3A%2F%2F127.0.0.1", "redirect_uri=http%3A%2F%2Flocalhost"},
		"no PKCE": {"code_challenge_method=S256", "code_challenge_method=plain"}, "another client": {"client_id=client-", "client_id=x-"}, "a token at once": {"response_type=code", "response_type=token"},
	} {
		bad := strings.Replace(good, change[0], change[1], 1)
		if bad == good {
			t.Fatal(what)
		}
		stays(what, bad)
	}

	path, _ := a.browse(good)
	if len(path) != 4 {
		t.Fatalf("the way: %q", path)
	}
	stays("the way back, a second time", path[2])
	stays("a way back nobody waits for", a.server["issuer"].(string)+"/callback?code=x&state=y")
	u, _ := url.Parse(path[3])
	code := u.Query().Get("code")
	a.back = "http://127.0.0.1:21999/other"
	if resp, got := a.change(code); resp.StatusCode != 400 || got["error"] != "invalid_grant" {
		t.Errorf("the code for another address: %d %v", resp.StatusCode, got)
	}

	a.back = "http://127.0.0.1:21999/callback?a=1"
	first, _ := s.visit("GET", a.address(), "", "")
	second, _ := s.visit("GET", first.Header.Get("Location"), "", "")
	s.m.signs.mu.Lock()
	for k, v := range s.m.signs.open {
		v.until = time.Now().Add(-time.Second)
		s.m.signs.open[k] = v
	}
	s.m.signs.mu.Unlock()
	stays("too late", second.Header.Get("Location"))

	g.iss = "https://evil.example"
	if q := a.arrive(); q.Has("code") || q.Get("error") != "server_error" || q.Get("state") != "its own" {
		t.Errorf("an answer of another sign-in server: %v", q)
	}
	g.iss = "-"
	if q := a.arrive(); q.Has("code") || q.Get("error") != "server_error" {
		t.Errorf("an answer without the name it promised: %v", q)
	}
	g.iss, g.refuse = "", "access_denied"
	if q := a.arrive(); q.Get("error") != "access_denied" || q.Get("iss") != a.server["issuer"] {
		t.Errorf("the person said no: %v", q)
	}
}

// The way back is never Buggregator: the code would be in an event, or go on to
// another MCP server.
func TestSignIn_BackToUs(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	s.m.SetOwnPort(func(port int) bool { return port == 8080 })
	a := s.signAgent()
	_, port, _ := strings.Cut(strings.TrimPrefix(s.url, "http://"), ":")
	ours := []string{s.url + "/mcp/other", "http://localhost:" + port + "/mock/x", "http://[::1]:0" + port + "/x", "https://127.0.0.1:" + port + "/x", "http://127.0.0.1:8080/x"}
	for _, back := range ours {
		if resp, got := a.register(back); resp.StatusCode != 400 || got["error"] != "invalid_redirect_uri" || len(g.clients) != 0 {
			t.Errorf("%s: %d %v", back, resp.StatusCode, got)
		}
	}
	a.register("http://127.0.0.1:5/mock/x")
	for _, port := range []string{port, "8080"} { // a program may take any port
		a.back = "http://127.0.0.1:" + port + "/mock/x"
		if resp, _ := s.visit("GET", a.address(), "", ""); resp.StatusCode != 400 {
			t.Errorf("the browser goes on to port %s: %d", port, resp.StatusCode)
		}
	}
	// Who asked for the page may have named another host than the browser does.
	a.back = "http://127.0.0.1:21999/mock/x"
	page, _ := s.visit("GET", a.address(), "", "")
	signIn, _ := s.visit("GET", page.Header.Get("Location"), "", "")
	s.m.SetOwnPort(func(port int) bool { return port == 21999 })
	if resp, _ := s.visit("GET", signIn.Header.Get("Location"), "", ""); resp.StatusCode != 400 || resp.Header.Get("Location") != "" {
		t.Errorf("the code goes on: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Without a port in the name of the host it is the usual one.
	r := httptest.NewRequest("GET", "http://bugs.example/", nil)
	for back, want := range map[string]bool{"http://127.0.0.1/x": true, "https://localhost/x": true, "http://127.0.0.1:81/x": false, "cursor://localhost/x": false} {
		if got := s.m.atUs(r, back); got != want {
			t.Errorf("%s: %v", back, got)
		}
	}
}

// What is checked is what goes on, and nothing of it fills the memory.
func TestSignIn_Parameters(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	a := s.signAgent()
	a.register(a.back)
	for what, more := range map[string]string{"twice": "&code_challenge_method=plain", "a long state": ""} {
		address := a.address() + more
		if more == "" {
			address = strings.Replace(address, "state=its+own", "state="+strings.Repeat("x", maxSignInText), 1)
		}
		if resp, _ := s.visit("GET", address, "", ""); resp.StatusCode != 400 {
			t.Errorf("%s: %d", what, resp.StatusCode)
		}
	}
	if resp, got := a.register("http://127.0.0.1:1/" + strings.Repeat("x", maxSignInText)); resp.StatusCode != 400 {
		t.Errorf("a long way back: %d %v", resp.StatusCode, got)
	}
	a.register(a.back)
	code := a.arrive().Get("code")
	before := len(g.asked)
	form := "client_id=" + fmt.Sprint(a.client["client_id"]) + "&code=" + code
	if resp, got := s.visit("POST", a.server["token_endpoint"].(string), "application/x-www-form-urlencoded", form+"&grant_type=refresh_token&grant_type=authorization_code"); resp.StatusCode != 400 || got["error"] != "invalid_request" || len(g.asked) != before {
		t.Errorf("two grants: %d %v", resp.StatusCode, got)
	}
	for i := range maxSignIns + 5 { // each program that reads is one in the list
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("User-Agent", fmt.Sprint(i)+strings.Repeat("x", 2*startLen))
		s.m.recordSignIn(&signInStep{r: r, agent: t.Context(), id: "x", project: "default", address: &url.URL{}}, stepAboutServer, time.Now(), nil)
	}
	s.m.signs.rows.Lock()
	if last := s.m.signs.list[len(s.m.signs.list)-1]; len(s.m.signs.list) != maxSignIns || len(last.browser) > startLen+5 || len(last.agent) > startLen+5 {
		t.Errorf("%d sign-ins are kept, a name has %d characters", len(s.m.signs.list), len(last.browser))
	}
	s.m.signs.rows.Unlock()
	// A code that waits counts as an open sign-in.
	s.m.signs.mu.Lock()
	for i := len(s.m.signs.open) + len(s.m.signs.codes); i < maxSignIns; i++ {
		s.m.signs.codes[sha256.Sum256([]byte(fmt.Sprint(i)))] = signInOpen{until: time.Now().Add(time.Hour)}
	}
	s.m.signs.mu.Unlock()
	if resp, _ := s.visit("GET", a.address(), "", ""); resp.StatusCode != 503 {
		t.Errorf("one too many: %d", resp.StatusCode)
	}
	if resp, got := a.change(code); resp.StatusCode != 200 {
		t.Errorf("the code: %d %v", resp.StatusCode, got)
	}
}

// A sign-in server may give every agent the same id: each keeps its way back.
func TestSignIn_SameClient(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	a, b := s.signAgent(), s.signAgent()
	a.register(a.back)
	b.back = "cursor://anysphere.cursor-mcp/oauth/callback"
	g.mu.Lock()
	clear(g.clients) // it counts from there
	g.mu.Unlock()
	b.register(b.back)
	if a.client["client_id"] != b.client["client_id"] {
		t.Fatal(a.client, b.client)
	}
	if resp, got := a.change(a.arrive().Get("code")); resp.StatusCode != 200 {
		t.Errorf("the first agent: %d %v", resp.StatusCode, got)
	}
}

// A server may not ask for tokens of another one, nor for a refresh token that
// another sign-in server gave.
func TestSignIn_OfAnotherServer(t *testing.T) {
	g, other := newSignShop(t), newSignShop(t)
	s := newStand(t, g.config())
	s.post(callOrders)
	a := s.signAgent()
	a.register(a.back)
	_, got := a.change(a.arrive().Get("code"))
	g.mu.Lock()
	g.signInAt = other.as
	g.mu.Unlock()
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {got["refresh_token"].(string)}}
	b := s.signAgent()
	if b.register(b.back); b.client["client_id"] != a.client["client_id"] { // the new sign-in server gives out the id of the old one
		t.Fatal(b.client)
	}
	if resp, got := a.token(refresh); resp.StatusCode != 400 || got["error"] != "invalid_client" || slices.Contains(other.asked, "POST /token") {
		t.Errorf("the refresh token went on, its client id is known there: %d %v", resp.StatusCode, other.asked)
	}
	if _, err := s.db.Exec(`DELETE FROM mcp_signin_clients WHERE issuer = ?`, other.as); err != nil {
		t.Fatal(err)
	}
	if resp, _ := a.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {got["refresh_token"].(string)}}); resp.StatusCode != 400 || slices.Contains(other.asked, "POST /token") {
		t.Errorf("the refresh token went on: %d %v", resp.StatusCode, other.asked)
	}
	g.mu.Lock()
	g.resource = "https://bank.example/mcp"
	g.mu.Unlock()
	if resp, got := s.visit("GET", s.url+aboutServerPath+"/mcp/shop", "", ""); resp.StatusCode != 502 || got["error"] != "invalid_target" {
		t.Errorf("a token for another server: %d %v", resp.StatusCode, got)
	}
}

// Servers that do less.
func TestSignIn_Less(t *testing.T) {
	g := newSignShop(t)
	g.noAbout = true // it signs people in at its own origin, as it was before 2025-06
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: g.mcp + "/mcp"}, {Name: "open", URL: upstream(t, http.NotFound) + "/mcp"}}})
	g.iss = "-"
	a := s.signAgent()
	a.register(a.back)
	if resp, got := a.change(a.arrive().Get("code")); resp.StatusCode != 200 {
		t.Errorf("an older server: %d %v", resp.StatusCode, got)
	}
	for _, name := range []string{"open", "nobody"} {
		if resp, got := s.visit("GET", s.url+aboutServerPath+"/mcp/"+name, "", ""); resp.StatusCode != 404 || got["error"] != "not_found" {
			t.Errorf("%s: %d %v", name, resp.StatusCode, got)
		}
	}

	g = newSignShop(t)
	g.noClients = true
	s = newStand(t, g.config())
	s.post(callOrders)
	a = s.signAgent()
	check(t, a.server, nil, "registration_endpoint")
	if resp, got := s.visit("POST", a.server["issuer"].(string)+"/register", "application/json", `{"redirect_uris":["http://localhost/"]}`); resp.StatusCode != 400 || !strings.Contains(fmt.Sprint(got), "as a header") {
		t.Errorf("no registration: %d %v", resp.StatusCode, got)
	}

	// A server whose address leads back to us.
	var us string
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, us+aboutServerPath+"/mcp/loop", http.StatusFound)
	}))
	t.Cleanup(loop.Close)
	s = newStand(t, Config{Servers: []ServerConfig{{Name: "loop", URL: loop.URL + "/mcp"}}})
	us = s.url
	if resp, _ := s.visit("GET", s.url+aboutServerPath+"/mcp/loop", "", ""); resp.StatusCode != 404 {
		t.Errorf("a loop: %d", resp.StatusCode)
	}
}

// signIns are the sign-ins the page shows, each as «state: step step!reason».
func (s *stand) signIns() (list []any, short []string) {
	s.t.Helper()
	s.m.rec.queue.Flush()
	list = s.list("servers/shop/signins")
	for _, x := range list {
		line := fmt.Sprintf("%v %v:", at(x, "kind"), at(x, "state"))
		for _, step := range at(x, "steps").([]any) {
			line += fmt.Sprintf(" %v", at(step, "step"))
			if why := at(step, "reason"); why != nil {
				line += fmt.Sprintf("!%v", why)
			}
		}
		short = append(short, line)
	}
	return list, short
}

func (s *stand) wantSignIn(want string) any {
	s.t.Helper()
	list, short := s.signIns()
	if len(short) == 0 || short[0] != want {
		s.t.Errorf("the newest sign-in is not\n%s\n%s", want, strings.Join(short, "\n"))
		return nil
	}
	return list[0]
}

// Each step is kept with its time and what came of it, a failed one with the
// reason and the server's own words, without the secrets in them.
func TestSignIn_Steps(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	s.post(callOrders)
	a := s.signAgent()
	if list, _ := s.signIns(); len(list) != 0 {
		t.Errorf("an agent that only read is shown: %v", list)
	}
	a.register(a.back)
	s.wantSignIn("sign_in open: asked about_server about_sign_in register")
	code := a.arrive().Get("code")
	_, got := a.change(code)
	s.post(callOrders, "Authorization", "Bearer "+got["access_token"].(string))
	one := s.wantSignIn("sign_in done: asked about_server about_sign_in register browser back token call")
	check(t, one, "Claude Code", "agent")
	check(t, one, true, "steps", 0, "facts", "hint")
	check(t, one, g.resource, "steps", 1, "facts", "resource")
	check(t, one, 201, "steps", 3, "http_status")
	check(t, one, map[string]any{"expires_in": 60, "scope": nil, "refresh_token": true}, "steps", 6, "facts")
	if at(one, "steps", 6, "duration_ms") == nil || at(one, "steps", 6, "at") == nil {
		t.Errorf("no time: %v", at(one, "steps", 6))
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {got["refresh_token"].(string)}}
	a.token(refresh)
	one = s.wantSignIn("sign_in done: asked about_server about_sign_in register browser back token call")
	check(t, one, 1, "refreshes")
	refresh.Set("refresh_token", "expired-zebra-quartz")
	a.token(refresh)
	one = s.wantSignIn("refresh failed: token!refused")
	check(t, one, "invalid_grant", "steps", 0, "said")
	if s.told.count("events.project.default", SignInEvent) < 3 {
		t.Error("the pages are not told")
	}

	// A new sign-in with the registration there is, and the person says no.
	g.refuse = "access_denied"
	s.signAgent()
	a.arrive()
	s.wantSignIn("sign_in failed: about_server about_sign_in browser back!declined")
	g.refuse = ""
	// The server does not take the token it asked for.
	s.signAgent()
	_, got = a.change(a.arrive().Get("code"))
	g.mu.Lock()
	g.secrets = slices.DeleteFunc(g.secrets, func(v string) bool { return v == got["access_token"] })
	g.mu.Unlock()
	s.post(callOrders, "Authorization", "Bearer "+got["access_token"].(string))
	one = s.wantSignIn("sign_in failed: about_server about_sign_in browser back token call!token_not_taken")
	check(t, one, "invalid_token", "steps", 5, "said")

	s.m.rec.queue.Flush()
	if _, err := s.m.PruneBefore(t.Context(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.signIns(); len(list) != 0 {
		t.Errorf("after the cleaning: %v", list)
	}
}

// What a server repeats of the secrets it was sent is not kept, and with names
// only nothing of what it says.
func TestSignIn_SecretsInErrors(t *testing.T) {
	for _, names := range []bool{false, true} {
		g := newSignShop(t)
		g.repeats = true
		cfg := g.config()
		cfg.Names = names
		s := newStand(t, cfg)
		s.post(callOrders)
		a := s.signAgent()
		a.register(a.back)
		code := a.arrive().Get("code")
		if _, got := a.change(code); !strings.Contains(fmt.Sprint(got), code) {
			t.Fatalf("the agent does not get the answer as it was: %v", got)
		}
		one := s.wantSignIn("sign_in failed: asked about_server about_sign_in register browser back token!refused")
		said, _ := at(one, "steps", 6, "said").(string)
		if names != (said == "") || !names && !strings.Contains(said, "invalid_grant: bad") {
			t.Errorf("names %v: %q", names, said)
		}
		for _, secret := range append(g.secrets, verifier) {
			if where := s.inDatabase(secret); where != nil {
				t.Errorf("%s is in %v: %s", secret, where, said)
			}
		}
	}
}

// The problem «needs a key» says what a person can do.
func TestSignIn_NeedsKey(t *testing.T) {
	for want, set := range map[string]func(*signShop){
		"works": func(*signShop) {}, "no_registration": func(g *signShop) { g.noClients = true },
		"no_description": func(g *signShop) {
			g.noAbout = true
			g.mcp = upstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
		},
		"fails": func(g *signShop) { g.resource = "https://bank.example/mcp" },
	} {
		g := newSignShop(t)
		set(g)
		s := newStand(t, g.config())
		s.post(callOrders)
		wantsKey := func() any {
			list := s.list("problems")
			return list[max(0, slices.IndexFunc(list, func(p any) bool { return at(p, "kind") == "needs_key" }))]
		}
		check(t, wantsKey(), nil, "facts", "sign_in")
		_, about := s.visit("GET", s.url+aboutServerPath+"/mcp/shop", "", "")
		p := wantsKey()
		check(t, p, "needs_key", "kind")
		check(t, p, want, "facts", "sign_in")
		if advice := fmt.Sprint(at(p, "facts", "advice")); !strings.Contains(advice, "as a header: Authorization: Bearer") || want == "no_registration" && !strings.Contains(advice, "GitHub") {
			t.Errorf("%s: %s", want, advice)
		}
		if want == "no_registration" {
			s.visit("GET", at(about, "authorization_servers", 0).(string)+openIDPath, "", "")
			s.wantSignIn("sign_in failed: asked about_server about_sign_in!no_registration")
		}
		if want == "fails" {
			s.wantSignIn("sign_in failed: asked about_server!wrong_address")
		}
	}
}
