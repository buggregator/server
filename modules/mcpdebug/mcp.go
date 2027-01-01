package mcpdebug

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
	agentWhole    = 30_000 // bytes of the arguments, and of the answer, of one call
	agentStderr   = 3000   // the end of it
	agentStarts   = 3      // of a program asked for by its name
	agentInside   = 50     // things inside a call
	agentLog      = 20     // the last lines
	agentLine     = 500    // bytes of one
	agentFailures = 1000   // the newest, that are put into groups
	agentOpen     = 20     // calls that go on
)

type problemsInput struct {
	Server  string `json:"server,omitempty" jsonschema:"Only this MCP server (its name in Buggregator)"`
	Since   string `json:"since,omitempty" jsonschema:"Only calls that began at this moment or later: RFC 3339 or unix seconds. Use it after a fix. The state of a server is always the last one seen"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Kinds of failures to return, the last seen first (default 20, max 100)"`
}

type callsInput struct {
	Server  string `json:"server,omitempty" jsonschema:"Only calls to this MCP server (its name in Buggregator)"`
	Tool    string `json:"tool,omitempty" jsonschema:"Exact name of the tool, or the uri of a resource, or the name of a prompt"`
	State   string `json:"state,omitempty" jsonschema:"failed, slow, or one state: running, waiting (for a person's answer), ok, tool_error, protocol_error, cancelled, lost (no answer came)"`
	Query   string `json:"query,omitempty" jsonschema:"Only calls with this text in the name, the error or the first 500 characters of the arguments or the answer"`
	Run     string `json:"run,omitempty" jsonschema:"Only calls of this run (run_id): what the agent did for one question"`
	Since   string `json:"since,omitempty" jsonschema:"Only calls that began at this moment or later: RFC 3339 or unix seconds"`
	Service bool   `json:"service,omitempty" jsonschema:"The other messages instead of calls: initialize, tools/list, ping"`
	Before  string `json:"before,omitempty" jsonschema:"next of the page before"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Calls to return, newest first (default 20, max 100)"`
}

type oneCallInput struct {
	ID string `json:"id" jsonschema:"The id of a call, from mcp_problems, mcp_calls or mcp_wait"`
}

type serversInput struct {
	Server  string `json:"server,omitempty" jsonschema:"Name of one MCP server in Buggregator: returns it with its tools and, for a program, its last starts with stderr. Omit to list all"`
	Tool    string `json:"tool,omitempty" jsonschema:"With server: the whole definition of this tool, with its input schema"`
	Project string `json:"project,omitempty" jsonschema:"Project key"`
}

type waitInput struct {
	Server     string `json:"server,omitempty" jsonschema:"Only calls to this MCP server (its name in Buggregator)"`
	Tool       string `json:"tool,omitempty" jsonschema:"Exact name of the tool"`
	State      string `json:"state,omitempty" jsonschema:"failed, or one state a call ends with: ok, tool_error, protocol_error, cancelled, lost. Omit for any end"`
	Since      string `json:"since,omitempty" jsonschema:"Only calls that ended after this: cursor of mcp_calls or mcp_wait, RFC 3339 or unix seconds. Without it only what ends from now on counts"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Seconds to wait (default 15, max 60)"`
	Project    string `json:"project,omitempty" jsonschema:"Project key"`
}

// MCPInstructions implements mcp.Instructor.
func (m *Module) MCPInstructions() string {
	return "A call to another MCP server failed, or such a server did not start: mcp_problems."
}

// RegisterMCPTools adds the mcp_* tools. All of them read what is stored: none
// calls a tool, asks a server or starts a program.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mcp_problems",
		Description: "What went wrong between agents and the other MCP servers that are connected through Buggregator. Start here when an MCP tool failed or is missing. " +
			"servers: those that did not start (with the exit code and the end of stderr), broke down, cannot be reached or want a key. " +
			"failures: failed calls, equal ones counted together, each with its error, the id of the last one for mcp_call, and worked: the next call of that tool that went well, with its arguments. " +
			"open: calls that still have no answer. slow: tools with slow answers. " +
			"Empty: nothing failed in what Buggregator saw. A server that an agent reaches directly is not seen.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in problemsInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentProblems(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mcp_calls",
		Description: "Calls of agents (source: agent) and of people from the Buggregator page (form, repeat) to other MCP servers, newest first: " +
			"server, tool, state, error, time, and the beginnings of the arguments and the answer. Then mcp_call with an id for the whole. " +
			"cursor marks the last end that is stored: pass it to mcp_wait as since.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in callsInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentCalls(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mcp_call",
		Description: "One call to an MCP server: arguments, answer, questions to the person, the server's log lines, and inside: " +
			"the exceptions, HTTP requests, SQL and logs Buggregator got from the server while it worked on the call, often the real reason of a failure " +
			"(tie: trace is exact, time is a guess; an item with a type is an event for event_get). " +
			"For a server that is a program also its stderr. Secrets are hidden as ***.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in oneCallInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentCall(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mcp_servers",
		Description: "The MCP servers connected through Buggregator, with the state last seen, how many tools and calls they have and which agents use them. " +
			"With server: its tools with their use, and for a program its last starts (command, exit code, stderr, lines on stdout that are no messages). " +
			"With server and tool: the input schema. Nothing is asked or started: it is what was last seen.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in serversInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentServers(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "mcp_wait",
		Description: "Wait until a call to an MCP server is over, then return it. It only waits: something else has to make the call, now or after since. " +
			"Take cursor from mcp_calls before you start that, and pass it as since. " +
			"No end in time answers timed_out=true with the calls that are still open; call again with the returned cursor to wait on, or to get the next one.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in waitInput) (*sdkmcp.CallToolResult, any, error) {
		return forAgent(m.agentWait(ctx, in))
	})
}

// sinceOf reads a moment as unix microseconds.
func sinceOf(s string) (int64, error) {
	t, ok := mcptool.ParseTime(s)
	if !ok {
		return 0, fmt.Errorf("since: not a time: %q (use RFC 3339 or unix seconds)", s)
	}
	return int64(math.Round(t * 1e6)), nil
}

func (f *conditions) began(since string) error {
	if since == "" {
		return nil
	}
	at, err := sinceOf(since)
	if err == nil {
		f.add(`c.started_at >= ?`, at/1000)
	}
	return err
}

// known makes sure that there is a server of this name: a misspelled one would
// look like one without calls.
func (m *Module) known(ctx context.Context, server, project string) (id string, err error) {
	if server == "" {
		return "", nil
	}
	id, err = m.serverID(ctx, server, project)
	var missing notFoundError
	if !errors.As(err, &missing) {
		return id, err
	}
	rows, err := m.serverRows(ctx, `? IN ('', project)`, project)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", errors.New(noServers)
	}
	names := []string{}
	for _, s := range rows {
		names = append(names, s.Name)
	}
	list, _ := mcptool.Cut(strings.Join(names, ", "), 1000)
	return "", fmt.Errorf("no MCP server %q in Buggregator, there are: %s", secrets.Text(server), list)
}

const noServers = "no MCP server is connected through Buggregator, so none of their calls are seen. " +
	"An HTTP server: PUT /api/mcp/servers/<name> {\"url\": \"…\"} on Buggregator, and give the agent <Buggregator>/mcp/<name> as its address. " +
	"A program: put «buggregator mcp-tap --» before its command in the settings of the agent"

func (m *Module) agentProblems(ctx context.Context, in problemsInput) (map[string]any, error) {
	if _, err := m.known(ctx, in.Server, in.Project); err != nil {
		return nil, err
	}
	servers, never, count, err := m.badServers(ctx, in)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"servers": servers}
	if count == 0 {
		out["hint"] = noServers
	}
	if len(never) > 0 {
		out["never_called"] = never
	}
	f := &conditions{}
	f.add(`c.state IN ` + failedStates)
	// A new agent tries server/discover on an old server, and asks for lists a
	// server does not have: no failure.
	f.add(`(c.service = 0 OR c.method != 'server/discover' AND COALESCE(c.error_code, 0) != -32601)`)
	f.whose(in.Server, "", in.Project)
	if err := f.began(in.Since); err != nil {
		return nil, err
	}
	list, err := m.calls(ctx, callSelect+` WHERE `+f.and()+` ORDER BY c.started_at DESC, c.id DESC LIMIT ?`, append(f.args, agentFailures)...)
	if err != nil {
		return nil, err
	}
	if out["failures"], err = m.groups(ctx, list, mcptool.Limit(in.Limit, 20, 100), out); err != nil {
		return nil, err
	}
	if out["open"], err = m.openCalls(ctx, in.Server, "", in.Project); err != nil {
		return nil, err
	}
	if out["slow"], err = m.slowTools(ctx, in); err != nil {
		return nil, err
	}
	return out, nil
}

// groups puts equal failures together, the last seen first.
func (m *Module) groups(ctx context.Context, list []*callRow, limit int, out map[string]any) ([]any, error) {
	type key struct {
		server, method, name, state, source, text string
		code                                      int
	}
	type group struct {
		last  *callRow
		first time.Time
		count int
	}
	found, order := map[key]*group{}, []*group{}
	for _, c := range list {
		k := key{server: c.ServerID, method: c.Method, name: c.Name, state: c.State, source: c.Source, text: c.Error}
		if c.ErrorCode != nil {
			k.code = *c.ErrorCode
		}
		g := found[k]
		if g == nil {
			g = &group{last: c}
			found[k], order = g, append(order, g)
		}
		g.first, g.count = c.Started, g.count+1
	}
	if len(list) == agentFailures {
		out["more_failures"] = fmt.Sprintf("only the newest %d failed calls are looked at", agentFailures)
	} else if len(order) > limit {
		out["more_failures"] = fmt.Sprintf("%d kinds of failures are left out, raise limit", len(order)-limit)
	}
	groups := []any{}
	for _, g := range order[:min(len(order), limit)] {
		v := agentCallJSON(g.last)
		for _, k := range []string{"started_at", "run_id", "rounds", "answer_start", "bytes_in", "bytes_out"} {
			delete(v, k)
		}
		v["last_call_id"], v["count"], v["last_at"] = g.last.ID, g.count, stamp(g.last.Started)
		delete(v, "id")
		if g.count > 1 {
			v["first_at"] = stamp(g.first)
		}
		if g.last.State == stateProtocol && g.last.ErrorCode != nil {
			v["explain"] = explainKey(g.last)
		}
		worked, err := m.nextOK(ctx, g.last)
		if err != nil {
			return nil, err
		}
		v["worked"] = bounded(worked)
		groups = append(groups, v)
	}
	return groups, nil
}

// badServers are those an agent cannot use as it is now, and those
// nobody has called.
func (m *Module) badServers(ctx context.Context, in problemsInput) (bad []any, never []any, count int, err error) {
	rows, err := m.serverRows(ctx, `? IN ('', id, name) AND ? IN ('', project)`, in.Server, in.Project)
	if err != nil {
		return nil, nil, 0, err
	}
	bad = []any{}
	for _, s := range rows {
		v := map[string]any{"name": s.Name, "project": s.Project, "transport": s.Transport, "target": s.Target, "state": s.State}
		if !s.Seen.IsZero() {
			v["last_seen"] = stamp(s.Seen)
		}
		if s.Transport == "stdio" {
			starts, err := m.agentStarts(ctx, s.ID, 1)
			if err != nil {
				return nil, nil, 0, err
			}
			if len(starts) == 0 || !brokenStart(starts[0]) {
				continue
			}
			v["last_start"] = startForAgent(starts[0])
			bad = append(bad, v)
			continue
		}
		switch s.State {
		case serverNeverCalled:
			never = append(never, map[string]any{"name": s.Name, "project": s.Project})
			continue
		case serverUnreachable, serverNeedsKey:
		default:
			continue
		}
		// What it failed with, a message around a call included.
		list, err := m.calls(ctx, callSelect+` WHERE c.server_id = ? AND c.state IN `+failedStates+` ORDER BY c.started_at DESC, c.id DESC LIMIT 1`, s.ID)
		if err != nil {
			return nil, nil, 0, err
		}
		if len(list) > 0 {
			v["error"], v["http_status"], v["last_call_id"] = list[0].Error, list[0].HTTPStatus, list[0].ID
		}
		bad = append(bad, v)
	}
	return bad, never, len(rows), nil
}

// brokenStart: the program did not come up, broke down, has said nothing yet or
// writes to stdout what is no message. An agent that is done stops it with a
// signal: that is no failure.
func brokenStart(s *startRow) bool {
	switch {
	case s.Error != "" || s.StrayCount > 0 || s.state() == startDidNotStart:
		return true
	case s.state() == startRunning:
		return time.Since(s.Started) > 5*time.Second
	case s.Signal != "":
		return !slices.Contains([]string{"SIGTERM", "SIGINT", "SIGHUP", "SIGKILL"}, s.Signal)
	}
	return s.ExitCode != nil && !slices.Contains([]int{0, 128 + 2, 128 + 15}, *s.ExitCode)
}

func (m *Module) agentStarts(ctx context.Context, serverID string, limit int) ([]*startRow, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+startColumns+` FROM mcp_starts WHERE server_id = ? ORDER BY started_at DESC, id DESC LIMIT ?`, serverID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*startRow
	for rows.Next() {
		s, err := scanStart(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, rows.Err()
}

// startForAgent is a start without what says nothing, and with the end of a
// long stderr: the reason is there.
func startForAgent(s *startRow) map[string]any {
	v := startJSON(s)
	text, cut := s.Stderr, false
	if over := len(text) - agentStderr; over > 0 {
		text, cut = strings.ToValidUTF8(text[over:], ""), true
	}
	if s.Content {
		v["stderr"] = text
	} else {
		v["content_not_kept"] = true
	}
	if cut || len(s.Stderr) < s.StderrSize {
		v["stderr_is_the_end_of"] = s.StderrSize
	}
	if s.StrayCount == 0 {
		delete(v, "stray")
	}
	for _, k := range []string{"content", "stderr_size"} {
		delete(v, k)
	}
	maps.DeleteFunc(v, func(k string, x any) bool { return x == "" || (k == "stray_count" || k == "dropped") && x == 0 })
	return v
}

// openCalls are those without an end, the oldest first.
func (m *Module) openCalls(ctx context.Context, server, tool, project string) ([]any, error) {
	f := &conditions{}
	f.add(`c.service = 0 AND c.state IN ('running', 'waiting')`)
	f.whose(server, tool, project)
	list, err := m.calls(ctx, callSelect+` WHERE `+f.and()+` ORDER BY c.started_at, c.id LIMIT ?`, append(f.args, agentOpen)...)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, c := range list {
		v := agentCallJSON(c)
		v["open_ms"] = time.Since(c.Started).Milliseconds()
		out = append(out, v)
	}
	return out, nil
}

func (m *Module) slowTools(ctx context.Context, in problemsInput) ([]any, error) {
	f := &conditions{}
	f.add(`c.service = 0 AND c.duration_ms >= ?`, m.cfg.SlowMs)
	f.whose(in.Server, "", in.Project)
	if err := f.began(in.Since); err != nil {
		return nil, err
	}
	rows, err := m.db.QueryContext(ctx, `SELECT COALESCE(s.name, ''), c.project, c.name, COUNT(*), MAX(c.duration_ms), c.id FROM mcp_calls c LEFT JOIN mcp_servers s ON s.id = c.server_id
		WHERE `+f.and()+` GROUP BY c.server_id, c.name ORDER BY 5 DESC LIMIT 10`, f.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var server, project, name, id string
		var count, most int64
		if err := rows.Scan(&server, &project, &name, &count, &most, &id); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"server": server, "project": project, "name": name, "count": count, "slowest_ms": most, "slowest_call_id": id})
	}
	return out, rows.Err()
}

// agentCallJSON is a call as the API has it, without what says nothing.
func agentCallJSON(c *callRow) map[string]any {
	v := callJSON(c)
	v["server"] = c.ServerName
	delete(v, "changed")
	if c.Content {
		delete(v, "content")
	} else {
		v["content_not_kept"] = true
	}
	if !c.Service {
		delete(v, "service")
	}
	if c.Rounds < 2 {
		delete(v, "rounds")
	}
	return v
}

func (m *Module) agentCalls(ctx context.Context, in callsInput) (map[string]any, error) {
	last := m.ends.last()
	if _, err := m.known(ctx, in.Server, in.Project); err != nil {
		return nil, err
	}
	q := map[string][]string{"q": {in.Query}, "before": {in.Before}}
	one := slices.Contains(append([]string{stateRunning, stateWaiting}, endStates...), in.State)
	if !one {
		q["state"] = []string{in.State}
	}
	f, err := m.callFilters(q)
	if err != nil {
		return nil, errors.New("state must be failed, slow, running, waiting, ok, tool_error, protocol_error, cancelled or lost")
	}
	if one {
		f.add(`c.state = ?`, in.State)
	}
	f.add(`c.service = ?`, in.Service)
	f.whose(in.Server, in.Tool, in.Project)
	if in.Run != "" {
		f.add(`c.run_id = ? AND c.run_id != ''`, in.Run)
	}
	if err := f.began(in.Since); err != nil {
		return nil, err
	}
	_, before, err := page(q)
	if err != nil {
		return nil, errors.New("before must be next of the page before")
	}
	if before != nil {
		f.add(`(c.started_at, c.id) < (?, ?)`, before.T, before.I)
	}
	limit := mcptool.Limit(in.Limit, 20, 100)
	list, err := m.calls(ctx, callSelect+` WHERE `+f.and()+` ORDER BY c.started_at DESC, c.id DESC LIMIT ?`, append(f.args, limit+1)...)
	if err != nil {
		return nil, err
	}
	out, calls := map[string]any{"cursor": moment(last)}, []any{}
	if len(list) > limit {
		list = list[:limit]
		out["next"] = cursor{list[limit-1].Started.UnixMilli(), list[limit-1].ID}.String()
	}
	for _, c := range list {
		calls = append(calls, agentCallJSON(c))
	}
	out["calls"] = calls
	if len(calls) == 0 {
		var servers int
		if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_servers WHERE ? IN ('', project)`, in.Project).Scan(&servers); err != nil {
			return nil, err
		}
		if out["hint"] = "no such call was seen; mcp_servers shows the servers that did not start or were never called"; servers == 0 {
			out["hint"] = noServers
		}
	}
	return out, nil
}

// ownRequest is a request to our own API handlers.
func ownRequest(ctx context.Context, id string) *http.Request {
	r := (&http.Request{}).WithContext(ctx)
	r.SetPathValue("id", id)
	return r
}

func (m *Module) agentCall(ctx context.Context, in oneCallInput) (map[string]any, error) {
	c, _, err := m.oneCall(ctx, in.ID)
	var missing notFoundError
	if errors.As(err, &missing) {
		return nil, errors.New("no call with this id: it may be deleted by now, mcp_calls lists what there is")
	}
	if err != nil {
		return nil, err
	}
	v, err := m.getCall(ownRequest(ctx, c.ID))
	if err != nil {
		return nil, err
	}
	all := v.(map[string]any)
	call := agentCallJSON(c)
	delete(call, "args_start")
	delete(call, "answer_start")
	out := map[string]any{"call": call, "client": all["client"], "protocol": all["protocol"], "explain": all["explain"], "worked": bounded(all["next_ok"])}
	if request, ok := all["request"].(map[string]any); ok {
		out["arguments"] = bounded(request["arguments"])
		if request["truncated"] == true {
			out["arguments_truncated"] = true
		}
	}
	if answer, ok := all["answer"].(map[string]any); ok {
		text, cut := mcptool.Cut(answer["text"].(string), agentWhole)
		a := map[string]any{"text": text, "size": answer["size"]}
		if cut || answer["truncated"] == true || len(answer["text"].(string)) >= shownText-4 {
			a["cut"] = true
		}
		if answer["twice"] != true { // else the text has it all
			a["structured"] = bounded(answer["structured"])
		}
		out["answer"] = a
	}
	if list := all["questions"].([]*question); len(list) > 0 {
		out["questions"] = list
	}
	if list := all["progress"].([]any); len(list) > 0 {
		out["last_progress"] = list[len(list)-1]
	}
	if list := all["log"].([]any); len(list) > 0 {
		lines := []string{}
		for _, line := range list[max(0, len(list)-agentLog):] {
			lines = append(lines, mcptool.Line(string(marshal(line)), agentLine))
		}
		out["log"] = lines
	}
	if c.Transport == "stdio" && (isFailed(c.State) || c.Ended.IsZero()) {
		if out["program"], err = m.startOf(ctx, c); err != nil {
			return nil, err
		}
	}
	if c.Service {
		return out, nil
	}
	v, err = m.getInside(ownRequest(ctx, c.ID))
	if err != nil {
		return nil, err
	}
	within := v.(map[string]any)
	if items := within["items"].([]any); len(items) > 0 {
		if len(items) > agentInside {
			// What failed is the reason to look.
			slices.SortStableFunc(items, func(a, b any) int {
				return cmp.Compare(failedFirst(a), failedFirst(b))
			})
			items, within["truncated"] = items[:agentInside], true
		}
		within["items"] = items
		if within["tie"] == tieTrace {
			delete(within, "other_calls_at_once")
		}
		out["inside"] = within
	} else {
		out["inside"] = "nothing: the server reports no errors, requests or logs to Buggregator, or nothing happened"
	}
	return out, nil
}

func failedFirst(item any) int {
	if item.(map[string]any)["is_error"] == true {
		return 0
	}
	return 1
}

// startOf is the start of the program a call ran in.
func (m *Module) startOf(ctx context.Context, c *callRow) (any, error) {
	s, err := scanStart(m.db.QueryRowContext(ctx, `SELECT `+startColumns+` FROM mcp_starts WHERE server_id = ? AND started_at <= ? ORDER BY started_at DESC, id DESC LIMIT 1`,
		c.ServerID, c.Started.UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return startForAgent(s), nil
}

// bounded is stored JSON, as a text when it is too long for an agent.
func bounded(v any) any {
	if v == nil {
		return nil
	}
	if raw := marshal(v); len(raw) > agentWhole {
		text, _ := mcptool.Cut(string(raw), agentWhole)
		return map[string]any{"cut": true, "size": len(raw), "start": text}
	}
	return v
}

func (m *Module) agentServers(ctx context.Context, in serversInput) (map[string]any, error) {
	if in.Server == "" {
		if in.Tool != "" {
			return nil, errors.New("tool needs server: the name of the MCP server that has it")
		}
		_, items, err := m.serverItems(ownRequest(ctx, ""), `? IN ('', project)`, in.Project)
		if err != nil {
			return nil, err
		}
		for _, s := range items {
			serverForAgent(s)
		}
		out := map[string]any{"servers": append([]map[string]any{}, items...)}
		if len(items) == 0 {
			out["hint"] = noServers
		}
		return out, nil
	}
	id, err := m.known(ctx, in.Server, in.Project)
	if err != nil {
		return nil, err
	}
	v, err := m.getList(tools)(ownRequest(ctx, id))
	if err != nil {
		return nil, err
	}
	list := v.(map[string]any)
	data, _ := list["data"].([]map[string]any)
	if in.Tool != "" {
		names := []string{}
		for _, t := range data {
			name, _ := t["name"].(string)
			if name != in.Tool {
				names = append(names, name)
				continue
			}
			for _, k := range []string{"input_schema", "output_schema", "annotations"} {
				if raw, ok := t[k].(json.RawMessage); ok { // kept as the server sent it
					clean, _ := secrets.JSON(raw)
					t[k] = bounded(json.RawMessage(clean))
				}
			}
			delete(t, "confirm")
			return map[string]any{"server": in.Server, "tool": t, "seen_at": list["seen_at"]}, nil
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("the tools of this server were not seen: no agent has asked it for tools/list through Buggregator")
		}
		all, _ := mcptool.Cut(strings.Join(names, ", "), 4000)
		return nil, fmt.Errorf("the server has no tool %q, it has: %s", secrets.Text(in.Tool), all)
	}
	if v, err = m.server(ownRequest(ctx, id), id); err != nil {
		return nil, err
	}
	card := v.(map[string]any)
	serverForAgent(card)
	delete(card, "starts")
	delete(card, "capabilities")
	if text, ok := card["instructions"].(string); ok {
		card["instructions"], _ = mcptool.Cut(secrets.Text(text), 2000)
	}
	if list["seen_at"] != nil {
		own := []any{}
		for _, t := range data {
			about, _ := t["description"].(string)
			own = append(own, map[string]any{"name": t["name"], "description": mcptool.Line(secrets.Text(about), 200),
				"calls": t["calls"], "failed": t["failed"], "median_ms": t["median_ms"]})
		}
		card["tools"], card["tools_seen_at"] = own, list["seen_at"]
	}
	starts, err := m.agentStarts(ctx, id, agentStarts)
	if err != nil {
		return nil, err
	}
	if len(starts) > 0 {
		last := []any{}
		for _, s := range starts {
			last = append(last, startForAgent(s))
		}
		card["last_starts"] = last
	}
	if in.Project == "" {
		rows, err := m.serverRows(ctx, `name = ? AND id != ?`, in.Server, id)
		if err != nil {
			return nil, err
		}
		others := []string{}
		for _, s := range rows {
			others = append(others, s.Project)
		}
		if len(others) > 0 {
			card["same_name_in_projects"] = others
		}
	}
	return map[string]any{"server": card}, nil
}

// serverForAgent: the host Buggregator is asked at is not known here.
func serverForAgent(s map[string]any) {
	if s["address"] != nil {
		s["address"] = "/mcp/" + s["name"].(string) + " on Buggregator"
	}
	delete(s, "id")
	delete(s, "read_only")
}

func (m *Module) agentWait(ctx context.Context, in waitInput) (map[string]any, error) {
	var since int64
	var err error
	if in.Since == "" {
		m.rec.queue.Flush() // what is over by now does not count
		since = m.ends.last()
	} else if since, err = sinceOf(in.Since); err != nil {
		return nil, err
	}
	if _, err := m.known(ctx, in.Server, in.Project); err != nil {
		return nil, err
	}
	f, err := m.endFilter(in.Server, in.Tool, in.State, in.Project, &since)
	if err != nil {
		return nil, err
	}
	waiting, cancel := context.WithTimeout(ctx, time.Duration(mcptool.Limit(in.TimeoutSec, 15, 60))*time.Second)
	defer cancel()
	waiting, stop := m.untilStop(waiting)
	defer stop()
	// The first one: the next wait goes on after it.
	list, err := m.waitEnds(waiting, f, 1, true)
	if err != nil {
		if ctx.Err() != nil || waiting.Err() == nil {
			return nil, err
		}
		open, err := m.openCalls(ctx, in.Server, in.Tool, in.Project)
		return map[string]any{"timed_out": true, "open": open, "cursor": moment(since)}, err
	}
	m.rec.queue.Flush() // the contents are stored after the call
	out, err := m.agentCall(ctx, oneCallInput{ID: list[0].ID})
	if err != nil {
		return nil, err
	}
	out["timed_out"], out["cursor"] = false, moment(list[0].EndSeq)
	return out, nil
}

// moment is a cursor for since.
func moment(us int64) string {
	return time.UnixMicro(us).UTC().Format("2006-01-02T15:04:05.000000Z")
}

// forAgent makes the answer of a tool: without the fields that do not apply, and
// without secrets. What was said in a call is stored without them; this also
// takes them out of what others tell: the titles of events, what a tool says of
// itself.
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
	return mcptool.JSON(tidy(plain)), nil, nil
}

// whatWasSaid are the fields with JSON of the agent or the server: a null there
// is a value.
var whatWasSaid = map[string]bool{"arguments": true, "structured": true, "input_schema": true, "output_schema": true, "annotations": true, "reply": true, "schema": true}

func tidy(v any) any {
	switch v := v.(type) {
	case map[string]any:
		maps.DeleteFunc(v, func(_ string, x any) bool { return x == nil })
		for k, x := range v {
			if !whatWasSaid[k] {
				v[k] = tidy(x)
			} else {
				v[k] = cleaned(x)
			}
		}
	case []any:
		for i, x := range v {
			v[i] = tidy(x)
		}
	case string:
		return secrets.Text(v)
	}
	return v
}

// cleaned hides secrets in JSON by the names of its fields too.
func cleaned(v any) any {
	out, _ := secrets.JSON(marshal(v))
	return json.RawMessage(out)
}
