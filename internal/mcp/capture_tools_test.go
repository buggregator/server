package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	mcpserver "github.com/buggregator/server/v2/internal/mcp"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/ray"
	"github.com/buggregator/server/v2/modules/sms"
	"github.com/buggregator/server/v2/modules/smtp"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// captureSession is a client of a server with the capture modules; add
// stores an event the way the event service does.
func captureSession(t *testing.T) (session *sdkmcp.ClientSession, add func(uuid, typ string, ts float64, payload string)) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	reg := module.NewRegistry()
	mods := []module.Module{smtp.New("127.0.0.1:0", nil, db), ray.New(), sms.New(), httpdumps.New(nil, db)}
	var providers []mcpserver.ToolProvider
	for _, m := range mods {
		reg.Register(m)
		providers = append(providers, m.(mcpserver.ToolProvider))
	}
	if err := reg.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	store.SetFacetFunc(reg.Previews().Facets)

	ctx := context.Background()
	ct, st := sdkmcp.NewInMemoryTransports()
	ss, err := mcpserver.NewServer(db, store, store, providers...).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	session, err = sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session, func(uuid, typ string, ts float64, payload string) {
		ev := event.Event{UUID: uuid, Type: typ, Project: "default", Timestamp: ts, Payload: json.RawMessage(payload)}
		if err := store.Store(ctx, ev); err != nil {
			t.Error(err)
			return
		}
		reg.NotifyEventStored(ev)
	}
}

// uuids are the "uuid" values of the rows under key, in order.
func uuids(t *testing.T, text, key string) string {
	t.Helper()
	var res map[string]json.RawMessage
	var rows []struct{ UUID string }
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(res[key], &rows); err != nil {
		t.Fatalf("%s: %v in %s", key, err, text)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.UUID)
	}
	return strings.Join(out, ",")
}

func TestMCP_Mail(t *testing.T) {
	session, add := captureSession(t)
	add("m1", "smtp", 1000, `{"subject":"Welcome","from":[{"email":"shop@x.io"}],"to":[{"email":"ann@x.io"}],"text":"hi","html":"","raw":"SECRET-RAW"}`)
	add("m2", "smtp", 1010, `{"subject":"Your code","from":[{"email":"shop@x.io"}],"to":[{"email":"bob@x.io"}],"text":"",
		"html":"<div hidden>Teaser</div><style>p{color:#112233}</style><p>Code <b>481516</b></p><a href=\"https://x.io/v?a=1&amp;b=2\">Confirm</a>","raw":"SECRET-RAW"}`)

	for _, tt := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "m2,m1"},
		{map[string]any{"to": "ANN"}, "m1"},
		{map[string]any{"subject_contains": "code"}, "m2"},
		{map[string]any{"since": "1005"}, "m2"},
		{map[string]any{"limit": 1}, "m2"},
		{map[string]any{"project": "shop"}, ""},
	} {
		text := callTool(t, session, "smtp_list", tt.args)
		if got := uuids(t, text, "messages"); got != tt.want {
			t.Errorf("smtp_list %v = %q, want %q", tt.args, got, tt.want)
		}
		if strings.Contains(text, "SECRET-RAW") {
			t.Error("smtp_list returns the raw source")
		}
	}

	var mail struct {
		Text string `json:"text"`
		HTML string `json:"html"`
	}
	_ = json.Unmarshal([]byte(callTool(t, session, "smtp_get", map[string]any{"uuid": "m2"})), &mail)
	if mail.Text != "Code 481516 Confirm" || mail.HTML != "" {
		t.Errorf("smtp_get = %+v", mail)
	}

	var ex struct {
		Codes []string `json:"codes"`
		Links []struct{ URL string }
	}
	_ = json.Unmarshal([]byte(callTool(t, session, "smtp_extract", map[string]any{"uuid": "m2"})), &ex)
	if !slices.Equal(ex.Codes, []string{"481516"}) || len(ex.Links) != 1 || ex.Links[0].URL != "https://x.io/v?a=1&b=2" {
		t.Errorf("smtp_extract = %+v", ex)
	}

	// Stored mail answers at once, later mail ends the wait, none times out.
	if text := callTool(t, session, "smtp_wait", map[string]any{"to": "ann"}); !strings.Contains(text, `"uuid": "m1"`) {
		t.Errorf("smtp_wait for stored mail = %s", text)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		add("m3", "smtp", 2000, `{"subject":"Reset","to":[{"email":"ann@x.io"}],"raw":""}`)
	}()
	if text := callTool(t, session, "smtp_wait", map[string]any{"to": "ann", "since": "1500", "timeout_sec": 10}); !strings.Contains(text, `"uuid": "m3"`) {
		t.Errorf("smtp_wait for new mail = %s", text)
	}
	if text := callTool(t, session, "smtp_wait", map[string]any{"to": "nobody", "timeout_sec": 1}); !strings.Contains(text, `"found": false`) {
		t.Errorf("smtp_wait without mail = %s", text)
	}
}

func TestMCP_HTTPRequests(t *testing.T) {
	session, add := captureSession(t)
	add("h1", "http-dump", 1000, `{"host":"localhost:8000","request":{"method":"POST","uri":"hooks/order","headers":{},"body":"{\"id\":1}","post":{"id":1}}}`)
	add("h2", "http-dump", 1010, `{"host":"api.stripe.com","proxy":true,"duration_ms":12.5,"request":{"method":"GET","uri":"/v1/charges","headers":{"Traceparent":["00-`+checkoutTrace+`-b7ad6b7169203331-01"]},"body":""},"response":{"status_code":502,"body":"привет"}}`)
	add("h3", "http-dump", 1020, `{"host":"localhost:8000","request":{"method":"GET","uri":"mock/users","headers":{},"body":""},"mock":{"matched":true,"status":200,"body":"[]"}}`)

	for _, tt := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "h3,h2,h1"},
		{map[string]any{"method": "post"}, "h1"},
		{map[string]any{"host": "Stripe"}, "h2"},
		{map[string]any{"path_contains": "/HOOKS"}, "h1"},
		{map[string]any{"status": 200}, "h3"},
		{map[string]any{"min_status": 400}, "h2"},
		{map[string]any{"is_proxy": true}, "h2"},
		{map[string]any{"is_proxy": false}, "h3,h1"},
		{map[string]any{"since": "1010"}, "h3,h2"},
	} {
		if got := uuids(t, callTool(t, session, "http_list", tt.args), "requests"); got != tt.want {
			t.Errorf("http_list %v = %q, want %q", tt.args, got, tt.want)
		}
	}
	if text := callTool(t, session, "http_list", map[string]any{"is_proxy": true}); !strings.Contains(text, checkoutTrace) {
		t.Errorf("no trace_id in %s", text)
	}

	// 3 bytes hold one and a half Cyrillic letters: the cut stays valid text.
	text := callTool(t, session, "http_get", map[string]any{"uuid": "h2", "max_body_chars": 3})
	if !strings.Contains(text, `"body": "п"`) || !strings.Contains(text, `"body_total_bytes": 12`) {
		t.Errorf("http_get = %s", text)
	}
	if text := callTool(t, session, "http_get", map[string]any{"uuid": "h1"}); strings.Contains(text, `"post"`) {
		t.Errorf("the body stands twice in %s", text)
	}
}

func TestMCP_RayAndSMS(t *testing.T) {
	session, add := captureSession(t)
	add("r1", "ray", 1000, `{"payloads":[{"type":"log","content":{"values":["<span class=sf-dump-str>cart</span> a < b"]},"origin":{"file":"/app/a.php","line_number":7}},
		{"type":"color","content":{"color":"red"}},{"type":"label","content":{"label":"Order"}}]}`)
	add("r2", "ray", 1010, `{"payloads":[{"type":"log","content":{"values":[42]}}]}`)
	add("s1", "sms", 1000, `{"from":"Shop","to":"+7900","message":"Code 1234","gateway":"twilio"}`)
	add("s2", "sms", 1010, `{"from":"Shop","to":"+7911","message":"Hi","gateway":"vonage"}`)

	for _, tt := range []struct {
		tool, key string
		args      map[string]any
		want      string
	}{
		{"ray_list", "dumps", map[string]any{}, "r2,r1"},
		{"ray_list", "dumps", map[string]any{"color": "RED"}, "r1"},
		{"ray_list", "dumps", map[string]any{"label": "ord"}, "r1"},
		{"sms_list", "messages", map[string]any{"to": "7900"}, "s1"},
		{"sms_list", "messages", map[string]any{"gateway": "Vonage"}, "s2"},
		{"sms_list", "messages", map[string]any{"since": "1005"}, "s2"},
	} {
		if got := uuids(t, callTool(t, session, tt.tool, tt.args), tt.key); got != tt.want {
			t.Errorf("%s %v = %q, want %q", tt.tool, tt.args, got, tt.want)
		}
	}
	text := callTool(t, session, "ray_list", map[string]any{"color": "red"})
	for _, want := range []string{`"content": "cart a < b"`, `"origin": "/app/a.php:7"`, `"label": "Order"`} {
		if !strings.Contains(text, want) {
			t.Errorf("ray_list: no %s in %s", want, text)
		}
	}
}
