package mqtt

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/internal/secrets"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	agentText     = 2000            // bytes of a content in a list
	agentStart    = 200             // of the beginning of one
	agentWhole    = 50_000          // of a message asked for by its id
	agentClients  = 20              // of one topic or message
	agentSubs     = 10_000          // that are looked through
	agentFindTime = 3 * time.Second // for going through messages
)

type connectionsInput struct {
	Client   string `json:"client,omitempty" jsonschema:"Exact name (client id): returns that client with its last connection, subscriptions, breaks, refusals and its talk with the broker. Omit to list clients."`
	Query    string `json:"query,omitempty" jsonschema:"List only clients whose name or login contains this text"`
	State    string `json:"state,omitempty" jsonschema:"List only online, offline or bad clients (bad: something was refused, or the last connection broke)"`
	Problems bool   `json:"problems,omitempty" jsonschema:"With client: only what went wrong in its talk"`
	Project  string `json:"project,omitempty" jsonschema:"Project key"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Clients, or packets of the talk, to return (default 30, max 200)"`
}

type topicsInput struct {
	Topic   string `json:"topic,omitempty" jsonschema:"Exact topic, or a filter with + and #: shop/+/created, shop/#"`
	Query   string `json:"query,omitempty" jsonschema:"Only topics whose name or last message contains this text"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Topics to return, the last used first (default 50, max 500)"`
}

type messagesInput struct {
	ID      int64  `json:"id,omitempty" jsonschema:"One message by its id, with its whole content"`
	Topic   string `json:"topic,omitempty" jsonschema:"Exact topic, or a filter with + and #: shop/+/created, shop/#"`
	Client  string `json:"client,omitempty" jsonschema:"Only messages this client published (exact name)"`
	Query   string `json:"query,omitempty" jsonschema:"Only messages whose content contains this text"`
	Since   string `json:"since,omitempty" jsonschema:"Only messages from this moment on: RFC 3339 or unix seconds"`
	Before  int64  `json:"before,omitempty" jsonschema:"Only messages older than the one with this id, for the next page"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Messages to return, newest first (default 20, max 100)"`
}

// MCPInstructions implements mcp.Instructor.
func (m *Module) MCPInstructions() string {
	return "An MQTT message did not arrive: mqtt_messages, then mqtt_connections."
}

// RegisterMCPTools adds the mqtt_* tools, all of them reads.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mqtt_messages",
		Description: "MQTT messages that went between apps and the broker through Buggregator, newest first: who published each, its content, " +
			"what the broker answered (ack: refused has a code; with qos 0 a broker never answers, and one of MQTT 3.1.1 may drop a message it does not allow " +
			"without a word) and who got it (delivered, heard is their number). subscribers are the clients with a subscription to these topics now, also refused and offline ones: " +
			"compare since and subscribed_at with the time of the message. Start here when a message did not arrive. No message in the answer: it was not published through Buggregator under this topic, " +
			"see mqtt_topics for a similar name and mqtt_connections for the app. Clients that talk to the broker directly are not seen. Secrets in contents are hidden.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in messagesInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentMessages(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mqtt_topics",
		Description: "MQTT topics that had messages, the last used first: how many messages, the last one with its sender, and how many connected clients " +
			"subscribe to the topic (subscribers, 0: nobody gets its messages now). Use it to find the exact name of a topic.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in topicsInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentTopics(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mqtt_connections",
		Description: "MQTT clients that connected to the broker through Buggregator, the broken and refused ones first, each with its subscriptions, " +
			"and whether apps can connect at all (port). With client: its last connection, why connections broke, which topics were refused, " +
			"and the talk packet by packet, newest first (dir up is app to broker).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in connectionsInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentConnections(ctx, in))
	})
}

func (m *Module) agentConnections(ctx context.Context, in connectionsInput) (map[string]any, error) {
	where, args := `1 = 1`, []any{}
	add := func(cond string, a ...any) { where, args = where+` AND `+cond, append(args, a...) }
	if in.Project != "" {
		add(`c.project = ?`, in.Project)
	}
	limit := mcptool.Limit(in.Limit, 30, 200)
	if in.Client != "" {
		add(`c.name = ?`, in.Client)
		list, _, err := m.clients(ctx, where, 1, args...)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("no client named %q connected through Buggregator; omit client for the list", secrets.Text(in.Client))
		}
		id := list[0]["id"].(int64)
		out, err := m.client(ctx, id)
		if err != nil {
			return nil, err
		}
		cond := `p.client_id = ?`
		if in.Problems {
			cond += ` AND p.bad = 1`
		}
		packets, err := m.packets(ctx, cond+` ORDER BY p.n DESC LIMIT ?`, id, limit)
		talk := make([]any, len(packets))
		for i, p := range packets {
			talk[i] = p.json()
		}
		out["talk"] = talk
		return out, err
	}
	if in.Query != "" {
		add(`(c.name LIKE ? ESCAPE '\' OR c.login LIKE ? ESCAPE '\')`, like(in.Query), like(in.Query))
	}
	switch in.State {
	case "":
	case "online":
		add(`c.online = 1`)
	case "offline":
		add(`c.online = 0`)
	case "bad":
		add(clientBad)
	default:
		return nil, errors.New("state must be online, offline or bad")
	}
	list, _, err := m.clients(ctx, where, limit+1, args...)
	if err != nil {
		return nil, err
	}
	more := len(list) > limit
	list = list[:min(len(list), limit)]
	subs, err := m.subscribers(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		mine, count := []any{}, 0
		for _, s := range subs {
			if s.client != c["id"] {
				continue
			}
			if count++; count <= agentClients {
				mine = append(mine, s.json(false))
			}
		}
		delete(c, "subs") // of the last connection only
		c["subscriptions"], c["subscriptions_total"] = mine, count
	}
	port, err := m.port(ctx)
	return map[string]any{"port": port, "clients": list, "more": more}, err
}

// port tells whether apps can connect, and what is behind.
func (m *Module) port(ctx context.Context) (any, error) {
	v, err := m.status((&http.Request{}).WithContext(ctx), nil)
	if err != nil {
		return nil, err
	}
	s, out := v.(map[string]any), map[string]any{}
	for _, k := range []string{"listening", "why_not", "address", "upstream", "dropped"} {
		out[k] = s[k]
	}
	if s["way"] == "none" {
		out["hint"] = "No broker is configured: set MQTT_UPSTREAM (mqtt.upstream) to its address and let the app connect to Buggregator instead."
	}
	return out, nil
}

// subscriber is a client with one of its subscriptions.
type subscriber struct {
	client       int64
	name, filter string
	online       bool
	since, last  int64
	at           int64
	qos          int
	granted      sql.NullInt64
	earlier      bool // asked for on a connection before the last
}

// subscribers are the subscriptions of all clients, the connected ones first. A
// session that goes on has those of its earlier connections too.
func (m *Module) subscribers(ctx context.Context) (list []subscriber, err error) {
	type key struct {
		client int64
		filter string
	}
	seen := map[key]bool{}
	// In slices: a client may have many connections, and who writes waits.
	for from := int64(0); len(list) < agentSubs; {
		var to sql.NullInt64
		if err := m.db.QueryRowContext(ctx, `SELECT MAX(id) FROM (SELECT id FROM mqtt_clients WHERE id > ? ORDER BY id LIMIT 50)`, from).Scan(&to); err != nil {
			return nil, err
		}
		if !to.Valid {
			break
		}
		if err := m.query(ctx, func(rows *sql.Rows) error {
			var s subscriber
			err := rows.Scan(&s.client, &s.name, &s.online, &s.since, &s.last, &s.filter, &s.qos, &s.granted, &s.at, &s.earlier)
			if k := (key{s.client, s.filter}); !seen[k] {
				seen[k] = true
				list = append(list, s)
			}
			return err
		}, `SELECT c.id, c.name, c.online, c.since, c.last_at, s.filter, s.qos, s.granted, s.at, l.id != (SELECT MAX(id) FROM mqtt_links WHERE client_id = c.id)
			FROM mqtt_clients c JOIN mqtt_links l ON l.client_id = c.id
				AND l.id >= COALESCE((SELECT MAX(id) FROM mqtt_links WHERE client_id = c.id AND COALESCE(clean, 1) = 1), 0)
			JOIN mqtt_subs s ON s.link_id = l.id
			WHERE c.id > ? AND c.id <= ? ORDER BY c.id, l.id DESC, s.filter LIMIT ?`, from, to.Int64, agentSubs); err != nil {
			return nil, err
		}
		from = to.Int64
	}
	slices.SortStableFunc(list, func(a, b subscriber) int {
		if a.online != b.online {
			if a.online {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.last, a.last)
	})
	return list, nil
}

func (s subscriber) refused() bool { return s.granted.Int64 >= 128 }

func (s subscriber) json(client bool) map[string]any {
	out := map[string]any{"filter": s.filter, "qos": s.qos, "subscribed_at": stamp(time.UnixMilli(s.at))}
	switch {
	case s.refused():
		out["refused"], out["code"] = true, s.granted.Int64
	case !s.granted.Valid:
		out["answered"] = false
	}
	if s.earlier {
		out["earlier_connection"] = true
	}
	if client {
		out["client"], out["online"], out["since"] = s.name, s.online, stamp(time.UnixMilli(s.since))
	}
	return out
}

// covers tells whether a subscription gets the messages of a topic.
func covers(filter, topic string) bool {
	if rest, ok := strings.CutPrefix(filter, "$share/"); ok { // $share/<group>/<filter>
		_, filter, _ = strings.Cut(rest, "/")
	}
	if strings.HasPrefix(topic, "$") && !strings.HasPrefix(filter, "$") {
		return false // those of the broker itself are asked for by name
	}
	for {
		f, moreF, inF := strings.Cut(filter, "/")
		if f == "#" {
			return true
		}
		t, moreT, inT := strings.Cut(topic, "/")
		if f != "+" && f != t {
			return false
		}
		if !inT {
			return !inF || moreF == "#" // a/# has a too
		}
		if !inF {
			return false
		}
		filter, topic = moreF, moreT
	}
}

// foundTopic is a topic an agent asks about.
type foundTopic struct {
	id, last, at int64
	name         string
}

// findTopics are the topics of a filter, the last used first.
func (m *Module) findTopics(ctx context.Context, filter, text, project string) (list []foundTopic, err error) {
	where, args := `1 = 1`, []any{}
	add := func(cond string, a ...any) { where, args = where+` AND `+cond, append(args, a...) }
	wild := isFilter(filter)
	if filter != "" && !wild {
		add(`name = ?`, filter)
	}
	if text != "" {
		add(`(name LIKE ? ESCAPE '\' OR last_start LIKE ? ESCAPE '\')`, like(text), like(text))
	}
	if project != "" {
		add(`project = ?`, project)
	}
	err = m.query(ctx, func(rows *sql.Rows) error {
		var t foundTopic
		err := rows.Scan(&t.id, &t.name, &t.last, &t.at)
		if !wild || covers(filter, t.name) {
			list = append(list, t)
		}
		return err
	}, `SELECT id, name, last_id, last_at FROM mqtt_topics WHERE `+where, args...)
	slices.SortFunc(list, func(a, b foundTopic) int { return cmp.Or(cmp.Compare(b.last, a.last), cmp.Compare(b.id, a.id)) })
	return list, err
}

func isFilter(s string) bool { return strings.ContainsAny(s, "+#") }

func (m *Module) agentTopics(ctx context.Context, in topicsInput) (map[string]any, error) {
	found, err := m.findTopics(ctx, in.Topic, in.Query, in.Project)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"topics": []any{}, "total": len(found)}
	if len(found) == 0 {
		out["port"], err = m.port(ctx)
		return out, err
	}
	found = found[:min(len(found), mcptool.Limit(in.Limit, 50, 500))]
	ids := make([]any, len(found))
	for i, t := range found {
		ids[i] = t.id
	}
	list, err := m.topics(ctx, maxStart, `t.id IN `+marks(len(ids))+` ORDER BY t.last_id DESC, t.id DESC`, ids...)
	if err != nil {
		return nil, err
	}
	subs, err := m.subscribers(ctx)
	for _, t := range list {
		clients := map[int64]bool{}
		for _, s := range subs {
			if s.online && !s.refused() && covers(s.filter, t["name"].(string)) {
				clients[s.client] = true
			}
		}
		t["subscribers"] = len(clients)
	}
	out["topics"] = list
	return out, err
}

func marks(n int) string {
	return `(` + strings.TrimSuffix(strings.Repeat("?, ", n), ", ") + `)`
}

func (m *Module) agentMessages(ctx context.Context, in messagesInput) (map[string]any, error) {
	out := map[string]any{}
	ids := []int64{in.ID}
	if in.ID == 0 {
		found, more, complete, err := m.findMessages(ctx, in)
		if err != nil {
			return nil, err
		}
		if out["more"] = more; !complete {
			out["incomplete"] = "not all messages were searched; narrow with topic or since"
		}
		ids = found
	}
	// One by one: a content may have 256 KiB, and who writes waits for a read.
	list, size, topics := []map[string]any{}, 0, []string{}
	for _, id := range ids {
		if size >= pageBytes {
			out["more"] = true
			break
		}
		part, n, err := m.messages(ctx, `m.id = ?`, id)
		if err != nil {
			return nil, err
		}
		if size += n; len(part) == 0 { // deleted a moment ago
			continue
		}
		msg := part[0]
		// Nothing can be hidden in bytes.
		delete(msg, "base64")
		most := agentText
		if in.ID != 0 {
			most = agentWhole
		}
		if text, ok := msg["text"].(string); ok {
			// Hidden first: half a secret is not known as one.
			text, cut := mcptool.Cut(secrets.Text(text), most)
			msg["text"], msg["cut"] = text, cut || msg["truncated"].(bool)
		}
		delete(msg, "truncated")
		if err := m.fate(ctx, id, msg); err != nil {
			return nil, err
		}
		if name := msg["topic"].(string); !slices.Contains(topics, name) {
			topics = append(topics, name)
		}
		list = append(list, msg)
	}
	if in.ID != 0 && len(list) == 0 {
		return nil, errors.New("message not found: it may be deleted by now")
	}
	out["messages"] = list
	var err error
	if len(list) == 0 {
		if out["port"], err = m.port(ctx); err != nil {
			return nil, err
		}
		if in.Topic != "" && !isFilter(in.Topic) {
			topics = append(topics, in.Topic)
		}
	}
	subs, err := m.subscribers(ctx)
	about := []any{}
	for _, name := range topics[:min(len(topics), agentClients)] {
		clients, count := []any{}, 0
		for _, s := range subs {
			if covers(s.filter, name) {
				if count++; count <= agentClients {
					clients = append(clients, s.json(true))
				}
			}
		}
		about = append(about, map[string]any{"topic": name, "total": count, "clients": clients})
	}
	out["subscribers"] = about
	return out, err
}

// findMessages returns the ids of the newest messages asked for.
func (m *Module) findMessages(ctx context.Context, in messagesInput) (ids []int64, more, complete bool, err error) {
	limit := mcptool.Limit(in.Limit, 20, 100)
	cond, args, since := ``, []any{}, int64(0)
	add := func(c string, a ...any) { cond, args = cond+` AND `+c, append(args, a...) }
	if in.Client != "" {
		add(`client_id IN (SELECT id FROM mqtt_clients WHERE name = ?)`, in.Client)
	}
	if len(in.Query) > maxFind {
		return nil, false, false, errors.New("query is too long")
	}
	if in.Query != "" {
		add(`kind != 'bytes' AND CAST(body AS TEXT) LIKE ? ESCAPE '\'`, like(in.Query))
	}
	if in.Since != "" {
		t, ok := mcptool.ParseTime(in.Since)
		if !ok {
			return nil, false, false, fmt.Errorf("since: not a time: %q (use RFC 3339 or unix seconds)", in.Since)
		}
		since = int64(math.Floor(t * 1000))
		add(`at >= ?`, since)
	}
	if in.Before != 0 {
		add(`id < ?`, in.Before)
	}
	topics, err := m.findTopics(ctx, in.Topic, "", in.Project)
	if err != nil {
		return nil, false, false, err
	}
	most := limit + 1 // one more tells that there is more
	slice := most
	if cond != "" {
		slice = sliceRows
	}
	end := time.Now().Add(agentFindTime)
	complete = true
	for _, t := range topics {
		// The topics come by their last message: no later one has a newer.
		if !complete || len(ids) == most && t.last < ids[most-1] {
			break
		}
		if t.at < since {
			continue
		}
		mine := 0
		if err := m.walk(ctx, t.id, math.MaxInt64, false, slice, func(lo, hi int64) (bool, error) {
			oldest := int64(math.MaxInt64)
			err := m.query(ctx, func(rows *sql.Rows) error {
				err := rows.Scan(&oldest)
				ids, mine = append(ids, oldest), mine+1
				return err
			}, `SELECT id FROM mqtt_messages WHERE topic_id = ? AND n BETWEEN ? AND ?`+cond+` ORDER BY n DESC LIMIT ?`,
				append(append([]any{t.id, lo, hi}, args...), most)...)
			slices.SortFunc(ids, func(a, b int64) int { return cmp.Compare(b, a) })
			ids = ids[:min(len(ids), most)]
			if mine >= most || len(ids) == most && oldest < ids[most-1] {
				return false, err
			}
			complete = time.Now().Before(end)
			return complete, err
		}); err != nil {
			return nil, false, false, err
		}
	}
	if len(ids) == most {
		return ids[:limit], true, complete, nil
	}
	return ids, false, complete, nil
}

// fate adds what became of a message: the answer of the broker, and who got it.
func (m *Module) fate(ctx context.Context, id int64, msg map[string]any) error {
	delivered := []any{}
	err := m.query(ctx, func(rows *sql.Rows) error {
		var p packetRow
		var name string
		if err := rows.Scan(&name, &p.at, &p.dir, &p.qos, &p.ack, &p.code, &p.linkEnded); err != nil {
			return err
		}
		if p.dir == "up" {
			msg["ack"] = p.answer() // the last, when it was sent again
		} else if len(delivered) < agentClients {
			delivered = append(delivered, map[string]any{"client": name, "at": stamp(time.UnixMilli(p.at)), "qos": p.qos, "ack": p.answer()})
		}
		return nil
	}, `SELECT c.name, p.at, p.dir, p.qos, p.ack_us, p.code, l.id IS NULL OR l.ended_at IS NOT NULL
		FROM mqtt_packets p JOIN mqtt_clients c ON c.id = p.client_id LEFT JOIN mqtt_links l ON l.id = p.link_id
		WHERE p.message_id = ? ORDER BY p.id LIMIT 200`, id)
	msg["delivered"] = delivered
	var raw string
	if err == nil {
		err = m.db.QueryRowContext(ctx, `SELECT props FROM mqtt_messages WHERE id = ?`, id).Scan(&raw)
	}
	if errors.Is(err, sql.ErrNoRows) { // deleted a moment ago
		return nil
	}
	if raw != "" {
		msg["properties"] = json.RawMessage(raw)
	}
	return err
}

// forAgent makes the answer of a tool: without secrets, without the fields that
// do not apply, and with words beside the codes.
func forAgent(v map[string]any, err error) (*sdkmcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var plain any
	if err := d.Decode(&plain); err != nil {
		return nil, nil, err
	}
	return mcptool.JSON(tidy("", plain)), nil, nil
}

func tidy(name string, v any) any {
	switch v := v.(type) {
	case map[string]any:
		maps.DeleteFunc(v, func(_ string, v any) bool { return v == nil })
		for k, item := range v {
			v[k] = tidy(k, item)
		}
		// A packet has its code in the note. That of a CONNACK, or of the break
		// after it, may be one of 3.1.1.
		says := v
		if note, ok := v["note"].(map[string]any); ok {
			says = note
		}
		if code, ok := says["code"].(json.Number); ok {
			n, _ := code.Int64()
			means := codes[n]
			if name == "breaks" || v["type"] == "CONNACK" || v["type"] == "closed" {
				means = cmp.Or(means, oldCodes[n])
			}
			if means != "" {
				says["code_means"] = means
			}
		}
	case []any:
		for i, item := range v {
			v[i] = tidy(name, item)
		}
	case string:
		if secrets.Field(name) {
			return secrets.Mark
		}
		v = secrets.Text(v)
		if name == "start" {
			v, _ = mcptool.Cut(v, agentStart)
		}
		return v
	}
	return v
}

// codes are the reasons of MQTT 5.0 that say no; 128 is also the refusal of a
// subscription in 3.1.1.
var codes = map[int64]string{
	0x10: "no matching subscribers", 0x80: "unspecified error, refused", 0x81: "malformed packet", 0x82: "protocol error", 0x83: "implementation specific error",
	0x84: "unsupported protocol version", 0x85: "client identifier not valid", 0x86: "bad user name or password", 0x87: "not authorized",
	0x88: "server unavailable", 0x89: "server busy", 0x8A: "banned", 0x8B: "server shutting down", 0x8C: "bad authentication method",
	0x8D: "keep alive timeout", 0x8E: "session taken over: another client connected with this name", 0x8F: "topic filter invalid", 0x90: "topic name invalid",
	0x91: "packet identifier in use", 0x92: "packet identifier not found", 0x93: "receive maximum exceeded", 0x94: "topic alias invalid",
	0x95: "packet too large", 0x96: "message rate too high", 0x97: "quota exceeded", 0x98: "administrative action", 0x99: "payload format invalid",
	0x9A: "retain not supported", 0x9B: "QoS not supported", 0x9C: "use another server", 0x9D: "server moved", 0x9E: "shared subscriptions not supported",
	0x9F: "connection rate exceeded", 0xA0: "maximum connect time", 0xA1: "subscription identifiers not supported", 0xA2: "wildcard subscriptions not supported",
}

// oldCodes are those of a CONNACK in 3.1.1.
var oldCodes = map[int64]string{1: "unsupported protocol version", 2: "client identifier not valid", 3: "server unavailable", 4: "bad user name or password", 5: "not authorized"}
