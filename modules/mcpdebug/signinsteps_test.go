package mcpdebug

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/storage"
)

// wantSignIns compares all sign-ins the page shows, the newest first.
func (s *stand) wantSignIns(what string, want ...string) {
	s.t.Helper()
	if _, short := s.signIns(); !slices.Equal(short, want) {
		s.t.Errorf("%s:\n%s\nwant\n%s", what, strings.Join(short, "\n"), strings.Join(want, "\n"))
	}
}

const wholeSignIn = "sign_in done: asked about_server about_sign_in register browser back token"

func TestSignIn_WhoseStep(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	s.post(callOrders)
	a := s.signAgent()
	a.register(a.back)
	s.signAgent() // another one only reads
	code := a.arrive().Get("code")
	s.wantSignIns("the browser is of the one that registered", "sign_in open: asked about_server about_sign_in register browser back")
	b := s.signAgent()
	b.register(b.back)
	a.change(code)
	s.wantSignIns("both", wholeSignIn, "sign_in open: about_server about_sign_in register")
	b.change(b.arrive().Get("code"))
	b.arrive()
	s.wantSignIns("again with the old registration", "sign_in open: browser back", "sign_in done: about_server about_sign_in register browser back token", wholeSignIn)

	// A sign-in server that gives all agents the same id.
	g = newSignShop(t)
	s = newStand(t, g.config())
	a, b = s.signAgent(), s.signAgent()
	a.register(a.back)
	g.mu.Lock()
	clear(g.clients)
	g.mu.Unlock()
	b.back = "http://127.0.0.1:21999/other"
	b.register(b.back)
	codeB, codeA := b.arrive().Get("code"), a.arrive().Get("code")
	s.signAgent()
	a.change(codeA)
	list, _ := s.signIns()
	if len(list) != 2 {
		t.Fatalf("%d sign-ins", len(list))
	}
	b.change(codeB)
	s.wantSignIns("the same id", "sign_in done: register browser back token", "sign_in done: about_server about_sign_in register browser back token")
}

// sayShop has a sign-in server whose token endpoint answers as say does.
func sayShop(t *testing.T, issuer string, say func(r *http.Request) (int, any)) *signShop {
	g := newSignShop(t)
	var as string
	as = upstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case aboutSignInPath:
			signInJSON(w, 200, map[string]any{"issuer": firstOfTwo(issuer, as), "authorization_endpoint": as + "/authorize", "token_endpoint": as + "/token", "registration_endpoint": as + "/register", "code_challenge_methods_supported": []string{"S256"}})
		case "/register":
			signInJSON(w, 201, map[string]any{"client_id": "c1", "client_secret": "s"})
		case "/token":
			_ = r.ParseForm()
			status, v := say(r)
			signInJSON(w, status, v)
		default:
			w.WriteHeader(404)
		}
	})
	g.signInAt = as
	return g
}

func TestSignIn_NoSecretInSteps(t *testing.T) {
	refresh := func(r *http.Request) string { return r.Form.Get("refresh_token") }
	for name, c := range map[string]struct {
		refresh, secret string
		say             func(r *http.Request) string
		found           string
	}{
		"longer than what is kept": {strings.Repeat("Zebra4417Quartz", 300), "", refresh, "Zebra4417"},
		"three times":              {strings.Repeat("Zebra4417Quartz", 100), "", func(r *http.Request) string { return refresh(r) + " " + refresh(r) + " " + refresh(r) }, "Zebra4417"},
		"cut by the server":        {strings.Repeat("Zebra4417Quartz", 100), "", func(r *http.Request) string { return refresh(r)[:60] + "…" }, "Quartz"},
		"Basic":                    {"r", "Zebra/44+17=Quartz", func(*http.Request) string { return "wrong secret Zebra/44+17=Quartz" }, "Zebra"},
		"as a path":                {"Zebra 44/17 Quartz", "", func(r *http.Request) string { return url.PathEscape(refresh(r)) }, "Zebra"},
		"small letters":            {"Zebra/44/17/Quartz", "", func(*http.Request) string { return "Zebra%2f44%2f17%2fQuartz" }, "Zebra"},
		"HTML":                     {"Zebra+44&17'Quartz", "", func(r *http.Request) string { return html.EscapeString(refresh(r)) }, "Zebra"},
	} {
		g := sayShop(t, "", func(r *http.Request) (int, any) {
			return 400, map[string]any{"error": "invalid_grant", "error_description": "it says " + c.say(r)}
		})
		s := newStand(t, g.config())
		s.post(callOrders)
		a := s.signAgent()
		a.register(a.back)
		req, _ := http.NewRequest("POST", a.server["token_endpoint"].(string), strings.NewReader(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.refresh}, "client_id": {"c1"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if c.secret != "" {
			req.SetBasicAuth("c1", url.QueryEscape(c.secret))
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		one := s.wantSignIn("refresh failed: token!refused")
		if said := fmt.Sprint(at(one, "steps", 0, "said")); !strings.HasPrefix(said, "invalid_grant: it says ") || s.inDatabase(c.found) != nil {
			t.Errorf("%s: %s, in %v", name, said, s.inDatabase(c.found))
		}
	}

	// The scope is a text of the server too, and so is its name.
	for _, names := range []bool{false, true} {
		g := sayShop(t, "", func(r *http.Request) (int, any) {
			return 200, map[string]any{"access_token": "access-Zebra4417", "scope": "read " + r.Form.Get("code") + " access-Zebra4417"}
		})
		cfg := g.config()
		cfg.Names = names
		s := newStand(t, cfg)
		a := s.signAgent()
		a.register(a.back)
		sv, _, _ := s.m.find("shop")
		s.m.signs.keepCode("code-Zebra4417", signInOpen{server: sv.row.ID, client: "c1", issuer: g.signInAt, callback: "x", back: a.back})
		a.change("code-Zebra4417")
		one := s.wantSignIn("sign_in done: about_server about_sign_in register token")
		want := any("read *** ***")
		if names {
			want = nil
		}
		check(t, one, want, "steps", 3, "facts", "scope")
		if where := s.inDatabase("Zebra4417"); where != nil {
			t.Errorf("names %v: in %v", names, where)
		}
	}
	g := sayShop(t, "https://x/?token=Zebra4417&"+strings.Repeat("y", 900_000), nil)
	s := newStand(t, g.config())
	s.post(callOrders)
	s.visit("GET", s.url+aboutServerPath+"/mcp/shop", "", "")
	s.wantSignIn("sign_in failed: asked about_server!wrong_name")
	var size int
	if err := s.db.QueryRow(`SELECT max(length(steps)) FROM mcp_signins`).Scan(&size); err != nil || size > 3000 || s.inDatabase("Zebra4417") != nil {
		t.Errorf("%v: a row of %d, in %v", err, size, s.inDatabase("Zebra4417"))
	}
}

// «Needs a key» does not promise a sign-in that failed.
func TestSignIn_WayThatFailed(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	way := func(want string) {
		t.Helper()
		s.post(callOrders)
		s.m.rec.queue.Flush()
		if got, _ := s.m.signInWay("shop"); got != want {
			t.Errorf("sign_in is %v, want %s", got, want)
		}
	}
	s.post(callOrders)
	a := s.signAgent()
	a.register(a.back)
	way("works")
	g.repeats = true
	a.change(a.arrive().Get("code"))
	way("fails")
	s.signAgent() // the descriptions are as good as before
	way("fails")
	g.repeats = false
	_, got := a.change(a.arrive().Get("code"))
	way("works")
	g.mu.Lock()
	g.secrets = slices.DeleteFunc(g.secrets, func(v string) bool { return v == got["access_token"] })
	g.mu.Unlock()
	s.post(callOrders, "Authorization", "Bearer "+got["access_token"].(string))
	way("fails")

	// An agent that does not wait for the answer says nothing of the server.
	g = newSignShop(t)
	g.signInAt = upstream(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	s = newStand(t, g.config())
	s.post(callOrders)
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	req, _ := http.NewRequestWithContext(ctx, "GET", s.url+aboutServerPath+"/mcp/shop", nil)
	if resp, err := http.DefaultTransport.RoundTrip(req); err == nil {
		resp.Body.Close()
		t.Error("it waited")
	}
	time.Sleep(200 * time.Millisecond)
	s.wantSignIns("the agent left")
	if got, _ := s.m.signInWay("shop"); got != nil {
		t.Errorf("the agent left: %v", got)
	}
}

// A database that is busy holds up neither the sign-in nor the call, and what
// happened meanwhile is there after.
func TestSignIn_BusyDatabase(t *testing.T) {
	db, err := storage.OpenPooled("file:"+filepath.Join(t.TempDir(), "e.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(300)", 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	g := newSignShop(t)
	s := standOn(t, db, g.config())
	s.post(callOrders)
	a := s.signAgent()
	a.register(a.back)
	code := a.arrive().Get("code")
	s.m.rec.queue.Flush()
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, got := a.change(code)
	s.m.signInCall(s.m.servers["shop"], http.Header{"Authorization": {"Bearer " + got["access_token"].(string)}}, time.Now(), &http.Response{StatusCode: 200})
	a.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {got["refresh_token"].(string)}})
	if took := time.Since(began); took > 250*time.Millisecond {
		t.Errorf("the agent waited %v", took)
	}
	time.Sleep(500 * time.Millisecond) // one try has failed
	if _, err := c.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	want := wholeSignIn + " call"
	for range 30 {
		if _, short := s.signIns(); short[0] == want {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.wantSignIns("after", want)
}

func TestSignIn_FirstCall(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	a := s.signAgent()
	a.register(a.back)
	_, got := a.change(a.arrive().Get("code"))
	answers := func(status int) {
		s.m.signInCall(s.m.servers["shop"], http.Header{"Authorization": {"Bearer " + got["access_token"].(string)}}, time.Now(),
			&http.Response{StatusCode: status, Header: http.Header{"Www-Authenticate": {`Bearer error="insufficient_scope"`}}})
	}
	answers(503)
	s.wantSignIn("sign_in done: about_server about_sign_in register browser back token")
	answers(403)
	one := s.wantSignIn("sign_in failed: about_server about_sign_in register browser back token call!not_allowed")
	check(t, one, "insufficient_scope", "steps", 6, "said")
}

func TestSignIn_ClearedAndFlooded(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	a := s.signAgent()
	a.register(a.back)
	s.m.forgetSignIns("another")
	s.wantSignIn("sign_in open: about_server about_sign_in register")
	s.api("DELETE", "calls", 200)
	s.wantSignIns("cleared")
	a.change(a.arrive().Get("code"))
	s.wantSignIns("only what came after", "sign_in done: browser back token")

	for i := range 2 * signInsKept { // any page can send a browser there
		s.visit("GET", a.server["issuer"].(string)+"/authorize?client_id=x"+fmt.Sprint(i), "", "")
	}
	s.wantSignIns("the real one stays", "sign_in failed: browser!client_not_known", "sign_in done: browser back token")
	if s.m.signs.list[len(s.m.signs.list)-1].client != "" {
		t.Error("the id of a stranger is kept")
	}
}

// The step is known as the agent's, or a stranger's, also when it fails early.
func TestSignIn_WhoseFailedStep(t *testing.T) {
	g := newSignShop(t)
	s := newStand(t, g.config())
	a := s.signAgent()
	a.register(a.back)
	a.browse(a.address() + "&state=2")
	s.wantSignIns("a parameter twice", "sign_in failed: about_server about_sign_in register browser!wrong_request")
	a.change(a.arrive().Get("code"))
	b := s.signAgent()
	b.register(b.back)

	g.signInAt = upstream(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	s.m.signs.mu.Lock()
	clear(s.m.signs.known)
	s.m.signs.mu.Unlock()
	b.browse(b.address())
	for i := range 20 {
		id := "&client_id=x" + fmt.Sprint(i)
		s.visit("POST", a.server["token_endpoint"].(string), "application/x-www-form-urlencoded", "grant_type=refresh_token&refresh_token=x"+id)
		s.visit("GET", a.server["authorization_endpoint"].(string)+"?response_type=code"+id, "", "")
	}
	s.wantSignIns("one of each for the strangers", "sign_in failed: browser!no_sign_in", "refresh failed: token!no_sign_in",
		"sign_in failed: about_server about_sign_in register browser!no_sign_in",
		"sign_in done: browser back token", "sign_in failed: about_server about_sign_in register browser!wrong_request")
}

func TestUnsaid(t *testing.T) {
	basic := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("me:pass-word-1234"))}}
	if got := unsaid("me:pass-word-1234 and pass-word-1234, ok", secretsOf(basic, nil)); got != "*** and ***, ok" {
		t.Error(got)
	}
}
