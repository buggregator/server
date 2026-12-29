package httpdumps

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// serviceSpec has what broke or matters in the real specs: a surrogate pair
// (Twilio), {Sid}.json paths (Twilio), /x/{id} before /x/receiving (Resend),
// ?beta=true paths (OpenAI), a base path.
const serviceSpec = `{
  "openapi": "3.0.1",
  "info": {"title": "Spec title \ud83d\ude00"},
  "servers": [{"url": "https://api.example.com/v1"}],
  "paths": {
    "/emails/{id}": {"get": {"operationId": "getEmail", "summary": "One email", "tags": ["Emails"],
      "responses": {"200": {"content": {"application/json": {"schema": {"type": "object", "properties": {"id": {"type": "string"}, "n": {"type": "integer", "example": 7}, "f": {"type": "number", "example": 1.5}}}}}}}}},
    "/emails/receiving": {"get": {"operationId": "receiving", "responses": {"200": {"content": {"application/json": {"example": {"list": "\ud83d\ude00"}}}}}}},
    "/emails": {"post": {"operationId": "send", "deprecated": true, "responses": {"201": {"description": "ok"}}}},
    "/emails/{id}?beta=true": {"get": {"responses": {"200": {"description": "ok"}}}},
    "/Messages/{Sid}.json": {"get": {"operationId": "fetchMessage",
      "responses": {"200": {"content": {"application/json": {"schema": {"type": "object", "properties": {"Sid": {"type": "string"}}}}}}}}}
  }
}`

func ruleKeys(rules []MockRule) string {
	keys := make([]string, len(rules))
	for i, r := range rules {
		keys[i] = r.Method + " " + r.Path
	}
	return strings.Join(keys, ", ")
}

func TestOpenAPI_Operations(t *testing.T) {
	for _, c := range []struct {
		name string
		ops  []string
		want string // rules in order
		err  string
	}{
		{"all, specific first", nil, "GET /v1/emails/receiving, GET /v1/emails/{id}, POST /v1/emails, GET /v1/Messages/{Sid}.json", ""},
		{"star", []string{"*"}, "GET /v1/emails/receiving, GET /v1/emails/{id}, POST /v1/emails, GET /v1/Messages/{Sid}.json", ""},
		{"one", []string{"POST /emails"}, "POST /v1/emails", ""},
		{"with the base path, any case of the method", []string{"post /v1/emails"}, "POST /v1/emails", ""},
		{"another parameter name", []string{"GET /emails/{email_id}", "GET /Messages/{id}.json"}, "GET /v1/emails/{id}, GET /v1/Messages/{Sid}.json", ""},
		{"wrong method", []string{"POST /emails", "DELETE /emails"}, "", "not in the spec: DELETE /emails"},
		{"not an operation", []string{"/emails"}, "", "is not METHOD /path"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res, err := buildOpenAPIRules([]byte(serviceSpec), OpenAPIImport{Operations: c.ops})
			if c.err != "" {
				var verr ValidationError
				if !errors.As(err, &verr) || !strings.Contains(verr["operations"], c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := ruleKeys(res.Rules); got != c.want {
				t.Errorf("rules = %s\nwant    %s", got, c.want)
			}
		})
	}
}

// JSON is read as JSON: escapes YAML refuses, numbers as written; a broken
// document says where.
func TestOpenAPI_JSON(t *testing.T) {
	res := importSpec(t, serviceSpec, OpenAPIImport{})
	if res.Title != "Spec title 😀" {
		t.Errorf("title = %q", res.Title)
	}
	if body := ruleBy(t, res.Rules, "GET", "/v1/emails/receiving").Body; !strings.Contains(body, "😀") {
		t.Errorf("example = %s", body)
	}
	got := renderFor(t, ruleBy(t, res.Rules, "GET", "/v1/emails/{id}"), "/v1/emails/e_1")
	var v map[string]any
	if err := json.Unmarshal([]byte(got), &v); err != nil || v["id"] != "e_1" || v["n"] != 7.0 || v["f"] != 1.5 {
		t.Errorf("body = %s (%v)", got, err)
	}
	if _, err := buildOpenAPIRules([]byte(`{"openapi": "3.0.0", "paths": {"/a": [}}`), OpenAPIImport{}); err == nil || !strings.Contains(err.Error(), "invalid character") {
		t.Errorf("broken JSON: %v", err)
	}
	// YAML may start with a brace too.
	if _, err := buildOpenAPIRules([]byte(`{openapi: 3.0.0, paths: {/a: {get: {responses: {200: {description: ok}}}}}}`), OpenAPIImport{}); err != nil {
		t.Errorf("flow YAML: %v", err)
	}
	if _, err := buildOpenAPIRules([]byte("openapi: 3.0.0\n"+strings.Repeat("#", maxOpenAPIYAML)), OpenAPIImport{}); err == nil || !strings.Contains(err.Error(), "at most 10 MB") {
		t.Errorf("large YAML: %v", err)
	}
}

func TestMockPath_ParamWithSuffix(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		match         bool
		params        map[string]string
	}{
		{"/Messages/{Sid}.json", "/Messages/SM1.json", true, map[string]string{"Sid": "SM1"}},
		{"/Messages/{Sid}.json", "/Messages/SM1", false, nil},
		{"/Messages/{Sid}.json", "/Messages/.json", false, nil},
		{"/files/v{n}", "/files/v2", true, map[string]string{"n": "2"}},
		{"/users/{id}", "/users/a.json", true, map[string]string{"id": "a.json"}},
	} {
		if err := validateMockPath(c.pattern); err != nil {
			t.Errorf("%s: %v", c.pattern, err)
		}
		if got := matchMockPath(c.pattern, c.path); got != c.match {
			t.Errorf("%s on %s = %v", c.pattern, c.path, got)
		}
		if c.match {
			for k, v := range c.params {
				if got := mockPathParams(c.pattern, c.path)[k]; got != v {
					t.Errorf("%s on %s: %s = %q, want %q", c.pattern, c.path, k, got, v)
				}
			}
		}
	}
	for _, bad := range []string{"/{", "/}", "/{}", "/{}.json", "/{a}{b}.json", "/a{"} {
		if err := validateMockPath(bad); err == nil && bad != "/a{" { // "/a{" has always been plain text
			t.Errorf("%s is accepted", bad)
		}
	}
}

// withService puts one service in the list, served by a fake download.
func withService(t *testing.T, env *mockEnv, ops ...string) {
	t.Helper()
	old := mockServices
	mockServices = []MockService{{ID: "mailer", Name: "Mailer", URL: "https://specs.example.com/mailer.json", Operations: ops}}
	t.Cleanup(func() { mockServices = old })
	env.mod.mocks.fetch = func(_ context.Context, url string) ([]byte, error) {
		if url != "https://specs.example.com/mailer.json" {
			t.Errorf("downloaded %s", url)
		}
		return []byte(serviceSpec), nil
	}
}

func TestMockServices_API(t *testing.T) {
	env := newMockEnv(t, nil)
	withService(t, env, "POST /emails", "GET /gone")
	post := func(path, body string) (int, map[string]any) {
		w := env.do(t, "POST", path, body, map[string]string{"Content-Type": "application/json"})
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %s", path, w.Body.String())
		}
		return w.Code, out
	}

	if w := env.do(t, "GET", "/api/mocks/services", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"mailer"`) {
		t.Errorf("services: %d %s", w.Code, w.Body.String())
	}

	code, out := post("/api/mocks/import/openapi/operations", `{"service":"mailer"}`)
	ops, _ := out["operations"].([]any)
	if code != 200 || out["group"] != "openapi:Mailer" || out["base_path"] != "/v1" || len(ops) != 4 {
		t.Fatalf("operations: %d %v", code, out)
	}
	for _, o := range ops {
		op := o.(map[string]any)
		if op["recommended"] != (op["operation"] == "POST /emails") {
			t.Errorf("recommended: %v", op)
		}
	}
	if len(env.mod.mocks.list()) != 0 {
		t.Error("the list of operations stored rules")
	}

	// One click: the usual operations; one the service dropped is reported.
	code, out = post("/api/mocks/import/openapi", `{"service":"mailer"}`)
	if code != 200 || out["group"] != "openapi:Mailer" || ruleKeys(env.mod.mocks.list()) != "POST /v1/emails" {
		t.Fatalf("import: %d %v", code, out)
	}
	if sk, _ := out["skipped"].([]any); len(sk) != 1 || sk[0].(map[string]any)["path"] != "/v1/gone" {
		t.Errorf("skipped = %v", out["skipped"])
	}
	if w := env.do(t, "POST", "/mock/v1/emails", "{}", nil); w.Code != 201 {
		t.Errorf("mock answered %d", w.Code)
	}
	// The caller's choice replaces the group.
	if code, out = post("/api/mocks/import/openapi", `{"service":"mailer","operations":["GET /emails/{id}"]}`); code != 200 || ruleKeys(env.mod.mocks.list()) != "GET /v1/emails/{id}" {
		t.Errorf("picked: %d %v", code, out)
	}

	// A refused import keeps the rules there were.
	for _, c := range []struct{ body, field string }{
		{`{"service":"nope"}`, "service"},
		{`{"service":"mailer","url":"https://x.example"}`, "spec"},
		{`{"service":"mailer","operations":["GET /gone"]}`, "operations"},
	} {
		code, out := post("/api/mocks/import/openapi", c.body)
		if errs, _ := out["errors"].(map[string]any); code != 422 || errs[c.field] == nil {
			t.Errorf("%s: %d %v", c.body, code, out)
		}
	}
	if ruleKeys(env.mod.mocks.list()) != "GET /v1/emails/{id}" {
		t.Errorf("rules = %s", ruleKeys(env.mod.mocks.list()))
	}
}

// Over a real connection: a client that is still sending reads the answer
// with the limit, not a closed connection.
func TestOpenAPI_TooLargeBody(t *testing.T) {
	env := newMockEnv(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readOpenAPIImport(w, r)
	}))
	defer srv.Close()
	body := io.MultiReader(strings.NewReader(`{"spec":"`), strings.NewReader(strings.Repeat("x", maxOpenAPIBody+(8<<20))), strings.NewReader(`"}`))
	resp, err := http.Post(srv.URL, "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(msg), "20 MB") {
		t.Errorf("%d %s", resp.StatusCode, msg)
	}
	big, _ := json.Marshal(map[string]string{"spec": strings.Repeat("x", MaxOpenAPISpec+1)})
	if w := env.do(t, "POST", "/api/mocks/import/openapi", string(big), map[string]string{"Content-Type": "application/json"}); w.Code != 422 || !strings.Contains(w.Body.String(), "20 MB") {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}

func TestMockServices_MCP(t *testing.T) {
	env := newMockEnv(t, nil)
	withService(t, env, "POST /emails")
	cs := connectMockTools(t, env, true)

	var services struct {
		Services []MockService `json:"services"`
	}
	if text, isErr := mockCall(t, cs, "mock_services_list", map[string]any{}, &services); isErr || len(services.Services) != 1 {
		t.Fatalf("services: %s", text)
	}
	var found struct {
		Total      int                `json:"total"`
		Operations []OpenAPIOperation `json:"operations"`
	}
	mockCall(t, cs, "mock_openapi_operations", map[string]any{"service": "mailer", "search": "get EMAIL", "limit": 1}, &found)
	if found.Total != 2 || len(found.Operations) != 1 || found.Operations[0].Operation != "GET /emails/{id}" {
		t.Errorf("operations = %+v", found)
	}
	if text, isErr := mockCall(t, cs, "mock_import_openapi", map[string]any{"service": "mailer", "operations": []string{"GET /emails/{id}"}}, nil); isErr {
		t.Fatalf("import: %s", text)
	}
	if got := ruleKeys(env.mod.mocks.list()); got != "GET /v1/emails/{id}" {
		t.Errorf("rules = %s", got)
	}
	if text, isErr := mockCall(t, cs, "mock_import_openapi", map[string]any{"service": "mailer", "operations": []string{"GET /nope"}}, nil); !isErr || !strings.Contains(text, "not in the spec") {
		t.Errorf("unknown operation: %s", text)
	}
	if tools := toolNames(t, connectMockTools(t, env, false)); tools["mock_services_list"] != nil || tools["mock_openapi_operations"] != nil {
		t.Error("import tools exist with mock_write off")
	}
}

// The list itself: ids are unique, every operation is one an import takes.
func TestMockServices_List(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range mockServices {
		if seen[s.ID] || s.Name == "" || !strings.HasPrefix(s.URL, "https://") || len(s.Operations) == 0 {
			t.Errorf("service %+v", s)
		}
		seen[s.ID] = true
		for _, op := range s.Operations {
			if method, _, ok := cutOperation(op); !ok || !mockMethods[method] {
				t.Errorf("%s: operation %q", s.ID, op)
			}
		}
	}
}

// Shapes the services' specs use: a root anyOf echoes the path parameter
// (Stripe's customer), a decimal is a number as text (Stripe), an example's
// value is only a $ref to a shared example (GitHub).
func TestOpenAPI_ServiceSchemas(t *testing.T) {
	res := importSpec(t, `
openapi: 3.0.0
paths:
  /customers/{customer}:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                anyOf:
                  - type: object
                    properties:
                      id: {type: string}
                      amount: {type: string, format: decimal}
                      owner:
                        anyOf:
                          - type: object
                            properties: {id: {type: string, enum: [own]}}
                  - {type: object}
  /issues/{n}:
    get:
      responses:
        "200":
          content:
            application/json:
              examples:
                default: {value: {$ref: "#/components/examples/issue"}}
components:
  examples:
    issue: {value: {number: 42}}
`, OpenAPIImport{})
	var got struct {
		ID, Amount string
		Owner      struct{ ID string }
	}
	body := renderFor(t, ruleBy(t, res.Rules, "GET", "/customers/{customer}"), "/customers/cus_9")
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.ID != "cus_9" || got.Owner.ID != "own" {
		t.Errorf("body = %s (%v)", body, err)
	}
	if _, err := strconv.ParseFloat(got.Amount, 64); err != nil {
		t.Errorf("amount = %q", got.Amount)
	}
	if body := ruleBy(t, res.Rules, "GET", "/issues/{n}").Body; !strings.Contains(body, `"number": 42`) {
		t.Errorf("example = %s", body)
	}
}

// add keeps what the group has, edits included, and puts a specific path
// before the parameter that would take it.
func TestOpenAPI_AddToGroup(t *testing.T) {
	env := newMockEnv(t, nil)
	withService(t, env, "GET /emails/{id}", "POST /emails")
	in := OpenAPIImport{Service: "mailer"}
	if _, err := importOpenAPI(context.Background(), env.mod.mocks, in, "api"); err != nil {
		t.Fatal(err)
	}
	edited := ruleBy(t, env.mod.mocks.list(), "GET", "/v1/emails/{id}")
	edited.Body, edited.Template = "mine", false
	if _, err := env.mod.mocks.update(edited.ID, edited); err != nil {
		t.Fatal(err)
	}

	in.Add, in.Operations = true, []string{"GET /emails/{id}", "GET /emails/receiving", "GET /Messages/{Sid}.json"}
	res, err := importOpenAPI(context.Background(), env.mod.mocks, in, "api")
	if err != nil {
		t.Fatal(err)
	}
	if got := ruleKeys(res.Rules); got != "GET /v1/emails/receiving, GET /v1/Messages/{Sid}.json" {
		t.Errorf("added = %s", got)
	}
	if got := ruleKeys(env.mod.mocks.list()); got != "GET /v1/emails/receiving, GET /v1/emails/{id}, POST /v1/emails, GET /v1/Messages/{Sid}.json" {
		t.Errorf("rules = %s", got)
	}
	if w := env.do(t, "GET", "/mock/v1/emails/7", "", nil); w.Body.String() != "mine" {
		t.Errorf("the edited rule answers %s", w.Body.String())
	}
	if w := env.do(t, "GET", "/mock/v1/emails/receiving", "", nil); !strings.Contains(w.Body.String(), "😀") {
		t.Errorf("receiving answers %s", w.Body.String())
	}
	// A double click: the operation is stored once.
	twice := in
	twice.Operations = []string{"*"}
	env.mod.mocks.deleteGroup("openapi:Mailer")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := importOpenAPI(context.Background(), env.mod.mocks, twice, "api"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := len(env.mod.mocks.list()); n != 4 {
		t.Errorf("%d rules after imports at once, want 4", n)
	}
	// Nothing left to add is no error.
	if res, err = importOpenAPI(context.Background(), env.mod.mocks, in, "api"); err != nil || len(res.Rules) != 0 {
		t.Errorf("again: %v, %d rules", err, len(res.Rules))
	}
}

// A rule is named by the summary; the id tells apart operations that share
// one, also when only one of them is imported.
func TestOpenAPI_RuleNames(t *testing.T) {
	long := strings.Repeat("слово ", 20)
	spec := `{"openapi": "3.0.0", "info": {"title": "Names"}, "paths": {
    "/customers": {"post": {"operationId": "PostCustomers", "summary": " Create a\n customer ", "responses": {"200": {}}}},
    "/account": {"get": {"operationId": "GetAccount", "summary": "Retrieve account", "responses": {"200": {}}}},
    "/accounts/{id}": {"get": {"summary": "Retrieve account", "responses": {"200": {}}}},
    "/ping": {"get": {"operationId": "Ping", "summary": "  ", "responses": {"200": {}}}},
    "/bare": {"get": {"responses": {"200": {}}}},
    "/beta": {"get": {"operationId": "Beta", "summary": "Answer", "responses": {"200": {}}}},
    "/beta?beta=true": {"get": {"operationId": "BetaQuery", "summary": "Answer", "responses": {"200": {}}}},
    "/long/a": {"get": {"operationId": "LongA", "summary": "` + long + `a", "responses": {"200": {}}}},
    "/long/b": {"get": {"operationId": "LongB", "summary": "` + long + `b", "responses": {"200": {}}}}
  }}`
	cut := strings.TrimSpace(strings.Repeat("слово ", 13)) + "…"
	want := map[string]string{
		"POST /customers":    "Create a customer",
		"GET /account":       "Retrieve account (GetAccount)",
		"GET /accounts/{id}": "Retrieve account (GET /accounts/{id})",
		"GET /ping":          "Ping",
		"GET /bare":          "GET /bare",
		"GET /beta":          "Answer",
		"GET /long/a":        cut + " (LongA)",
		"GET /long/b":        cut + " (LongB)",
	}
	all := importSpec(t, spec, OpenAPIImport{})
	if len(all.Rules) != len(want) {
		t.Fatalf("rules = %s, skipped %+v", ruleKeys(all.Rules), all.Skipped)
	}
	for op, name := range want {
		method, path, _ := strings.Cut(op, " ")
		if got := ruleBy(t, all.Rules, method, path).Name; got != name {
			t.Errorf("%s = %q, want %q", op, got, name)
		}
		if got := importSpec(t, spec, OpenAPIImport{Operations: []string{op}}).Rules[0].Name; got != name {
			t.Errorf("%s alone = %q, want %q", op, got, name)
		}
	}
}
