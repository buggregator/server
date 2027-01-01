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
	items     []*related.Item
	truncated bool
	spans     *sentry.Spans
	calls     map[string]string // the calls with this trace id → their span
}

func (m *Module) looker() *looker { return &looker{m: m, traces: map[string]*traceRead{}} }

// inside looks by the trace id, and only when that finds nothing by time.
func (l *looker) inside(ctx context.Context, c *callRow) (*inside, error) {
	periods, err := l.m.periods(ctx, c)
	if err != nil {
		return nil, err
	}
	if c.TraceID != "" {
		t, err := l.trace(ctx, c.TraceID)
		if err != nil {
			return nil, err
		}
		if items := t.under(c, periods); len(items) > 0 {
			return &inside{tie: tieTrace, items: t.nest(c, items), truncated: t.truncated}, nil
		}
	}
	return l.byTime(ctx, c, periods)
}

func (l *looker) trace(ctx context.Context, id string) (*traceRead, error) {
	if t := l.traces[id]; t != nil {
		return t, nil
	}
	t := &traceRead{spans: &sentry.Spans{}, calls: map[string]string{}}
	l.traces[id] = t
	onlyTied := 0.0
	res, err := related.Find(ctx, l.m.db, related.Input{TraceID: id, WindowSec: &onlyTied, Limit: related.MaxLimit})
	if errors.Is(err, related.ErrNotFound) {
		return t, nil
	}
	if err != nil {
		return nil, err
	}
	t.items, t.truncated = res.Items, res.Truncated || res.Omitted > 0
	if has, err := sentry.HasSignals(ctx, l.m.db); err != nil {
		return nil, err
	} else if has {
		if t.spans, err = sentry.TraceSpans(ctx, l.m.db, id); err != nil {
			return nil, err
		}
	}
	rows, err := l.m.db.QueryContext(ctx, `SELECT id, span_id FROM mcp_calls WHERE trace_id = ? AND trace_id != ''`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var call, span string
		if err := rows.Scan(&call, &span); err != nil {
			return nil, err
		}
		t.calls[call] = span
	}
	return t, rows.Err()
}

// under are the items of the trace that belong to the call. A trace we made is
// all of its call. An agent's covers a whole question: there it is what hangs
// under the call's span, and where the way up is not known, what happened
// during the call.
func (t *traceRead) under(c *callRow, periods []related.Period) (out []*related.Item) {
	others := map[string]bool{}
	alone := true
	for id, span := range t.calls {
		if id != c.ID {
			others[span], alone = true, false
		}
	}
	during := func(it *related.Item) bool {
		return slices.ContainsFunc(periods, func(p related.Period) bool { return it.Start() >= p.From && it.Start() <= p.To })
	}
	roots := map[string]bool{}
	for _, span := range t.spans.Of {
		roots[span] = true
	}
	for _, it := range t.items {
		if ownEvent(it) || it.Kind == sentry.SignalSpan && roots[it.SpanID] { // its transaction is there
			continue
		}
		if c.TraceBy == "buggregator" && alone {
			out = append(out, it)
			continue
		}
		if t.spanOf(it) == c.SpanID && !isMoment(it) {
			continue // the agent's own span around the call
		}
		mine, known := false, false
		for at, steps := t.above(it), 0; at != "" && steps <= len(t.spans.Parent); steps++ {
			if at == c.SpanID && !others[at] {
				mine, known = true, true
				break
			}
			if at == c.SpanID || others[at] {
				known = at != c.SpanID
				break
			}
			parent, ok := t.spans.Parent[at]
			if known = ok; !ok {
				break
			}
			at = parent
		}
		if mine || !known && during(it) {
			out = append(out, it)
		}
	}
	return out
}

// isMoment: the item is in a span, and none itself.
func isMoment(it *related.Item) bool {
	return it.Kind != sentry.SignalTransaction && it.Kind != sentry.SignalSpan
}

// spanOf is the span an item is, or the one it happened in.
func (t *traceRead) spanOf(it *related.Item) string {
	if it.Kind == sentry.SignalTransaction {
		return t.spans.Of[it.ID]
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
		for at, steps := t.above(it), 0; at != "" && at != c.SpanID && steps <= len(t.spans.Parent); steps++ {
			if id := bySpan[at]; id != "" && id != it.ID {
				parents[it.ID] = id
				break
			}
			at = t.spans.Parent[at]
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

// ownEvent: a card about a call, or a call to a model, is nothing a server did
// inside.
func ownEvent(it *related.Item) bool { return it.Type == "mcp" || it.Type == "genai" }

// byTime guesses: what the project got while the call ran, without what is
// known to be of another call.
func (l *looker) byTime(ctx context.Context, c *callRow, periods []related.Period) (*inside, error) {
	res, err := related.Find(ctx, l.m.db, related.Input{Periods: periods, Project: c.Project, Limit: related.MaxLimit})
	if err != nil {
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
		if taken, err = l.m.texts(ctx, `SELECT DISTINCT trace_id FROM mcp_calls WHERE trace_id != '' AND trace_id IN (SELECT value FROM json_each(?))`, string(marshal(traces))); err != nil {
			return nil, err
		}
	}
	out := &inside{truncated: res.Truncated || res.Omitted > 0}
	for _, it := range res.Items {
		// A request that ran before the call began is not of it. The call's own
		// trace is among the taken: what it holds was looked at already.
		if ownEvent(it) || slices.Contains(taken, strings.ToLower(it.TraceID)) || it.Kind == sentry.SignalTransaction && it.Start() < periods[0].From {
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
	c, _, err := m.oneCall(r)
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
	Kind       string    `json:"kind"` // call, inside, error
	Title      string    `json:"title"`
	Sub        *string   `json:"sub"`
	StartMs    int64     `json:"start_ms"`
	DurationMs *int64    `json:"duration_ms"`
	IsError    bool      `json:"is_error"`
	Word       any       `json:"word"`
	Tie        *string   `json:"tie"`
	CallID     *string   `json:"call_id"`
	Event      *eventRef `json:"event"`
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
	rows, truncated, l := []timelineRow{}, false, m.looker()
	shown := map[string]bool{} // two calls at once may guess the same
	for _, c := range calls {
		if len(rows) >= maxRows {
			truncated = true
			break
		}
		id := "call:" + c.ID
		row := timelineRow{ID: id, Kind: "call", Title: cmp.Or(c.Name, c.Method), Sub: &c.ServerName, StartMs: c.Started.Sub(run.Started).Milliseconds(),
			DurationMs: c.DurationMs, IsError: isFailed(c.State), CallID: &c.ID}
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
	total := run.Last.Sub(run.Started).Milliseconds()
	for _, row := range rows {
		end := row.StartMs
		if row.DurationMs != nil {
			end += *row.DurationMs
		}
		total = max(total, end)
	}
	return map[string]any{"run": runJSON(run), "total_ms": total, "model": "none", "rows": rows, "truncated": truncated}, nil
}
