package luaplugins

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/httpdumps"
)

func TestDecodeXML(t *testing.T) {
	leaf := func(name, text string) string {
		return fmt.Sprintf(`{"name":%q,"attributes":{},"text":%q,"children":[]}`, name, text)
	}
	for in, want := range map[string]string{
		"\xEF\xBB\xBF<?xml version=\"1.0\"?>\n<!-- c --><a x=\"1 &lt; 2\">b<c>d</c><![CDATA[<e>]]></a>\n": `{"name":"a","attributes":{"x":"1 \u003c 2"},"text":"b\u003ce\u003e","children":[` + leaf("c", "d") + `]}`,
		`<s:a xmlns:s="u" xmlns="v" s:b="1"/>`:                             `{"name":"a","attributes":{"b":"1"},"text":"","children":[]}`,
		`<!DOCTYPE a [<!ENTITY x SYSTEM "file:///etc/passwd">]><a>&x;</a>`: "xml: XML syntax error on line 1: invalid character entity &x;",
		`<?xml version="1.0" encoding="ISO-8859-1"?><a/>`:                  "xml: opening charset \"ISO-8859-1\": only UTF-8 is read",
		"": "xml: no element", "a": "xml: text outside the element", "<a/><b/>": "xml: a second element after the end of the first",
		"<a><b>":                   "xml: XML syntax error on line 1: unexpected EOF",
		strings.Repeat("<a>", 300): "xml: nested too deep",
		"<a>" + strings.Repeat("<b/>", maxElements) + "</a>": "xml: over 100000 elements",
	} {
		e, err := decodeXML([]byte(in))
		b, _ := json.Marshal(e)
		got := string(b)
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%.80q\n got %s\nwant %s", in, got, want)
		}
	}
}

// XML has one shape, as the body of a request and from xml.decode, and only a
// plugin that asks for it gets it.
func TestXMLBody(t *testing.T) {
	const parse = `parse = function(req)
	    local bad, why = xml.decode("<a>")
	    return { title = tostring(json.encode(xml.decode('<a k="v"><b>t</b></a>')) == json.encode(req.body)) .. " " .. tostring(bad) .. " " .. why }
	  end }`
	const good, broken, js = `<a k="v"><b>t</b></a>`, `<a><b>t</b>`, `{"name":"a"}`
	for takes, want := range map[string][3]string{ // of good, broken, js: card, dump with the error, or neither
		`takes = { format = "xml" }`:         {"card", "error", ""},
		`takes = { format = "any" }`:         {"card", "error", "card"},
		`takes = { format = "json" }`:        {"", "", "card"},
		`takes = { method = "POST" }`:        {"", "", "card"},
		`match = function() return true end`: {"", "", "card"},
		`takes = { format = "xml", body = { name = "a", ["children.0.text"] = "t" } }`:  {"card", "", ""},
		`takes = { format = "xml", body = { name = "a", ["children.0.text"] = "no" } }`: {"", "", ""},
	} {
		m, _ := newTestModule(t, map[string]string{"x.lua": "return { api = 1, " + takes + ", " + parse})
		for i, body := range []string{good, broken, js} {
			inc, p := handle(t, m, body)
			got := ""
			if inc != nil && inc.Type == Type {
				got = "card"
				if title := fmt.Sprint(p["title"]); title != fmt.Sprint(body == good)+" nil xml.decode: xml: XML syntax error on line 1: unexpected EOF" {
					t.Errorf("%s: title = %s", takes, title)
				}
				if stored := p["request"].(map[string]any)["body"]; stored != body {
					t.Errorf("%s: the stored body = %v", takes, stored)
				}
			} else if inc != nil {
				got = "error"
				if !strings.Contains(fmt.Sprint(p["plugin_error"]), "the body: xml: ") {
					t.Errorf("%s: plugin_error = %v", takes, p["plugin_error"])
				}
			}
			if got != want[i] {
				t.Errorf("%s of %s: %q, want %q", takes, body, got, want[i])
			}
		}
	}
}

// XML, and JSON of a plugin that takes any format, may have maxReport bytes,
// other JSON maxBody.
func TestBodySize(t *testing.T) {
	js := func(size int) string { return `{"a":"` + strings.Repeat("b", size-8) + `"}` }
	xml := func(size int) string { return "<a>" + strings.Repeat("b", size-7) + "</a>" }
	for _, c := range []struct {
		takes, body string
		want        bool
	}{
		{`takes = { format = "any" }`, xml(maxReport), true},
		{`takes = { format = "any" }`, xml(maxReport + 1), false},
		{`takes = { format = "any" }`, js(maxReport), true},
		{`takes = { format = "any" }`, js(maxReport + 1), false},
		{`takes = { method = "POST" }`, js(maxBody), true},
		{`takes = { method = "POST" }`, js(maxBody + 1), false},
		{`match = function() return true end`, js(maxBody + 1), false},
	} {
		m, _ := newTestModule(t, map[string]string{"x.lua": "return { api = 1, " + c.takes + ", parse = function() return {} end }"})
		r := httptest.NewRequest("POST", "/", strings.NewReader(c.body))
		r.ContentLength = -1
		inc, err := m.HTTPHandler().Handle(r)
		if err != nil || (inc != nil) != c.want {
			t.Errorf("%s: %.5s of %d bytes: taken %v, %v", c.takes, c.body, len(c.body), inc != nil, err)
		}
	}
}

func TestTryXML(t *testing.T) {
	both := `return { api = 1, listen = { port = 4010, message = "close" }, takes = { format = "xml" },
	  parse = function(i) return { title = i.body and i.body.name or i.bytes } end }`
	m, _ := newTestModule(t, map[string]string{"json.lua": plug(`return {}`)})
	m.store = &events{list: []event.Event{{UUID: "u", Type: "http-dump", Payload: json.RawMessage(`{"request":{"method":"POST","uri":"x","body":"<a/>"}}`)}}}
	try := func(in tryInput) *tryResult {
		t.Helper()
		out, err := m.try(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := try(tryInput{Source: both, Event: "u"}); out.Card == nil || out.Card.Title != "a" {
		t.Errorf("a request: %+v", out)
	}
	if out := try(tryInput{Source: both, Text: "<b/>"}); len(out.Messages) != 1 || out.Messages[0].Card.Title != "<b/>" {
		t.Errorf("bytes: %+v", out)
	}
	if out := try(tryInput{Name: "json", Event: "u"}); out.Taken || out.Why != "format" {
		t.Errorf("a plugin for JSON: %+v", out)
	}
	large, _ := json.Marshal(map[string]any{"request": map[string]string{"method": "POST", "uri": "x", "body": `{"a":"` + strings.Repeat("b", maxBody) + `"}`}})
	m.store = &events{list: []event.Event{{UUID: "u", Type: "http-dump", Payload: large}}}
	if out, err := m.try(t.Context(), tryInput{Name: "json", Event: "u"}); err == nil || !strings.Contains(err.Error(), "over 1 MB") {
		t.Errorf("large JSON: %+v %v", out, err)
	}
}

// Reports of real tools through the two ready plugins, over the port and HTTP.
func TestReports(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../../examples/plugins/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	port := freePort(t)
	m, s, _ := listenModule(t, map[string]string{"eslint.lua": read("eslint.lua"),
		"reports.lua": strings.Replace(read("reports.lua"), "port = 4010", fmt.Sprint("port = ", port), 1)}, nil)
	send := func(path, body string) payload {
		t.Helper()
		inc, err := m.HTTPHandler().Handle(httptest.NewRequest("POST", path, strings.NewReader(body)))
		if err != nil || inc == nil || inc.Type != Type {
			t.Fatalf("%s: %+v %v", path, inc, err)
		}
		var p payload
		_ = json.Unmarshal(inc.Payload, &p)
		return p
	}

	const head = `<?xml version="1.0" encoding="UTF-8"?>`
	const twoSuites = `<testsuites><testsuite name="/app/phpunit.xml" time="1"><testsuite name="Unit"><testcase name="a"/></testsuite><testsuite name="Feature"><testcase name="b"><failure>x</failure></testcase></testsuite></testsuite></testsuites>`
	const twoSuitesTeamCity = "##teamcity[testSuiteStarted name='/app/phpunit.xml']\n##teamcity[testSuiteStarted name='Unit']\n##teamcity[testStarted name='a']\n##teamcity[testFinished name='a' duration='1']\n##teamcity[testSuiteFinished name='Unit']\n" +
		"##teamcity[testSuiteStarted name='Feature']\n##teamcity[testStarted name='b']\n##teamcity[testFailed name='b' message='x']\n##teamcity[testFinished name='b' duration='1']\n##teamcity[testSuiteFinished name='Feature']\n##teamcity[testSuiteFinished name='/app/phpunit.xml']\n"
	reports := []struct{ report, title, label string }{
		{read("requests/phpunit.xml"), "shop: 2 of 10 tests failed", "failed"},
		{read("requests/phpstan.xml"), "PHPStan: 4 problems in 1 file", "4 error"},
		{read("requests/phpcs.xml"), "PHP_CodeSniffer: 3 problems in 1 file", "3 error"},
		{head + "\n<checkstyle>\n</checkstyle>\n", "PHPStan: no problems", "clean"},
		{head + "\n<checkstyle version=\"4.0.4\">\n</checkstyle>\n", "PHP_CodeSniffer: no problems", "clean"},
		{`{"runs":[{"tool":{"driver":{"name":"T"}},"results":[{"message":{"text":"m"}}]}]}`, "T: 1 problem in 1 file", "1 warning"},
		{twoSuites, "1 of 2 tests failed", "failed"},
		{`<testsuites><testsuite name="cart" time="1"><testcase name="a" time="1"/></testsuite><testsuite name="order" time="9"><testcase name="b" time="9"/></testsuite></testsuites>`, "2 tests passed", "passed"},
		{`<testsuites><testsuite name="/a/x.xml"><testcase name="a" time="5"/><testsuite name="Inner" time="1"><testcase name="b" time="1"/></testsuite></testsuite></testsuites>`, "2 tests passed", "passed"},
		{"##teamcity[testSuiteStarted name='Shop\\Tests\\CartTest']\n##teamcity[testSuiteStarted name='testTotal']\n##teamcity[testStarted name='one']\n##teamcity[testFinished name='one' duration='1']\n##teamcity[testSuiteFinished name='testTotal']\n" + // a data provider
			"##teamcity[testStarted name='b']\n##teamcity[testFailed name='b' message='x']\n##teamcity[testFinished name='b' duration='1']\n##teamcity[testSuiteFinished name='Shop\\Tests\\CartTest']\n", "1 of 2 tests failed", "failed"},
		{twoSuitesTeamCity, "1 of 2 tests failed", "failed"}, // over the port only
		{`<testsuites/>`, "no tests ran", "no tests"},
		{read("requests/gotestsum.xml"), "2 of 6 tests failed", "failed"},
		{`{"runs":[{"tool":{"driver":{"name":"Trivy","rules":[]}},"results":[]}]}`, "Trivy: no problems", "clean"},
		{read("requests/phpunit.teamcity.txt"), "shop: 2 of 10 tests failed", "failed"}, // over the port only
	}
	for i, c := range reports {
		talk(t, port, c.report)
		p := s.wait(t, i+1)[i]
		if p.Title != c.title || p.Labels[0].Text != c.label {
			t.Errorf("port: %s | %+v | %s", p.Title, p.Labels, p.Error)
		}
		for part, time := range map[string]string{`name="order"`: "10.00 s", `name="Inner"`: "6.00 s"} {
			if strings.Contains(c.report, part) && p.Labels[2].Text != time {
				t.Errorf("time = %+v, want %s", p.Labels, time)
			}
		}
		if strings.Contains(c.report, "##teamcity") {
			continue
		}
		if p := send("/reports/app", c.report); p.Title != c.title || p.Labels[0].Text != c.label || p.Labels[len(p.Labels)-1].Text != "app" {
			t.Errorf("http: %s | %+v", p.Title, p.Labels)
		}
	}
	for _, i := range []int{0, len(reports) - 1} { // JUnit and TeamCity
		b := s.wait(t, len(reports))[i].Blocks[1]
		if b.Title != `Shop\Tests\CartTest::testDiscountIsInPercent` || !strings.HasPrefix(*b.Code, "A discount of 10") {
			t.Errorf("failure %d = %s %s", i, b.Title, *b.Code)
		}
	}
	talk(t, port, read("requests/phpunit.xml")[:2000])
	if p := s.wait(t, len(reports)+1)[len(reports)]; !strings.Contains(p.Error, "not whole: xml.decode") {
		t.Errorf("cut = %s", p.Error)
	}
	if p := send("/reports/eslint", read("requests/eslint.json")); p.Plugin != "eslint" || p.Title != "ESLint: 4 problems in 1 file" {
		t.Errorf("eslint = %+v", p)
	}
}

// sendTo sends a request a plugin must make a card of.
func sendTo(t *testing.T, m *Module, path, body string, headers ...string) payload {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	inc, err := m.HTTPHandler().Handle(r)
	if err != nil || inc == nil || inc.Type != Type {
		t.Fatalf("%s %.100s: %+v %v", path, body, inc, err)
	}
	var p payload
	if err := json.Unmarshal(inc.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// readyModule has the named ready plugins, without the port of reports.
func readyModule(t *testing.T, names ...string) *Module {
	t.Helper()
	files := map[string]string{}
	for _, name := range names {
		e, err := readExample(name)
		if err != nil {
			t.Fatal(err)
		}
		files[name+".lua"] = strings.Replace(e.Source, `listen = { port = 4010, message = "close" },`, "", 1)
	}
	m, _ := newTestModule(t, files)
	return m
}

func exampleRequest(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../examples/plugins/requests/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

func labelTexts(p payload) string {
	var out []string
	for _, l := range p.Labels {
		out = append(out, l.Text+" "+l.Color)
	}
	return strings.Join(out, ", ")
}

func rowsText(b Block) string {
	var out []string
	for _, row := range b.Rows {
		out = append(out, strings.Join(row, " | "))
	}
	for _, i := range b.Items {
		out = append(out, i.Key+" = "+i.Value)
	}
	return strings.Join(out, "\n")
}

// A Go test that only holds subtests is not counted.
func TestGoSubtests(t *testing.T) {
	m := readyModule(t, "reports")
	p := sendTo(t, m, "/reports/shop", exampleRequest(t, "gotestsum.xml"))
	if len(p.Blocks) != 3 || !strings.HasSuffix(p.Blocks[1].Title, "TestCart/discount/percent") || !strings.HasSuffix(p.Blocks[2].Title, "::TestOrder") {
		t.Fatalf("blocks = %+v", p.Blocks)
	}
	// What the parent printed is kept with the subtest, without its RUN and FAIL lines.
	if code := *p.Blocks[1].Code; !strings.HasSuffix(code, "example.com/shop::TestCart:\n    cart_test.go:6: prices of the spring sale") {
		t.Errorf("details = %s", code)
	}
	tests := func(names ...string) string {
		s := "<testsuite>"
		for _, n := range names {
			name, result, _ := strings.Cut(n, " ")
			s += `<testcase classname="p" name="` + name + `">` + result + `</testcase>`
		}
		return s + "</testsuite>"
	}
	for in, want := range map[string]string{
		tests("TestA", "TestA/b", "TestA/c"):                                                            "2 tests passed",
		tests("TestA/b/c <failure/>", "TestA/b <failure/>", "TestA <failure/>"):                         "1 of 1 test failed",
		tests("TestA <failure/>", "TestA/b <failure/>", "TestA/c <failure/>"):                           "2 of 2 tests failed",
		tests("TestA <failure/>", "TestA/b"):                                                            "1 of 2 tests failed", // it failed by itself
		tests("TestA <failure/>", "TestA/b <failure/>", "TestA/b/c"):                                    "1 of 2 tests failed", // so did the middle one
		tests("TestA/b <failure/>"):                                                                     "1 of 1 test failed",  // no parent in the report
		tests("TestA <skipped/>", "TestA/b"):                                                            "1 test passed",
		tests("total <failure/>", "total/b <failure/>"):                                                 "2 of 2 tests failed", // not Go
		tests("TestA/x <failure/>", "TestA <failure/>", "TestB/TestA/x <failure/>", "TestB <failure/>"): "2 of 2 tests failed",
		// -count=2: the same names twice.
		tests("TestA/b <failure/>", "TestA <failure/>", "TestA/b <failure/>", "TestA <failure/>"): "2 of 2 tests failed",
		// Names with a slash are no parents: nothing that failed or passed is lost.
		tests("TestA//u <failure>x</failure>", "TestA//u/1 <failure>y</failure>", "TestA <failure/>", "TestB//u", "TestB//u/1", "TestB"): "2 of 4 tests failed",
		tests("TestA//u <failure/>", "TestA//u/1 <failure/>", "TestA <failure/>"):                                                        "2 of 2 tests failed",
		tests("TestA/u <failure>x</failure>", "TestA/u/1 <failure>y</failure>", "TestA <failure/>"):                                      "2 of 2 tests failed",
	} {
		if p := sendTo(t, m, "/reports/x", in); p.Title != want {
			t.Errorf("%s: %s, want %s", in, p.Title, want)
		}
	}
}

// Reports of security scanners show the worst first; the word «linter» is for linters.
func TestSecurityReports(t *testing.T) {
	m := readyModule(t, "reports")
	p := sendTo(t, m, "/reports/shop", exampleRequest(t, "trivy.sarif"))
	if p.Title != "Trivy: 13 problems in 1 file" || labelTexts(p) != "2 critical red, 4 high red, 5 medium yellow, 2 low blue, security gray, shop gray" {
		t.Errorf("trivy = %s | %s", p.Title, labelTexts(p))
	}
	if len(p.Blocks) != 11 || p.Blocks[10].Title != "More: 3 of 3" || !strings.HasPrefix(rowsText(p.Blocks[10]), "medium | ") {
		t.Fatalf("trivy blocks = %+v", p.Blocks)
	}
	if b := p.Blocks[0]; b.Title != "critical · CVE-2019-14234 · requirements.txt:1" || b.Type != "text" ||
		!strings.HasPrefix(*b.Text, "Django: SQL injection possibility") || strings.Count(*b.Text, "https://") != 1 {
		t.Errorf("trivy worst = %s | %s", b.Title, *b.Text)
	}

	p = sendTo(t, m, "/reports/shop", exampleRequest(t, "semgrep.sarif"))
	if p.Title != "Semgrep OSS: 2 problems in 1 file" || labelTexts(p) != "1 high red, 1 medium yellow, security gray, 1 suppressed gray, shop gray" {
		t.Errorf("semgrep = %s | %s", p.Title, labelTexts(p))
	}
	if b := p.Blocks[0]; !strings.HasSuffix(b.Title, "cart.py:12") || !strings.HasPrefix(*b.Text, "Found 'subprocess'") || !strings.Contains(*b.Text, "\nhttps://semgrep.dev/") {
		t.Errorf("semgrep worst = %s | %s", b.Title, *b.Text)
	}

	for in, want := range map[string]string{
		`{"runs":[{"tool":{"driver":{"name":"Trivy"}}}]}`: "clean green, security gray, x gray",
		`{"runs":[{"tool":{"driver":{"name":"T","rules":[{"id":"a","properties":{"tags":["security"]}}]}},"results":[{"ruleId":"a"}]}]}`:                                                                        "1 medium yellow, security gray, x gray",
		`{"runs":[{"tool":{"driver":{"name":"T","rules":[{"id":"a","defaultConfiguration":{"level":"note"}}]}},"results":[{"ruleIndex":0}]}]}`:                                                                  "1 note blue, linter gray, x gray",
		`{"runs":[{"tool":{"driver":{"name":"CodeQL"},"extensions":[{"rules":[{"id":"a","properties":{"security-severity":"9.1"}}]}]},"results":[{"ruleId":"a","kind":"fail"},{"ruleId":"a","kind":"pass"}]}]}`: "1 critical red, security gray, x gray",
	} {
		if got := labelTexts(sendTo(t, m, "/reports/x", in)); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// The ready plugins that take a report of one kind, on real and on odd data.
func TestReadyReports(t *testing.T) {
	m := readyModule(t, "job", "agent-report", "coverage", "k6", "gitlab")
	many := func(n int, one string) string { return strings.TrimSuffix(strings.Repeat(one+",", n), ",") }
	long := strings.Repeat("я", 30000)
	pipeline := []string{"X-Gitlab-Event", "Pipeline Hook"}
	for _, c := range []struct {
		path, body, title, labels string
		block                     int    // from 1, 0: none is looked at
		rows                      string // it begins with
		headers                   []string
	}{
		{"/jobs/export", exampleRequest(t, "job.json"), "export: failed", "failed red, job gray, 42 s gray", 1, "orders sent = 1211\norders skipped = 3", nil},
		{"/jobs/a", `{"ok":true,"seconds":3725.5}`, "a: done", "ok green, job gray, 1 h 2 min gray", 0, "", nil},
		{"/jobs/a", `{"ok":"yes","seconds":"soon","items":[],"output":""}`, "a: failed", "failed red, job gray, soon gray", 0, "", nil},
		{"/jobs/a", `{"ok":true,"seconds":0.25,"items":[` + many(600, "1") + `],"output":{"a":1}}`, "a: done", "ok green, job gray, 0.25 s gray", 1, "1 = 1\n", nil},

		{"/jobs/a", `{"ok":true,"seconds":1e300}`, "a: done", "ok green, job gray, 1e+300 s gray", 0, "", nil},

		{"/agent-report", exampleRequest(t, "agent-report.json"), "Fix the rounding of refunds", "waits for you yellow, claude gray", 3, "src/Refund.php | one rounding instead of two", nil},
		{"/agent-report", `{"task":"` + long + `","result":["r"],"question":" ","files":"a.php","checks":["go test",{"command":"x","ok":false}]}`,
			strings.Repeat("я", 280) + "…", "done green, agent gray, a check failed red", 3, "go test | not said\nx | failed", nil},
		{"/agent-report", `{"task":"t","result":"` + long + `","files":[` + many(600, `{"path":"a"}`) + `],"checks":{"command":"x","ok":true}}`, "t", "done green, agent gray", 3, "x | passed", nil},

		{"/coverage/shop", exampleRequest(t, "coverage.xml"), "Coverage shop: 76.9 %", "76.9 % yellow, coverage gray", 1, "cart.py | 70 % | 7, 12, 16\ntest_cart.py | 100 % | ", nil},
		{"/coverage/a", `<coverage><class filename="a"><methods><method><lines><line number="1" hits="0"/></lines></method></methods><lines><line number="1" hits="2"/><line number="2" hits="0"/><line number="3" hits="0"/><line/></lines></class><class filename="a"><line number="4" hits="1"/></class></coverage>`,
			"Coverage a: 50 %", "50 % yellow, coverage gray", 1, "a | 50 % | 2-3", nil},
		{"/coverage/a", `<coverage line-rate="0.9999"><class filename="a"><line number="1" hits="1"/></class></coverage>`, "Coverage a: 99.9 %", "99.9 % green, coverage gray", 0, "", nil},
		{"/coverage/a", `<coverage line-rate="0"/>`, "Coverage a: no lines in the report", "no lines yellow, coverage gray", 0, "", nil},

		{"/k6/shop", exampleRequest(t, "k6.json"), "k6 shop: 1 of 2 limits crossed", "failed red, load test gray", 2, "http_req_duration | p(95)<0.01 | crossed\nhttp_req_failed | rate<0.01 | kept", nil},
		{"/k6/a", `{"metrics":{"http_req_failed":{"value":0.5},"http_req_duration":{"med":2,"thresholds":{"p(95)<1":true,"p(95)<9":false}}}}`,
			"k6 a: 1 of 2 limits crossed", "failed red, load test gray", 1, "Median = 2.0 ms\nFailed = 50.0 %", nil}, // --summary-export
		{"/k6/" + strings.Repeat("%D1%8F", 300), `{"metrics":{}}`, "k6 " + strings.Repeat("я", 200) + "…: no limits set", "no limits gray, load test gray", 0, "", nil},
		{"/k6/a", `{"metrics":{"iterations":{"values":{"count":3}}}}`, "k6 a: no limits set", "no limits gray, load test gray", 0, "", nil},
		{"/k6/a", `{"metrics":{"x":{"thresholds":{"rate<1":{"ok":true}}}}}`, "k6 a: all limits kept", "passed green, load test gray", 0, "", nil},

		{"/webhooks/gitlab", exampleRequest(t, "gitlab.json"), "Pipeline #31: failed", "gitlab gray, failed red", 2, "build | image | success | 48 s\ntest | phpunit | failed | 132 s\ndeploy | staging | skipped | ", pipeline},
		{"/any", `{"object_kind":"pipeline","builds":[` + many(600, `{"name":"a"}`) + `]}`, "Pipeline #nil: ?", "gitlab gray", 0, "", pipeline},
		{"/any", `{"object_kind":"merge_request","user":{"name":"A"},"object_attributes":{"iid":7,"title":"` + long + `","state":"merged","source_branch":"f","target_branch":"main"}}`,
			"Merge request !7: " + strings.Repeat("я", 262) + "…", "gitlab gray, merged green", 1, "Branch = f\nInto = main\nAuthor = A", []string{"X-Gitlab-Event", "Merge Request Hook"}},
		{"/any", `{"object_kind":"push","ref":"r","list":[` + many(60000, `[1]`) + `]}`, "Push Hook", "gitlab gray", 1, "Branch = r", []string{"X-Gitlab-Event", "Push Hook"}},
		{"/any", `{"object_kind":"push","ref":"refs/heads/main","user_name":"A"}`, "Push Hook", "gitlab gray", 1, "Branch = refs/heads/main\nAuthor = A", []string{"X-Gitlab-Event", "Push Hook"}},
	} {
		p := sendTo(t, m, c.path, c.body, c.headers...)
		if p.Title != c.title || labelTexts(p) != c.labels {
			t.Errorf("%s %.80s\n got %s | %s\nwant %s | %s", c.path, c.body, p.Title, labelTexts(p), c.title, c.labels)
		}
		if c.block > 0 && (len(p.Blocks) < c.block || !strings.HasPrefix(rowsText(p.Blocks[c.block-1]), c.rows)) {
			t.Errorf("%s %.80s: block %d = %.300s", c.path, c.body, c.block, fmt.Sprintf("%+v", p.Blocks))
		}
	}
}

func TestReadyPlugins(t *testing.T) {
	m, _ := newTestModule(t, nil)
	added := func() (out []string) {
		for _, e := range m.examples() {
			if len(e.Title) < 10 || !strings.HasPrefix(e.About, e.Title) || strings.Contains(e.Title, "--") || strings.HasSuffix(e.Title, ":") || strings.Contains(e.Title, "://") || e.Source == "" {
				t.Errorf("example = %q %q", e.Title, e.About)
			}
			if e.Added {
				out = append(out, e.Name)
			}
		}
		return out
	}
	files, _ := filepath.Glob("../../examples/plugins/*.lua")
	if n := len(m.examples()); n == 0 || n != len(files) || added() != nil {
		t.Errorf("examples = %d, added %v", n, added())
	}
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"example":"eslint"}`, 200}, {`{"example":"eslint"}`, 409}, {`{"example":"eslint","overwrite":true}`, 200},
		{`{"example":"stripe","name":"pay"}`, 200}, {`{"example":"no"}`, 404}, {`{"example":"../embed"}`, 404},
		{`{"example":"stripe","source":"return {}"}`, 422}, {`{"source":"return {}"}`, 422},
	} {
		if code, v := api(t, m, "POST", "/api/plugins", c.body); code != c.want {
			t.Errorf("%s = %d %v, want %d", c.body, code, v, c.want)
		}
	}
	if got := added(); !slices.Equal(got, []string{"eslint"}) {
		t.Errorf("added = %v", got)
	}
	if v, err := m.get("pay", ""); err != nil || v.State != "ok" {
		t.Errorf("pay = %+v %v", v, err)
	}
	if code, v := api(t, m, "GET", "/api/plugin-examples", ""); code != 200 || len(v["examples"].([]any)) != len(files) {
		t.Errorf("GET = %d %v", code, v)
	}
	if off := New("", httpdumps.New(nil, nil).HTTPHandler()); len(off.examples()) != 0 {
		t.Error("examples with plugins off")
	}
}

// series and numbers of a card come later within api = 1: a file with them
// must already load and make its card here.
func TestLaterCardFields(t *testing.T) {
	f := job{Name: "p", Source: plug(`return { title = "x", series = "shop", numbers = { { "tests", 3 } } }`), Request: &request{Body: json.RawMessage(`{}`)}}.run(func() {})
	if f.Card == nil || f.Card.Title != "x" || len(f.Warnings) != 2 {
		t.Errorf("frame = %+v", f)
	}
}
