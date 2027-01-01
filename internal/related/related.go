// Package related finds what else happened around one event or one trace:
// exceptions, requests, logs, calls, mail, dumps. GET /api/related and the MCP
// tool debug_correlate share it.
package related

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/modules/sentry"
)

// Period is a stretch of time, in unix seconds.
type Period = sentry.Period

// Input says where to start (exactly one of UUID, TraceID, RequestID, At and
// Periods) and how far to look.
type Input struct {
	UUID, TraceID, RequestID string
	At                       string // RFC 3339 or unix seconds
	// Only, with TraceID, are the items to read (Item.ID), as picked from
	// ReadTrace: the limits count these alone.
	Only []string
	// Periods takes all that happened in them, by time only: there is no window
	// around. Sorted, apart from each other.
	Periods   []Period
	WindowSec *float64 // nil = DefaultWindow, 0 = only what an id ties
	Project   string   // "" = every project
	Limit     int
	// TiedProjectsOnly keeps time matches to the projects of the tied items.
	// Without it default is read too, where signals without a project land,
	// and every project when the tied items are only there.
	TiedProjectsOnly bool
	// AroundParts looks for time matches around the start and the end of each
	// tied item, not over the whole period from the first to the last, and
	// leaves out those that name another machine than the tied items do.
	AroundParts bool
}

// Result is the timeline, sorted by start.
type Result struct {
	AnchorTime  string
	TraceIDs    []string
	From, To    string // the window; "" when only ids were followed
	Items       []*Item
	Tied, Near  map[string]int // items by kind before the limit: by an id, only by time
	Cause       *Item          // the likely cause; nil without a failure
	Truncated   bool           // a read hit its cap
	Omitted     int            // items left out by the limit
	OtherTraces int            // items in the window that belong to other traces
	OtherHosts  int            // AroundParts: items in the window from other machines
}

// ErrNotFound: nothing is stored for the start that was asked.
var ErrNotFound = errors.New("not found")

const (
	DefaultWindow = 5.0 // seconds
	MaxWindow     = 300.0
	// DefaultLimit and MaxLimit bound the items of one answer.
	DefaultLimit = 100
	MaxLimit     = 300
	// maxSpan caps the period the window is put around: a trace that
	// runs for an hour does not pull in an hour of unrelated events.
	maxSpan = 600.0
	// maxPeriods caps the periods of AroundParts: each is a condition of
	// every read.
	maxPeriods = 100
	maxRows    = 300
	titleMax   = 300
)

// How an item got on the timeline, strongest first.
const (
	ByAnchor  = "anchor"
	ByTrace   = "trace"
	ByRequest = "request_id"
	ByTime    = "time"
)

// Item is one thing that happened.
type Item struct {
	Time       string `json:"time"`
	OffsetMS   int64  `json:"offset_ms"`
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Level      string `json:"level,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	DurationMS *int64 `json:"duration_ms,omitempty"`
	Service    string `json:"service,omitempty"`
	Host       string `json:"host,omitempty"` // the machine it came from, when it says so
	Project    string `json:"project,omitempty"`
	TraceID    string `json:"trace_id,omitempty"`
	MatchedBy  string `json:"matched_by"`
	// Type is the event type of a feed event (ID is its uuid); "" for a row
	// of traces or logs.
	Type string `json:"-"`
	// Status is that of the answer to an HTTP call, 0 when there is none.
	Status int `json:"-"`
	// SpanID is the span itself, or the one an exception or a log is of. A
	// transaction has only the parent here: see sentry.TraceSpans.
	SpanID       string `json:"-"`
	ParentSpanID string `json:"-"`

	start, end float64 // unix seconds
	received   float64 // when the server got a feed event; 0 = unknown
}

// Start is when it happened, in unix seconds.
func (it *Item) Start() float64 { return it.start }

// Brief names the item without its details, for likely_cause.
func (it *Item) Brief() map[string]any {
	return map[string]any{
		"kind": it.Kind, "id": it.ID, "title": it.Title, "time": it.Time, "matched_by": it.MatchedBy,
	}
}

// correlation collects the timeline; an item found twice keeps its first,
// stronger match.
type correlation struct {
	db      *sql.DB
	project string
	// tiedProjectsOnly: see Input.
	tiedProjectsOnly bool
	only             []string // see Input
	// sentry: the Sentry tables are there (sentry.HasSignals). Without them
	// only the feed is read.
	sentry bool
	items  map[string]*Item
	traces []string
	// center is where a capped read keeps its rows, by the server's clock;
	// 0 = not known. truncated: some read hit its cap.
	center    float64
	truncated bool
}

func (c *correlation) add(it Item, matched string) {
	if old, seen := c.items[it.ID]; seen {
		// An exception read from its table is a feed event as well.
		old.Type, old.Host = cmp.Or(old.Type, it.Type), cmp.Or(old.Host, it.Host)
		return
	}
	it.MatchedBy = matched
	it.Title = mcptool.Line(it.Title, titleMax)
	c.items[it.ID] = &it
}

func (c *correlation) addTrace(id string) {
	if id != "" && !slices.Contains(c.traces, id) {
		c.traces = append(c.traces, id)
	}
}

// Find reads the timeline around the start that in names.
func Find(ctx context.Context, db *sql.DB, in Input) (*Result, error) {
	in.RequestID = strings.TrimSpace(in.RequestID)
	given := 0
	for _, v := range []string{in.UUID, in.TraceID, in.RequestID, in.At} {
		if v != "" {
			given++
		}
	}
	if len(in.Periods) > 0 {
		given++
	}
	if given != 1 {
		return nil, errors.New("give exactly one of uuid, trace_id, request_id or at")
	}
	window := DefaultWindow
	if in.WindowSec != nil {
		window = min(max(*in.WindowSec, 0), MaxWindow)
	}

	c := &correlation{db: db, project: in.Project, tiedProjectsOnly: in.TiedProjectsOnly, only: in.Only, items: map[string]*Item{}}
	var err error
	if c.sentry, err = sentry.HasSignals(ctx, db); err != nil {
		return nil, fmt.Errorf("failed to look for the Sentry tables: %w", err)
	}
	anchor, err := c.anchor(ctx, in)
	if err != nil {
		return nil, err
	}
	for _, id := range c.traces {
		if err := c.addTraceItems(ctx, id); err != nil {
			return nil, err
		}
	}
	if len(c.items) == 0 && in.At == "" && len(in.Periods) == 0 {
		return nil, fmt.Errorf("%w: nothing stored for %s", ErrNotFound, in.TraceID+in.RequestID)
	}

	// The period of what is tied together, else the moment itself.
	var moments []float64
	for _, it := range c.items {
		moments = append(moments, it.start, it.end)
		if it.received > 0 {
			moments = append(moments, it.received)
		}
	}
	from, to := math.Inf(1), math.Inf(-1)
	for _, m := range moments {
		from, to = min(from, m), max(to, m)
	}
	if anchor == 0 {
		anchor = from
	}
	if to-from > maxSpan || len(c.items) == 0 {
		// Other signals are timed by the server's clock, so is the period.
		// A long trace usually fails near its end: go around the failure.
		from = anchor
		if c.center > 0 {
			from = c.center
		} else if it := c.failure(); it != nil {
			from = cmp.Or(it.received, it.end)
		}
		to, moments = from, []float64{from}
	}
	otherTraces, otherHosts := 0, 0
	if n := len(in.Periods); n > 0 {
		window, from, to = 0, in.Periods[0].From, in.Periods[n-1].To
		if otherTraces, otherHosts, err = c.addWindow(ctx, in.Periods, nil); err != nil {
			return nil, err
		}
	}
	if window > 0 {
		if c.center == 0 {
			c.center = from
			if it := c.failure(); it != nil {
				c.center = cmp.Or(it.received, it.end)
			}
		}
		periods := []sentry.Period{{From: from - window, To: to + window}}
		var hosts []string
		if in.AroundParts {
			periods, hosts = around(moments, window), c.hosts()
		}
		if otherTraces, otherHosts, err = c.addWindow(ctx, periods, hosts); err != nil {
			return nil, err
		}
	}

	items := make([]*Item, 0, len(c.items))
	for _, it := range c.items {
		it.Time = mcptool.Time(it.start)
		it.OffsetMS = int64(math.Round((it.start - anchor) * 1000))
		items = append(items, it)
	}
	byStart := func(a, b *Item) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.ID, b.ID))
	}
	slices.SortFunc(items, byStart)
	cause := likelyCause(items)
	tied, near := map[string]int{}, map[string]int{}
	for _, it := range items {
		if it.MatchedBy == ByTime {
			near[it.Kind]++
		} else {
			tied[it.Kind]++
		}
	}

	// Over the limit, drop what matters least: time matches before tied
	// ones, quiet items before errors, far ones before near ones.
	limit := mcptool.Limit(in.Limit, DefaultLimit, MaxLimit)
	omitted := max(len(items)-limit, 0)
	if omitted > 0 {
		rank := func(it *Item) int {
			switch {
			case it.MatchedBy == ByAnchor || it == cause:
				return 0
			case it.MatchedBy != ByTime && it.IsError:
				return 1
			case it.MatchedBy != ByTime:
				return 2
			case it.IsError:
				return 3
			}
			return 4
		}
		slices.SortStableFunc(items, func(a, b *Item) int {
			return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(math.Abs(a.start-anchor), math.Abs(b.start-anchor)))
		})
		items = items[:limit]
		slices.SortFunc(items, byStart)
	}

	res := &Result{
		AnchorTime: mcptool.Time(anchor), TraceIDs: append([]string{}, c.traces...),
		Items: items, Tied: tied, Near: near, Cause: cause,
		Truncated: c.truncated, Omitted: omitted, OtherTraces: otherTraces, OtherHosts: otherHosts,
	}
	if window > 0 || len(in.Periods) > 0 {
		res.From, res.To = mcptool.Time(from-window), mcptool.Time(to+window)
	}
	return res, nil
}

// anchor finds the start: its items, its traces and its time (0: take the
// earliest item).
func (c *correlation) anchor(ctx context.Context, in Input) (float64, error) {
	switch {
	case in.UUID != "":
		list, err := c.events(ctx, "e.uuid = ?", in.UUID)
		if err != nil {
			return 0, err
		}
		if len(list) == 0 {
			return 0, fmt.Errorf("event %w: %s", ErrNotFound, in.UUID)
		}
		it := list[0]
		if it.TraceID == "" && (it.Type == "sentry" || it.Type == "profiler") {
			if it.TraceID, err = sentry.EventTraceID(ctx, c.db, it.ID, c.sentry); err != nil {
				return 0, fmt.Errorf("failed to find the event's trace: %w", err)
			}
		}
		c.addTrace(it.TraceID)
		c.center = it.received
		c.add(it, ByAnchor)
		return it.start, nil

	case in.TraceID != "":
		c.addTrace(event.NormalizeFacetValue(event.FacetTrace, in.TraceID))
		return 0, nil

	case in.RequestID != "":
		if len(in.RequestID) < 6 {
			return 0, errors.New("request_id is too short to search for: at least 6 characters")
		}
		cond, args := "e.uuid IN (SELECT uuid FROM (SELECT uuid, payload FROM events", []any{}
		if c.project != "" {
			cond += " WHERE project = ?"
			args = append(args, c.project)
		}
		cond += " ORDER BY timestamp DESC LIMIT 5000) WHERE instr(payload, ?) > 0)"
		list, err := c.events(ctx, cond, append(args, in.RequestID)...)
		if err != nil {
			return 0, err
		}
		for _, it := range list {
			c.addTrace(it.TraceID)
			c.add(it, ByRequest)
		}
		var traces []string
		if c.sentry {
			if traces, err = sentry.TracesMentioning(ctx, c.db, in.RequestID, c.project); err != nil {
				return 0, fmt.Errorf("failed to search traces: %w", err)
			}
		}
		for _, id := range traces {
			c.addTrace(id)
		}
		if len(c.traces) > 5 {
			c.traces = c.traces[:5]
		}
		return 0, nil
	}
	if len(in.Periods) > 0 {
		return in.Periods[0].From, nil
	}
	at, ok := mcptool.ParseTime(in.At)
	if !ok {
		return 0, fmt.Errorf("at: not a time: %q (use RFC 3339 or unix seconds)", in.At)
	}
	c.center = at
	return at, nil
}

func (c *correlation) addTraceItems(ctx context.Context, traceID string) error {
	cond, args := feedOfTrace(traceID, c.sentry)
	if c.only != nil {
		list, err := json.Marshal(c.only)
		if err != nil {
			return err
		}
		cond, args = "SELECT value FROM json_each(?)", []any{string(list)}
	}
	if c.sentry {
		signals, truncated, err := sentry.TraceSignals(ctx, c.db, traceID, c.project, c.center, c.only)
		if err != nil {
			return fmt.Errorf("failed to read trace %s: %w", traceID, err)
		}
		c.truncated = c.truncated || truncated
		for _, s := range signals {
			c.add(signalItem(s), ByTrace)
		}
	}
	// Feed events: those that carry the id, the trace's exceptions (already
	// here from their table, this tells which are in the feed) and profiles.
	list, err := c.events(ctx, "e.uuid IN ("+cond+")", args...)
	if err != nil {
		return err
	}
	for _, it := range list {
		if it.TraceID == "" {
			it.TraceID = traceID
		}
		c.add(it, ByTrace)
	}
	return nil
}

// feedOfTrace selects the uuids of a trace's feed events.
func feedOfTrace(traceID string, hasSentry bool) (string, []any) {
	query, args := "SELECT uuid FROM event_facets WHERE key = ? AND value = ?", []any{event.FacetTrace, traceID}
	if hasSentry {
		query += ` UNION SELECT event_id FROM sentry_error_events WHERE trace_id = ?
			UNION SELECT profile_uuid FROM sentry_transactions WHERE trace_id = ? AND profile_uuid IS NOT NULL`
		args = append(args, traceID, traceID)
	}
	return query, args
}

// around returns the periods of window seconds around each moment, those that
// meet joined into one. With more than maxPeriods, neighbours a few seconds
// apart are joined too.
func around(moments []float64, window float64) []sentry.Period {
	slices.Sort(moments)
	join := func(gap float64) (out []sentry.Period) {
		for _, m := range moments {
			if n := len(out); n > 0 && m-window <= out[n-1].To+gap {
				out[n-1].To = m + window
				continue
			}
			out = append(out, sentry.Period{From: m - window, To: m + window})
		}
		return out
	}
	if out := join(0); len(out) <= maxPeriods {
		return out
	}
	return join(maxSpan / (maxPeriods - 1))
}

// hosts are the machines the items found so far came from.
func (c *correlation) hosts() (out []string) {
	for _, it := range c.items {
		if it.Host != "" && !slices.Contains(out, it.Host) {
			out = append(out, it.Host)
		}
	}
	return out
}

// addWindow adds what happened in periods (sorted, apart from each other).
// With a trace known, items of another trace are some other request: they are
// only counted. So are, with hosts given, the items of another machine.
func (c *correlation) addWindow(ctx context.Context, periods []sentry.Period, hosts []string) (otherTraces, otherHosts int, err error) {
	projects := c.windowProjects()
	cond, args := "CAST(e.timestamp AS REAL) >= ? AND CAST(e.timestamp AS REAL) <= ?", []any{periods[0].From, periods[len(periods)-1].To}
	if len(periods) > 1 {
		// The unary + leaves the index on time to the bounds above.
		cond += " AND (" + strings.Repeat("+CAST(e.timestamp AS REAL) BETWEEN ? AND ? OR ", len(periods)-1) + "+CAST(e.timestamp AS REAL) BETWEEN ? AND ?)"
		for _, p := range periods {
			args = append(args, p.From, p.To)
		}
	}
	if len(projects) > 0 {
		cond += " AND +e.project IN (?" + strings.Repeat(", ?", len(projects)-1) + ")"
		for _, p := range projects {
			args = append(args, p)
		}
	}
	list, err := c.events(ctx, cond, args...)
	if err != nil {
		return 0, 0, err
	}
	if c.sentry {
		signals, truncated, err := sentry.WindowSignals(ctx, c.db, periods, projects, c.center)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to read requests and logs: %w", err)
		}
		c.truncated = c.truncated || truncated
		for _, s := range signals {
			list = append(list, signalItem(s))
		}
	}
	for _, it := range list {
		if _, seen := c.items[it.ID]; !seen {
			if len(c.traces) > 0 && it.TraceID != "" && !slices.Contains(c.traces, it.TraceID) {
				otherTraces++
				continue
			}
			if len(hosts) > 0 && it.Host != "" && !slices.Contains(hosts, it.Host) {
				otherHosts++
				continue
			}
		}
		c.add(it, ByTime)
	}
	return otherTraces, otherHosts, nil
}

// windowProjects are the projects of the tied items plus default, where
// signals without a project land (most mail and dumps). Tied items only in
// default say nothing about the project: then every project counts (nil).
func (c *correlation) windowProjects() []string {
	if c.project != "" {
		return []string{c.project}
	}
	var out []string
	if !c.tiedProjectsOnly || len(c.items) == 0 {
		out = []string{"default"}
	}
	for _, it := range c.items {
		if (it.Project != "" || c.tiedProjectsOnly) && !slices.Contains(out, it.Project) {
			out = append(out, it.Project)
		}
	}
	if len(out) == 1 && !c.tiedProjectsOnly {
		return nil
	}
	return out
}

// failedEventSQL is describeEvent's error mark in SQL, so a capped read
// keeps the failures.
const failedEventSQL = `CASE WHEN NOT json_valid(e.payload) THEN 0
	WHEN e.type = 'sentry' THEN COALESCE(NULLIF(json_extract(e.payload, '$.level'), ''), 'error') IN ('error', 'fatal')
	WHEN e.type = 'monolog' THEN COALESCE(lower(json_extract(e.payload, '$.level_name')) IN ('error', 'critical', 'alert', 'emergency'), 0)
	WHEN e.type = 'http-dump' THEN COALESCE(json_extract(e.payload, '$.error'), '') <> ''
		OR COALESCE(NULLIF(json_extract(e.payload, '$.response.status_code'), 0), json_extract(e.payload, '$.mock.status'), 0) >= 500
	WHEN e.type = 'smtp' THEN json_type(e.payload, '$.rejected') IS NOT NULL
	ELSE 0 END`

// events reads feed events as items, at most maxRows: the failures
// first, then those nearest c.center (see nearestFirst in modules/sentry). A payload over 1 MB (a big profile)
// is not loaded: the item then has no title. The unary + keeps the index on
// project out: every caller narrows better, by uuid or by time. The host facet
// of an HTTP call and of a dump is the host of a URL, not a machine.
func (c *correlation) events(ctx context.Context, cond string, args ...any) ([]Item, error) {
	query := `SELECT e.uuid, e.type, CASE WHEN length(e.payload) <= 1048576 THEN e.payload ELSE '' END,
			CAST(e.timestamp AS REAL), COALESCE(e.project, ''),
			COALESCE((SELECT value FROM event_facets f WHERE f.uuid = e.uuid AND f.key = '` + event.FacetTrace + `' LIMIT 1), ''),
			CASE WHEN e.type IN ('http-dump', 'var-dump') THEN '' ELSE
				COALESCE((SELECT value FROM event_facets f WHERE f.uuid = e.uuid AND f.key = '` + event.FacetHost + `' LIMIT 1), '') END
		FROM events e WHERE ` + cond
	if c.project != "" {
		query += " AND +e.project = ?"
		args = append(args, c.project)
	}
	near := "abs(CAST(e.timestamp AS REAL) - ?)"
	if c.center == 0 {
		near = "e.timestamp * CASE WHEN " + failedEventSQL + " THEN 1 ELSE -1 END + ?"
	}
	rows, err := c.db.QueryContext(ctx, query+" ORDER BY ("+failedEventSQL+") DESC, "+near+" LIMIT ?",
		append(args, c.center, maxRows+1)...)
	if err != nil {
		return nil, fmt.Errorf("failed to read events: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		if len(out) == maxRows {
			c.truncated = true
			break
		}
		var it Item
		var typ, payload string
		if err := rows.Scan(&it.ID, &typ, &payload, &it.start, &it.Project, &it.TraceID, &it.Host); err != nil {
			return nil, err
		}
		it.Type, it.end, it.received = typ, it.start, it.start
		describeEvent(&it, typ, []byte(payload))
		out = append(out, it)
	}
	return out, rows.Err()
}

func signalItem(s sentry.Signal) Item {
	return Item{
		Kind: s.Kind, ID: s.ID, Title: s.Title, Level: s.Level, IsError: s.IsError, DurationMS: s.DurationMS,
		Service: s.Service, Host: s.Host, Project: s.Project, TraceID: s.TraceID,
		start: float64(s.Start.UnixMicro()) / 1e6, end: float64(s.End.UnixMicro()) / 1e6,
		SpanID: s.SpanID, ParentSpanID: s.ParentSpanID,
	}
}

// failure is the likely cause among the items found so far.
func (c *correlation) failure() *Item {
	items := slices.SortedFunc(maps.Values(c.items), func(a, b *Item) int { return cmp.Compare(a.ID, b.ID) })
	return likelyCause(items)
}

// likelyCause is the earliest failure among the strongest matches: an
// exception or a failed span; without one, a failed HTTP call, mail or
// request; then an error log. A span that failed because its child failed is
// no cause. items are sorted by start.
func likelyCause(items []*Item) *Item {
	failedParents := map[string]bool{}
	for _, it := range items {
		if it.Kind == sentry.SignalSpan && it.ParentSpanID != "" {
			failedParents[it.TraceID+it.ParentSpanID] = true
		}
	}
	rank := func(it *Item) int {
		r := 2
		switch it.Kind {
		case sentry.SignalException:
			r = 0
		case sentry.SignalSpan:
			if r = 0; failedParents[it.TraceID+it.SpanID] {
				r = 1
			}
		case sentry.SignalLog:
			r = 3
		}
		if it.MatchedBy == ByTime {
			r += 4
		}
		return r
	}
	var best *Item
	for _, it := range items {
		if !it.IsError {
			continue
		}
		// By end: a call fails when it ends, not when it starts.
		if best == nil || cmp.Or(cmp.Compare(rank(it), rank(best)), cmp.Compare(it.end, best.end)) < 0 {
			best = it
		}
	}
	return best
}

// describeEvent fills an item's kind, title and error mark from the event's
// payload; a type it does not know keeps its name as the kind.
func describeEvent(it *Item, typ string, payload []byte) {
	it.Kind = typ
	switch typ {
	case "sentry":
		it.Kind = sentry.SignalException
		var p struct {
			Level     string          `json:"level"`
			Timestamp any             `json:"timestamp"`
			Message   json.RawMessage `json:"message"`
			Exception struct {
				Values []struct{ Type, Value string } `json:"values"`
			} `json:"exception"`
			Contexts struct {
				Trace struct {
					TraceID string `json:"trace_id"`
				} `json:"trace"`
			} `json:"contexts"`
		}
		_ = json.Unmarshal(payload, &p)
		// When it was thrown, by the app's clock; it is received later.
		if ts, ok := mcptool.ParseTime(event.ScalarString(p.Timestamp)); ok {
			it.start, it.end = ts, ts
		}
		it.Level = cmp.Or(p.Level, "error")
		it.IsError = it.Level == "error" || it.Level == "fatal"
		it.TraceID = cmp.Or(it.TraceID, p.Contexts.Trace.TraceID)
		if n := len(p.Exception.Values); n > 0 {
			it.Title = p.Exception.Values[n-1].Type + ": " + p.Exception.Values[n-1].Value
		} else if json.Unmarshal(p.Message, &it.Title) != nil {
			m := event.Object(p.Message)
			it.Title = cmp.Or(event.ScalarString(m["formatted"]), event.ScalarString(m["message"]))
		}
	case "monolog":
		it.Kind = sentry.SignalLog
		var p struct {
			Message   string `json:"message"`
			Channel   string `json:"channel"`
			LevelName string `json:"level_name"`
		}
		_ = json.Unmarshal(payload, &p)
		it.Title, it.Level = p.Message, strings.ToLower(p.LevelName)
		if p.Channel != "" {
			it.Title = "[" + p.Channel + "] " + it.Title
		}
		it.IsError = slices.Contains([]string{"error", "critical", "alert", "emergency"}, it.Level)
	case "http-dump":
		it.Kind = "http"
		var p struct {
			Host     string   `json:"host"`
			Error    string   `json:"error"`
			Duration *float64 `json:"duration_ms"`
			Request  struct{ Method, URI string }
			Response struct {
				Status int `json:"status_code"`
			} `json:"response"`
			Mock struct {
				Status int `json:"status"`
			} `json:"mock"`
		}
		_ = json.Unmarshal(payload, &p)
		it.Title = p.Request.Method + " " + p.Host + "/" + strings.TrimLeft(p.Request.URI, "/")
		if status := cmp.Or(p.Response.Status, p.Mock.Status); status > 0 {
			it.Title += fmt.Sprintf(" → %d", status)
			it.Status = status
			it.IsError = status >= 500
		}
		if p.Error != "" {
			it.Title += " → " + p.Error
			it.IsError = true
		}
		if p.Duration != nil {
			ms := int64(math.Round(*p.Duration))
			it.DurationMS = &ms
		}
	case "smtp":
		it.Kind = "mail"
		var p struct {
			Subject string                   `json:"subject"`
			To      []struct{ Email string } `json:"to"`
			Reject  json.RawMessage          `json:"rejected"`
		}
		_ = json.Unmarshal(payload, &p)
		to := make([]string, len(p.To))
		for i, a := range p.To {
			to[i] = a.Email
		}
		it.Title, it.IsError = p.Subject+" → "+strings.Join(to, ", "), len(p.Reject) > 0
	case "sms":
		var p struct{ To, Message string }
		_ = json.Unmarshal(payload, &p)
		it.Title = p.To + ": " + p.Message
	case "var-dump":
		it.Kind = "dump"
		var p struct {
			Payload struct{ Type, Value, Label string } `json:"payload"`
		}
		_ = json.Unmarshal(payload, &p)
		it.Title = mcptool.PlainText(p.Payload.Value, "")
		if p.Payload.Label != "" {
			it.Title = p.Payload.Label + ": " + it.Title
		}
	case "ray":
		var p struct {
			Payloads []struct {
				Type    string `json:"type"`
				Content struct {
					Values []any `json:"values"`
				} `json:"content"`
			} `json:"payloads"`
		}
		_ = json.Unmarshal(payload, &p)
		for i, pl := range p.Payloads {
			if i > 0 {
				it.Title += ", "
			}
			it.Title += pl.Type
			for _, v := range pl.Content.Values {
				if s := event.ScalarString(v); s != "" {
					it.Title += " " + mcptool.PlainText(s, "")
				}
			}
		}
	case "profiler":
		it.Kind = "profile"
		var p struct {
			App     string `json:"app_name"`
			TraceID string `json:"trace_id"`
		}
		_ = json.Unmarshal(payload, &p)
		it.Title, it.TraceID = p.App, cmp.Or(it.TraceID, p.TraceID)
	default:
		var p map[string]any
		_ = json.Unmarshal(payload, &p)
		it.Title = cmp.Or(event.ScalarString(p["title"]), event.ScalarString(p["name"]))
	}
}
