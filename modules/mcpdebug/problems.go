package mcpdebug

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/secrets"
)

// Kinds of problems. The words for a person are the page's.
const (
	didNotStart   = "did_not_start" // a program ended before its first answer
	brokeDown     = "broke_down"    // it answered, then ended with an error
	noAnswer      = "no_answer"     // it runs and says nothing
	strayOutput   = "stray_output"  // lines on stdout that are no messages
	notReached    = "unreachable"
	wantsKey      = "needs_key"
	callFailed    = "failed"
	unknownTool   = "unknown_tool"
	otherVersion  = "version" // of the protocol
	bigAnswer     = "big_answer"
	slowTool      = "slow"
	answeredTwice = "answered_twice"
	wasCancelled  = "cancelled"
	// Guesses.
	queued        = "queue"          // calls that waited for each other
	wrongArgument = "wrong_argument" // the same tool went well with another value
	sameAgain     = "same_again"     // a call that had gone well already
	costlyUnused  = "costly_unused"  // a long description of a tool nobody calls
)

var problemKinds = []string{didNotStart, brokeDown, noAnswer, strayOutput, notReached, wantsKey, callFailed, unknownTool, otherVersion,
	bigAnswer, slowTool, answeredTwice, wasCancelled, queued, wrongArgument, sameAgain, costlyUnused}

const (
	levelError = "err"
	levelWarn  = "warn"
	levelInfo  = "info"
)

const (
	maxProblems    = 200
	lookedFailures = 1000 // the newest, that are put into groups
	maxProof       = 20   // calls a problem names
	readRetries    = 400  // failed calls whose arguments are compared, the newest
	readPart       = 2000 // calls read at a time: others store meanwhile

	// An answer of more characters Claude Code puts into a file. Measured; of
	// other agents the limit is not known.
	claudeLimit = 50_000
	claudeCode  = "claude-code"
	// A character has at most 4 bytes, so this many may be over the limit.
	claudeBytes = 4 * claudeLimit

	queueMin    = 3                      // calls in a row
	queueGap    = 500 * time.Millisecond // the model itself takes longer for its next step
	queueWaited = time.Second            // less is no loss
	costlyFrom  = 500                    // tokens, about
	factLen     = 200                    // characters of a value, 10 times that of a schema
	factStderr  = 1000                   // bytes
	factLines   = 3
)

// problem is one thing that is wrong, with its proof.
type problem struct {
	Kind, Level string
	Sure        bool // else a guess
	Server      *serverRow
	Method      string
	Tool        string
	Count       int
	First, Last time.Time
	Calls       []string // the newest first
	Start       *startRow
	Facts       map[string]any
	Muted       bool

	of   string   // what tells it from others of its kind on the server
	call *callRow // the last one, of a failure
}

// key stays the same for the same problem. It is not read by people and holds
// no text of a call.
func (p *problem) key() string {
	key := p.Kind + ":" + p.Server.ID
	if of := strings.Trim(p.Method+"\n"+p.Tool+"\n"+p.of, "\n"); of != "" {
		sum := sha256.Sum256([]byte(of))
		key += ":" + hex.EncodeToString(sum[:8])
	}
	return key
}

// serverOfKey is the server a key is about, "" when it is no key.
func serverOfKey(key string) string {
	parts := strings.Split(key, ":")
	if len(key) > 200 || len(parts) < 2 || len(parts) > 3 || !slices.Contains(problemKinds, parts[0]) {
		return ""
	}
	return parts[1]
}

// ofServer: it is about the server as it is now, not about calls.
func (p *problem) ofServer() bool {
	return slices.Contains([]string{didNotStart, brokeDown, noAnswer, strayOutput, notReached, wantsKey}, p.Kind)
}

// ofFailure: it is about equal failed calls.
func (p *problem) ofFailure() bool {
	return slices.Contains([]string{callFailed, unknownTool, otherVersion}, p.Kind)
}

func (p *problem) saw(id string, at time.Time) {
	p.Count++
	if p.First.IsZero() || at.Before(p.First) {
		p.First = at
	}
	if !at.Before(p.Last) {
		p.Last = at
	}
	if len(p.Calls) < maxProof {
		p.Calls = append(p.Calls, id)
	}
}

// about is where problems are looked for: "" is any.
type about struct {
	server, project string
	from            int64 // unix milliseconds: only calls that began then or later
}

func (a about) filter() *conditions {
	f := &conditions{}
	f.whose(a.server, "", a.project)
	if a.from > 0 {
		f.add(`c.started_at >= ?`, a.from)
	}
	return f
}

// findings are the problems there are now.
type findings struct {
	list    []*problem
	servers []serverRow
	calls   int  // looked at
	more    bool // there are more calls than were looked at
	failed  bool // and more failures
}

// problems works out what is wrong, from what is stored: the one place for the
// page and for agents.
func (m *Module) problems(ctx context.Context, a about) (*findings, error) {
	out := &findings{}
	var err error
	if out.servers, err = m.serverRows(ctx, `transport != 'mock' AND ? IN ('', id, name) AND ? IN ('', project)`, a.server, a.project); err != nil {
		return nil, err
	}
	byID := map[string]*serverRow{}
	for i := range out.servers {
		byID[out.servers[i].ID] = &out.servers[i]
	}
	if err = m.brokenServers(ctx, out); err != nil {
		return nil, err
	}
	seen, err := m.look(ctx, a, out)
	if err != nil {
		return nil, err
	}
	seen.servers = byID
	if err = m.failures(ctx, a, seen, out); err != nil {
		return nil, err
	}
	if err = m.markTools(ctx, seen); err != nil {
		return nil, err
	}
	out.list = append(out.list, seen.measured(m.cfg.SlowMs)...)
	out.list = append(out.list, seen.queues()...)
	out.list = append(out.list, seen.again()...)
	if !out.more && a.from == 0 { // else «nobody called it» is not known
		out.list = append(out.list, seen.unused()...)
	}
	wrong, err := m.wrongArguments(ctx, seen)
	if err != nil {
		return nil, err
	}
	out.list = append(out.list, wrong...)

	muted, err := m.texts(ctx, `SELECT key FROM mcp_muted`)
	if err != nil {
		return nil, err
	}
	hidden := map[string]bool{}
	for _, key := range muted {
		hidden[key] = true
	}
	for _, p := range out.list {
		p.Muted = hidden[p.key()]
	}
	return out, nil
}

// brokenServers adds the servers an agent cannot use as they are now.
func (m *Module) brokenServers(ctx context.Context, out *findings) error {
	for i := range out.servers {
		s := &out.servers[i]
		if s.Transport == "stdio" {
			starts, err := m.agentStarts(ctx, s.ID, keptStarts)
			if err != nil {
				return err
			}
			out.list = append(out.list, startProblems(s, starts)...)
			continue
		}
		p := &problem{Level: levelError, Sure: true, Server: s, Count: 1, First: s.Seen, Last: s.Seen, Facts: map[string]any{"text": nil, "http_status": nil}}
		switch s.State {
		case serverUnreachable:
			p.Kind = notReached
		case serverNeedsKey:
			p.Kind = wantsKey
			p.Facts["sign_in"], p.Facts["advice"] = m.signInWay(s.Name)
		default:
			continue
		}
		// What it failed with, a message around a call included. A notification
		// leaves no call.
		list, err := m.calls(ctx, callSelect+` WHERE c.id = ?`, s.StateCall)
		if err != nil {
			return err
		}
		if len(list) > 0 {
			p.Calls, p.call = []string{list[0].ID}, list[0]
			p.Facts["text"], p.Facts["http_status"] = orNull(list[0].Error), list[0].HTTPStatus
		}
		out.list = append(out.list, p)
	}
	return nil
}

// startProblems is what is wrong with the last start of a program.
func startProblems(s *serverRow, starts []*startRow) (list []*problem) {
	if len(starts) == 0 {
		return nil
	}
	last := starts[0]
	add := func(kind, level string, sure bool, facts map[string]any) *problem {
		p := &problem{Kind: kind, Level: level, Sure: sure, Server: s, Count: 1, First: last.Started, Last: last.Started, Start: last, Facts: facts}
		list = append(list, p)
		return p
	}
	var stderr any
	if last.Content {
		text := last.Stderr
		if over := len(text) - factStderr; over > 0 {
			text = strings.ToValidUTF8(text[over:], "")
		}
		stderr = orNull(text)
	}
	if kind := ended(last); kind != "" {
		failed, first := 0, last.Started
		for _, one := range starts {
			if ended(one) != "" {
				failed, first = failed+1, one.Started
			}
		}
		// Of a start that Buggregator or the tap lost sight of, nobody saw the end.
		seen := last.Error != "" || last.ExitCode != nil || last.Signal != ""
		p := add(kind, levelError, seen, map[string]any{"exit_code": last.ExitCode, "signal": orNull(last.Signal), "error": orNull(last.Error), "stderr": stderr,
			"end_seen": seen, "lived_ms": last.Ended.Sub(last.Started).Milliseconds(), "starts": len(starts), "failed_starts": failed})
		p.Count, p.First = failed, first
	} else if running := time.Since(last.Started); last.state() == startRunning && running > 5*time.Second {
		add(noAnswer, levelWarn, true, map[string]any{"running_ms": running.Milliseconds(), "stderr": stderr})
	}
	if last.StrayCount > 0 {
		var lines any
		if last.Content {
			lines = last.Stray[:min(len(last.Stray), factLines)]
		}
		add(strayOutput, levelError, true, map[string]any{"lines": lines, "line_count": last.StrayCount})
	}
	return list
}

// ended is the problem a start ended with, if it is one. An agent that is done
// stops its programs with a signal: that is none.
func ended(s *startRow) string {
	switch {
	case s.Error != "" || s.state() == startDidNotStart:
		return didNotStart
	case s.Ended.IsZero():
	case s.Signal != "":
		if !slices.Contains([]string{"SIGTERM", "SIGINT", "SIGHUP", "SIGKILL"}, s.Signal) {
			return brokeDown
		}
	case s.ExitCode != nil && !slices.Contains([]int{0, 128 + 2, 128 + 15}, *s.ExitCode):
		return brokeDown
	}
	return ""
}

// seenCall is what the problems need to know of a call.
type seenCall struct {
	id, server, run, method, name, state, source, client, hash string
	progress, content                                          bool
	started, took, ended                                       int64 // unix milliseconds, milliseconds
	rounds, size                                               int
	chars                                                      sql.NullInt64
	twice                                                      bool
}

func (c *seenCall) at() time.Time { return time.UnixMilli(c.started) }

// toolKey is one tool, resource or prompt of a server.
type toolKey struct{ server, method, name string }

func (c *seenCall) tool() toolKey { return toolKey{c.server, c.method, c.name} }

// seenCalls are the calls that are looked at, the newest first.
type seenCalls struct {
	all     []*seenCall
	runs    map[string][]*seenCall // of agents, the oldest first
	servers map[string]*serverRow
	tools   map[toolKey]*toolMark
	// spoiled are the tools a rule hides now and those of calls a rule changed.
	// Those calls prove nothing about a server and are not in all.
	spoiled map[toolKey]bool
}

// look reads the newest calls, in parts.
func (m *Module) look(ctx context.Context, a about, out *findings) (*seenCalls, error) {
	s := &seenCalls{runs: map[string][]*seenCall{}, spoiled: map[toolKey]bool{}}
	f := a.filter()
	f.add(`c.service = 0`)
	query := `SELECT c.id, c.server_id, c.run_id, c.method, c.name, c.state, c.source, c.client, c.args_hash, c.progress IS NOT NULL,
		c.started_at, COALESCE(c.duration_ms, -1), COALESCE(c.ended_us / 1000, 0), c.rounds, c.bytes_out, c.answer_chars, COALESCE(c.answer_twice, 0), c.content, c.changed != ''
		FROM mcp_calls c WHERE ` + f.and()
	var last *seenCall
	for {
		where, args, n := ``, slices.Clone(f.args), 0
		if last != nil {
			where, args = ` AND (c.started_at, c.id) < (?, ?)`, append(args, last.started, last.id)
		}
		rows, err := m.db.QueryContext(ctx, query+where+` ORDER BY c.started_at DESC, c.id DESC LIMIT ?`, append(args, readPart)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			c, changed := &seenCall{}, false
			if err := rows.Scan(&c.id, &c.server, &c.run, &c.method, &c.name, &c.state, &c.source, &c.client, &c.hash, &c.progress,
				&c.started, &c.took, &c.ended, &c.rounds, &c.size, &c.chars, &c.twice, &c.content, &changed); err != nil {
				rows.Close()
				return nil, err
			}
			if n, last = n+1, c; changed {
				s.spoiled[c.tool()] = true
				continue
			}
			if len(s.all) < searchIn {
				s.all = append(s.all, c)
			} else {
				out.more = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if n < readPart || out.more {
			break
		}
	}
	out.calls = len(s.all)
	for _, c := range slices.Backward(s.all) {
		if c.run != "" && c.source == byAgents {
			s.runs[c.run] = append(s.runs[c.run], c)
		}
	}
	return s, nil
}

// failures puts equal failed calls together, the last seen first. Messages
// around the calls count too.
func (m *Module) failures(ctx context.Context, a about, seen *seenCalls, out *findings) error {
	f := a.filter()
	f.add(`c.state IN ` + failedStates + ` AND c.changed = ''`)
	// A new agent tries server/discover on an old server, and asks for lists a
	// server does not have: no failure.
	f.add(`(c.service = 0 OR c.method != 'server/discover' AND COALESCE(c.error_code, 0) != -32601)`)
	list, err := m.calls(ctx, callSelect+` WHERE `+f.and()+` ORDER BY c.started_at DESC, c.id DESC LIMIT ?`, append(f.args, lookedFailures+1)...)
	if err != nil {
		return err
	}
	if out.failed = len(list) > lookedFailures; out.failed {
		list = list[:lookedFailures]
	}
	there := map[toolKey]bool{} // tools that were said not to be found
	found := map[string]*problem{}
	for _, c := range list {
		server := seen.servers[c.ServerID]
		if server == nil {
			continue
		}
		code := 0
		if c.ErrorCode != nil {
			code = *c.ErrorCode
		}
		of := strings.Join([]string{c.State, strconv.Itoa(code), c.Source, c.Error}, "\n")
		id := strings.Join([]string{c.ServerID, c.Method, c.Name, of}, "\n")
		p := found[id]
		if p == nil {
			p = &problem{Kind: callFailed, Level: levelError, Sure: true, Server: server, Method: c.Method, Tool: c.Name, of: of, call: c}
			var explain any
			if c.State == stateProtocol && c.ErrorCode != nil {
				key := explainKey(c, false)
				if k := (toolKey{c.ServerID, c.Method, c.Name}); key == "unknown_tool" {
					if _, asked := there[k]; !asked {
						if there[k], err = m.isTool(ctx, c); err != nil {
							return err
						}
					}
					key = explainKey(c, there[k])
				}
				explain = key
				switch key {
				case "unknown_tool":
					p.Kind = unknownTool
				case "unsupported_version":
					p.Kind = otherVersion
				}
			}
			p.Facts = map[string]any{"state": c.State, "code": c.ErrorCode, "explain": explain, "text": nil, "http_status": c.HTTPStatus, "source": c.Source, "worked_call_id": nil}
			if c.Content {
				p.Facts["text"] = orNull(c.Error)
			}
			found[id] = p
			out.list = append(out.list, p)
		}
		p.saw(c.ID, c.Started)
	}
	worked := seen.worked()
	for _, p := range found {
		if ok := worked[p.call.ID]; ok != nil {
			p.Facts["worked_call_id"] = ok.id
		}
	}
	return nil
}

// worked has, for each failed call of an agent, the next one of the same tool in
// its run that went well.
func (s *seenCalls) worked() map[string]*seenCall {
	all := map[string]*seenCall{}
	for _, run := range s.runs {
		next := map[toolKey]*seenCall{}
		for _, c := range slices.Backward(run) {
			if c.state == stateOK {
				next[c.tool()] = c
			} else if isFailed(c.state) && next[c.tool()] != nil {
				all[c.id] = next[c.tool()]
			}
		}
	}
	return all
}

// by puts the calls that which takes together by their tool. It also counts all
// answered calls of each.
func (s *seenCalls) by(which func(*seenCall) bool) (found map[toolKey][]*seenCall, total map[toolKey]int) {
	found, total = map[toolKey][]*seenCall{}, map[toolKey]int{}
	for _, c := range s.all {
		if s.servers[c.server] == nil {
			continue
		}
		if c.ended > 0 {
			total[c.tool()]++
		}
		if which(c) {
			found[c.tool()] = append(found[c.tool()], c)
		}
	}
	return found, total
}

func (s *seenCalls) problem(k toolKey, kind, level string, sure bool, calls []*seenCall) *problem {
	p := &problem{Kind: kind, Level: level, Sure: sure, Server: s.servers[k.server], Method: k.method, Tool: k.name}
	for _, c := range calls {
		p.saw(c.id, c.at())
	}
	return p
}

// measured are the problems that numbers tell.
func (s *seenCalls) measured(slowMs int) (list []*problem) {
	longest := func(calls []*seenCall) *seenCall {
		return slices.MaxFunc(calls, func(a, b *seenCall) int { return cmp.Compare(a.took, b.took) })
	}
	slow, total := s.by(func(c *seenCall) bool { return c.took >= int64(slowMs) })
	for k, calls := range slow {
		p := s.problem(k, slowTool, levelWarn, true, calls)
		worst := longest(calls)
		took := make([]int64, len(calls))
		for i, c := range calls {
			took[i] = c.took
		}
		slices.Sort(took)
		p.Facts = map[string]any{"slowest_ms": worst.took, "slowest_call_id": worst.id, "median_ms": (&usage{took: took}).median(), "slow_ms": slowMs,
			"calls_total": max(total[k], len(calls)), "progress": slices.ContainsFunc(calls, func(c *seenCall) bool { return c.progress })}
		list = append(list, p)
	}
	agents := func(which func(*seenCall) bool) map[toolKey][]*seenCall {
		found, _ := s.by(func(c *seenCall) bool { return c.source == byAgents && which(c) })
		return found
	}
	ended := agents(func(c *seenCall) bool { return c.ended > 0 })
	answered := map[toolKey]int{} // of agents
	for k, calls := range agents(func(c *seenCall) bool { return c.state == stateOK || c.state == stateTool }) {
		answered[k] = len(calls)
	}
	for k, calls := range agents(func(c *seenCall) bool { return c.state == stateCancelled }) {
		p := s.problem(k, wasCancelled, levelInfo, true, calls)
		p.Facts = map[string]any{"longest_ms": longest(calls).took, "calls_total": len(ended[k])}
		list = append(list, p)
	}
	for k, calls := range agents(func(c *seenCall) bool { return c.twice }) {
		p := s.problem(k, answeredTwice, levelInfo, true, calls)
		p.Facts = map[string]any{"calls_total": answered[k], "chars": calls[0].chars.Int64}
		list = append(list, p)
	}
	big := agents(func(c *seenCall) bool {
		return c.method == "tools/call" && (c.chars.Int64 > claudeLimit || !c.chars.Valid && c.state != stateProtocol && c.size > claudeBytes)
	})
	for k, calls := range big {
		most := slices.MaxFunc(calls, func(a, b *seenCall) int {
			return cmp.Or(cmp.Compare(a.chars.Int64, b.chars.Int64), cmp.Compare(a.size, b.size))
		})
		p := s.problem(k, bigAnswer, levelWarn, most.chars.Valid, calls)
		p.Facts = map[string]any{"chars": nil, "size": most.size, "largest_call_id": most.id, "limit_chars": claudeLimit, "limit_of": claudeCode, "client": orNull(most.client)}
		if most.chars.Valid {
			p.Facts["chars"] = most.chars.Int64
		}
		list = append(list, p)
	}
	return list
}

// queues guesses at calls that waited for each other: of one tool, each begun
// right after the end of the one before, though the tool does not say that it
// only reads. Agents call such a tool one by one.
func (s *seenCalls) queues() (list []*problem) {
	type row struct{ total, longest int64 }
	waited, best, rows := map[toolKey][]*seenCall{}, map[toolKey][]*seenCall{}, map[toolKey]row{}
	for _, run := range s.runs {
		open := map[toolKey][]*seenCall{}
		over := func(k toolKey) {
			calls := open[k]
			delete(open, k)
			if len(calls) < queueMin {
				return
			}
			r := row{total: calls[len(calls)-1].ended - calls[0].started}
			for _, c := range calls {
				r.longest = max(r.longest, c.took)
			}
			if r.total-r.longest < queueWaited.Milliseconds() {
				return
			}
			waited[k] = append(waited[k], calls...)
			if len(calls) > len(best[k]) {
				best[k], rows[k] = calls, r
			}
		}
		for _, c := range run {
			k := c.tool()
			if mark := s.tools[k]; mark == nil || mark.reads != nil {
				continue // its mark is not known, or there is one
			}
			if calls := open[k]; len(calls) > 0 {
				if gap := c.started - calls[len(calls)-1].ended; gap < 0 || gap > queueGap.Milliseconds() {
					over(k)
				}
			}
			if c.ended == 0 || c.rounds > 1 { // it goes on, or waited for a person
				over(k)
				continue
			}
			open[k] = append(open[k], c)
		}
		for k := range open {
			over(k)
		}
	}
	for k, calls := range waited {
		slices.SortFunc(calls, func(a, b *seenCall) int { return cmp.Or(cmp.Compare(b.started, a.started), cmp.Compare(b.id, a.id)) })
		p := s.problem(k, queued, levelWarn, false, calls)
		p.Facts = map[string]any{"in_a_row": len(best[k]), "total_ms": rows[k].total, "longest_ms": rows[k].longest}
		list = append(list, p)
	}
	return list
}

// again guesses at calls made once more with the same arguments after they had
// gone well. Reading twice is no harm, nor is a call that needs no arguments.
func (s *seenCalls) again() (list []*problem) {
	type same struct {
		toolKey
		hash string
	}
	none := map[string]bool{"": true}
	for _, empty := range []string{"null", "{}"} {
		sum := sha256.Sum256([]byte(empty))
		none[hex.EncodeToString(sum[:16])] = true
	}
	found, before := map[toolKey][]*seenCall{}, map[string]*seenCall{}
	for _, run := range s.runs {
		good := map[same]*seenCall{}
		for _, c := range run {
			mark := s.tools[c.tool()]
			if c.method != "tools/call" || c.state != stateOK || none[c.hash] || mark != nil && (mark.reads == true || mark.idempotent) {
				continue
			}
			k := same{c.tool(), c.hash}
			if old := good[k]; old == nil {
				good[k] = c
			} else if c.started >= old.ended { // else both were asked for at once
				found[c.tool()] = append(found[c.tool()], c)
				before[c.id] = old
			}
		}
	}
	for k, calls := range found {
		slices.SortFunc(calls, func(a, b *seenCall) int { return cmp.Or(cmp.Compare(b.started, a.started), cmp.Compare(b.id, a.id)) })
		level, destroys := levelInfo, any(nil)
		if mark := s.tools[k]; mark != nil {
			destroys = mark.destroys
		}
		if destroys == true {
			level = levelWarn
		}
		p := s.problem(k, sameAgain, level, false, calls)
		old := before[calls[0].id]
		p.Facts = map[string]any{"first_call_id": old.id, "first_at": stamp(old.at()), "destructive": destroys}
		list = append(list, p)
	}
	return list
}

// unused are the tools with a long description that no agent called, of servers
// that are called.
func (s *seenCalls) unused() (list []*problem) {
	calls, used := map[string]int{}, map[toolKey]bool{}
	for _, c := range s.all {
		if c.source == byAgents {
			calls[c.server]++
			used[c.tool()] = true
		}
	}
	whole := map[string]int{}
	for k, mark := range s.tools {
		whole[k.server] += mark.size
	}
	for k, mark := range s.tools {
		if calls[k.server] == 0 || used[k] || s.spoiled[k] || tokensAbout(mark.size) < costlyFrom {
			continue
		}
		p := &problem{Kind: costlyUnused, Level: levelInfo, Server: s.servers[k.server], Method: k.method, Tool: k.name, Count: 1, First: mark.seen, Last: mark.seen}
		p.Facts = map[string]any{"tokens_about": tokensAbout(mark.size), "size": mark.size, "server_tokens_about": tokensAbout(whole[k.server]),
			"calls_of_server": calls[k.server], "seen_at": stamp(mark.seen)}
		list = append(list, p)
	}
	return list
}

// toolMark is what the problems need to know of a tool.
type toolMark struct {
	size       int
	reads      any // true, false, or nil when it does not say
	destroys   any
	idempotent bool
	schema     map[string]json.RawMessage // of its arguments
	seen       time.Time
}

// markTools reads the tools of the servers that were called.
func (m *Module) markTools(ctx context.Context, s *seenCalls) error {
	s.tools = map[toolKey]*toolMark{}
	called := map[string]bool{}
	for _, c := range s.all {
		called[c.server] = true
	}
	for id := range called {
		if s.servers[id] == nil {
			continue
		}
		marks, err := m.toolMarks(ctx, s.servers[id])
		if err != nil {
			return err
		}
		for name, mark := range marks {
			s.tools[toolKey{id, tools.use, name}] = mark
		}
		for _, r := range m.rules.of(&server{row: *s.servers[id]}) {
			if r.Action == doHide {
				s.spoiled[toolKey{id, tools.use, r.Tool}] = true
			}
		}
	}
	return nil
}

// toolMarks reads the newest list of tools of a server, by name.
func (m *Module) toolMarks(ctx context.Context, srv *serverRow) (map[string]*toolMark, error) {
	all := map[string]*toolMark{}
	var items []byte
	var seen int64
	err := m.db.QueryRowContext(ctx, `SELECT items, last_seen FROM mcp_lists WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC LIMIT 1`,
		srv.ID, tools.name, srv.listTarget()).Scan(&items, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	var list []listItem
	if err := json.Unmarshal(items, &list); err != nil {
		return nil, err
	}
	for _, it := range list {
		var tool struct {
			Name        string                     `json:"name"`
			Annotations map[string]json.RawMessage `json:"annotations"`
			Schema      json.RawMessage            `json:"inputSchema"`
		}
		if json.Unmarshal(it.Item, &tool) != nil || tool.Name == "" {
			continue
		}
		mark := &toolMark{size: it.Size, destroys: mcpwire.Destructive(it.Item), idempotent: string(tool.Annotations["idempotentHint"]) == "true", seen: time.UnixMilli(seen)}
		switch string(tool.Annotations["readOnlyHint"]) {
		case "true":
			mark.reads = true
		case "false":
			mark.reads = false
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		_ = json.Unmarshal(tool.Schema, &schema)
		mark.schema = schema.Properties
		all[start(tool.Name, startLen)] = mark
	}
	return all, nil
}

// wrongArguments guesses at an argument a model gets wrong: a call failed, and
// the next good one of the tool in the run differs in this argument only.
func (m *Module) wrongArguments(ctx context.Context, s *seenCalls) ([]*problem, error) {
	worked := s.worked()
	var pairs []retry
	ids := []string{}
	for _, c := range s.all {
		// Without contents there is nothing to compare.
		if ok := worked[c.id]; ok != nil && c.content && ok.content && c.method == "tools/call" && (c.state == stateTool || c.state == stateProtocol) && (c.hash == "" || c.hash != ok.hash) {
			pairs = append(pairs, retry{bad: c, good: ok})
			ids = append(ids, c.id, ok.id)
		}
		if len(pairs) == readRetries {
			break
		}
	}
	if len(pairs) == 0 {
		return nil, nil
	}
	sent, err := m.arguments(ctx, ids)
	if err != nil {
		return nil, err
	}
	type argument struct {
		toolKey
		name string
	}
	found := map[argument][]retry{}
	for _, p := range pairs {
		name, ok := onlyOther(sent[p.bad.id], sent[p.good.id])
		if !ok {
			continue
		}
		p.sent, p.worked = sent[p.bad.id][name], sent[p.good.id][name]
		k := argument{p.bad.tool(), name}
		found[k] = append(found[k], p)
	}
	var list []*problem
	for k, pairs := range found {
		// Another order number that is there says nothing about the argument. The
		// same value refused in several runs does, and so does how the two differ.
		runs, of := map[string]bool{}, map[string]map[string]bool{}
		var shown *retry
		for i, p := range pairs {
			runs[p.bad.run] = true
			value := string(p.sent)
			if of[value] == nil {
				of[value] = map[string]bool{}
			}
			of[value][p.bad.run] = true
			if shown == nil && p.telling() {
				shown = &pairs[i]
			}
		}
		for i, p := range pairs {
			if shown == nil && len(of[string(p.sent)]) > 1 {
				shown = &pairs[i]
			}
		}
		if shown == nil {
			continue
		}
		p := &problem{Kind: wrongArgument, Level: levelWarn, Server: s.servers[k.server], Method: k.method, Tool: k.toolKey.name, of: k.name}
		if p.Server == nil {
			continue
		}
		for _, one := range pairs {
			p.saw(one.bad.id, one.bad.at())
		}
		// The one that is told about comes first.
		p.Calls = append([]string{shown.bad.id}, slices.DeleteFunc(p.Calls, func(id string) bool { return id == shown.bad.id })...)
		p.Facts = map[string]any{"argument": start(k.name, factLen), "sent": shortValue(shown.sent), "worked": shortValue(shown.worked),
			"sent_missing": shown.sent == nil, "worked_missing": shown.worked == nil, "schema": nil, "runs": len(runs), "worked_call_id": shown.good.id}
		if mark := s.tools[k.toolKey]; mark != nil && mark.schema[k.name] != nil {
			p.Facts["schema"] = shortSchema(k.name, mark.schema[k.name])
		}
		list = append(list, p)
	}
	return list, nil
}

// retry is a call that failed, and the one that went well with another value.
type retry struct {
	bad, good    *seenCall
	sent, worked json.RawMessage // nil: it was not there
}

// telling: how the two values differ says that the first was wrong in itself.
func (r *retry) telling() bool {
	if r.sent == nil || r.worked == nil {
		return true
	}
	var a, b any
	if json.Unmarshal(r.sent, &a) != nil || json.Unmarshal(r.worked, &b) != nil {
		return false
	}
	x, isText := a.(string)
	y, both := b.(string)
	if isText && both {
		return letters(x) != "" && letters(x) == letters(y)
	}
	return reflect.TypeOf(a) != reflect.TypeOf(b)
}

// arguments are those of calls that are kept whole, by call.
func (m *Module) arguments(ctx context.Context, ids []string) (map[string]map[string]json.RawMessage, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT call_id, body FROM mcp_parts WHERE seq = 0 AND kind = 'request' AND truncated = 0 AND octet_length(body) <= 65536
		AND call_id IN (SELECT value FROM json_each(?))`, string(marshal(ids)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bodies := map[string][]byte{}
	for rows.Next() {
		var id string
		var body []byte
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		bodies[id] = body
	}
	rows.Close() // others store while these are read
	if err := rows.Err(); err != nil {
		return nil, err
	}
	all := map[string]map[string]json.RawMessage{}
	for id, body := range bodies {
		var args map[string]json.RawMessage
		if json.Unmarshal(body, &args) == nil {
			all[id] = args
		}
	}
	return all, nil
}

// onlyOther is the one argument in which a and b differ.
func onlyOther(a, b map[string]json.RawMessage) (name string, ok bool) {
	if a == nil || b == nil {
		return "", false
	}
	names := maps.Clone(a)
	maps.Copy(names, b)
	for k := range names {
		if a[k] != nil && b[k] != nil && string(canonical(a[k])) == string(canonical(b[k])) {
			continue
		}
		if ok {
			return "", false
		}
		name, ok = k, true
	}
	return name, ok
}

// shortValue is a value for a fact: whole, or the beginning of it as a text.
func shortValue(raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	if len(raw) <= factLen {
		return raw
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	return start(text, factLen)
}

// shortSchema is the schema of an argument without secrets, null when it is long.
func shortSchema(name string, raw json.RawMessage) any {
	clean, _ := secrets.JSON(marshal(map[string]json.RawMessage{name: raw}))
	var of map[string]json.RawMessage
	if json.Unmarshal(clean, &of) != nil || len(of[name]) > 10*factLen {
		return nil
	}
	return of[name]
}

// letters is a text without what people write in several ways.
func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

// order puts what is sure first, then the worst, then the last seen.
func (f *findings) order() {
	rank := map[string]int{levelError: 0, levelWarn: 1, levelInfo: 2}
	guess := func(p *problem) int {
		if p.Sure {
			return 0
		}
		return 1
	}
	slices.SortFunc(f.list, func(a, b *problem) int {
		return cmp.Or(cmp.Compare(guess(a), guess(b)), cmp.Compare(rank[a.Level], rank[b.Level]), b.Last.Compare(a.Last), cmp.Compare(a.key(), b.key()))
	})
}

func (p *problem) json() map[string]any {
	calls := p.Calls
	if calls == nil {
		calls = []string{}
	}
	var one, began, first, last any
	if len(calls) > 0 {
		one = calls[0]
	}
	if p.Start != nil {
		began = p.Start.ID
	}
	if !p.Last.IsZero() {
		first, last = stamp(p.First), stamp(p.Last)
	}
	return map[string]any{
		"key": p.key(), "kind": p.Kind, "sure": p.Sure, "level": p.Level,
		"server": map[string]any{"id": p.Server.ID, "name": p.Server.Name, "project": p.Server.Project, "transport": p.Server.Transport},
		"method": orNull(p.Method), "tool": orNull(p.Tool), "count": p.Count, "first_at": first, "last_at": last,
		"call_id": one, "calls": calls, "start_id": began, "facts": p.Facts, "muted": p.Muted,
	}
}

// listProblems answers GET /api/mcp/problems.
func (m *Module) listProblems(r *http.Request) (any, error) {
	q := r.URL.Query()
	found, err := m.problems(r.Context(), about{server: strings.TrimSpace(q.Get("server")), project: strings.TrimSpace(q.Get("project"))})
	if err != nil {
		return nil, err
	}
	found.order()
	left := max(len(found.list)-maxProblems, 0)
	data := []any{}
	for _, p := range found.list[:len(found.list)-left] {
		data = append(data, p.json())
	}
	return map[string]any{"data": data, "meta": map[string]any{"calls": found.calls, "truncated": found.more || found.failed, "left_out": left}}, nil
}

// muteProblem answers POST /api/mcp/problems/mute.
func (m *Module) muteProblem(r *http.Request) (any, error) {
	var in struct {
		Key   string `json:"key"`
		Muted *bool  `json:"muted"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&in); err != nil || in.Muted == nil {
		return nil, inputError(`the body must be JSON: {"key": "<key of a problem>", "muted": true}`)
	}
	server := serverOfKey(in.Key)
	if server == "" {
		return nil, inputError("key must be that of a problem in /api/mcp/problems")
	}
	ctx := r.Context()
	if *in.Muted {
		res, err := m.db.ExecContext(ctx, `INSERT INTO mcp_muted (key, server_id, muted_at) SELECT ?1, id, ?2 FROM mcp_servers WHERE id = ?3
			ON CONFLICT (key) DO UPDATE SET muted_at = excluded.muted_at`, in.Key, time.Now().UnixMilli(), server)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, notFoundError("there is no such server any more")
		}
	} else if _, err := m.db.ExecContext(ctx, `DELETE FROM mcp_muted WHERE key = ?`, in.Key); err != nil {
		return nil, err
	}
	if projects, err := m.texts(ctx, `SELECT project FROM mcp_servers WHERE id = ?`, server); err == nil {
		m.live.changed(projects...)
	}
	return map[string]any{"key": in.Key, "muted": *in.Muted}, nil
}
