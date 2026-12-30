package eventmatch_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	"github.com/buggregator/server/v2/modules/csp"
	"github.com/buggregator/server/v2/modules/html"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/inspector"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/profiler"
	"github.com/buggregator/server/v2/modules/ray"
	"github.com/buggregator/server/v2/modules/sentry"
	"github.com/buggregator/server/v2/modules/sms"
	"github.com/buggregator/server/v2/modules/smtp"
	"github.com/buggregator/server/v2/modules/vardumper"
	"github.com/buggregator/server/v2/modules/xdebugtrace"
)

const trace = "4bf92f3577b34da6a3ce929d0e0e4736"

func views() *event.PreviewRegistry {
	r := event.NewPreviewRegistry()
	for typ, m := range map[string]interface{ PreviewMapper() event.PreviewMapper }{
		"csp": csp.New(), "html": html.New(), "http-dump": httpdumps.New(nil, nil), "inspector": inspector.New(), "monolog": monolog.New(""),
		"profiler": profiler.New(), "ray": ray.New(), "sentry": sentry.New(), "sms": sms.New(), "smtp": &smtp.Module{},
		"var-dump": vardumper.New(""), "xdebug-trace": &xdebugtrace.Module{},
	} {
		r.Register(typ, m.PreviewMapper())
	}
	return r
}

// The summaries and the fields are those Buggregator Trap gives such events.
func TestViews(t *testing.T) {
	r := views()
	for _, tt := range []struct{ typ, payload, summary, fields, text string }{
		{"monolog", `{"message":"Payment <b>declined</b>","level_name":"ERROR","channel":"app","context":{"order":7},"extra":{"trace_id":"` + trace + `"}}`,
			"ERROR app: Payment declined", `{"channel":"app","level":"ERROR","trace_id":"` + trace + `"}`, `"order": 7`},
		{"monolog", `{"message":"x","context":[]}`, "x", `{}`, "Message:\nx"},
		{"smtp", `{"subject":"Order","from":[{"email":"shop@example.com","name":"Shop"}],"to":[{"email":"ann@example.com"},{"name":"Bob"}],"cc":[{"email":"c@example.com"}],"bcc":["d@example.com"],"text":"","html":"<style>p{}</style><p>Hello &amp; <b>welcome</b></p>","parts":[{"type":"text/x-amp-html","label":"AMP"}]}`,
			"Order from shop@example.com to ann@example.com, Bob; versions: AMP",
			`{"bcc":["d@example.com"],"cc":["c@example.com"],"from":["shop@example.com"],"subject":"Order","to":["ann@example.com","Bob"]}`, "Hello & welcome"},
		{"http-dump", `{"host":"api.test","request":{"method":"POST","uri":"pay/a b","headers":{"Traceparent":["00-` + trace + `-00f067aa0ba902b7-01"]},"body":"card=1"}}`,
			"POST /pay/a b", `{"host":"api.test","method":"POST","path":"/pay/a b","trace_id":"` + trace + `"}`, "card=1"},
		{"var-dump", `{"payload":{"type":"App\\User","value":"<pre class=sf-dump><span class=sf-dump-label>user</span> <span>App\\User</span> {\n  id: 5\n}</pre>","label":"user"},"context":{"source":{"file":"a.php","line":3}}}`,
			`user: App\User { id: 5 }`, `{"file":"a.php","label":"user","value_type":"App\\User"}`, "{\n  id: 5"},
		{"var-dump", `{"payload":{"type":"boolean","value":""},"context":{}}`, "false", `{"value_type":"boolean"}`, "false"},
		{"ray", `{"payloads":[{"type":"log","content":{"values":["a",1]},"origin":{"file":"b.php","line_number":9}},{"type":"color","content":{"color":"red"}},{"type":"exception","content":{"class":"E","message":"boom"}}]}`,
			`log: a, 1; color: {"color":"red"}; exception: E: boom`, `{"color":["red"],"exception":["E"],"payload_type":["log","color","exception"]}`, "b.php:9"},
		{"sentry", `{"level":"error","environment":"prod","transaction":"GET /","contexts":{"trace":{"trace_id":"` + trace + `"},"response":{"status_code":500}},"exception":{"values":[{"type":"Cause","value":"a"},{"type":"RuntimeError","value":"boom","stacktrace":{"frames":[{"filename":"index.php","lineno":1},{"filename":"pay.php","lineno":12,"function":"pay","context_line":"throw $e;"}]}}]}}`,
			"RuntimeError: boom", `{"environment":"prod","exception":["Cause","RuntimeError"],"level":"error","status":500,"trace_id":"` + trace + `","transaction":"GET /"}`, "#0 pay.php:12 in pay\n     > | throw $e;"},
		{"sentry", `{"logentry":{"message":"hi"}}`, "hi", `{}`, "Message: hi"},
		{"sentry", `{"exception":{"values":"odd"},"threads":[1],"breadcrumbs":{"values":[{"message":"m","timestamp":1.5}]}}`, "sentry", `{}`, "00:00:01.500 m"},
		{"profiler", `{"app_name":"shop","peaks":{"wt":1500},"edges":{"e":{"callee":"main()","cost":{"wt":1500,"ct":1}}},"total_edges":1,"tags":[]}`,
			"shop (xhprof), wall time 1.50 ms, 1 edges", `{"format":"xhprof","name":"shop"}`, "main(): 1 calls"},
		{"csp", `{"reports":[{"type":"csp-violation","url":"https://a.test/","directive":"img-src","blocked":"https://b.test/x.png","disposition":"enforce"},{"type":"deprecation","message":"old"}]}`,
			"img-src blocked https://b.test/x.png on https://a.test/ (+1 more)",
			`{"blocked":["https://b.test/x.png"],"directive":["img-src"],"disposition":["enforce"],"page":["https://a.test/"],"report_type":["csp-violation","deprecation"]}`, `"message": "old"`},
		{"html", `{"title":"Invoice","html":"<h1>Hi</h1>","size":2048}`, "Invoice (2.0 KB)", `{"kind":"page","title":"Invoice"}`, "<h1>Hi</h1>"},
		{"xdebug-trace", `{"url":"GET /x","summary":{"duration":0.0125,"calls":7,"truncated":true,"top":[{"func":"foo","count":2}]}}`, "GET /x, 12.50 ms, 7 calls, cut", `{}`, "foo: 2 calls"},
		{"sms", `{"from":"Shop","to":"+100","message":"Code 42"}`, "Code 42 from Shop to +100", `{"from":"Shop","to":"+100"}`, "Code 42"},
		{"inspector", `[{"type":"transaction","model":"m"}]`, "transaction m", `{}`, `"model": "m"`},
		{"unknown", `{"a":1}`, "unknown", `{}`, `"a": 1`},
	} {
		ev := event.Event{Type: tt.typ, Payload: json.RawMessage(tt.payload)}
		summary, fields := r.Describe(ev)
		if summary != tt.summary {
			t.Errorf("%s: summary %q, want %q", tt.typ, summary, tt.summary)
		}
		if got := event.JSONText(fields); got != tt.fields {
			t.Errorf("%s: fields %s, want %s", tt.typ, got, tt.fields)
		}
		if text := r.Text(ev); !strings.Contains(text, tt.text) {
			t.Errorf("%s: no %q in the text:\n%s", tt.typ, tt.text, text)
		}
		// A payload of another shape must not break a list.
		for _, odd := range []string{`{}`, `[]`, `null`, `"x"`, `7`} {
			ev.Payload = json.RawMessage(odd)
			if summary, _ := r.Describe(ev); summary == "" {
				t.Errorf("%s %s: no summary", tt.typ, odd)
			}
			_ = r.Text(ev)
		}
	}
}

func TestConditions(t *testing.T) {
	r := views()
	mail := event.Event{Type: "smtp", Payload: json.RawMessage(`{"subject":"Your order","from":[{"email":"shop@example.com"}],"to":[{"email":"ann@example.com"},{"email":"bob@test.org"}],"text":"Total: 10 EUR"}`)}
	for query, want := range map[string]bool{
		"where[to]=*@EXAMPLE.com":                  true,
		"where[to]=example.com":                    false, // as a whole
		"where[to][]=x&where[to][]=bob@test.org":   true,  // any of the values
		"where[to]=x&where[to]=y":                  false,
		"where[to]=bob*&where[subject]=your order": true, // all of the fields
		"where[to]=bob*&where[subject]=order":      false,
		"where[level]=*":                           false, // a mail has no level
		"search=order total":                       true,  // the summary and the text
		"search=order refund":                      false,
		"match=total: \\d%2B eur":                  true,
		"where[from]=shop*&match=refund":           false,
	} {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		c, err := eventmatch.Parse(q, r)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if got, err := c.Match(mail); got != want || err != nil {
			t.Errorf("%s: %v, %v", query, got, err)
		}
		if len(eventmatch.Without(q)) != 0 {
			t.Errorf("%s: left %v", query, eventmatch.Without(q))
		}
	}
	for _, bad := range []string{"where=x", "where[]=x", "where[nope]=x", "where[to]=", "where[to=x", "where[to][a]=x", "search=a&match=b"} {
		q, _ := url.ParseQuery(bad)
		if _, err := eventmatch.Parse(q, r); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
	if c, err := eventmatch.Parse(url.Values{"type": {"smtp"}, "q": {"x"}}, r); c != nil || err != nil {
		t.Errorf("no conditions: %v, %v", c, err)
	}

	narrow := func(query string, opts event.FindOptions) string {
		q, _ := url.ParseQuery(query)
		c, err := eventmatch.Parse(q, r)
		if err != nil {
			t.Fatal(err)
		}
		c.Narrow(&opts)
		return strings.Join(opts.Types, ",")
	}
	if got := narrow("where[subject]=x", event.FindOptions{}); got != "smtp" {
		t.Errorf("types with a subject: %q", got)
	}
	if got := narrow("where[subject]=x&where[channel]=y", event.FindOptions{}); got != "" {
		t.Errorf("no type has both: %q", got)
	}
	if got := narrow("where[level]=x", event.FindOptions{Types: []string{"monolog", "ray"}}); got != "monolog" {
		t.Errorf("of the types asked: %q", got)
	}
}
