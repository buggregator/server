package smtp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

func TestRuleNormalize(t *testing.T) {
	tests := []struct {
		name    string
		rule    Rule
		wantErr string // a key of RuleError; "" = valid
	}{
		{"defaults", Rule{Reply: RuleReply{Code: 550}}, ""},
		{"bad stage", Rule{Stage: "helo", Reply: RuleReply{Code: 550}}, "stage"},
		{"2xx code", Rule{Reply: RuleReply{Code: 250}}, "reply.code"},
		{"enhanced class differs", Rule{Reply: RuleReply{Code: 550, Enhanced: "4.2.2"}}, "reply.enhanced"},
		{"enhanced ok", Rule{Reply: RuleReply{Code: 452, Enhanced: "4.2.2"}}, ""},
		{"multi-line message", Rule{Reply: RuleReply{Code: 550, Message: "a\r\nb"}}, "reply.message"},
		{"disconnect needs no code", Rule{Action: "disconnect"}, ""},
		{"accept without delay", Rule{Action: "accept"}, "delay_ms"},
		{"delay over max", Rule{Reply: RuleReply{Code: 451}, DelayMs: MaxRuleDelay + 1}, "delay_ms"},
		{"probability 101", Rule{Reply: RuleReply{Code: 451}, Probability: 101}, "probability"},
		{"subject at rcpt", Rule{Stage: "rcpt", Reply: RuleReply{Code: 550}, Conditions: []RuleCondition{{Field: "subject", Value: "x"}}}, "conditions.0"},
		{"to at mail", Rule{Stage: "mail", Reply: RuleReply{Code: 550}, Conditions: []RuleCondition{{Field: "to", Value: "x"}}}, "conditions.0"},
		{"from at auth", Rule{Stage: "auth", Reply: RuleReply{Code: 535}, Conditions: []RuleCondition{{Field: "from", Value: "x"}}}, "conditions.0"},
		{"header without name", Rule{Reply: RuleReply{Code: 550}, Conditions: []RuleCondition{{Field: "header", Value: "x"}}}, "conditions.0"},
		{"bad op", Rule{Reply: RuleReply{Code: 550}, Conditions: []RuleCondition{{Field: "from", Op: "regex"}}}, "conditions.0"},
		{"to at rcpt", Rule{Stage: "rcpt", Reply: RuleReply{Code: 550}, Conditions: []RuleCondition{{Field: "to", Value: "*@x"}}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.rule
			err := r.Normalize()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			verr, ok := err.(RuleError)
			if !ok || verr[tt.wantErr] == "" {
				t.Fatalf("want error on %q, got %v", tt.wantErr, err)
			}
		})
	}

	r := Rule{Reply: RuleReply{Code: 550}}
	r.Normalize()
	if r.Stage != StageData || r.Action != ActionReply || r.Probability != 100 || r.Reply.Message != defaultMessage {
		t.Errorf("defaults not filled: %+v", r)
	}
}

func TestGlobMatch(t *testing.T) {
	tests := []struct {
		pattern, s string
		want       bool
	}{
		{"*@example.com", "bob@example.com", true},
		{"*@example.com", "BOB@Example.COM", true},
		{"*@example.com", "bob@example.org", false},
		{"bob@*", "bob@x.y", true},
		{"a*b*c", "a--b--c", true},
		{"a*b*c", "a--c--b", false},
		{"exact@x", "exact@x", true},
		{"exact@x", "exact@xy", false},
		{"*", "", true},
	}
	for _, tt := range tests {
		if got := globMatch(tt.pattern, tt.s); got != tt.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", tt.pattern, tt.s, got, tt.want)
		}
	}
}

func TestRuleConditionHolds(t *testing.T) {
	subject := "Your Invoice #42"
	view := &sessionView{
		Stage: StageData, From: "app@shop.test", To: []string{"a@x.test", "b@full.test"}, Subject: &subject,
		Header: map[string][]string{"X-Mailer": {"PHPMailer"}},
	}
	tests := []struct {
		c    RuleCondition
		want bool
	}{
		{RuleCondition{Field: "to", Op: "equals", Value: "*@full.test"}, true}, // any recipient
		{RuleCondition{Field: "to", Op: "not_equals", Value: "*@full.test"}, false},
		{RuleCondition{Field: "from", Op: "equals", Value: "app@shop.test"}, true},
		{RuleCondition{Field: "subject", Op: "contains", Value: "invoice"}, true},
		{RuleCondition{Field: "header", Name: "X-Mailer", Op: "equals", Value: "phpmailer"}, true},
		{RuleCondition{Field: "header", Name: "X-Missing", Op: "not_exists"}, true},
		{RuleCondition{Field: "header", Name: "X-Missing", Op: "equals", Value: "*"}, false},
	}
	for _, tt := range tests {
		tt.c.normalize(StageData)
		if got := tt.c.holds(view); got != tt.want {
			t.Errorf("%s %q = %v, want %v", tt.c, tt.c.Value, got, tt.want)
		}
	}
}

// openRulesDB is an in-memory database with the core and SMTP migrations.
func openRulesDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.AddFromFS("smtp", migrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	return db
}

// startRulesSMTP runs the real SMTP server with the given config rules and
// returns its address, the store and the rule store.
func startRulesSMTP(t *testing.T, config ...Rule) (string, *storage.SQLiteStore, *ruleStore) {
	t.Helper()
	db := openRulesDB(t)
	store := storage.NewSQLiteStore(db)
	es := serverhttp.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	mod := New("127.0.0.1:0", nil, db)
	mod.SetRules(config)
	if err := mod.OnInit(db); err != nil {
		t.Fatal(err)
	}
	srv := newSMTPServer("127.0.0.1:0", es, nil, db, mod.rules)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { srv.server.Serve(l); close(done) }()
	t.Cleanup(func() { srv.server.Close(); <-done })
	return l.Addr().String(), store, mod.rules
}

// waitSMTP returns the stored SMTP payloads once there are want of them.
func waitSMTP(t *testing.T, store *storage.SQLiteStore, want int) []ParsedEmail {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		events, err := store.FindAll(context.Background(), event.FindOptions{Type: "smtp"})
		if err != nil {
			t.Fatal(err)
		}
		if len(events) >= want || time.Now().After(deadline) {
			out := make([]ParsedEmail, len(events))
			for i, e := range events {
				json.Unmarshal(e.Payload, &out[i])
			}
			if len(out) != want {
				t.Fatalf("stored %d smtp events, want %d", len(out), want)
			}
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func dial(t *testing.T, addr string) *smtp.Client {
	t.Helper()
	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Hello("localhost"); err != nil {
		t.Fatal(err)
	}
	return c
}

func writeData(c *smtp.Client, msg string) error {
	w, err := c.Data()
	if err != nil {
		return err
	}
	w.Write([]byte(msg))
	return w.Close()
}

const plainMail = "From: app@shop.test\r\nTo: a@ok.test\r\nSubject: Your Invoice 7\r\n\r\nbody\r\n"

// TestSMTPRules_RcptPartial: one recipient refused at RCPT, the other
// accepted; the message is stored with the refused one listed.
func TestSMTPRules_RcptPartial(t *testing.T) {
	addr, store, _ := startRulesSMTP(t, Rule{
		Name: "mailbox-full", Stage: StageRcpt,
		Conditions: []RuleCondition{{Field: FieldTo, Value: "*@full.test"}},
		Reply:      RuleReply{Code: 452, Enhanced: "4.2.2", Message: "Mailbox full"},
	})
	c := dial(t, addr)
	if err := c.Mail("app@shop.test"); err != nil {
		t.Fatal(err)
	}
	err := c.Rcpt("x@full.test")
	if err == nil || !strings.Contains(err.Error(), "452") || !strings.Contains(err.Error(), "Mailbox full") {
		t.Fatalf("RCPT x@full.test: want 452 Mailbox full, got %v", err)
	}
	if err := c.Rcpt("a@ok.test"); err != nil {
		t.Fatalf("RCPT a@ok.test: %v", err)
	}
	if err := writeData(c, plainMail); err != nil {
		t.Fatal(err)
	}
	c.Quit()

	got := waitSMTP(t, store, 1)[0]
	if got.Attempt || got.Rejected != nil {
		t.Errorf("accepted message marked: attempt=%v rejected=%+v", got.Attempt, got.Rejected)
	}
	if len(got.RejectedRecipients) != 1 || got.RejectedRecipients[0].Email != "x@full.test" ||
		got.RejectedRecipients[0].Code != 452 || got.RejectedRecipients[0].RuleName != "mailbox-full" {
		t.Errorf("rejected_recipients = %+v", got.RejectedRecipients)
	}
}

// TestSMTPRules_MailRefused: a MAIL FROM rule refuses; the attempt is
// stored without a body when the client resets.
func TestSMTPRules_MailRefused(t *testing.T) {
	addr, store, _ := startRulesSMTP(t, Rule{
		Stage: StageMail, Conditions: []RuleCondition{{Field: FieldFrom, Value: "*@blocked.test"}},
		Reply: RuleReply{Code: 550, Enhanced: "5.7.1", Message: "Sender blocked"},
	})
	c := dial(t, addr)
	err := c.Mail("bob@blocked.test")
	if err == nil || !strings.Contains(err.Error(), "550") || !strings.Contains(err.Error(), "5.7.1 Sender blocked") {
		t.Fatalf("MAIL: want 550 5.7.1 Sender blocked, got %v", err)
	}
	c.Reset()
	c.Quit()

	got := waitSMTP(t, store, 1)[0]
	if !got.Attempt || got.Rejected == nil || got.Rejected.Stage != StageMail || got.Rejected.Code != 550 {
		t.Fatalf("attempt = %+v, rejected = %+v", got.Attempt, got.Rejected)
	}
	if len(got.From) != 1 || got.From[0].Email != "bob@blocked.test" || got.Raw != "" {
		t.Errorf("attempt envelope: from=%+v raw=%q", got.From, got.Raw)
	}
}

// TestSMTPRules_DataRefused: a DATA rule on the subject refuses; the message
// is stored whole with the rejection.
func TestSMTPRules_DataRefused(t *testing.T) {
	addr, store, _ := startRulesSMTP(t, Rule{
		Name: "no-invoices", Conditions: []RuleCondition{{Field: FieldSubject, Op: OpContains, Value: "invoice"}},
		Reply: RuleReply{Code: 554, Message: "Spam"},
	})
	c := dial(t, addr)
	c.Mail("app@shop.test")
	c.Rcpt("a@ok.test")
	err := writeData(c, plainMail)
	if err == nil || !strings.Contains(err.Error(), "554") {
		t.Fatalf("DATA: want 554, got %v", err)
	}
	c.Quit()

	got := waitSMTP(t, store, 1)[0]
	if got.Attempt || got.Rejected == nil || got.Rejected.Stage != StageData || got.Rejected.RuleName != "no-invoices" {
		t.Fatalf("rejected = %+v attempt=%v", got.Rejected, got.Attempt)
	}
	if got.Subject != "Your Invoice 7" || got.Text == "" {
		t.Errorf("message not stored whole: subject=%q text=%q", got.Subject, got.Text)
	}
}

// TestSMTPRules_Disconnect: a RCPT rule drops the connection; the attempt
// is stored as dropped.
func TestSMTPRules_Disconnect(t *testing.T) {
	addr, store, _ := startRulesSMTP(t, Rule{Stage: StageRcpt, Action: ActionDisconnect})
	c := dial(t, addr)
	c.Mail("app@shop.test")
	if err := c.Rcpt("a@ok.test"); err == nil {
		t.Fatal("RCPT: want a dropped connection, got success")
	}
	got := waitSMTP(t, store, 1)[0]
	if !got.Attempt || got.Rejected == nil || got.Rejected.Action != ActionDisconnect || got.Rejected.Stage != StageRcpt {
		t.Fatalf("attempt=%v rejected=%+v", got.Attempt, got.Rejected)
	}
}

// TestSMTPRules_Auth: an AUTH rule for one project refuses its login; the
// other project logs in.
func TestSMTPRules_Auth(t *testing.T) {
	addr, _, _ := startRulesSMTP(t, Rule{Stage: StageAuth, Project: "locked", Reply: RuleReply{Code: 535, Enhanced: "5.7.8", Message: "Bad credentials"}})
	c := dial(t, addr)
	err := c.Auth(smtp.PlainAuth("", "locked", "x", "127.0.0.1"))
	if err == nil || !strings.Contains(err.Error(), "535") {
		t.Fatalf("AUTH locked: want 535, got %v", err)
	}
	c2 := dial(t, addr)
	if err := c2.Auth(smtp.PlainAuth("", "open", "x", "127.0.0.1")); err != nil {
		t.Fatalf("AUTH open: %v", err)
	}
}

// TestSMTPRules_DelayAndProbability: an accept rule pauses before the
// answer; a rule that loses its roll lets the step through.
func TestSMTPRules_DelayAndProbability(t *testing.T) {
	addr, store, rules := startRulesSMTP(t,
		Rule{Stage: StageMail, Conditions: []RuleCondition{{Field: FieldFrom, Value: "slow@x.test"}}, Action: ActionAccept, DelayMs: 300},
		Rule{Stage: StageMail, Probability: 30, Reply: RuleReply{Code: 451, Message: "Try later"}},
	)
	c := dial(t, addr)
	start := time.Now()
	if err := c.Mail("slow@x.test"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Errorf("MAIL answered after %v, want at least 300ms", d)
	}
	c.Reset()

	rules.roll = func() int { return 30 } // 30 >= 30 %: does not fire
	if err := c.Mail("a@x.test"); err != nil {
		t.Fatalf("lost roll: want success, got %v", err)
	}
	c.Reset()
	rules.roll = func() int { return 29 }
	if err := c.Mail("a@x.test"); err == nil || !strings.Contains(err.Error(), "451") {
		t.Fatalf("won roll: want 451, got %v", err)
	}
	c.Reset()
	c.Quit()
	waitSMTP(t, store, 1) // only the refused MAIL is an attempt
}

// TestRuleStore_LostRollFallsThrough: a matching rule that loses its roll is
// skipped and the next matching rule decides (#9100).
func TestRuleStore_LostRollFallsThrough(t *testing.T) {
	s := newRuleStore(nil)
	flaky := Rule{Name: "flaky", Probability: 30, Reply: RuleReply{Code: 451}}
	invoices := Rule{Name: "invoices", Conditions: []RuleCondition{{Field: FieldSubject, Op: OpContains, Value: "invoice"}}, Action: ActionDisconnect}
	rules := []Rule{flaky, invoices}
	for i := range rules {
		rules[i].Enabled = true
		if err := rules[i].Normalize(); err != nil {
			t.Fatal(err)
		}
	}
	s.setConfig(rules)
	invoice, other := "Invoice 7", "Hello"
	for _, tc := range []struct {
		name    string
		subject *string
		roll    int
		want    string // rule name; "" = none
	}{
		{"won roll", &invoice, 29, "flaky"},
		{"lost roll, next rule matches", &invoice, 30, "invoices"},
		{"lost roll, nothing else", &other, 99, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.roll = func() int { return tc.roll }
			got := s.match(&sessionView{Stage: StageData, Subject: tc.subject})
			name := ""
			if got != nil {
				name = got.Name
			}
			if name != tc.want {
				t.Errorf("match = %q, want %q", name, tc.want)
			}
		})
	}
}

// TestSMTPRules_API: REST CRUD, validation, read-only config rules, order;
// a stored rule applies to the next session.
func TestSMTPRules_API(t *testing.T) {
	addr, _, rules := startRulesSMTP(t, Rule{Name: "cfg", Stage: StageMail, Conditions: []RuleCondition{{Field: FieldFrom, Value: "never@x"}}, Reply: RuleReply{Code: 550}})
	mux := http.NewServeMux()
	registerRuleAPI(mux, rules, func(h http.Handler) http.Handler { return h })
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewBufferString(body)))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	if code, out := do("POST", "/api/smtp/rules", `{"stage":"rcpt","reply":{"code":250}}`); code != 422 || out["errors"].(map[string]any)["reply.code"] == nil {
		t.Fatalf("invalid create: %d %v", code, out)
	}
	code, created := do("POST", "/api/smtp/rules", `{"name":"busy","stage":"rcpt","conditions":[{"field":"to","value":"*@busy.test"}],"reply":{"code":450,"message":"Busy"}}`)
	if code != 201 || created["source"] != "api" || created["enabled"] != true {
		t.Fatalf("create: %d %v", code, created)
	}
	id := created["id"].(string)
	code, second := do("POST", "/api/smtp/rules", `{"name":"second","reply":{"code":550}}`)
	if code != 201 {
		t.Fatalf("create second: %d", code)
	}

	c := dial(t, addr)
	c.Mail("a@x.test")
	if err := c.Rcpt("u@busy.test"); err == nil || !strings.Contains(err.Error(), "450") {
		t.Fatalf("stored rule not applied: %v", err)
	}

	if code, _ := do("PUT", "/api/smtp/rules/config-1", `{"reply":{"code":550}}`); code != 409 {
		t.Errorf("update config rule: %d, want 409", code)
	}
	if code, out := do("PUT", "/api/smtp/rules/"+id, `{"name":"busy","stage":"rcpt","enabled":false,"reply":{"code":450}}`); code != 200 || out["enabled"] != false {
		t.Errorf("update: %d %v", code, out)
	}
	if code, out := do("POST", "/api/smtp/rules/order", `{"ids":["`+second["id"].(string)+`"]}`); code != 200 {
		t.Errorf("order: %d %v", code, out)
	} else if list := out["data"].([]any); list[0].(map[string]any)["id"] != "config-1" || list[1].(map[string]any)["name"] != "second" {
		t.Errorf("order: config rule first, then second; got %v", list)
	}
	if code, _ := do("DELETE", "/api/smtp/rules/"+id, ""); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do("GET", "/api/smtp/rules/"+id, ""); code != 404 {
		t.Errorf("get deleted: %d, want 404", code)
	}
}

// TestSMTPRules_DefaultProject: mail sent without AUTH is stored under
// "default", so a rule for project default answers it; a rule for another
// project does not (#9101).
func TestSMTPRules_DefaultProject(t *testing.T) {
	addr, _, _ := startRulesSMTP(t,
		Rule{Project: "other", Stage: StageRcpt, Reply: RuleReply{Code: 550, Message: "other"}},
		Rule{Project: "default", Stage: StageRcpt, Conditions: []RuleCondition{{Field: FieldTo, Value: "*@x.test"}}, Reply: RuleReply{Code: 450, Message: "default"}},
	)
	c := dial(t, addr)
	if err := c.Mail("app@shop.test"); err != nil {
		t.Fatal(err)
	}
	err := c.Rcpt("u@x.test")
	if err == nil || !strings.Contains(err.Error(), "450") {
		t.Fatalf("RCPT without AUTH: want 450 from the default rule, got %v", err)
	}
	if err := c.Rcpt("u@y.test"); err != nil {
		t.Fatalf("RCPT u@y.test: want success, got %v", err)
	}
}
