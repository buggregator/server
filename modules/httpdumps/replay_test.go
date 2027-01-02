package httpdumps

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/testport"
	"github.com/buggregator/server/v2/modules/proxy"
)

var jsonType = map[string]string{"Content-Type": "application/json"}

func storePayload(t *testing.T, env *mockEnv, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	inc := &event.Incoming{UUID: event.GenerateUUID(), Type: "http-dump", Project: "default", Payload: raw}
	if err := env.mod.HandleIncoming(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return inc.UUID
}

// proxied stores an exchange as the HTTP proxy does.
func proxied(t *testing.T, env *mockEnv, method, target string, h http.Header, body string) string {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	return storePayload(t, env, proxy.DumpPayload(&proxy.CapturedRequest{
		Method: method, URL: target, URI: r.URL.Path, Host: r.URL.Host, Scheme: r.URL.Scheme,
		Headers: h, Query: r.URL.Query(), Body: []byte(body),
	}, &proxy.CapturedResponse{StatusCode: 201, Headers: http.Header{"Content-Type": {"text/plain"}, "Set-Cookie": {"s=1; Path=/"}}, Body: []byte("made")}, 12, ""))
}

// echo answers with what it got.
func echo(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"method": r.Method, "uri": r.RequestURI, "headers": r.Header, "body": string(body)})
	}))
	t.Cleanup(srv.Close)
	return srv
}

type echoed struct {
	Method, URI, Body string
	Headers           http.Header
}

func replay(t *testing.T, env *mockEnv, uuid, body string) (ReplayResult, echoed) {
	t.Helper()
	w := env.do(t, "POST", "/api/http-dump/"+uuid+"/replay", body, jsonType)
	if w.Code != 200 {
		t.Fatalf("replay: %d %s", w.Code, w.Body)
	}
	var res ReplayResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	var e echoed
	json.Unmarshal([]byte(res.Body), &e)
	return res, e
}

func TestReplay_RepeatsAProxiedRequest(t *testing.T) {
	env, up := newMockEnv(t, nil), echo(t)
	uuid := proxied(t, env, "POST", up.URL+"/a%2Fb?x=1&x=2&a=3", http.Header{
		"Authorization": {"Bearer t"}, "Content-Type": {"text/plain"}, "Content-Length": {"999"}, "Content-Encoding": {"gzip"},
	}, "hello")

	res, got := replay(t, env, uuid, "")
	if got.Method != "POST" || got.URI != "/a%2Fb?x=1&x=2&a=3" || got.Body != "hello" {
		t.Fatalf("sent %+v", got)
	}
	if got.Headers.Get("Authorization") != "Bearer t" || got.Headers.Get("Content-Encoding") != "" || got.Headers.Get("Content-Length") != "5" {
		t.Fatalf("headers %v", got.Headers)
	}

	d, err := loadDump(context.Background(), env.mod.db, res.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Response == nil || d.Response.Status != 200 || d.Project != "default" || d.Direct {
		t.Fatalf("stored %+v", d)
	}
	var raw string
	env.mod.db.QueryRow(`SELECT json_extract(payload, '$.replayed_from') FROM events WHERE uuid = ?`, res.UUID).Scan(&raw)
	if raw != uuid {
		t.Fatalf("replayed_from = %q", raw)
	}
	// A replay can be replayed.
	if _, again := replay(t, env, res.UUID, `{}`); again.Body != "hello" {
		t.Fatalf("second replay sent %+v", again)
	}
}

// The key of a model call is masked in its dump, so a replay gets it again; the
// replay's own dump must not hold it either.
func TestReplay_MasksTheKeyGivenAgain(t *testing.T) {
	const key = "sk-proj-abcdefghijklmnopqrstuvwxyz"
	env := newMockEnv(t, nil)
	var sent string // the answer that is given back hides the key
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent = r.Header.Get("Authorization") }))
	defer up.Close()
	stored := func(uuid string) (payload string) {
		t.Helper()
		if err := env.mod.db.QueryRow(`SELECT json_extract(payload, '$.request', '$.url') FROM events WHERE uuid = ?`, uuid).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	give := `{"headers":{"Authorization":"Bearer ` + key + `"}}`

	masked := proxied(t, env, "POST", up.URL+"/v1/chat/completions", http.Header{"Authorization": {"Bearer ***wxyz"}}, "{}")
	res, _ := replay(t, env, masked, give)
	if sent != "Bearer "+key {
		t.Errorf("sent %q", sent)
	}
	if p := stored(res.UUID); strings.Contains(p, key) || !strings.Contains(p, "***wxyz") {
		t.Errorf("stored %s", p)
	}
	// Any other request is stored as it was sent.
	plain := proxied(t, env, "POST", up.URL+"/x", http.Header{"Authorization": {"Bearer t"}}, "{}")
	if res, _ := replay(t, env, plain, give); !strings.Contains(stored(res.UUID), key) {
		t.Error("a request that is no model call was masked")
	}
}

// A masked key never goes out: the caller is told to give it again.
func TestReplay_RefusesAMaskedKey(t *testing.T) {
	env, up := newMockEnv(t, nil), echo(t)
	inHeader := proxied(t, env, "POST", up.URL+"/v1/chat/completions", http.Header{"Authorization": {"Bearer ***wxyz"}}, "{}")
	inURL := proxied(t, env, "POST", up.URL+"/v1beta/models/g:generateContent?key=***wxyz", nil, "{}")
	for _, uuid := range []string{inHeader, inURL} {
		if w := env.do(t, "POST", "/api/http-dump/"+uuid+"/replay", "", jsonType); w.Code != 422 || !strings.Contains(w.Body.String(), "masked") {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	}
	if _, got := replay(t, env, inHeader, `{"headers":{"Authorization":null}}`); got.Headers.Get("Authorization") != "" {
		t.Errorf("sent %v", got.Headers)
	}
}

func TestReplay_Overrides(t *testing.T) {
	env, up := newMockEnv(t, nil), echo(t)
	uuid := proxied(t, env, "POST", up.URL+"/old", http.Header{"X-A": {"1"}, "X-B": {"2"}}, "old")
	_, got := replay(t, env, uuid, `{"url":"`+up.URL+`/new?q=1","method":"put","headers":{"x-a":null,"X-B":"3","X-C":"4"},"body":""}`)
	if got.Method != "PUT" || got.URI != "/new?q=1" || got.Body != "" {
		t.Fatalf("sent %+v", got)
	}
	if got.Headers.Get("X-A") != "" || got.Headers.Get("X-B") != "3" || got.Headers.Get("X-C") != "4" {
		t.Fatalf("headers %v", got.Headers)
	}
}

func TestReplay_ShowsRedirectsAndFailures(t *testing.T) {
	env, up := newMockEnv(t, nil), echo(t)
	if res, _ := replay(t, env, proxied(t, env, "GET", up.URL+"/redirect", nil, ""), ""); res.StatusCode != 302 {
		t.Fatalf("a redirect was followed: %+v", res)
	}
	uuid := proxied(t, env, "GET", "http://"+testport.Nobody+"/", nil, "")
	if res, _ := replay(t, env, uuid, ""); res.Error == "" || res.StatusCode != 0 || res.UUID == "" {
		t.Fatalf("no answer: %+v", res)
	}
	// Cloud metadata is refused at dial time, in every mode.
	if res, _ := replay(t, env, uuid, `{"url":"http://169.254.169.254/latest/"}`); !strings.Contains(res.Error, "not allowed") {
		t.Fatalf("metadata address: %+v", res)
	}
	env.mod.SetReplayTo(MockProxyPublic)
	if res, _ := replay(t, env, uuid, `{"url":"`+up.URL+`"}`); !strings.Contains(res.Error, "not allowed") {
		t.Fatalf("a local address in public mode: %+v", res)
	}
}

func TestReplay_Refusals(t *testing.T) {
	env := newMockEnv(t, nil)
	direct := storePayload(t, env, map[string]any{"host": "localhost:8000", "request": map[string]any{"method": "POST", "uri": "hook", "body": "x"}})
	cut := proxied(t, env, "POST", "http://127.0.0.1:1/", nil, strings.Repeat("x", proxy.MaxCapturedBody+1))
	binary := proxied(t, env, "POST", "http://127.0.0.1:1/", nil, "\xff\xfe")
	upload := storePayload(t, env, map[string]any{"host": "h", "url": "http://127.0.0.1:1/", "request": map[string]any{
		"method": "POST", "uri": "/", "headers": map[string]any{"Content-Type": []string{"multipart/form-data; boundary=x"}}}})

	for name, tt := range map[string]struct {
		uuid, body, field string
		headers           map[string]string
		code              int
	}{
		"sent to Buggregator": {direct, `{}`, "url", jsonType, 422},
		"cut body":            {cut, `{}`, "body", jsonType, 422},
		"binary body":         {binary, `{}`, "body", jsonType, 422},
		"upload":              {upload, `{}`, "body", jsonType, 422},
		"scheme":              {direct, `{"url":"file:///etc/passwd"}`, "url", jsonType, 422},
		"credentials in url":  {direct, `{"url":"http://u:p@h/"}`, "url", jsonType, 422},
		"header line break":   {direct, `{"url":"http://h/","headers":{"X":"a\r\nb"}}`, "headers", jsonType, 422},
		"cross-site form":     {direct, `{}`, "", map[string]string{"Content-Type": "text/plain"}, 415},
		"unknown dump":        {"none", `{}`, "", jsonType, 404},
	} {
		w := env.do(t, "POST", "/api/http-dump/"+tt.uuid+"/replay", tt.body, tt.headers)
		var out struct{ Errors map[string]string }
		json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != tt.code || (tt.field != "" && out.Errors[tt.field] == "") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	env.mod.SetReplayTo(MockProxyOff)
	if w := env.do(t, "POST", "/api/http-dump/"+direct+"/replay", `{"url":"http://h/"}`, jsonType); w.Code != 403 {
		t.Errorf("off: %d", w.Code)
	}
}

func export(t *testing.T, env *mockEnv, format string, uuids ...string) string {
	t.Helper()
	w := env.do(t, "GET", "/api/http-dumps/export?format="+format+"&uuids="+strings.Join(uuids, ","), "", nil)
	if w.Code != 200 {
		t.Fatalf("export: %d %s", w.Code, w.Body)
	}
	return w.Body.String()
}

func TestExport_Curl(t *testing.T) {
	env := newMockEnv(t, nil)
	uuid := proxied(t, env, "PUT", "https://api.example.com/a?b=1&c=2", http.Header{
		"X-Name": {"it's"}, "Accept-Encoding": {"gzip"}, "Content-Length": {"3"}, "X-Empty": {""},
	}, "a'b\n$HOME `id`")
	want := `curl -X PUT 'https://api.example.com/a?b=1&c=2' \
  --compressed \
  -H 'X-Empty;' \
  -H 'X-Name: it'\''s' \
  -H 'Content-Type:' \
  --data-raw 'a'\''b
$HOME ` + "`id`'\n"
	if got := export(t, env, "curl", uuid); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// The command, run by a real shell, sends the captured request.
func TestExport_CurlRuns(t *testing.T) {
	for _, tool := range []string{"sh", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	env, up := newMockEnv(t, nil), echo(t)
	body := "{\"a\":\"it's $HOME `id` \\\\ \\\"q\\\"\"}\n@file\n"
	uuid := proxied(t, env, "PATCH", up.URL+"/x[1]?q={a}&z=%20", http.Header{"X-Quote": {`a'b"c $x`}, "Content-Type": {"application/json"}}, body)
	cmd := exec.Command("sh", "-c", export(t, env, "curl", uuid))
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var got echoed
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Method != "PATCH" || got.URI != "/x[1]?q={a}&z=%20" || got.Body != body || got.Headers.Get("X-Quote") != `a'b"c $x` {
		t.Fatalf("curl sent %+v", got)
	}
}

func TestExport_HTTPFile(t *testing.T) {
	env := newMockEnv(t, nil)
	a := proxied(t, env, "POST", "https://api.example.com/a", http.Header{"Content-Type": {"application/json"}}, `{"a":1}`)
	b := proxied(t, env, "GET", "https://api.example.com/b", nil, "")
	want := "POST https://api.example.com/a\nContent-Type: application/json\n\n{\"a\":1}\n\n###\n\nGET https://api.example.com/b\n"
	if got := export(t, env, "http", a, b); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
}

func TestExport_HAR(t *testing.T) {
	env := newMockEnv(t, nil)
	a := proxied(t, env, "POST", "https://api.example.com/a?x=1&x=2", http.Header{"Content-Type": {"application/json"}, "Cookie": {"k=v"}}, `{"a":1}`)
	cut := proxied(t, env, "POST", "https://api.example.com/big", nil, strings.Repeat("x", proxy.MaxCapturedBody+1))
	mocked := storePayload(t, env, map[string]any{"host": "localhost:8000", "request": map[string]any{"method": "GET", "uri": "mock/users"},
		"mock": map[string]any{"status": 404, "headers": map[string]string{"Content-Type": "text/plain"}, "body": "no"}})

	var har struct {
		Log struct {
			Version string
			Entries []harEntry
		}
	}
	if err := json.Unmarshal([]byte(export(t, env, "har", a, cut, mocked)), &har); err != nil {
		t.Fatal(err)
	}
	if har.Log.Version != "1.2" || len(har.Log.Entries) != 3 {
		t.Fatalf("%+v", har)
	}
	e := har.Log.Entries[0]
	if e.Request.PostData.Text != `{"a":1}` || len(e.Request.QueryString) != 2 || e.Request.Cookies[0] != (harNameValue{"k", "v"}) {
		t.Errorf("request %+v", e.Request)
	}
	if e.Response.Status != 201 || e.Response.Content.Text != "made" || e.Response.Cookies[0].Name != "s" || e.Time != 12 {
		t.Errorf("response %+v", e.Response)
	}
	if p := har.Log.Entries[1].Request.PostData; p.Text != "" || !strings.Contains(p.Comment, "512 KB") {
		t.Errorf("cut body: %+v", p)
	}
	if e := har.Log.Entries[2]; e.Response.Status != 404 || e.Request.URL != "http://localhost:8000/mock/users" {
		t.Errorf("mock: %+v", e)
	}
}

// An answer that broke off does not pass for a whole one with its status.
func TestCutAnswerIsTold(t *testing.T) {
	env := newMockEnv(t, nil)
	whole := proxied(t, env, "GET", "https://api.example.com/whole", nil, "")
	cut := storePayload(t, env, proxy.DumpPayload(
		&proxy.CapturedRequest{Method: "GET", URL: "https://api.example.com/cut", URI: "/cut", Host: "api.example.com", Scheme: "https"},
		&proxy.CapturedResponse{StatusCode: 200, Body: []byte("par"), Cut: &proxy.Cut{By: proxy.CutByServer, Error: "unexpected EOF"}}, 12, ""))

	var har struct{ Log struct{ Entries []harEntry } }
	if err := json.Unmarshal([]byte(export(t, env, "har", whole, cut)), &har); err != nil {
		t.Fatal(err)
	}
	if got := har.Log.Entries[0].Response.Comment; got != "" {
		t.Errorf("whole answer in HAR: %q", got)
	}
	if got := har.Log.Entries[1].Response.Comment; got != "not whole, cut by the server: unexpected EOF" {
		t.Errorf("cut answer in HAR: %q", got)
	}

	list, err := listHTTP(context.Background(), env.mod.db, httpListInput{})
	if err != nil || len(list) != 2 {
		t.Fatalf("%v %v", list, err)
	}
	for _, item := range list {
		want := any(nil)
		if item["uuid"] == cut {
			want = "server"
		}
		if item["cut_by"] != want {
			t.Errorf("http_list %v: cut_by %v, want %v", item["path"], item["cut_by"], want)
		}
	}
}

// An export of a request sent to Buggregator itself can be sent again: it keeps
// the path and what names the type and the project, not the pipeline's headers.
func TestExport_DirectDumpKeepsTypeAndProject(t *testing.T) {
	env := newMockEnv(t, nil)
	r := httptest.NewRequest("POST", "/webhooks/payments", strings.NewReader(`{"a":1}`))
	r.Host = "localhost:8000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Buggregator-Event", "http-dump")
	r.Header.Set("X-Buggregator-Project", "shop")
	r.Header.Set("X-Buggregator-Detected-Type", "http-dump")
	r.Header.Set("X-Buggregator-Detected-Project", "shop")
	r.SetBasicAuth("http-dump", "shop")
	auth := r.Header.Get("Authorization")
	inc, err := (&handler{}).Handle(r)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(inc.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(inc.Payload), "X-Buggregator-Detected-") {
		t.Errorf("the pipeline's headers are stored: %s", inc.Payload)
	}
	uuid := storePayload(t, env, payload)
	// Dumps stored before still have them.
	payload["request"].(map[string]any)["headers"].(map[string]any)["X-Buggregator-Detected-Type"] = []string{"http-dump"}
	old := storePayload(t, env, payload)
	for _, id := range []string{uuid, old} {
		for _, format := range []string{"curl", "http", "har"} {
			got := export(t, env, format, id)
			for _, want := range []string{"http://localhost:8000/webhooks/payments", "Content-Type", "X-Buggregator-Event", "X-Buggregator-Project", auth} {
				if !strings.Contains(got, want) {
					t.Errorf("%s: no %s in\n%s", format, want, got)
				}
			}
			if strings.Contains(got, "X-Buggregator-Detected-") {
				t.Errorf("%s:\n%s", format, got)
			}
		}
	}

	// A replay goes to a real API: none of them.
	_, sent := replay(t, env, uuid, `{"url":"`+echo(t).URL+`/x"}`)
	for k := range sent.Headers {
		if strings.HasPrefix(k, "X-Buggregator-") || k == "Authorization" {
			t.Errorf("replay sent %s", k)
		}
	}
}

func TestExport_ProxiedDumpHasNoBuggregatorHeaders(t *testing.T) {
	env := newMockEnv(t, nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("http-dump", "shop")
	uuid := proxied(t, env, "GET", "https://api.example.com/a", http.Header{
		"X-Buggregator-Event": {"http-dump"}, "X-Buggregator-Project": {"shop"},
		"Authorization": r.Header["Authorization"], "X-Mine": {"1"},
	}, "")
	for _, format := range []string{"curl", "http", "har"} {
		if got := export(t, env, format, uuid); strings.Contains(got, "X-Buggregator-") || strings.Contains(got, "Authorization") || !strings.Contains(got, "X-Mine") {
			t.Errorf("%s:\n%s", format, got)
		}
	}
}

func TestExport_BadInput(t *testing.T) {
	env := newMockEnv(t, nil)
	for query, code := range map[string]int{"format=curl": 400, "format=pdf&uuids=a": 400, "format=har&uuids=none": 404} {
		if w := env.do(t, "GET", "/api/http-dumps/export?"+query, "", nil); w.Code != code {
			t.Errorf("%s: %d", query, w.Code)
		}
	}
}

// Captured text must not become .http syntax: a second request, a local file
// or a variable.
func TestExport_HTTPFileKeepsCapturedTextInert(t *testing.T) {
	env := newMockEnv(t, nil)
	send := func(target string, h http.Header, body string) string {
		return export(t, env, "http", proxied(t, env, "POST", target, h, body))
	}
	for name, body := range map[string]string{
		"separator": "a\n### b\nPOST http://evil.test/\n\nx",
		"after CR":  "a\r### b",
		"file":      "< /etc/passwd",
		"file enc":  "a\n  <@latin1 /etc/passwd",
		"script":    "a\n> {% client.log(1) %}",
		"variable":  "{{$env.HOME}}",
		"nbsp":      "<\u00a0/etc/hostname",
		"vtab":      "a\n<\v/etc/hostname",
		"em space":  "<\u2003/etc/hostname",
		"BOM":       "<\ufeff/etc/hostname",
		"nbsp sep":  "a\n\u00a0### b",
	} {
		got := send("https://api.example.com/a", nil, body)
		if !strings.HasPrefix(got, "# The body is not included: ") || !strings.HasSuffix(got, "\nPOST https://api.example.com/a\n") {
			t.Errorf("%s: %q", name, got)
		}
	}
	for _, body := range []string{"<?xml version=\"1.0\"?>\n<a>1 > 0</a>", "# title\n## part", `{"a":{"b":1}}`} {
		if got := send("https://api.example.com/a", nil, body); !strings.HasSuffix(got, "\n\n"+body+"\n") {
			t.Errorf("a harmless body is missing: %q", got)
		}
	}
	got := send("https://api.example.com/a?q={{$env.HOME}}", http.Header{"X-A": {"{{x}}"}, "X-B": {"1"}}, "")
	if strings.Contains(got, "{{$") || strings.Contains(got, "{{x") || !strings.Contains(got, "%7B%7B$env") || !strings.Contains(got, "\nX-B: 1\n") {
		t.Errorf("url and headers: %q", got)
	}
	for name, d := range map[string]*dumpRequest{
		"method": {Method: "###", URL: "http://api.test/a", Headers: http.Header{}, Body: "GET http://evil.test/"},
		"header": {Method: "POST", URL: "http://api.test/a", Headers: http.Header{"###": {"x"}}, Body: "GET http://evil.test/"},
	} {
		if got := httpFileRequest(d); strings.Contains("\n"+got, "\n###") || !strings.HasPrefix(got, "# The "+map[string]string{"method": "request", "header": "header"}[name]) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestWithoutOwnHeaders_BasicAuth(t *testing.T) {
	for user, kept := range map[string]bool{"http-dump": false, "mock": false, "alice": true} {
		r := httptest.NewRequest("GET", "http://h/", nil)
		r.SetBasicAuth(user, "proj")
		if got := withoutOwnHeaders(r.Header).Get("Authorization") != ""; got != kept {
			t.Errorf("%s: kept = %v", user, got)
		}
	}
}

// A body cut by the sender (Trap) must not pass for the whole one.
func TestReplayAndExport_BodyCutBySender(t *testing.T) {
	env := newMockEnv(t, nil)
	id := storePayload(t, env, map[string]any{"host": "app.test", "request": map[string]any{
		"method": "POST", "uri": "a", "body": "abc", "body_truncated": true}})
	for _, format := range []string{"curl", "http"} {
		if got := export(t, env, format, id); !strings.HasPrefix(got, "# The body is not included: only the start") || strings.Contains(got, "abc") {
			t.Errorf("%s: %q", format, got)
		}
	}
	w := env.do(t, "POST", "/api/http-dump/"+id+"/replay", `{"url":"http://127.0.0.1:1/"}`, jsonType)
	if w.Code == 200 || !strings.Contains(w.Body.String(), "give the body to send") {
		t.Errorf("replay of a cut body: %d %s", w.Code, w.Body)
	}
}
