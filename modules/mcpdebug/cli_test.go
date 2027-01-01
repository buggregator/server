package mcpdebug

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/mcpcli"
)

// «buggregator mcp repeat» against this module: it asks, calls once, and shows
// the answer.
func TestCLI_Repeat(t *testing.T) {
	bothVersions(t, func(t *testing.T, legacy bool) {
		f := newToolServer(legacy, fineAnswer)
		s := added(t, f.ServeHTTP)
		t.Setenv("HOME", t.TempDir())
		run := func(typed string, args ...string) (int, string) {
			var out bytes.Buffer
			code := mcpcli.Command(append([]string{"repeat", "-to", s.url}, args...), strings.NewReader(typed), &out, &out, "test")
			return code, out.String()
		}
		made := func(want int) {
			t.Helper()
			if got := len(f.calls("tools/call")); got != want {
				t.Fatalf("%d calls reached the server, not %d", got, want)
			}
		}
		if code, said := run("", "shop", "pay_order"); code != 1 || !strings.Contains(said, "-args") {
			t.Errorf("nothing is kept: %d %s", code, said)
		}
		if code, said := run("n\n", "shop", "pay_order", "-args", `{"id":77}`); code != 1 || !strings.Contains(said, "confirm the call") || !strings.Contains(said, "was not called") {
			t.Errorf("no: %d %s", code, said)
		}
		made(0)
		if code, said := run("y\n", "shop", "pay_order", "-args", `{"id":77}`); code != 0 || !strings.Contains(said, "ok, ") {
			t.Errorf("yes: %d %s", code, said)
		}
		made(1)
		if code, said := run("", "-yes", "shop", "pay_order"); code != 0 {
			t.Errorf("the newest: %d %s", code, said)
		}
		made(2)
		if args := f.calls("tools/call")[1].Params["arguments"].(map[string]any); args["id"] != float64(77) {
			t.Errorf("arguments = %v", args)
		}
		if code, said := run("", "-yes", "no-such-call"); code != 1 || !strings.Contains(said, "no such call") {
			t.Errorf("unknown: %d %s", code, said)
		}
		made(2)
	})
}

// attach knows by these words that a server is Buggregator under another name.
func TestCLI_LoopIsTold(t *testing.T) {
	f := newToolServer(false, fineAnswer)
	s := added(t, f.ServeHTTP)
	list := s.api("GET", "servers", 200)["data"].([]any)
	id := list[0].(map[string]any)["id"].(string)
	req := s.request(t.Context(), "PUT", "/api/mcp/servers/shop", `{"url":"`+s.url+`/mcp/shop"}`)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	if got := fmt.Sprint(s.send("refresh", `{"server":"`+id+`"}`, 502)); !strings.Contains(got, "leads back to Buggregator") {
		t.Error(got)
	}
}
