package httpdumps

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/modules/proxy"
)

func TestMatchHost(t *testing.T) {
	for _, tt := range []struct {
		pattern, host string
		want          bool
	}{
		{"", "anything:443", true},
		{"api.stripe.com", "api.stripe.com:443", true},
		{"api.stripe.com", "API.Stripe.com:443", true},
		{"api.stripe.com", "xapi.stripe.com:443", false},
		{"*.stripe.com", "api.stripe.com:443", true},
		{"*.stripe.com", "stripe.com:443", false},
		{"*.stripe.com", "api.stripe.com.evil.org:443", false},
		{"api.*.example.*", "api.eu.example.org:443", true},
		{"ab*ba", "aba:80", false},
		{"localhost:3000", "localhost:3000", true},
		{"localhost:3000", "localhost:3001", false},
		{"localhost", "localhost:3001", true},
	} {
		hostname, _, _ := strings.Cut(tt.host, ":")
		if got := matchHost(tt.pattern, hostname, tt.host); got != tt.want {
			t.Errorf("matchHost(%q, %q) = %v", tt.pattern, tt.host, got)
		}
	}
}

func TestProxyRule_Normalize(t *testing.T) {
	r := ProxyRule{Host: " API.Stripe.com ", Probability: 100}
	if err := r.Normalize(); err != nil {
		t.Fatal(err)
	}
	if r.Host != "api.stripe.com" || r.Method != "ANY" || r.Path != "/*" || r.Action != "respond" || r.Status != 200 {
		t.Errorf("defaults: %+v", r)
	}
	r = ProxyRule{Action: "reset", Status: 500, Body: "x", Probability: 100}
	if err := r.Normalize(); err != nil || r.Status != 0 || r.Body != "" {
		t.Errorf("a reset rule keeps an answer: %+v %v", r, err)
	}
	for field, bad := range map[string]ProxyRule{
		"host":        {Host: "https://api.stripe.com/", Probability: 100},
		"method":      {Method: "FETCH", Probability: 100},
		"path":        {Path: "v1", Probability: 100},
		"action":      {Action: "explode", Probability: 100},
		"status":      {Status: 101, Probability: 100},
		"headers":     {Headers: map[string]string{"X": "a\r\nY: b"}, Probability: 100},
		"body":        {Template: true, Body: "{{ if }}", Probability: 100},
		"delay_ms":    {DelayMs: MaxProxyRuleDelay + 1, Probability: 100},
		"jitter_ms":   {JitterMs: -1, Probability: 100},
		"probability": {Probability: 0},
	} {
		var verr ProxyRuleError
		if err := bad.Normalize(); !errors.As(err, &verr) || verr[field] == "" || len(verr) != 1 {
			t.Errorf("%s: err = %v", field, err)
		}
	}
}

func TestProxyRules_Intercept(t *testing.T) {
	s := newProxyRuleStore(nil)
	rolls := []int{}
	s.intN = func(n int) int { v := rolls[0]; rolls = rolls[1:]; return v }
	s.setConfig([]ProxyRule{
		{Name: "bad", Host: "a/b", Probability: 100},
		{Name: "sometimes", Host: "api.test", Path: "/pay", Action: "reset", Probability: 30},
		{Name: "tpl", Host: "api.test", Path: "/users/{id}", Method: "GET", Probability: 100, Template: true,
			Body: `{"id": {{ path "id" }}, "page": "{{ query "page" }}"}`, DelayMs: 100, JitterMs: 50},
		{Name: "big", Host: "api.test", Path: "/pay", Status: 402, Probability: 100,
			Conditions: []MockCondition{{In: "body", Name: "amount", Op: "equals", Value: "100"}}},
		{Name: "broken template", Path: "/tpl", Probability: 100, Template: true, Body: `{{ path "id" | json }}{{ repeat -1 }}`},
	})
	if n := len(s.list()); n != 4 {
		t.Fatalf("%d config rules, want 4 (the invalid one skipped)", n)
	}
	ask := func(method, url, body string) *proxy.Decision {
		return s.Intercept(httptest.NewRequest(method, url, nil), []byte(body))
	}

	rolls = []int{29}
	if d := ask("POST", "https://api.test/pay", `{"amount":100}`); d == nil || d.Action != "reset" {
		t.Errorf("roll 29 of 30: %+v", d)
	}
	rolls = []int{30} // a miss goes on to the next rule
	if d := ask("POST", "https://api.test/pay", `{"amount":100}`); d == nil || d.Status != 402 {
		t.Errorf("roll 30 of 30: %+v", d)
	}
	rolls = []int{99}
	if d := ask("POST", "https://api.test/pay", `{"amount":5}`); d != nil {
		t.Errorf("no rule should match: %+v", d)
	}
	rolls = []int{50}
	d := ask("GET", "https://api.test/users/42?page=2", "")
	if d == nil || string(d.Body) != `{"id": 42, "page": "2"}` || d.Delay != 150*time.Millisecond || d.Info["delay_ms"] != 150 {
		t.Errorf("template: %+v", d)
	}
	if d := ask("GET", "https://x.test/tpl", ""); d == nil || d.Status != 500 || d.Info["template_error"] == nil {
		t.Errorf("template error: %+v", d)
	}
}

func TestProxyRuleAPI(t *testing.T) {
	env := newMockEnv(t, nil)
	env.mod.SetProxyRules([]ProxyRule{{Name: "yaml", Host: "c.test", Probability: 100}})
	create := func(body string) ProxyRule {
		t.Helper()
		w := env.do(t, "POST", "/api/proxy/rules", body, nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		var r ProxyRule
		json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}
	a := create(`{"host":"a.test","status":500}`)
	b := create(`{"host":"b.test","action":"pass","delay_ms":10,"enabled":false}`)
	if !a.Enabled || a.Probability != 100 || a.Source != "api" || b.Enabled || b.Position != 1 {
		t.Fatalf("created %+v %+v", a, b)
	}

	for _, tt := range []struct {
		method, path, body string
		code               int
	}{
		{"POST", "/api/proxy/rules", `{"probability":0}`, 422},
		{"POST", "/api/proxy/rules", `{`, 400},
		{"PUT", "/api/proxy/rules/config-1", `{}`, 409},
		{"DELETE", "/api/proxy/rules/config-1", ``, 409},
		{"GET", "/api/proxy/rules/none", ``, 404},
		{"POST", "/api/proxy/rules/order", `{"ids":["config-1"]}`, 404},
		{"POST", "/api/proxy/rules/order", `{"ids":["` + b.ID + `","` + b.ID + `"]}`, 200},
		{"PUT", "/api/proxy/rules/" + a.ID, `{"host":"a2.test","status":429}`, 200},
	} {
		if w := env.do(t, tt.method, tt.path, tt.body, nil); w.Code != tt.code {
			t.Errorf("%s %s %s: %d, want %d: %s", tt.method, tt.path, tt.body, w.Code, tt.code, w.Body)
		}
	}

	// A new store over the same database reads the same rules.
	again := newProxyRuleStore(env.mod.db)
	if err := again.reload(); err != nil {
		t.Fatal(err)
	}
	got := again.list()
	if len(got) != 2 || got[0].ID != b.ID || got[0].Enabled || got[1].Host != "a2.test" || got[1].Status != 429 || got[1].CreatedAt != a.CreatedAt {
		t.Fatalf("stored rules: %+v", got)
	}
	if w := env.do(t, "DELETE", "/api/proxy/rules/"+a.ID, "", nil); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	if n := len(env.mod.proxyRules.list()); n != 2 { // yaml and b
		t.Fatalf("%d rules after the delete", n)
	}
}

func TestProxyMCP(t *testing.T) {
	env := newMockEnv(t, nil)
	cs := connectMockTools(t, env, true)
	var r ProxyRule
	if text, isErr := mockCall(t, cs, "proxy_rule_create", map[string]any{"host": "a.test", "status": 503}, &r); isErr || r.Source != "mcp" || !r.Enabled {
		t.Fatalf("create: %s", text)
	}
	mockCall(t, cs, "proxy_rule_update", map[string]any{"id": r.ID, "probability": 10}, &r)
	if r.Status != 503 || r.Probability != 10 {
		t.Fatalf("update changed more than asked: %+v", r)
	}
	if text, isErr := mockCall(t, cs, "proxy_rule_create", map[string]any{"action": "x"}, nil); !isErr || !strings.Contains(text, "action") {
		t.Fatalf("invalid rule: %s", text)
	}
	mockCall(t, cs, "proxy_rule_delete", map[string]any{"id": r.ID}, nil)
	if len(env.mod.proxyRules.list()) != 0 {
		t.Fatal("not deleted")
	}

	// Without write access only the readers are there.
	names := toolNames(t, connectMockTools(t, newMockEnv(t, nil), false))
	for _, n := range []string{"proxy_rule_create", "proxy_rule_update", "proxy_rule_delete", "http_dump_replay"} {
		if names[n] != nil {
			t.Errorf("%s offered without write access", n)
		}
	}
	for _, n := range []string{"proxy_rules_list", "http_dump_export"} {
		if names[n] == nil {
			t.Errorf("%s missing", n)
		}
	}
}
