package mcptap

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

func msg(h *hider, dir, line string) string {
	f := h.message(item{kind: dir, line: []byte(line), size: len(line)})
	if f == nil {
		return "nothing"
	}
	if f.Kind == mcpwire.Stray {
		return "stray: " + f.Text
	}
	if !json.Valid(f.Msg) {
		return "no JSON: " + string(f.Msg)
	}
	return string(f.Msg)
}

func TestHide(t *testing.T) {
	h := newHider([]string{"PWD=/home/me/shop", "DB_PASS=correct horse", "STRIPE_KEY=12345678", "API_TOKEN=qu\"o\\te/тайна", "SHORT_TOKEN=abc", "EDITOR=vim-is-good"}, false)
	for _, tt := range []struct{ dir, in, want string }{
		{mcpwire.In, `{"id":1,"method":"tools/call","params":{"arguments":{"password":"x1","path":"/home/me/shop/a"}}}`,
			`{"id":1,"method":"tools/call","params":{"arguments":{"password":"***","path":"/home/me/shop/a"}}}`},
		{mcpwire.Out, `{"id":1,"result":{"content":[{"type":"text","text":"it is correct horse, n 12345678 vim-is-good"}],"n":12345678,"m":123456789}}`,
			`{"id":1,"result":{"content":[{"type":"text","text":"it is ***, n *** vim-is-good"}],"n":"***","m":123456789}}`},
		{mcpwire.Out, `{"id":1,"result":{"text":"a qu\"o\\te\/\u0442айна b","x":"\\"}}`, `{"id":1,"result":{"text":"a *** b","x":"\\"}}`},
		{mcpwire.Out, `Connected with DB_TOKEN=other and correct horse`, `stray: Connected with DB_TOKEN=*** and ***`},
		{mcpwire.Out, `{"level":30,"msg":"a log line"}`, `stray: {"level":30,"msg":"a log line"}`},
		{mcpwire.In, `not JSON`, `nothing`},
		{mcpwire.In, `[{"id":1,"method":"a","params":{"token":"t"}},{"method":"b"}]`, `[{"id":1,"method":"a","params":{"token":"***"}},{"method":"b"}]`},
	} {
		if got := msg(h, tt.dir, tt.in); got != tt.want {
			t.Errorf("%s\n got %s\nwant %s", tt.in, got, tt.want)
		}
	}

	// In a list of tools «password» names a field; its state may be a secret.
	msg(h, mcpwire.In, `{"id":5,"method":"tools/list"}`)
	list := `{"id":5,"result":{"tools":[{"name":"login","inputSchema":{"properties":{"password":{"default":"none","x":"y"}}}}]}}`
	if got := msg(h, mcpwire.Out, list); got != list {
		t.Errorf("list: %s", got)
	}
	asked := msg(h, mcpwire.Out, `{"id":6,"result":{"resultType":"input_required","requestState":"abc/d"}}`)
	back := msg(h, mcpwire.In, `{"id":7,"method":"tools/call","params":{"requestState":"abc\/d"}}`)
	i := strings.Index(asked, "sha256:")
	if strings.Contains(asked+back, "abc") || i < 0 || !strings.Contains(back, asked[i:i+71]) {
		t.Errorf("state: %s, %s", asked, back)
	}
}

func TestHide_Command(t *testing.T) {
	h := newHider(nil, false)
	for in, want := range map[string]string{
		"docker run -e STRIPE_KEY=hunter22 img":      "docker run -e STRIPE_KEY=*** img",
		"docker run --env=STRIPE_KEY=hunter22 img":   "docker run --env=STRIPE_KEY=*** img",
		"docker run -e=DB_PASS=hunter22 --env=A=b i": "docker run -e=DB_PASS=*** --env=A=b i",
		"x --token -hunter22 --stripe-key --port 1":  "x --token *** --stripe-key --port 1",
	} {
		if got := strings.Join(h.command(strings.Fields(in)), " "); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// JSON in a text answer writes a value its own way.
func TestHide_Escaped(t *testing.T) {
	h := newHider([]string{"SHOP_API_KEY=ab/cd&12<é😀"}, false)
	for _, inner := range []string{`ab/cd&12<é😀`, `{"v":"ab\/cd&12<\u00e9\ud83d\ude00"}`, `{"v":"ab/cd\u002612\u003cé😀"}`, `{"v":"ab/cd&12<\u00e9\ud83d\ude00"}`} {
		line, _ := json.Marshal(map[string]any{"id": 1, "result": map[string]any{"text": inner}})
		if got := msg(h, mcpwire.Out, string(line)); strings.Contains(got, "ab") {
			t.Errorf("%s: %s", inner, got)
		}
	}
}

func TestHide_Stderr(t *testing.T) {
	h := newHider([]string{"DB_PASS=correct horse"}, false)
	var got string
	for _, piece := range []string{"start\n-----BEGIN RSA PRIVATE KEY-----\nAAAA\n", "BBBB\nCCCC\n", "DDDD\n-----END RSA PRIVATE KEY-----\nlogin correct horse\n", "Authorization: Bearer abcdef123456\n"} {
		got += h.stderr(piece)
	}
	for _, secret := range []string{"AAAA", "BBBB", "CCCC", "DDDD", "horse", "abcdef"} {
		if strings.Contains(got, secret) {
			t.Errorf("%s is in %q", secret, got)
		}
	}
	if !strings.HasPrefix(got, "start\n") || !strings.Contains(got, "login ***\n") {
		t.Errorf("%q", got)
	}
	// Only the end of the key was kept.
	if got := newHider(nil, false).stderr("DDDD\n-----END PRIVATE KEY-----\nready\n"); got != "***\nready\n" {
		t.Errorf("%q", got)
	}
}

// With -content names nothing of what was said leaves the process.
func TestHide_NamesOnly(t *testing.T) {
	const s = "CONTENTS"
	h := newHider(nil, true)
	sent := strings.Join(h.command([]string{"npx", s}), " ") + h.stderr(s)
	for _, x := range []struct{ dir, line string }{
		{mcpwire.In, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"claude-code"},"capabilities":{"x":"CONTENTS"}}}`},
		{mcpwire.Out, `{"id":0,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"shop"},"instructions":"CONTENTS"}}`},
		{mcpwire.In, `{"id":1,"method":"tools/call","params":{"name":"find_orders","arguments":{"CONTENTS":"CONTENTS"},"inputResponses":{"CONTENTS":1},"requestState":"CONTENTS","_meta":{"progressToken":4,"claudecode/toolUseId":"toolu_1","mine":"CONTENTS"}}}`},
		{mcpwire.Out, `{"method":"notifications/progress","params":{"progressToken":4,"progress":1,"total":2,"message":"CONTENTS"}}`},
		{mcpwire.Out, `{"method":"notifications/message","params":{"data":"CONTENTS"}}`},
		{mcpwire.Out, `{"id":1,"result":{"isError":true,"content":[{"type":"text","text":"CONTENTS"}],"structuredContent":{"a":"CONTENTS"},"inputRequests":{"a":"CONTENTS"},"requestState":"CONTENTS"}}`},
		{mcpwire.Out, `{"id":2,"error":{"code":-32602,"message":"CONTENTS","data":"CONTENTS"}}`},
		{mcpwire.In, `{"id":3,"method":"tools/list","params":{"cursor":"CONTENTS"}}`},
		{mcpwire.Out, `{"id":3,"result":{"tools":["CONTENTS",{"name":"pay","description":"CONTENTS","inputSchema":{"CONTENTS":1}}],"nextCursor":"CONTENTS"}}`},
		{mcpwire.Out, `{"id":3,"result":{"tools":[{"name":{"x":"CONTENTS"}}],"resources":[{"name":["CONTENTS"],"uri":{"CONTENTS":1}}]}}`},
		{mcpwire.Out, `{"id":4,"error":{"code":"CONTENTS","message":"CONTENTS"}}`},
		{mcpwire.Out, `{"id":5,"error":"CONTENTS"}`},
		{mcpwire.Out, `{"id":6,"result":["CONTENTS"]}`},
		{mcpwire.Out, `{"id":7,"result":null}`},
		{mcpwire.Out, s},
	} {
		sent += msg(h, x.dir, x.line) + "\n"
	}
	if strings.Contains(sent, s) {
		t.Errorf("sent: %s", sent)
	}
	for _, want := range []string{"find_orders", "claude-code", `"isError":true`, "-32602", "toolu_1", `"progress":1`, `"inputResponses":{"_":null}`, `"tools":[{},{"name":"pay"}]`, `"nextCursor":"sha256:`, `"cursor":"sha256:`, `{"id":4,"error":{"code":0`, `{"id":5,"error":{"code":0`, `{"id":6,"result":{}}`, `{"id":7,"result":{}}`} {
		if !strings.Contains(sent, want) {
			t.Errorf("%s is missing in %s", want, sent)
		}
	}
}
