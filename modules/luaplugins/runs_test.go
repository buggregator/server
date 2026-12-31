package luaplugins

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

func withDB(t *testing.T, m *Module) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mig := storage.NewMigrator(db)
	if err := mig.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterMigrations(mig); err != nil {
		t.Fatal(err)
	}
	if err := mig.Run(); err != nil {
		t.Fatal(err)
	}
	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
}

type sent []string

func (s *sent) Broadcast(channel, name string, _ any) { *s = append(*s, channel+" "+name) }

// card stores an event with a card as the pipeline would.
func card(t *testing.T, m *Module, uuid, plugin, project string, at int, c Card) {
	t.Helper()
	raw, err := json.Marshal(payload{Plugin: plugin, Card: c})
	if err != nil {
		t.Fatal(err)
	}
	ev := event.Event{UUID: uuid, Type: Type, Project: project, Timestamp: float64(at), Payload: raw}
	if err := storage.NewSQLiteStore(m.db).Store(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	m.OnEventStored(ev)
}

func TestRuns(t *testing.T) {
	m, _ := newTestModule(t, nil)
	withDB(t, m)
	var told sent
	m.SetBroadcaster(&told)
	point := func(failed float64) Card {
		return Card{Title: "t", Labels: []Label{{"failed", "red"}}, Series: "shop & co", Numbers: []Number{{"tests", 10}, {"failed", failed}, {"seconds", 0.5}}}
	}
	for i := range 40 {
		card(t, m, fmt.Sprintf("a%02d", i), "reports", "default", 100+i, point(float64(i)))
	}
	card(t, m, "b", "reports", "other", 500, point(0))
	card(t, m, "c", "copy", "default", 50, point(0))
	card(t, m, "d", "reports", "default", 900, Card{Title: "no series"})
	if len(told) != 42 || told[0] != "events.project.default plugin.run" || told[40] != "events.project.other plugin.run" {
		t.Errorf("told %d: %v", len(told), told)
	}

	// The feed is cleared but for one event, the history stays.
	if _, err := m.db.Exec(`DELETE FROM events WHERE uuid != 'a39'`); err != nil {
		t.Fatal(err)
	}
	get := func(path string, want int) string {
		t.Helper()
		code, v := api(t, m, "GET", path, "")
		if code != want {
			t.Fatalf("GET %s = %d %v", path, code, v)
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	var list struct {
		Series []seriesView `json:"series"`
	}
	_ = json.Unmarshal([]byte(get("/api/plugin-series", 200)), &list)
	if len(list.Series) != 3 || list.Series[0].Project != "other" || list.Series[1].Runs != 40 || len(list.Series[1].Last) != lastRuns || list.Series[2].Plugin != "copy" {
		t.Fatalf("series = %+v", list.Series)
	}
	if l := list.Series[1].Last; l[0].Event != "a39" || !l[0].Stored || l[1].Event != "a38" || l[1].Stored || l[0].At != 139000 {
		t.Errorf("last = %+v", l[:2])
	}
	_ = json.Unmarshal([]byte(get("/api/plugin-series?project=other", 200)), &list)
	if len(list.Series) != 1 {
		t.Errorf("of one project = %+v", list.Series)
	}

	q := "plugin=reports&series=" + url.QueryEscape("shop & co")
	want := `{"runs":[{"at":139000,"event":"a39","labels":[{"color":"red","text":"failed"}],"numbers":[{"name":"tests","value":10},{"name":"failed","value":39},{"name":"seconds","value":0.5}],"stored":true,"title":"t"}]}`
	if got := get("/api/plugin-series/runs?limit=1&"+q, 200); got != want {
		t.Errorf("runs = %s\nwant   %s", got, want)
	}
	if got := get("/api/plugin-series/runs?"+q, 200); strings.Count(got, `"event"`) != 40 {
		t.Errorf("all runs = %s", got)
	}
	if got := get("/api/plugin-series/runs?plugin=reports&series=no", 200); got != `{"runs":[]}` {
		t.Errorf("no runs = %s", got)
	}
	for _, bad := range []string{"/runs?plugin=reports", "/runs?limit=x&" + q, "/runs?limit=0&" + q, "/runs?" + q + "&series=b", "/runs?" + q + "&projct=a", "?project=", "?project=%zz"} {
		if got := get("/api/plugin-series"+bad, 400); !strings.Contains(got, `"kind":"invalid_argument"`) {
			t.Errorf("%s = %s", bad, got)
		}
	}
	// A mistyped project must not delete the history of the default one.
	if code, v := api(t, m, "DELETE", "/api/plugin-series?projct=other&"+q, ""); code != 400 {
		t.Errorf("DELETE = %d %v", code, v)
	}

	for _, want := range []int{204, 404} {
		if code, v := api(t, m, "DELETE", "/api/plugin-series?"+q, ""); code != want {
			t.Errorf("DELETE = %d %v, want %d", code, v, want)
		}
	}
	_ = json.Unmarshal([]byte(get("/api/plugin-series", 200)), &list)
	if len(list.Series) != 2 {
		t.Errorf("after the delete = %+v", list.Series)
	}
}

func TestRunsCaps(t *testing.T) {
	m, _ := newTestModule(t, nil)
	withDB(t, m)
	// 11000 runs in series of 1000, written past the caps.
	if _, err := m.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 10999)
		INSERT INTO plugin_runs SELECT 'e' || i, 'default', 'p', 's' || (i / 1000), i, 't', '[]', '[]' FROM n`); err != nil {
		t.Fatal(err)
	}
	card(t, m, "new", "p", "default", 100, Card{Title: "t", Series: "s10", Numbers: []Number{{"n", 1}}})
	count := func(where string) (n int) {
		if err := m.db.QueryRow(`SELECT COUNT(*) FROM plugin_runs WHERE ` + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(`series = 's10'`); got != maxRuns {
		t.Errorf("of the series = %d", got)
	}
	if got := count(`true`); got != maxAllRuns {
		t.Errorf("of all = %d", got)
	}
	if count(`event_uuid IN ('new', 'e10999')`) != 2 || count(`event_uuid = 'e0'`) != 0 {
		t.Error("not the oldest went")
	}
}

func TestSeries(t *testing.T) {
	for fields, want := range map[string]string{
		`series = " shop ", numbers = { { "tests", 3 }, { "seconds", 0.25 } }`: `shop [{tests 3} {seconds 0.25}]`,
		`title = "x"`:                                             ` []`,
		`series = "shop"`:                                         "card: series and numbers go together: a name, and at least one {name, number}",
		`numbers = { { "tests", 3 } }`:                            "card: series and numbers go together: a name, and at least one {name, number}",
		`series = "s", numbers = { { "tests", "3" } }`:            "card: numbers[1] must have a number, got string",
		`series = "s", numbers = { { "tests", 0/0 } }`:            "card: numbers[1] must be a finite number",
		`series = "s", numbers = { tests = 3 }`:                   "card: series and numbers go together: a name, and at least one {name, number}",
		`series = "s", numbers = { 3 }`:                           "card: numbers[1] must be {name, number}, got number",
		`series = "s", numbers = { { "", 3 } }`:                   "card: numbers[1] must have a name of at most 40 characters",
		`series = "s", numbers = { { "a", 3 }, { "a", 4 } }`:      `card: numbers[2]: the name "a" is there twice`,
		`series = string.rep("s", 101), numbers = { { "a", 3 } }`: "card: series is over 100 characters",
	} {
		f := job{Name: "p", Source: plug("return { " + fields + " }"), Request: &request{Body: json.RawMessage(`{}`)}}.run(func() {})
		got := f.Error
		if f.Card != nil {
			got = fmt.Sprint(f.Card.Series, " ", f.Card.Numbers)
		}
		if got != want || len(f.Warnings) > 0 {
			t.Errorf("%s\n got %s %v\nwant %s", fields, got, f.Warnings, want)
		}
	}
}

// The history of every ready plugin that has one, with real reports. The page
// takes red or green from failed, else errors, else a red label.
func TestReadyNumbers(t *testing.T) {
	m := readyModule(t, "reports", "eslint", "coverage", "k6", "job", "agent-report")
	long := strings.Repeat("я", 100)
	const clean = `<checkstyle/>`
	for _, c := range []struct{ path, body, want string }{
		{"/reports/app", exampleRequest(t, "phpunit.xml"), "app: shop [{tests 10} {failed 2} {skipped 1} {seconds 0.953048}]"},
		{"/reports/app", exampleRequest(t, "gotestsum.xml"), "app: tests [{tests 6} {failed 2} {skipped 0} {seconds 0.003878}]"},
		{"/reports/app", `<testsuites/>`, "app: tests [{tests 0} {failed 0} {skipped 0} {seconds 0}]"},
		{"/reports/app", `<testsuite name=" " time="1"><testcase name="a"/></testsuite>`, "app: Report [{tests 1} {failed 0} {skipped 0} {seconds 1}]"},
		{"/reports/app", exampleRequest(t, "phpstan.xml"), "app: PHPStan [{problems 4} {errors 4} {warnings 0} {files 1}]"},
		{"/reports/app", clean, "app: PHPStan [{problems 0} {errors 0} {warnings 0} {files 0}]"},
		{"/reports/app", exampleRequest(t, "trivy.sarif"), "app: Trivy [{problems 13} {critical 2} {high 4} {medium 5} {low 2}]"},
		{"/reports/app", `{"runs":[{"tool":{"driver":{"name":"Trivy"}}}]}`, "app: Trivy [{problems 0} {critical 0} {high 0} {medium 0} {low 0}]"},
		{"/reports/" + strings.Repeat("%D1%8F", 100), clean, strings.Repeat("я", 29) + " …: PHPStan [{problems 0} {errors 0} {warnings 0} {files 0}]"},
		{"/reports/eslint", exampleRequest(t, "eslint.json"), "ESLint [{problems 4} {errors 3} {warnings 1} {files 1}]"},
		{"/reports/eslint", `[{"filePath":"a","messages":[]}]`, "ESLint [{problems 0} {errors 0} {warnings 0} {files 0}]"},
		{"/coverage/app", exampleRequest(t, "coverage.xml"), "app: Coverage [{percent 76.9}]"},
		{"/coverage/app", `<coverage/>`, " []"},
		{"/k6/app", exampleRequest(t, "k6.json"), "app: k6 [{p95 0.5968135999999999} {failed_requests 0} {requests 43092} {limits_crossed 1}]"},
		{"/k6/app", `{"metrics":{"x":{"thresholds":{"rate<1":{"ok":true}}}}}`, "app: k6 [{limits_crossed 0}]"},
		{"/k6/app", `{"metrics":{"http_reqs":{"count":40},"http_req_failed":{"value":0.05},"http_req_duration":{"p(95)":12.5}}}`, "app: k6 [{p95 12.5} {failed_requests 2} {requests 40} {limits_crossed 0}]"},
		{"/jobs/export", `{"ok":false,"seconds":"42"}`, "export [{seconds 42}]"},
		{"/jobs/export", `{"ok":true}`, " []"},
		{"/jobs/export", `{"ok":true,"seconds":"soon"}`, " []"},
		{"/agent-report", `{"task":"` + long + `","result":"r"}`, " []"},
	} {
		p := sendTo(t, m, c.path, c.body)
		if got := fmt.Sprint(p.Series, " ", p.Numbers); got != c.want {
			t.Errorf("%s %.60s\n got %s\nwant %s", c.path, c.body, got, c.want)
		}
	}
	// Warnings only: no red label.
	if got := labelTexts(sendTo(t, m, "/reports/eslint", `[{"filePath":"a","messages":[{"severity":1,"message":"m"}]}]`)); got != "1 warning yellow, linter gray" {
		t.Errorf("labels = %s", got)
	}
}

// A plugin added from an earlier server is marked, an edited one is not.
func TestNewerText(t *testing.T) {
	m, dir := newTestModule(t, map[string]string{"eslint.lua": "return {}", "job.lua": "return {}"})
	newer := func(name string) any {
		t.Helper()
		_, v := api(t, m, "GET", "/api/plugins", "")
		for _, p := range v["plugins"].([]any) {
			if p := p.(map[string]any); p["name"] == name {
				return p["newer"]
			}
		}
		t.Fatalf("no %s in %v", name, v)
		return nil
	}
	if got := newer("eslint"); got != nil {
		t.Errorf("a text of the person = %v", got)
	}
	old, err := os.ReadFile("testdata/eslint-2.24.0.lua")
	if err != nil {
		t.Fatal(err)
	}
	text := unixLines(string(old))
	for _, c := range []struct {
		name, text string
		want       any
	}{
		{"eslint", text, true}, {"eslint", strings.ReplaceAll(text, "\n", "\r\n"), true},
		{"eslint", text + "-- mine\n", nil}, {"job", text, nil},
	} {
		writePlugin(t, dir, c.name+".lua", c.text)
		if got := newer(c.name); got != c.want {
			t.Errorf("%s of %d bytes = %v, want %v", c.name, len(c.text), got, c.want)
		}
	}
	writePlugin(t, dir, "eslint.lua", text)
	if code, v := api(t, m, "POST", "/api/plugins", `{"example":"eslint","overwrite":true}`); code != 200 || newer("eslint") != nil {
		t.Errorf("after the refresh = %d %v", code, v)
	}
	if v, err := m.get("eslint", ""); err != nil || len(*v.Versions) != 1 {
		t.Errorf("versions = %+v %v", v.Versions, err)
	}
}

// A ready plugin whose text changes adds a line to shipped.txt.
func TestShippedTexts(t *testing.T) {
	m, _ := newTestModule(t, nil)
	for _, e := range m.examples() {
		if !slices.Contains(shipped(e.Name), textHash(e.Source)) {
			t.Errorf("add this line to examples/plugins/shipped.txt and keep the old ones:\n%s %s", textHash(e.Source), e.Name)
		}
	}
}
