package mcpdebug

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestVersions_Compare: what changed in the tools, field by field.
func TestVersions_Compare(t *testing.T) {
	const pay = `{"name":"pay","inputSchema":{"type":"object"}}`
	version, list := "1.0", ""
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		answerJSONBody(w, 200, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"tools":[%s],"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"shop","version":%q}}}}`, list, version))
	})
	see := func(v string, all ...string) {
		version, list = v, strings.Join(all, ",")
		s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		time.Sleep(2 * time.Millisecond) // versions are told apart by their time
	}
	s.post(callOrders) // the server is known then
	path := "servers/" + s.id()
	s.api("GET", path+"/compare", 409)
	see("1.0", pay, `{"name":"gone"}`, `{"name":"find","description":"Find.","inputSchema":{"type":"object","properties":{"status":{"type":"string"},"old":{"type":"null"}},"required":["status"]}}`)
	s.api("GET", path+"/compare", 409)
	see("1.1", `{"name":"new"}`, `{"inputSchema":{"required":["status"],"properties":{"status":{"enum":["PAID"],"type":"string"}},"type":"object"},"name":"find","description":"Find orders."}`, pay)
	// The same list in another order is no version.
	see("1.1", pay, `{"name":"new"}`, `{"inputSchema":{"required":["status"],"properties":{"status":{"enum":["PAID"],"type":"string"}},"type":"object"},"name":"find","description":"Find orders."}`)

	versions := s.list(path + "/versions")
	if len(versions) != 2 {
		t.Fatalf("%d versions, want 2", len(versions))
	}
	check(t, versions, "1.1", 0, "version")
	check(t, versions, "1.0", 1, "version")
	got := s.api("GET", path+"/compare", 200)
	check(t, got, versions[1], "from")
	check(t, got, versions[0], "to")
	check(t, got, []any{map[string]any{"name": "new", "now": map[string]any{"name": "new"}}}, "added")
	check(t, got, []any{map[string]any{"name": "gone", "was": map[string]any{"name": "gone"}}}, "removed")
	check(t, got, 1, "same")
	check(t, got, 0, "not_compared")
	check(t, got, "find", "changed", 0, "name")
	check(t, got, "Find.", "changed", 0, "was", "description")
	check(t, got, []any{
		map[string]any{"path": []string{"description"}, "was": "Find.", "now": "Find orders."},
		map[string]any{"path": []string{"inputSchema", "properties", "old"}, "was": map[string]any{"type": "null"}},
		map[string]any{"path": []string{"inputSchema", "properties", "status", "enum"}, "now": []any{"PAID"}},
	}, "changed", 0, "fields")

	// The other way round, and with itself.
	hash := func(i int) string { return at(versions[i], "hash").(string) }
	back := s.api("GET", path+"/compare?from="+hash(0)+"&to="+hash(1), 200)
	check(t, back, "new", "removed", 0, "name")
	check(t, s.api("GET", path+"/compare?from="+hash(0)+"&to="+hash(0), 200), 3, "same")
	s.api("GET", path+"/compare?from=nope", 404)
	s.api("GET", path+"/compare?to="+hash(1), 409) // nothing before it
	s.api("GET", "servers/nope/compare", 404)
	s.api("GET", "servers/nope/versions", 404)
}

// TestVersions_NamesOnly: a tool of which only the name is kept is not called
// the same.
func TestVersions_NamesOnly(t *testing.T) {
	db, list := openDB(t), `{"name":"a"}`
	url := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
		answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"tools":[`+list+`]}}`)
	})
	s := standOn(t, db, Config{Servers: []ServerConfig{{Name: "shop", URL: url, Names: true}}})
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	time.Sleep(2 * time.Millisecond)
	list = `{"name":"a"},{"name":"b"}`
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	got := s.api("GET", "servers/"+s.id()+"/compare", 200)
	check(t, got, "b", "added", 0, "name")
	check(t, got, 0, "same")
	check(t, got, 1, "not_compared")
	check(t, got, false, "from", "content")
}
