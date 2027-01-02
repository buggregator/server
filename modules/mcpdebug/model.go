package mcpdebug

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/related"
	"github.com/buggregator/server/v2/modules/genai"
)

// An agent may send with a call the id its model gave the use of the tool
// (Claude Code does). Module genai keeps which answer has that id: so a call is
// tied to the answer that asked for it, and to the question of the person.

const (
	maxAsked = 4000 // uses of tools remembered
	// clockSlack covers the clocks of a tap and of Buggregator.
	clockSlack = time.Second
	// guessFor is how long after an answer a guess may still take it.
	guessFor = 10 * time.Minute
)

// How a call was found to be asked for by an answer.
const (
	tieID    = "id"    // certain
	tieGuess = "guess" // the id is no unique one
)

// Why a timeline has no requests to the model.
const (
	modelOff     = "off"
	modelNoID    = "no_id"
	modelNotSeen = "not_seen"
)

// WatchModels makes the calls to models that g keeps part of the runs.
func (m *Module) WatchModels(g *genai.Module) {
	m.models, m.rec.models = true, true
	g.SetAnswerObserver(m.rec.answered)
}

// toolUses are the uses of tools that answers asked for, by id.
type toolUses struct {
	by    map[string]*genai.Answer
	order []string // oldest first
}

func (a *toolUses) put(answer *genai.Answer) {
	if a.by == nil {
		a.by = map[string]*genai.Answer{}
	}
	for _, id := range answer.ToolUseIDs {
		if a.by[id] == nil {
			a.order = append(a.order, id)
		}
		a.by[id] = answer
	}
	for _, id := range answer.SharedIDs {
		if a.by[id] != nil {
			delete(a.by, id)
			a.order = slices.DeleteFunc(a.order, func(one string) bool { return one == id })
		}
	}
	for len(a.order) > maxAsked {
		delete(a.by, a.order[0])
		a.order = a.order[1:]
	}
}

// of is the answer that asked for a call, nil when it is not known.
func (a *toolUses) of(c *call) *genai.Answer {
	if answer := a.by[c.ToolUseID]; c.ToolUseID != "" && answer != nil && !answer.Started.After(c.Started.Add(clockSlack)) {
		return answer
	}
	return nil
}

// answered takes an answer of a model that was stored. Its calls may have come
// before: they move to the run of the question.
func (r *recorder) answered(a *genai.Answer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked.put(a)
	r.loose = slices.DeleteFunc(r.loose, func(c *call) bool {
		if r.asked.of(c) != a {
			return false
		}
		r.move(c, r.modelRun(c, a))
		return true
	})
}

// modelRun is the run of the question a call was asked for. r.mu is held.
func (r *recorder) modelRun(c *call, a *genai.Answer) *run {
	var found *run
	for _, old := range slices.Backward(r.runs) {
		if old.Turn == a.Question.CallID && old.Project == c.Project {
			found = old
			break
		}
	}
	if found == nil {
		found = r.begin(&run{runRow: runRow{ID: newID(), Project: c.Project, By: "model", Turn: a.Question.CallID, Started: a.Question.Started,
			Client: c.Client, ClientTitle: c.ClientTitle, ClientVersion: c.ClientVersion}})
	}
	if c.Started.Before(found.Started) {
		found.Started = c.Started
	}
	found.ChatID, found.question = a.ChatID, a.Question.Text
	if found.TraceID == "" {
		found.TraceID = c.runTrace
	}
	return found
}

// begin takes a new run in. r.mu is held.
func (r *recorder) begin(one *run) *run {
	r.runs = append(r.runs, one)
	if len(r.runs) > maxRemembered {
		r.runs = slices.Delete(r.runs, 0, 1)
	}
	return one
}

// move takes a call from its run to another one. r.mu is held.
func (r *recorder) move(c *call, to *run) {
	from := c.run
	if from == to || from == nil {
		return
	}
	open, failed := !c.done() && !c.parked(), isFailed(c.State)
	from.remove(c, open, failed)
	w := write{moved: &moved{call: c.ID, from: from.ID, project: c.Project}}
	if from.Calls > 0 {
		row := from.runRow
		w.run = &row
	} else {
		r.runs = slices.DeleteFunc(r.runs, func(one *run) bool { return one == from })
	}
	last := to.Last
	to.add(c)
	if !open {
		to.open--
		to.lastEnd = later(to.lastEnd, c.ended)
	}
	if c.parked() {
		to.askedTill = later(to.askedTill, from.askedTill)
	}
	to.Last = later(last, later(c.Started, c.ended))
	if failed {
		to.Failed++
		to.of[c.ServerID].failed++
	}
	w.moved.to = to.ID
	// The new run first: the two may be stored in different batches, and the card
	// of the feed is made from its row once the call is there.
	row := to.runRow
	r.queue.Put(write{run: &row}, 0, true)
	r.queue.Put(w, 0, true)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// remove takes a call out of a run.
func (r *run) remove(c *call, open, failed bool) {
	r.Calls--
	if open {
		r.open--
	}
	if failed {
		r.Failed--
	}
	if of := r.of[c.ServerID]; of != nil {
		of.calls--
		if failed {
			of.failed--
		}
		if of.calls <= 0 {
			delete(r.of, c.ServerID)
			r.Servers = slices.DeleteFunc(slices.Clone(r.Servers), func(name string) bool { return name == c.ServerName })
		}
	}
	r.members = slices.DeleteFunc(r.members, func(one member) bool { return one.id == c.ID })
	r.names = nil
	for i, one := range r.members {
		// A run by model starts with the question.
		if r.By != "model" && (i == 0 || one.started.Before(r.Started)) {
			r.Started = one.started
		}
		if !slices.Contains(r.names, one.name) {
			r.names = append(r.names, one.name)
		}
	}
	r.retitle()
}

// retitle names a run: by the question when it is known and may be shown, else
// by its tools. The question may tell what a server without contents was asked.
func (r *run) retitle() {
	if r.question != "" && !r.namesOnly {
		r.Title = r.question
	} else {
		r.Title = runTitle(r.names)
	}
}

// moved is a call that went to another run.
type moved struct{ call, from, to, project string }

// askedBy is the answer that asked for a call, in a timeline.
type askedBy struct {
	Row string `json:"row"`
	Tie string `json:"tie"`
}

type tokens struct {
	In     *int64 `json:"in"`
	Cached *int64 `json:"cached"`
	Out    *int64 `json:"out"`
}

// modelPart is what the model did in a run.
type modelPart struct {
	calls []*genai.Call // the oldest first
	asked map[string]*askedBy
	seen  string // none, proxy or traces
	why   string // there are none
}

func (m *Module) modelPart(ctx context.Context, run *runRow, calls []*callRow) (*modelPart, error) {
	p := &modelPart{asked: map[string]*askedBy{}, seen: "none"}
	if run.By == "person" {
		return p, nil
	}
	if !m.models {
		p.why = modelOff
		return p, nil
	}
	p.why = modelNoID
	asking := []string{}
	for _, c := range calls {
		if c.ToolUseID == "" || c.Source != byAgents {
			continue
		}
		p.why = modelNotSeen
		id, tie, err := m.askedFor(ctx, c)
		if err != nil {
			return nil, err
		}
		if id != "" {
			p.asked[c.ID] = &askedBy{modelRow(id), tie}
			asking = append(asking, id)
		}
	}
	var err error
	if p.calls, err = genai.TurnCalls(ctx, m.db, run.Turn, asking, maxRows+1); err != nil {
		return nil, err
	}
	if len(p.calls) > 0 {
		p.seen, p.why = "traces", ""
	}
	for _, c := range p.calls {
		if c.Source == genai.SourceProxy {
			p.seen = "proxy"
		}
	}
	return p, nil
}

// asks tells whether the answer that asked for a call is still in calls.
func (p *modelPart) asks(c *callRow) bool {
	by := p.asked[c.ID]
	return by != nil && slices.ContainsFunc(p.calls, func(one *genai.Call) bool { return modelRow(one.ID) == by.Row })
}

func modelRow(id string) string { return "model:" + id }

// askedFor finds the answer that asked for a call, "" when it is not known.
func (m *Module) askedFor(ctx context.Context, c *callRow) (id, tie string, err error) {
	uses, err := genai.ToolUses(ctx, m.db, c.ToolUseID, time.Time{})
	if err != nil || len(uses) == 0 {
		return "", "", err
	}
	if genai.IsCertain(uses) {
		if uses[0].Started.After(c.Started.Add(clockSlack)) {
			return "", "", nil
		}
		return uses[0].CallID, tieID, nil
	}
	// An answer begun after the call is taken only when there is none before it.
	for _, until := range []time.Time{c.Started, c.Started.Add(clockSlack)} {
		if uses, err = genai.ToolUses(ctx, m.db, c.ToolUseID, until); err != nil {
			return "", "", err
		}
		for _, u := range uses {
			if isNameOf(u.Name, c.Name) && c.Started.Sub(u.Ended) <= guessFor {
				return u.CallID, tieGuess, nil
			}
		}
	}
	return "", "", nil
}

var noNameChar = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// isNameOf tells whether an agent may give its model the tool under this name:
// mcp__shop__pay_order for pay_order.
func isNameOf(given, tool string) bool {
	given, tool = noNameChar.ReplaceAllString(given, "_"), noNameChar.ReplaceAllString(tool, "_")
	before, ok := strings.CutSuffix(given, tool)
	return ok && tool != "" && (before == "" || strings.HasSuffix(before, "_") || strings.HasSuffix(before, "-"))
}

// modelTimelineRow has names, times and numbers only, no texts of the talk.
func modelTimelineRow(c *genai.Call, zero time.Time) timelineRow {
	took := c.DurationMs
	row := timelineRow{ID: modelRow(c.ID), Kind: "model", Title: cmp.Or(c.Model, c.RequestModel, c.Provider, "model"), StartMs: c.StartedAt.Sub(zero).Milliseconds(),
		DurationMs: &took, IsError: c.Error != "", GenAICallID: &c.ID, Tokens: &tokens{c.Input, c.Cached, c.Output}}
	if c.Provider != "" {
		row.Sub = &c.Provider
	}
	if name := cmp.Or(c.Model, c.RequestModel); name != "" {
		row.Model = &name
	}
	if row.IsError {
		row.Word = "failed"
		if c.StatusCode >= 400 {
			row.Word = strconv.Itoa(c.StatusCode)
		}
	}
	return row
}

// withoutModelDumps leaves out the HTTP dumps of requests to a model: the agent
// made them, not the server.
func (m *Module) withoutModelDumps(ctx context.Context, items []*related.Item) ([]*related.Item, error) {
	if !m.models {
		return items, nil
	}
	ids := []string{}
	for _, it := range items {
		if it.Type == "http-dump" {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return items, nil
	}
	dumps, err := genai.ProxiedDumps(ctx, m.db, ids)
	return slices.DeleteFunc(items, func(it *related.Item) bool { return dumps[it.ID] }), err
}
