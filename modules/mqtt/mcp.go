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
	agentOwnSubs  = 200             // of a client asked for by its name
	agentSubs     = 10_000          // that are looked through
	subRows       = 2000            // subscriptions that are read at once
	agentFindTime = 3 * time.Second // for going through messages, or subscriptions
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

type problemsInput struct {
	Kind    string `json:"kind,omitempty" jsonschema:"Only this kind: refused, loop, twins, will, nobody or no_answer"`
	Client  string `json:"client,omitempty" jsonschema:"Only problems of this client (exact name)"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Problems to return (default 30, max 200)"`
}

// MCPInstructions implements mcp.Instructor.
func (m *Module) MCPInstructions() string {
	return "An MQTT message did not arrive, or an app cannot connect: mqtt_problems, then mqtt_messages."
}

// RegisterMCPTools adds the mqtt_* tools, all of them reads.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mqtt_messages",
		Description: "MQTT messages that went between apps and the broker through Buggregator, newest first: who published each, its content, " +
			"what the broker answered (ack: refused has a code; with qos 0 a broker never answers, and one of MQTT 3.1.1 may drop a message it does not allow " +
			"without a word) and who got it (delivered, heard is their number). subscribers are the clients with a subscription to these topics now, also refused and offline ones: " +
			"compare since and subscribed_at with the time of the message. Start here when a message did not arrive. No message in the answer: it was not published through Buggregator under this topic, " +
			"see mqtt_topics for a similar name and mqtt_connections for the app. Clients that talk to the broker directly are not seen. Secrets in contents are hidden. " +
			"cursor marks the last message that is stored: pass it to mqtt_wait as since.",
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
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mqtt_problems",
		Description: "What went wrong between apps and the MQTT broker, as Buggregator saw it, errors first. Start here when something with MQTT does not work. Kinds: " +
			"refused (the broker said no to a login, a subscription or a message), loop (an app connects and breaks again and again), twins (two clients with one client id), " +
			"will (an app vanished), nobody (messages to a topic no client subscribed to), no_answer (no acknowledgement within 5 s). " +
			"Equal ones are counted together; message_id is the last one for mqtt_messages. means explains the kinds in the answer. They are facts of the past: compare last_at with now. " +
			"muted: the person has hidden this on the page, it is still there. port: whether apps can connect at all.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in problemsInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentProblems(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mqtt_wait",
		Description: "Wait until an MQTT message is published, then return it as mqtt_messages does. It only waits: something else has to send the message, now or after since. " +
			"Take cursor from mqtt_messages before you start that, and pass it as since. " +
			"No message in time answers timed_out=true; call again with the returned cursor to wait on, or to get the next one.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in waitInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentWait(ctx, in))
	})
}

// meanings say what each kind is, once for an answer.
var meanings = map[string]string{
	kindRefused:  "Somebody said no: by is who (buggregator: the broker was not reached), type is to what, code is the reason.",
	kindLoop:     "The app connects and breaks again and again. code and reason say why, if the broker told; see mqtt_connections with this client.",
	kindTwins:    "Two connections with one client id: the broker ends the older one each time. Give each its own id. sure false: guessed from the time, MQTT 3.1.1 does not tell.",
	kindWill:     "The connection ended without a goodbye and the client had left a will for that. seen: a client connected through Buggregator got it.",
	kindNobody:   "Messages to a topic no client connected through Buggregator had subscribed to, often a typo in the topic. Clients that talk to the broker directly are not seen.",
	kindNoAnswer: "A message with QoS 1 or 2 got no acknowledgement within 5 s from by. answered_ms: it came later.",
}

func (m *Module) agentProblems(ctx context.Context, in problemsInput) (map[string]any, error) {
	found, err := m.readProblems(ctx, in.Project, in.Kind, in.Client)
	if err != nil {
		return nil, err
	}
	limit := mcptool.Limit(in.Limit, 30, 200)
	list, means := []any{}, map[string]string{}
	for _, p := range found[:min(len(found), limit)] {
		// Flat: tidy hides a will by its topic, and explains a code.
		v := maps.Clone(p.facts)
		maps.Copy(v, map[string]any{"kind": p.kind, "level": p.level(), "sure": p.sure, "count": p.count, "first_at": stamp(p.first), "last_at": stamp(p.last),
			"client": p.client, "topic": orNull(p.topic), "message_id": nullInt(p.messageID)})
		if p.muted || p.kindMuted {
			v["muted"] = true
		}
		if code, ok := p.facts["code"].(float64); ok && p.facts["type"] == "CONNECT" {
			v["code_means"] = cmp.Or(codes[int64(code)], oldCodes[int64(code)])
		}
		list, means[p.kind] = append(list, v), meanings[p.kind]
	}
	out := map[string]any{"problems": list, "total": len(found), "means": means}
	out["port"], err = m.port(ctx)
	return out, err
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
		if err != nil {
			return nil, err
		}
		subs, all, err := m.subscribers(ctx, id)
		mine := []any{}
		for _, s := range subs[:min(len(subs), agentOwnSubs)] {
			mine = append(mine, s.json(false))
		}
		// Those of the last connection only.
		delete(out, "subs")
		delete(out["client"].(map[string]any), "subs")
		out["subscriptions"], out["subscriptions_total"] = mine, len(subs)
		notAll(out, all)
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
	subs, all, err := m.subscribers(ctx, 0)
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
	out := map[string]any{"port": port, "clients": list, "more": more}
	notAll(out, all)
	return out, err
}

// port tells whether apps can connect, and what is behind.
func (m *Module) port(ctx context.Context) (any, error) {
	v, err := m.status((&http.Request{}).WithContext(ctx), nil)
	if err != nil {
		return nil, err
	}
	s, out := v.(map[string]any), map[string]any{}
	for _, k := range []string{"way", "listening", "why_not", "address", "upstream", "dropped"} {
		out[k] = s[k]
	}
	if s["why_not"] == "bad_upstream_ca" {
		out["hint"] = "Apps cannot connect over MQTT: the file in MQTT_UPSTREAM_CA cannot be read or has no PEM certificate."
	}
	if s["way"] == "none" {
		out["hint"] = "Apps cannot connect over MQTT: why_not is off (MQTT_ADDR) or bad_upstream (MQTT_UPSTREAM cannot be used; without it Buggregator is the broker itself)."
	}
	return out, nil
}

// subscriber is a client with one of its subscriptions.
type subscriber struct {
	client       int64
	name, filter string
	online       bool
	since        int64
	at           int64
	qos          int
	granted      sql.NullInt64
	earlier      bool // asked for on a connection before the last
}

// subscribers are the subscriptions of a client, 0: of all, the connected ones
// first. Those of earlier connections count while the broker goes on with the
// session. all is false when there are more than it looks through.
func (m *Module) subscribers(ctx context.Context, client int64) (list []subscriber, all bool, err error) {
	return m.subscriptions(ctx, client, agentSubs, func(string) bool { return true })
}

// subscriptions are those of subscribers whose filter fits. It stops once it has
// so many as most.
func (m *Module) subscriptions(ctx context.Context, client int64, most int, fits func(filter string) bool) (list []subscriber, all bool, err error) {
	clients, err := m.sessions(ctx, client)
	if err != nil {
		return nil, false, err
	}
	type key struct {
		client int64
		filter string
	}
	seen, end := map[key]int{}, time.Now().Add(agentFindTime)
	// In slices: a client may have many connections, and who writes waits.
	for some := range slices.Chunk(clients, 50) {
		of, ids := map[int64]subscriber{}, make([]any, len(some))
		for i, c := range some {
			of[c.client], ids[i] = c, c.client
		}
		links, newest, done, client := map[int64][]int64{}, map[int64]int64{}, map[int64]bool{}, map[int64]int64{}
		if err := m.query(ctx, func(rows *sql.Rows) error {
			var c, id int64
			var goesOn sql.NullBool
			var open bool
			err := rows.Scan(&c, &id, &goesOn, &open)
			client[id] = c
			if of[c].apart() {
				if open && goesOn.Valid {
					links[c] = append(links[c], id)
				}
				return err
			}
			if newest[c] == 0 {
				newest[c] = id
			}
			if goesOn.Valid && !done[c] { // a refused sign-in changes no session
				links[c], done[c] = append(links[c], id), !goesOn.Bool
			}
			return err
		}, `SELECT client_id, id, session, ended_at IS NULL FROM mqtt_links WHERE client_id IN `+marks(len(ids))+` ORDER BY client_id, id DESC`, ids...); err != nil {
			return nil, false, err
		}
		order := []int64{}
		for _, c := range some {
			order = append(order, links[c.client]...)
		}
		for size := 10; len(order) > 0; { // of a slice, larger while they have few subscriptions
			part := order[:min(size, len(order))]
			order = order[len(part):]
			if len(list) >= most || time.Now().After(end) {
				return list, false, nil
			}
			found := map[int64][]subscriber{}
			rest := slices.Sorted(slices.Values(part))
			link, filter, pages := rest[0]-1, "", 0
			for more := true; more; pages++ { // who writes waits for one page, not for the slice
				if pages > 0 && time.Now().After(end) {
					return list, false, nil
				}
				read := 0
				if err := m.query(ctx, func(rows *sql.Rows) error {
					read++
					var qos int
					var granted sql.NullInt64
					var at int64
					err := rows.Scan(&link, &filter, &qos, &granted, &at)
					if !fits(filter) {
						return err
					}
					s := of[client[link]]
					s.filter, s.qos, s.granted, s.at, s.earlier = filter, qos, granted, at, !s.apart() && link != newest[s.client]
					found[link] = append(found[link], s)
					return err
				}, `SELECT link_id, filter, qos, granted, at FROM mqtt_subs WHERE link_id IN `+marks(len(rest))+` AND (link_id > ? OR filter > ?)
					ORDER BY link_id, filter LIMIT ?`, append(anys(rest), link, filter, subRows)...); err != nil {
					return nil, false, err
				}
				if more = read == subRows; more {
					rest = rest[slices.Index(rest, link):]
				}
			}
			if size = 10; pages == 1 {
				size = min(2*len(part), 200)
			}
			for _, link := range part { // the newest of a client first
				for _, s := range found[link] {
					k := key{s.client, s.filter}
					if i, has := seen[k]; !has {
						seen[k] = len(list)
						list = append(list, s)
					} else if s.apart() && list[i].refused() {
						list[i] = s // one of them was refused, another one may listen
					}
				}
			}
		}
	}
	return list, true, nil
}

// apart tells whether each connection is a client of its own: they gave no name.
func (s subscriber) apart() bool { return s.online && strings.HasPrefix(s.name, noName) }

// sessions are the clients without their subscriptions, in the order of
// subscribers.
func (m *Module) sessions(ctx context.Context, client int64) (list []subscriber, err error) {
	err = m.query(ctx, func(rows *sql.Rows) error {
		var s subscriber
		err := rows.Scan(&s.client, &s.name, &s.online, &s.since)
		list = append(list, s)
		return err
	}, `SELECT id, name, online, since FROM mqtt_clients WHERE ? IN (0, id) ORDER BY online DESC, last_at DESC, id`, client)
	return list, err
}

// notAll says in an answer that subscriptions may be missing in it.
func notAll(out map[string]any, all bool) {
	if !all {
		out["subscriptions_incomplete"] = "there are too many subscriptions to look through: some are missing here"
	}
}

func (s subscriber) refused() bool { return s.granted.Int64 >= 128 }

func (s subscriber) json(client bool) map[string]any {
	out := map[string]any{"filter": s.filter, "qos": s.qos, "subscribed_at": stamp(time.UnixMilli(s.at))}
	switch {
	case s.refused():
		out["refused"], out["code"] = true, s.granted.Int64
	case !s.granted.Valid:
		out["answered"] = false
	case s.granted.Int64 != int64(s.qos):
		out["granted"] = s.granted.Int64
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
	subs, all, err := m.subscribers(ctx, 0)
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
	notAll(out, all)
	return out, err
}

func marks(n int) string {
	return `(` + strings.TrimSuffix(strings.Repeat("?, ", n), ", ") + `)`
}

func (m *Module) agentMessages(ctx context.Context, in messagesInput) (map[string]any, error) {
	out := map[string]any{}
	ids := []int64{in.ID}
	if in.ID == 0 {
		last, _ := m.arrivals.last() // before the look: what it does not find comes after
		out["cursor"] = m.cursor(last)
	}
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
	subs, all, err := m.subscribers(ctx, 0)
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
	notAll(out, all)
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
		hideNamed(name, v)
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

// hideNamed hides a content whose topic says that it is a secret: a topic is
// the name of a value, as a field is in JSON.
func hideNamed(name string, v map[string]any) {
	topic, _ := v["topic"].(string)
	in := v
	if last, ok := v["last"].(map[string]any); ok { // v is a topic
		topic, _ = v["name"].(string)
		in = last
	}
	for _, k := range []string{"text", "start"} {
		s, ok := in[k].(string)
		if !ok || s == "" {
			continue
		}
		if secretTopic(topic) {
			in[k] = secrets.Mark
		} else if name == "will" || k == "text" && v["kind"] == kindWill { // cut before it was hidden: no half of a secret at its end
			in[k], _ = mcptool.Cut(s, agentStart)
		}
	}
}

// secretTopic tells whether the last level is the name of a secret, also before
// what is done with it: wifi/password/set.
func secretTopic(topic string) bool {
	levels := strings.Split(strings.Trim(topic, "/"), "/")
	last := len(levels) - 1
	if last > 0 && slices.Contains([]string{"set", "get", "state", "value"}, strings.ToLower(levels[last])) {
		last--
	}
	return secrets.Field(levels[last])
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
