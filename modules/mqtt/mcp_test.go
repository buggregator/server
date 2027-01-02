package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/mqttwire"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// tool calls a tool as an agent does; failed is its error.
func (s *stand) tool(name string, args map[string]any) (v any, failed string) {
	s.t.Helper()
	s.m.queue.Flush()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	s.m.RegisterMCPTools(server)
	ct, st := sdkmcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	defer ss.Close()
	cs, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		s.t.Fatal(err)
	}
	text := res.Content[0].(*sdkmcp.TextContent).Text
	if res.IsError {
		return nil, text
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		s.t.Fatalf("%v in %s", err, text)
	}
	return v, ""
}

func (s *stand) ask(name string, args map[string]any) any {
	s.t.Helper()
	v, failed := s.tool(name, args)
	if failed != "" {
		s.t.Fatalf("%s %v: %s", name, args, failed)
	}
	return v
}

func texts(v any, path ...any) string {
	list := []string{}
	for _, item := range at(v, path...).([]any) {
		list = append(list, fmt.Sprint(at(item, "text")))
	}
	return strings.Join(list, " ")
}

// The reasons a message does not arrive are in the answers.
func TestMCP_WhyNotArrived(t *testing.T) {
	s := newStand(t)
	worker := s.app(4, "worker", options{})
	worker.subscribe("orders/created", "admin/log")
	gone := s.app(4, "gone", options{})
	gone.subscribe("orders/created")
	gone.bye()
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients WHERE name = 'gone'`)
	shop := s.app(5, "shop", options{})
	shop.publish("orders/created", "one", 1)
	worker.want(mqttwire.Publish)
	shop.publish("orders/Created", "two", 1)
	shop.publish("admin/prices", "three", 1)

	// It did arrive. The app that left is told too.
	v := s.ask("mqtt_messages", map[string]any{"topic": "orders/created"})
	is(t, v, `"ok"`, "messages", 0, "ack", "state")
	is(t, v, `"shop"`, "messages", 0, "from", "client")
	is(t, v, `"worker"`, "messages", 0, "delivered", 0, "client")
	is(t, v, `"worker"`, "subscribers", 0, "clients", 0, "client")
	is(t, v, `"gone"`, "subscribers", 0, "clients", 1, "client")
	is(t, v, `false`, "subscribers", 0, "clients", 1, "online")

	// Nobody asked for this spelling.
	v = s.ask("mqtt_messages", map[string]any{"topic": "orders/Created"})
	is(t, v, `[]`, "messages", 0, "delivered")
	is(t, v, `[{"topic":"orders/Created","total":0,"clients":[]}]`, "subscribers")
	v = s.ask("mqtt_topics", map[string]any{"query": "CREATED"})
	is(t, v, `0`, "topics", 0, "subscribers")
	is(t, v, `1`, "topics", 1, "subscribers")

	// The broker refused it, and a subscription.
	v = s.ask("mqtt_messages", map[string]any{"topic": "admin/#"})
	is(t, v, `"refused"`, "messages", 0, "ack", "state")
	is(t, v, `"not authorized"`, "messages", 0, "ack", "code_means")
	v = s.ask("mqtt_messages", map[string]any{"topic": "admin/log"})
	is(t, v, `[]`, "messages")
	is(t, v, `true`, "port", "listening")
	is(t, v, `true`, "subscribers", 0, "clients", 0, "refused")

	v = s.ask("mqtt_connections", nil)
	got := []any{at(v, "clients", 0, "name"), at(v, "clients", 1, "name"), at(v, "clients", 2, "name")}
	if fmt.Sprint(got) != "[shop worker gone]" || at(v, "clients", 1, "subscriptions_total") != 2.0 {
		t.Errorf("the clients are %v", at(v, "clients"))
	}
	v = s.ask("mqtt_connections", map[string]any{"client": "shop", "problems": true})
	is(t, v, `"admin/prices"`, "refusals", 0, "topic")
	is(t, v, `"not authorized"`, "refusals", 0, "code_means")
	if talk := at(v, "talk").([]any); len(talk) != 1 || at(talk[0], "topic") != "admin/prices" {
		t.Errorf("the problems are %v", talk)
	}
	if _, failed := s.tool("mqtt_connections", map[string]any{"client": "nobody"}); !strings.Contains(failed, "nobody") {
		t.Errorf("an unknown client: %q", failed)
	}
}

// A refused sign-in is the reason an app says nothing at all.
func TestMCP_RefusedSignIn(t *testing.T) {
	s := newStand(t)
	s.broker.refuse = 5
	s.app(4, "shop", options{user: "shop", password: "geheim"})
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_links WHERE ended_at IS NOT NULL`)
	v := s.ask("mqtt_connections", map[string]any{"client": "shop"})
	is(t, v, `"not authorized"`, "breaks", 0, "code_means")
	is(t, v, `"not authorized"`, "talk", 1, "note", "code_means")
}

// A session that goes on is not asked for its subscriptions again.
func TestMCP_SessionGoesOn(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "a", options{})
	a.subscribe("t/+")
	a.bye()
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients`)
	connect := func(session, refuse byte) *app {
		t.Helper()
		s.broker.mu.Lock()
		s.broker.session, s.broker.refuse = session, refuse
		s.broker.mu.Unlock()
		return s.app(4, "a", options{})
	}
	ask := func(total string) any {
		t.Helper()
		v := s.ask("mqtt_messages", map[string]any{"topic": "t/1"})
		is(t, v, total, "subscribers", 0, "total")
		// The same in the list, and by name.
		is(t, s.ask("mqtt_connections", nil), total, "clients", 0, "subscriptions_total")
		if n := len(at(s.ask("mqtt_connections", map[string]any{"client": "a"}), "subscriptions").([]any)); fmt.Sprint(n) != total {
			t.Errorf("%d subscriptions by name, want %s", n, total)
		}
		return v
	}
	connect(1, 0).bye()
	b := connect(1, 0)
	is(t, ask(`1`), `true`, "subscribers", 0, "clients", 0, "earlier_connection")
	b.bye()
	// A refused sign-in does not end it, and is told by online.
	s.until([]string{"0"}, `SELECT online FROM mqtt_clients`)
	connect(0, 5)
	s.until([]string{"4"}, `SELECT COUNT(*) FROM mqtt_links`)
	is(t, ask(`1`), `false`, "subscribers", 0, "clients", 0, "online")
	// Taken back on a later connection.
	b = connect(1, 0)
	b.send(wire(0xa2, []byte{0, 9}, str("t/+")))
	s.until([]string{"1"}, `SELECT COUNT(*) FROM mqtt_packets WHERE type = 'UNSUBSCRIBE'`)
	ask(`0`)
	b.subscribe("t/+")
	ask(`1`)
	// The broker has a new session, and the app does not ask again.
	b.bye()
	connect(0, 0)
	s.until([]string{"6"}, `SELECT COUNT(*) FROM mqtt_links`)
	ask(`0`)
	is(t, s.ask("mqtt_topics", nil), `[]`, "topics")
}

// A client with many connections does not hide the subscriptions of others.
func TestMCP_BusyClient(t *testing.T) {
	s := newStand(t)
	for _, q := range []string{
		`INSERT INTO mqtt_clients (id, project, name, transport, source, online, since, first_at, last_at) SELECT value, 'default', 'c' || value, 'tcp', 'app', 1, 1, 1, 3 - value FROM json_each('[1,2]')`,
		`WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM k WHERE i < 200) INSERT INTO mqtt_links (id, client_id, addr, transport, session, connected_at, last_packet_at) SELECT i, 1, 'x', 'tcp', 1, 1, 1 FROM k`,
		`INSERT INTO mqtt_links (id, client_id, addr, transport, session, connected_at, last_packet_at) VALUES (201, 2, 'x', 'tcp', 0, 1, 1)`,
		`WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM k WHERE i < 50) INSERT INTO mqtt_subs SELECT l.id, 'w/' || i, 1, 1, 1 FROM mqtt_links l, k WHERE l.client_id = 1`,
		`INSERT INTO mqtt_subs VALUES (201, 'orders/created', 1, 1, 1)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	v := s.ask("mqtt_messages", map[string]any{"topic": "orders/created"})
	is(t, v, `1`, "subscribers", 0, "total")
	if at(v, "subscriptions_incomplete") != nil {
		t.Error("nothing is missing")
	}
	is(t, s.ask("mqtt_connections", map[string]any{"client": "c1"}), `50`, "subscriptions_total")
	// More than it looks through is said.
	if _, err := s.db.Exec(`WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM k WHERE i < 20000) INSERT INTO mqtt_subs SELECT 200, 'z/' || i, 1, 1, 1 FROM k`); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"mqtt_messages", "mqtt_connections"} {
		if at(s.ask(tool, nil), "subscriptions_incomplete") == nil {
			t.Errorf("%s does not say that some are missing", tool)
		}
	}
}

// A topic is the name of its value.
func TestMCP_SecretTopic(t *testing.T) {
	s := newStand(t)
	a := s.app(4, "a", options{willTopic: "door/pwd", will: "geheim-0"})
	for _, topic := range []string{"home/wifi/password", "home/wifi/password/set", "api_key"} {
		a.publish(topic, "geheim-1", 1)
	}
	a.publish("password/count", "open-1", 1)
	for _, tool := range []string{"mqtt_messages", "mqtt_topics", "mqtt_connections"} {
		raw, _ := json.Marshal(s.ask(tool, map[string]map[string]any{"mqtt_connections": {"client": "a"}}[tool]))
		if strings.Contains(string(raw), "geheim") || !strings.Contains(string(raw), "open-1") {
			t.Errorf("%s: %s", tool, raw)
		}
	}
}

func TestMCP_Messages(t *testing.T) {
	s := newStand(t)
	a, b := s.app(4, "a", options{}), s.app(4, "b", options{})
	for i := range 6 {
		a.publish(fmt.Sprintf("x/%d", i%2), fmt.Sprintf("a%d", i), 1)
	}
	b.publish("x/0", "b6", 1)
	a.publish("y", "a7", 1)
	a.publish("y", "\x00\x01", 1)
	a.publish("long", strings.Repeat("ж", 3000), 1)
	for _, c := range []struct {
		args map[string]any
		want string
		more bool
	}{
		{map[string]any{"topic": "x/#"}, "b6 a5 a4 a3 a2 a1 a0", false},
		{map[string]any{"topic": "x/+", "limit": 3}, "b6 a5 a4", true},
		{map[string]any{"topic": "x/0"}, "b6 a4 a2 a0", false},
		{map[string]any{"topic": "x/#", "client": "a", "limit": 2}, "a5 a4", true},
		{map[string]any{"query": "A1"}, "a1", false},
		{map[string]any{"client": "b"}, "b6", false},
		{map[string]any{"topic": "x/#", "before": 4}, "a2 a1 a0", false},
		{map[string]any{"topic": "x/#", "since": "2100-01-01T00:00:00Z"}, "", false},
		{map[string]any{"id": 1}, "a0", false},
	} {
		v := s.ask("mqtt_messages", c.args)
		if got := texts(v, "messages"); got != c.want || at(v, "more") == true != c.more {
			t.Errorf("%v: %q, more %v", c.args, got, at(v, "more"))
		}
	}
	v := s.ask("mqtt_messages", map[string]any{"topic": "long"})
	if n := len(at(v, "messages", 0, "text").(string)); n != agentText || at(v, "messages", 0, "cut") != true {
		t.Errorf("%d bytes of a long content", n)
	}
	v = s.ask("mqtt_messages", map[string]any{"id": at(v, "messages", 0, "id")})
	if n := len(at(v, "messages", 0, "text").(string)); n != 6000 {
		t.Errorf("%d bytes of a content asked for by its id", n)
	}
	v = s.ask("mqtt_messages", map[string]any{"topic": "y", "limit": 1})
	is(t, v, `"bytes"`, "messages", 0, "kind")
	if _, failed := s.tool("mqtt_messages", map[string]any{"id": 99}); failed == "" {
		t.Error("a message that is not there")
	}
}

// No tool gives away a secret, whatever part of the talk it is in.
func TestMCP_NoSecrets(t *testing.T) {
	s := newStand(t)
	const key = "sk-proj-ABCDEFGHIJKLMNOPQRST"
	a := s.app(5, "a", options{user: "shop", password: "geheim-1", willTopic: "w", will: `{"api_key":"geheim-2"}`})
	a.subscribe("t")
	a.publish("t", `{"order":7,"password":"geheim-3","text":"`+key+`"}`, 1)
	a.publish("t", strings.Repeat("x", agentText-20)+" password=geheim-4-and-more", 1)
	a.publish("t", "\x00geheim-5", 1)
	a.publish("t/"+key, "1", 1)
	user := func(name, value string) []byte { return append([]byte{0x26}, append(str(name), str(value)...)...) }
	props := append(user("token", "geheim-6"), user("note", "Bearer geheim-7geheim-7")...)
	a.send(wire(0x32, str("t"), []byte{0, 7}, []byte{byte(len(props))}, props, []byte("last")))
	a.want(mqttwire.Puback)
	all := ""
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"mqtt_messages", nil}, {"mqtt_messages", map[string]any{"id": 1}}, {"mqtt_messages", map[string]any{"id": 2}}, {"mqtt_messages", map[string]any{"id": 3}},
		{"mqtt_topics", nil}, {"mqtt_connections", nil}, {"mqtt_connections", map[string]any{"client": "a"}},
	} {
		raw, _ := json.Marshal(s.ask(c.tool, c.args))
		if strings.Contains(string(raw), "geheim") || strings.Contains(string(raw), key[:20]) {
			t.Errorf("%s %v: %s", c.tool, c.args, raw)
		}
		all += string(raw)
	}
	if !strings.Contains(all, `\"order\":7`) || !strings.Contains(all, `"token"`) {
		t.Errorf("too much is hidden: %s", all)
	}
}

// With a port that stays closed the answer says what to do.
func TestMCP_NoBroker(t *testing.T) {
	m := New(Config{Addr: ":1883", Upstream: "mqtts://b"})
	if err := m.OnInit(openDB(t)); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if way := at(ownStand(t).ask("mqtt_connections", nil), "port", "way"); way != "broker" {
		t.Errorf("the way is %v", way)
	}
	s := &stand{t: t, m: m, db: m.db}
	for _, tool := range []string{"mqtt_messages", "mqtt_topics", "mqtt_connections"} {
		v := s.ask(tool, nil)
		if hint, _ := at(v, "port", "hint").(string); !strings.Contains(hint, "MQTT_UPSTREAM") {
			t.Errorf("%s: %v", tool, v)
		}
	}
}

func TestCovers(t *testing.T) {
	for _, c := range []struct {
		filter, topic string
		want          bool
	}{
		{"a/b", "a/b", true}, {"a/b", "a/B", false}, {"a", "a/b", false}, {"a/b", "a", false},
		{"#", "a/b", true}, {"a/#", "a", true}, {"a/#", "a/b/c", true}, {"a/#", "ab", false},
		{"+", "a", true}, {"+", "a/b", false}, {"+/b", "a/b", true}, {"a/+", "a/", true}, {"a/+", "a", false}, {"a/+/c", "a/b/c", true}, {"a/+/#", "a", false},
		{"#", "$SYS/uptime", false}, {"+/uptime", "$SYS/uptime", false}, {"$SYS/#", "$SYS/uptime", true},
		{"$share/g/a/+", "a/b", true}, {"$share/g/a", "b", false}, {"/a", "a", false}, {"+/a", "/a", true},
	} {
		if got := covers(c.filter, c.topic); got != c.want {
			t.Errorf("covers(%q, %q) = %v", c.filter, c.topic, got)
		}
	}
}
