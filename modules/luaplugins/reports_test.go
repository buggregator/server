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

func TestXMLSize(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"x.lua": `return { api = 1, takes = { format = "any" }, parse = function() return {} end }`})
	for _, c := range []struct {
		body string
		want bool
	}{
		{"<a>" + strings.Repeat("b", maxXML-7) + "</a>", true},
		{"<a>" + strings.Repeat("b", maxXML-6) + "</a>", false},
		{`{"a":"` + strings.Repeat("b", maxBody) + `"}`, false},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(c.body))
		r.ContentLength = -1
		inc, err := m.HTTPHandler().Handle(r)
		if err != nil || (inc != nil) != c.want {
			t.Errorf("%.5s of %d bytes: taken %v, %v", c.body, len(c.body), inc != nil, err)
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
