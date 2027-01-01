package mcpdebug

import (
	"bytes"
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
