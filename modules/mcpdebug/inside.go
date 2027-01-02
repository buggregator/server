package mcpdebug

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/related"
	"github.com/buggregator/server/v2/modules/sentry"
)

const (
	// afterCall is how long after its end something may still be of a call.
	afterCall = 500 * time.Millisecond
	// atOnceBack bounds how long ago a call that still ran may have begun.
	atOnceBack = time.Hour
	maxRows    = 500 // of a timeline
	maxTraces  = 20  // of the later rounds of a call: each is read on its own
)

// How an item was found to be of a call.
const (
	tieTrace = "trace" // exact
	tieTime  = "time"  // a guess
)

// insideItem is something that happened inside a call.
type insideItem struct {
	*related.Item
	parent string // the item it hangs under, "" for the call itself
	depth  int
}

// inside is what a call did in the server, as far as Buggregator got it.
type inside struct {
	tie       string // of all items, "" when there are none
	items     []insideItem
	truncated bool
}

// looker finds what is inside calls, for one request: calls of one question may
// share a trace, which is read once.
type looker struct {
	m      *Module
	traces map[string]*traceRead
}

type traceRead struct {
	*related.Trace
	id     string
	calls  int            // with this trace id
	spans  map[string]int // the spans of these calls → how many have it
	owners map[string]string
}

func (m *Module) looker() *looker { return &looker{m: m, traces: map[string]*traceRead{}} }

// inside looks by the trace id, and only when that finds nothing by time.
func (l *looker) inside(ctx context.Context, c *callRow) (*inside, error) {
	periods, err := l.m.periods(ctx, c)
	if err != nil {
		return nil, err
	}
	rounds, cut, err := l.m.roundTraces(ctx, c)
	if err != nil {
		return nil, err
	}
	out, found := &inside{tie: tieTrace}, map[string]bool{}
	for _, round := range rounds {
		t, err := l.trace(ctx, round.TraceID)
		if err != nil {
			return nil, err
		}
		cut = cut || t.Truncated
		// Two rounds may have one trace.
		ids := slices.DeleteFunc(t.under(round, rounds, periods), func(id string) bool { return found[id] })
		if len(ids) == 0 {
			continue
		}
		onlyTied := 0.0
		res, err := related.Find(ctx, l.m.db, related.Input{TraceID: t.id, Only: ids, WindowSec: &onlyTied, Limit: related.MaxLimit})
		if errors.Is(err, related.ErrNotFound) { // deleted meanwhile
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			found[id] = true
		}
		cut = cut || res.Truncated || res.Omitted > 0
		out.items = append(out.items, t.nest(round, res.Items)...)
	}
	if len(out.items) > 0 {
		slices.SortStableFunc(out.items, func(a, b insideItem) int { return cmp.Compare(a.Start(), b.Start()) })
		out.truncated = cut
		return out, nil
	}
	in, err := l.byTime(ctx, c, periods)
	if err != nil {
		return nil, err
	}
	in.truncated = in.truncated || cut
	return in, nil
}

// roundTraces is the call once for each trace context its rounds came with. It
// reports whether some are left out.
func (m *Module) roundTraces(ctx context.Context, c *callRow) (list []*callRow, cut bool, err error) {
	if c.TraceID != "" {
		list = append(list, c)
	}
	if c.Rounds < 2 {
		return list, false, nil
	}
	rows, err := m.db.QueryContext(ctx, `SELECT trace_id, span_id, trace_by FROM mcp_traces WHERE call_id = ? ORDER BY id LIMIT ?`, c.ID, maxTraces+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for n := 0; rows.Next(); n++ {
		if n == maxTraces {
			cut = true
			break
		}
		round := *c
		if err := rows.Scan(&round.TraceID, &round.SpanID, &round.TraceBy); err != nil {
			return nil, false, err
		}
		list = append(list, &round)
	}
	return list, cut, rows.Err()
}

func (l *looker) trace(ctx context.Context, id string) (*traceRead, error) {
	if t := l.traces[id]; t != nil {
		return t, nil
	}
	whole, err := related.ReadTrace(ctx, l.m.db, id)
	if err != nil {
		return nil, err
	}
	t := &traceRead{Trace: whole, id: id, spans: map[string]int{}, owners: map[string]string{}}
	rows, err := l.m.db.QueryContext(ctx, `SELECT span_id, COUNT(*) FROM (SELECT span_id FROM mcp_calls WHERE trace_id = ?1 AND trace_id != ''
		UNION ALL SELECT span_id FROM mcp_traces WHERE trace_id = ?1) GROUP BY span_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var span string
		var n int
		if err := rows.Scan(&span, &n); err != nil {
			return nil, err
		}
		t.spans[span] = n
		t.calls += n
	}
	l.traces[id] = t
	return t, rows.Err()
}

// Owners of a span that are no call.
const (
	unknownOwner = "?" // the way up ends at a span nobody reported
	noOwner      = "-" // it ends at a root
)

// owner is the span of the call a span hangs under, or is.
func (t *traceRead) owner(span string) string {
	if span == "" {
		return unknownOwner
	}
	var way []string
	found := unknownOwner // also for a ring
	for at, steps := span, 0; steps <= len(t.Parent); steps++ {
		if at == "" {
			found = noOwner
			break
		}
		if known := t.owners[at]; known != "" {
			found = known
			break
		}
		way = append(way, at)
		if n := t.spans[at]; n > 0 {
			if n == 1 { // else it may be of any of them
				found = at
			}
			break
		}
		parent, ok := t.Parent[at]
		if !ok {
			break
		}
		at = parent
	}
	for _, at := range way {
		t.owners[at] = found
	}
	return found
}

// under are the ids of what belongs to the call, in the trace of one of its
// rounds. A trace we made is all of its call. An agent's covers a whole
// question: there it is what hangs under the call's span, and where the way up
// is not known, what happened during the call.
func (t *traceRead) under(c *callRow, rounds []*callRow, periods []related.Period) (ids []string) {
	all := c.TraceBy == "buggregator" && t.calls <= 1
	for _, r := range t.Rows {
		if isOwnType(t.Types[r.ID]) {
			continue
		}
		if !all {
			if r.Span != "" && slices.ContainsFunc(rounds, func(o *callRow) bool { return o.TraceID == c.TraceID && o.SpanID == r.Span }) {
				continue // the agent's own span around the call, or a round of it
			}
			if owner := t.owner(r.Above); owner != c.SpanID {
				at := float64(r.Start.UnixMicro()) / 1e6
				if owner != unknownOwner || !slices.ContainsFunc(periods, func(p related.Period) bool { return at >= p.From && at <= p.To }) {
					continue
				}
			}
		}
		ids = append(ids, r.ID)
	}
	return ids
}

// isMoment: the item is in a span, and none itself.
func isMoment(it *related.Item) bool {
	return it.Kind != sentry.SignalTransaction && it.Kind != sentry.SignalSpan
}

// spanOf is the span an item is, or the one it happened in.
func (t *traceRead) spanOf(it *related.Item) string {
	if it.Kind == sentry.SignalTransaction {
		return t.Of[it.ID]
	}
	return it.SpanID
}

// above is the span an item hangs under.
func (t *traceRead) above(it *related.Item) string {
	if isMoment(it) {
		return it.SpanID
	}
	return it.ParentSpanID
}

// nest puts items under each other as far as their spans tell.
func (t *traceRead) nest(c *callRow, items []*related.Item) []insideItem {
	bySpan := map[string]string{}
	for _, it := range items {
		if span := t.spanOf(it); span != "" && !isMoment(it) {
			bySpan[span] = it.ID
		}
	}
	parents := map[string]string{}
	for _, it := range items {
		for at, steps := t.above(it), 0; at != "" && at != c.SpanID && steps <= len(t.Parent); steps++ {
			if id := bySpan[at]; id != "" && id != it.ID {
				parents[it.ID] = id
				break
			}
			at = t.Parent[at]
		}
	}
	out := make([]insideItem, len(items))
	for i, it := range items {
		depth := 1
		for id := parents[it.ID]; id != "" && depth <= len(items); id = parents[id] {
			depth++
		}
		out[i] = insideItem{Item: it, parent: parents[it.ID], depth: depth}
	}
	return out
}

// isOwnType: a card about a call, or a call to a model, is nothing a server did
// inside.
func isOwnType(typ string) bool { return typ == "mcp" || typ == "genai" }

// byTime guesses: what the project got while the call ran, without what is
// known to be of another call.
func (l *looker) byTime(ctx context.Context, c *callRow, periods []related.Period) (*inside, error) {
	res, err := related.Find(ctx, l.m.db, related.Input{Periods: periods, Project: c.Project, Limit: related.MaxLimit})
	if err != nil {
		return nil, err
	}
	if res.Items, err = l.m.withoutModelDumps(ctx, res.Items); err != nil {
		return nil, err
	}
	var traces []string
	for _, it := range res.Items {
		if it.TraceID != "" {
			traces = append(traces, strings.ToLower(it.TraceID))
		}
	}
	taken := []string{}
	if len(traces) > 0 {
		if taken, err = l.m.texts(ctx, `SELECT trace_id FROM mcp_calls WHERE trace_id != '' AND trace_id IN (SELECT value FROM json_each(?1))
			UNION SELECT trace_id FROM mcp_traces WHERE trace_id IN (SELECT value FROM json_each(?1))`, string(marshal(traces))); err != nil {
			return nil, err
		}
	}
	out := &inside{truncated: res.Truncated || res.Omitted > 0}
	for _, it := range res.Items {
		// A request that ran before the call began is not of it. The call's own
		// trace is among the taken: what it holds was looked at already.
		if isOwnType(it.Type) || slices.Contains(taken, strings.ToLower(it.TraceID)) || it.Kind == sentry.SignalTransaction && it.Start() < periods[0].From {
			continue
		}
		out.items = append(out.items, insideItem{Item: it, depth: 1})
	}
	if len(out.items) > 0 {
		out.tie = tieTime
	}
	return out, nil
}

// periods are when the server worked on a call: not while it waited for a
// person. They are sorted and apart from each other.
func (m *Module) periods(ctx context.Context, c *callRow) ([]related.Period, error) {
	type stretch struct{ from, to time.Time }
	open := c.Started
	var list []stretch
	worked := time.Duration(0)
	if c.DurationMs != nil {
		worked = time.Duration(*c.DurationMs) * time.Millisecond
	}
	if c.Rounds > 1 || c.State == stateWaiting {
		rows, err := m.db.QueryContext(ctx, `SELECT at, kind FROM mcp_parts WHERE call_id = ? AND kind IN ('question', 'reply', 'answer') ORDER BY seq`, c.ID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var at int64
			var kind string
			if err := rows.Scan(&at, &kind); err != nil {
				return nil, err
			}
			when := time.UnixMilli(at)
			if kind == "reply" {
				open = when
			} else if !open.IsZero() {
				list = append(list, stretch{open, when})
				worked -= when.Sub(open)
				open = time.Time{}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if !open.IsZero() {
		end := open.Add(max(worked, 0))
		if c.State == stateRunning || c.State == stateListening {
			end = time.Now()
		}
		list = append(list, stretch{open, end})
	}
	unix := func(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }
	var out []related.Period
	for _, s := range list {
		p := related.Period{From: unix(s.from), To: unix(s.to.Add(afterCall))}
		if n := len(out); n > 0 && p.From <= out[n-1].To {
			out[n-1].To = max(out[n-1].To, p.To)
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// atOnce counts the other calls of the project that ran during the call: with
// some, a guess by time is weak.
func (m *Module) atOnce(ctx context.Context, c *callRow, periods []related.Period) (n int, err error) {
	from, to := int64(periods[0].From*1000), int64(periods[len(periods)-1].To*1000)-afterCall.Milliseconds()
	err = m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_calls WHERE project = ? AND service = 0 AND id != ?
		AND started_at <= ? AND started_at >= ? AND (state = 'running' OR started_at + COALESCE(duration_ms, 0) >= ?)`,
		c.Project, c.ID, to, from-atOnceBack.Milliseconds(), from).Scan(&n)
	return n, err
}

func sinceMs(from time.Time, it *related.Item) int64 {
	return int64(math.Round(it.Start()*1000)) - from.UnixMilli()
}

// describe is an item as the API writes it. A 404 is no failure of its own in
// the feed; inside a call it is the likely reason.
func describe(it *related.Item) (title string, isError bool, word any) {
	title, isError = it.Title, it.IsError
	if it.Status > 0 {
		status := fmt.Sprint(it.Status)
		title, isError, word = strings.TrimSuffix(title, " → "+status), isError || it.Status >= 400, status
	}
	return title, isError, word
}

func (m *Module) getInside(r *http.Request) (any, error) {
	ctx := r.Context()
	c, _, err := m.oneCall(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	in, err := m.looker().inside(ctx, c)
	if err != nil {
		return nil, err
	}
	periods, err := m.periods(ctx, c)
	if err != nil {
		return nil, err
	}
	others, err := m.atOnce(ctx, c, periods)
	if err != nil {
		return nil, err
	}
	items := make([]any, len(in.items))
	for i, it := range in.items {
		title, isError, word := describe(it.Item)
		items[i] = map[string]any{"kind": it.Kind, "type": orNull(it.Type), "id": it.ID, "title": title, "is_error": isError, "word": word,
			"offset_ms": sinceMs(c.Started, it.Item), "duration_ms": it.DurationMS, "depth": it.depth, "tie": in.tie}
	}
	return map[string]any{"tie": orNull(in.tie), "trace_id": orNull(c.TraceID), "items": items,
		"other_calls_at_once": others, "truncated": in.truncated}, nil
}

// timelineRow is a bar or a mark of the timeline.
type timelineRow struct {
	ID         string    `json:"id"`
	Parent     *string   `json:"parent"`
	Kind       string    `json:"kind"` // model, call, inside, error
	Title      string    `json:"title"`
	Sub        *string   `json:"sub"`
	StartMs    int64     `json:"start_ms"`
	DurationMs *int64    `json:"duration_ms"`
	IsError    bool      `json:"is_error"`
	Word       any       `json:"word"`
	Tie        *string   `json:"tie"`
	CallID     *string   `json:"call_id"`
	Event      *eventRef `json:"event"`
	// Of a request to a model.
	GenAICallID *string `json:"genai_call_id"`
	Model       *string `json:"model"`
	Tokens      *tokens `json:"tokens"`
	// Of a call.
	AskedBy *askedBy `json:"asked_by"`
	Changed any      `json:"changed"` // what a rule did to it
}

type eventRef struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func (m *Module) getTimeline(r *http.Request) (any, error) {
	ctx := r.Context()
	found, err := m.db.QueryContext(ctx, `SELECT `+runColumns+` FROM mcp_runs WHERE id = ?`, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	runs, err := scanRuns(found)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, notFoundError("there is no such run")
	}
	run := runs[0]
	calls, err := m.calls(ctx, callSelect+` WHERE c.run_id = ? AND c.run_id != '' ORDER BY c.started_at, c.id LIMIT ?`, run.ID, maxRows+1)
	if err != nil {
		return nil, err
	}
	model, err := m.modelPart(ctx, run, calls)
	if err != nil {
		return nil, err
	}
	if len(model.calls) > 0 && model.calls[0].StartedAt.Before(run.Started) {
		run.Started = model.calls[0].StartedAt
	}
	rows, truncated, l := []timelineRow{}, false, m.looker()
	// modelUntil adds the requests to the model begun before a call, with the one
	// that asked for it, or all for nil.
	modelUntil := func(c *callRow) {
		for len(model.calls) > 0 && (c == nil || model.calls[0].StartedAt.Before(c.Started) || model.asks(c)) {
			if len(rows) >= maxRows {
				truncated = true
				return
			}
			rows = append(rows, modelTimelineRow(model.calls[0], run.Started))
			model.calls = model.calls[1:]
		}
	}
	shown := map[string]bool{} // two calls at once may guess the same
	for _, c := range calls {
		modelUntil(c)
		if len(rows) >= maxRows {
			truncated = true
			break
		}
		id := "call:" + c.ID
		row := timelineRow{ID: id, Kind: "call", Title: cmp.Or(c.Name, c.Method), Sub: &c.ServerName, StartMs: c.Started.Sub(run.Started).Milliseconds(),
			DurationMs: c.DurationMs, IsError: isFailed(c.State), CallID: &c.ID, AskedBy: model.asked[c.ID], Changed: raw(c.Changed)}
		switch {
		case row.IsError:
			row.Word = "failed"
		case c.State != stateOK:
			row.Word = c.State
		}
		rows = append(rows, row)
		in, err := l.inside(ctx, c)
		if err != nil {
			return nil, err
		}
		truncated = truncated || in.truncated
		prefix := func(it string) string { return "in:" + it }
		for _, it := range in.items {
			if shown[it.ID] {
				continue
			}
			if len(rows) >= maxRows {
				truncated = true
				break
			}
			shown[it.ID] = true
			title, isError, word := describe(it.Item)
			row := timelineRow{ID: prefix(it.ID), Parent: &id, Kind: "inside", Title: title, StartMs: sinceMs(run.Started, it.Item),
				DurationMs: it.DurationMS, IsError: isError, Word: word, Tie: &in.tie}
			if it.parent != "" {
				parent := prefix(it.parent)
				row.Parent = &parent
			}
			if it.Kind == sentry.SignalException {
				row.Kind = "error"
			}
			if row.DurationMs == nil {
				row.DurationMs = new(int64(0))
			}
			if it.Type != "" {
				row.Event = &eventRef{it.Type, it.ID}
			}
			rows = append(rows, row)
		}
	}
	modelUntil(nil)
	total := run.Last.Sub(run.Started).Milliseconds()
	for _, row := range rows {
		end := row.StartMs
		if row.DurationMs != nil {
			end += *row.DurationMs
		}
		total = max(total, end)
	}
	return map[string]any{"run": runJSON(run), "total_ms": total, "model": model.seen, "model_why_not": orNull(model.why), "rows": rows, "truncated": truncated}, nil
}
