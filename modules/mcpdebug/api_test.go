package mcpdebug

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// threeCalls is a stand with calls of two servers in two projects: good, bad
// and one more bad.
func threeCalls(t *testing.T) *stand {
	t.Helper()
	u := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Bad") != "" {
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"50% off_sale"}]}}`)
			return
		}
		answerJSONBody(w, 200, okAnswer)
	})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}, {Name: "crm", URL: u, Project: "sales"}}})
	for _, c := range [][]string{{"shop", "find", ""}, {"shop", "pay", "1"}, {"crm", "find", "1"}} {
		req := s.request(t.Context(), "POST", "/mcp/"+c[0], fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q}}`, c[1]), "X-Bad", c[2])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		time.Sleep(2 * time.Millisecond) // the order of the list
	}
	return s
}

func TestAPI_Filters(t *testing.T) {
	s := threeCalls(t)
	for query, want := range map[string]string{
		"":                          "crm/find shop/pay shop/find",
		"project=default":           "shop/pay shop/find",
		"server=crm":                "crm/find",
		"tool=find":                 "crm/find shop/find",
		"state=failed":              "crm/find shop/pay",
		"state=slow":                "",
		"client=nobody":             "",
		"q=TWO+orders":              "shop/find",
		"q=50%25+off_":              "crm/find shop/pay",
		"q=5%25off":                 "",
		"service=1":                 "",
		"tool=find&project=default": "shop/find",
	} {
		var got []string
		for _, c := range s.list("calls?" + query) {
			got = append(got, fmt.Sprint(at(c, "server", "name"), "/", at(c, "name")))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("calls?%s: %v, want %s", query, got, want)
		}
		// The runs with these calls, and in them these only.
		got = nil
		for _, r := range s.list("runs?" + strings.Replace(query, "service=1", "q=nothing", 1)) {
			for _, c := range at(r, "calls").([]any) {
				got = append(got, fmt.Sprint(at(c, "server", "name"), "/", at(c, "name")))
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("runs?%s: %v, want %s", query, got, want)
		}
	}
	run := s.list("runs?project=default&state=failed")[0]
	check(t, run, 2, "calls_total")
	check(t, run, 0, "calls_more")
	if _, has := s.list("runs?calls=0")[0].(map[string]any)["calls"]; has {
		t.Error("calls=0 has calls")
	}
	for _, bad := range []string{"calls?state=odd", "calls?service=2", "calls?limit=0", "calls?limit=x", "runs?before=x"} {
		v := s.api("GET", bad, 400)
		if at(v, "message") == nil {
			t.Errorf("%s: %v", bad, v)
		}
	}
	s.api("GET", "calls/nope", 404)
}

func TestAPI_Pages(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	now := time.UnixMilli(1_700_000_000_000) // one time for all: the id decides
	s.m.rec.now = func() time.Time { return now }
	for i := range 7 {
		s.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t%d","_meta":{"io.modelcontextprotocol/clientInfo":{"name":"agent %d"}}}}`, i, i))
	}
	for _, list := range []string{"calls", "runs"} {
		seen, pages, before := map[any]bool{}, 0, ""
		for {
			page := s.api("GET", list+"?limit=3&before="+url.QueryEscape(before), 200)
			for _, x := range page["data"].([]any) {
				seen[at(x, "id")] = true
			}
			pages++
			if before, _ = at(page, "meta", "next").(string); before == "" {
				check(t, page, false, "meta", "has_more")
				break
			}
		}
		if len(seen) != 7 || pages != 3 {
			t.Errorf("%s: %d in %d pages", list, len(seen), pages)
		}
	}
}

func TestAPI_StatusAndClear(t *testing.T) {
	s := threeCalls(t)
	status := s.api("GET", "status", 200)
	check(t, status, true, "enabled")
	check(t, status, 3, "calls")
	check(t, status, 2, "servers")
	check(t, status, 0, "dropped")
	check(t, status, s.url+"/mcp/", "base_url")
	if at(status, "last_call_at") == nil {
		t.Error("no time of the last call")
	}

	s.api("DELETE", "calls?project=sales", 200)
	check(t, s.api("GET", "status", 200), 2, "calls")
	s.api("DELETE", "calls?project=%zz", 400)
	check(t, s.api("GET", "status", 200), 2, "calls")
	s.api("DELETE", "calls", 200)
	status = s.api("GET", "status", 200)
	check(t, status, 0, "calls")
	check(t, status, 2, "servers")
	check(t, status, nil, "last_call_at")
	var left int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM mcp_parts) + (SELECT COUNT(*) FROM mcp_runs)`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows are left, %v", left, err)
	}
	// Each project is told: sales by its own clear, default by that of all.
	for _, project := range []string{"sales", "default"} {
		for deadline := time.Now().Add(20 * time.Second); s.told.count("events.project."+project, ChangedEvent) == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s is not told", project)
			}
		}
	}
	if n := s.told.count("events.project.sales", CallEvent); n == 0 {
		t.Error("no call was told")
	}
}

// TestLive_ManyAtOnce: a flood is one notice to read the lists again.
func TestLive_ManyAtOnce(t *testing.T) {
	s := shop(t, http.NotFound)
	list := make([]write, liveMost+100)
	for i := range list {
		list[i] = write{call: &callRow{ID: fmt.Sprint(i), Project: "default"}}
	}
	s.m.live.calls(list[:liveMost])
	s.m.live.calls(list[liveMost:])
	if n := s.told.count("events.project.default", CallEvent); n != liveMost {
		t.Errorf("%d calls were told one by one", n)
	}
	for deadline := time.Now().Add(20 * time.Second); s.told.count("events.project.default", ChangedEvent) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no notice to read again")
		}
	}
}
