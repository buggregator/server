package mcp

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
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/modules/sentry"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type correlateInput struct {
	UUID      string   `json:"uuid,omitempty" jsonschema:"Start from this event, of any type"`
	TraceID   string   `json:"trace_id,omitempty" jsonschema:"Start from this trace"`
	RequestID string   `json:"request_id,omitempty" jsonschema:"Start from an id your app puts into its signals (an X-Request-Id header, a log context field, a Sentry tag); found as text in the newest events, transactions and logs. At least 6 characters"`
	At        string   `json:"at,omitempty" jsonschema:"Start from this moment (RFC 3339 or unix seconds) when you have no id"`
	WindowSec *float64 `json:"window_sec,omitempty" jsonschema:"Also take what happened this many seconds before and after (default 5, max 300); 0 = only what is tied by an id"`
	Project   string   `json:"project,omitempty" jsonschema:"Only this project. Without it: items tied by an id come from every project; items matched by time come from the projects of the tied ones plus default (where signals without a project land), or from every project when you start from at or all tied items are in default"`
	Limit     int      `json:"limit,omitempty" jsonschema:"Timeline items to return (default 100, max 300)"`
}

const (
	correlateWindow    = 5.0
	correlateWindowMax = 300.0
	// correlateSpan caps the period the window is put around: a trace that
	// runs for an hour does not pull in an hour of unrelated events.
	correlateSpan = 600.0
	correlateRows = 300
	titleMax      = 300
)

// How an item got on the timeline, strongest first.
const (
	byAnchor  = "anchor"
	byTrace   = "trace"
	byRequest = "request_id"
	byTime    = "time"
)

type correlateItem struct {
	Time       string `json:"time"`
	OffsetMS   int64  `json:"offset_ms"`
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Level      string `json:"level,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	DurationMS *int64 `json:"duration_ms,omitempty"`
	Service    string `json:"service,omitempty"`
	Project    string `json:"project,omitempty"`
	TraceID    string `json:"trace_id,omitempty"`
	MatchedBy  string `json:"matched_by"`

	start, end           float64 // unix seconds
	received             float64 // when the server got a feed event; 0 = unknown
	spanID, parentSpanID string
}

func registerCorrelateTools(server *sdkmcp.Server, db *sql.DB) {
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "debug_correlate",
		Description: "What else happened around one failure, in one call: a timeline of exceptions, failed spans, requests (transactions), logs, HTTP calls, mail, SMS, var-dumps, Ray dumps and profiles. " +
			"Give one of uuid (any event), trace_id, request_id or at. " +
			"matched_by says how sure each item is: trace and request_id items belong to the same request; time items only happened close to it and may be unrelated. Items of another trace are left out (other_traces counts them). " +
			"truncated=true: too much happened and only part was read, failures first; counts are too low and quiet items may be missing; narrow window_sec or project. " +
			"likely_cause is the earliest failure, a starting point and not a verdict. " +
			"Read an item in full by its kind: exception → sentry_event, transaction and span → trace_get with its trace_id, log → logs_list, http → http_get, mail → smtp_get, dump → vardump_get, profile → profiler_top, the rest → event_get.",
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in correlateInput) (*sdkmcp.CallToolResult, any, error) {
		res, err := correlate(ctx, db, in)
		if err != nil {
			return nil, nil, err
		}
		return mcptool.JSON(res), nil, nil
	})
}

// correlation collects the timeline; an item found twice keeps its first,
// stronger match.
type correlation struct {
	db      *sql.DB
	project string
	items   map[string]*correlateItem
	traces  []string
	// center is where a capped read keeps its rows, by the server's clock;
	// 0 = not known. truncated: some read hit its cap.
	center    float64
	truncated bool
}

func (c *correlation) add(it correlateItem, matched string) {
	if _, seen := c.items[it.ID]; seen {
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

func correlate(ctx context.Context, db *sql.DB, in correlateInput) (map[string]any, error) {
	in.RequestID = strings.TrimSpace(in.RequestID)
	given := 0
	for _, v := range []string{in.UUID, in.TraceID, in.RequestID, in.At} {
		if v != "" {
			given++
		}
	}
	if given != 1 {
		return nil, errors.New("give exactly one of uuid, trace_id, request_id or at")
	}
	window := correlateWindow
	if in.WindowSec != nil {
		window = min(max(*in.WindowSec, 0), correlateWindowMax)
	}

	c := &correlation{db: db, project: in.Project, items: map[string]*correlateItem{}}
	anchor, err := c.anchor(ctx, in)
	if err != nil {
		return nil, err
	}
	for _, id := range c.traces {
		if err := c.addTraceItems(ctx, id); err != nil {
			return nil, err
		}
	}
	if len(c.items) == 0 && in.At == "" {
		return nil, fmt.Errorf("nothing stored for %s", in.TraceID+in.RequestID)
	}

	// The period of what is tied together, else the moment itself.
	from, to := math.Inf(1), math.Inf(-1)
	for _, it := range c.items {
		from, to = min(from, it.start), max(to, it.end)
		if it.received > 0 {
			from, to = min(from, it.received), max(to, it.received)
		}
	}
	if anchor == 0 {
		anchor = from
	}
	if to-from > correlateSpan || len(c.items) == 0 {
		// Other signals are timed by the server's clock, so is the period.
		// A long trace usually fails near its end: go around the failure.
		from = anchor
		if c.center > 0 {
			from = c.center
		} else if it := c.failure(); it != nil {
			from = cmp.Or(it.received, it.end)
		}
		to = from
	}
	otherTraces := 0
	if window > 0 {
		if c.center == 0 {
			c.center = from
			if it := c.failure(); it != nil {
				c.center = cmp.Or(it.received, it.end)
			}
		}
		if otherTraces, err = c.addWindow(ctx, from-window, to+window); err != nil {
			return nil, err
		}
	}

	items := make([]*correlateItem, 0, len(c.items))
	for _, it := range c.items {
		it.Time = mcptool.Time(it.start)
		it.OffsetMS = int64(math.Round((it.start - anchor) * 1000))
		items = append(items, it)
	}
	byStart := func(a, b *correlateItem) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.ID, b.ID))
	}
	slices.SortFunc(items, byStart)
	cause := likelyCause(items)
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Kind]++
	}

	// Over the limit, drop what matters least: time matches before tied
	// ones, quiet items before errors, far ones before near ones.
	limit := mcptool.Limit(in.Limit, 100, 300)
	omitted := max(len(items)-limit, 0)
	if omitted > 0 {
		rank := func(it *correlateItem) int {
			switch {
			case it.MatchedBy == byAnchor || it == cause:
				return 0
			case it.MatchedBy != byTime && it.IsError:
				return 1
			case it.MatchedBy != byTime:
				return 2
			case it.IsError:
				return 3
			}
			return 4
		}
		slices.SortStableFunc(items, func(a, b *correlateItem) int {
			return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(math.Abs(a.start-anchor), math.Abs(b.start-anchor)))
		})
		items = items[:limit]
		slices.SortFunc(items, byStart)
	}

	res := map[string]any{
		"anchor_time": mcptool.Time(anchor),
		"trace_ids":   append([]string{}, c.traces...),
		"counts":      counts,
		"timeline":    items,
	}
	if window > 0 {
		res["window"] = map[string]any{"from": mcptool.Time(from - window), "to": mcptool.Time(to + window)}
	}
	if c.truncated {
		res["truncated"] = true
	}
	if omitted > 0 {
		res["omitted"] = omitted
	}
	if otherTraces > 0 {
		res["other_traces"] = otherTraces
	}
	if cause != nil {
		res["likely_cause"] = map[string]any{
			"kind": cause.Kind, "id": cause.ID, "title": cause.Title, "time": cause.Time, "matched_by": cause.MatchedBy,
		}
	}
	return res, nil
}

// anchor finds the start: its items, its traces and its time (0: take the
// earliest item).
func (c *correlation) anchor(ctx context.Context, in correlateInput) (float64, error) {
	switch {
	case in.UUID != "":
		list, err := c.events(ctx, "e.uuid = ?", in.UUID)
		if err != nil {
			return 0, err
		}
		if len(list) == 0 {
			return 0, fmt.Errorf("event not found: %s", in.UUID)
		}
		it := list[0]
		if it.TraceID == "" {
			if it.TraceID, err = sentry.EventTraceID(ctx, c.db, it.ID); err != nil {
				return 0, fmt.Errorf("failed to find the event's trace: %w", err)
			}
		}
		c.addTrace(it.TraceID)
		c.center = it.received
		c.add(it, byAnchor)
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
			c.add(it, byRequest)
		}
		traces, err := sentry.TracesMentioning(ctx, c.db, in.RequestID, c.project)
		if err != nil {
			return 0, fmt.Errorf("failed to search traces: %w", err)
		}
		for _, id := range traces {
			c.addTrace(id)
		}
		if len(c.traces) > 5 {
			c.traces = c.traces[:5]
		}
		return 0, nil
	}
	at, ok := mcptool.ParseTime(in.At)
	if !ok {
		return 0, fmt.Errorf("at: not a time: %q (use RFC 3339 or unix seconds)", in.At)
	}
	c.center = at
	return at, nil
}

func (c *correlation) addTraceItems(ctx context.Context, traceID string) error {
	signals, truncated, err := sentry.TraceSignals(ctx, c.db, traceID, c.project, c.center)
	if err != nil {
		return fmt.Errorf("failed to read trace %s: %w", traceID, err)
	}
	c.truncated = c.truncated || truncated
	var profiles []string
	for _, s := range signals {
		c.add(signalItem(s), byTrace)
		if s.ProfileUUID != "" {
			profiles = append(profiles, s.ProfileUUID)
		}
	}
	list, err := c.events(ctx, "e.uuid IN (SELECT uuid FROM event_facets WHERE key = ? AND value = ?)", event.FacetTrace, traceID)
	if err != nil {
		return err
	}
	for _, id := range profiles {
		more, err := c.events(ctx, "e.uuid = ?", id)
		if err != nil {
			return err
		}
		list = append(list, more...)
	}
	for _, it := range list {
		if it.TraceID == "" {
			it.TraceID = traceID
		}
		c.add(it, byTrace)
	}
	return nil
}

// addWindow adds what happened between from and to. With a trace known,
// items of another trace are some other request: they are only counted.
func (c *correlation) addWindow(ctx context.Context, from, to float64) (others int, err error) {
	projects := c.windowProjects()
	cond, args := "CAST(e.timestamp AS REAL) >= ? AND CAST(e.timestamp AS REAL) <= ?", []any{from, to}
	if len(projects) > 0 {
		cond += " AND e.project IN (?" + strings.Repeat(", ?", len(projects)-1) + ")"
		for _, p := range projects {
			args = append(args, p)
		}
	}
	list, err := c.events(ctx, cond, args...)
	if err != nil {
		return 0, err
	}
	signals, truncated, err := sentry.WindowSignals(ctx, c.db, unixTime(from), unixTime(to), projects, c.center)
	if err != nil {
		return 0, fmt.Errorf("failed to read requests and logs: %w", err)
	}
	c.truncated = c.truncated || truncated
	for _, s := range signals {
		list = append(list, signalItem(s))
	}
	for _, it := range list {
		if _, seen := c.items[it.ID]; !seen && len(c.traces) > 0 && it.TraceID != "" && !slices.Contains(c.traces, it.TraceID) {
			others++
			continue
		}
		c.add(it, byTime)
	}
	return others, nil
}

// windowProjects are the projects of the tied items plus default, where
// signals without a project land (most mail and dumps). Tied items only in
// default say nothing about the project: then every project counts (nil).
func (c *correlation) windowProjects() []string {
	if c.project != "" {
		return []string{c.project}
	}
	out := []string{"default"}
	for _, it := range c.items {
		if it.Project != "" && !slices.Contains(out, it.Project) {
			out = append(out, it.Project)
		}
	}
	if len(out) == 1 {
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

// events reads feed events as items, at most correlateRows: the failures
// first, then those nearest c.center (see nearestFirst in modules/sentry). A payload over 1 MB (a big profile)
// is not loaded: the item then has no title.
func (c *correlation) events(ctx context.Context, cond string, args ...any) ([]correlateItem, error) {
	query := `SELECT e.uuid, e.type, CASE WHEN length(e.payload) <= 1048576 THEN e.payload ELSE '' END,
			CAST(e.timestamp AS REAL), COALESCE(e.project, ''),
			COALESCE((SELECT value FROM event_facets f WHERE f.uuid = e.uuid AND f.key = '` + event.FacetTrace + `' LIMIT 1), '')
		FROM events e WHERE ` + cond
	if c.project != "" {
		query += " AND e.project = ?"
		args = append(args, c.project)
	}
	near := "abs(CAST(e.timestamp AS REAL) - ?)"
	if c.center == 0 {
		near = "e.timestamp * CASE WHEN " + failedEventSQL + " THEN 1 ELSE -1 END + ?"
	}
	rows, err := c.db.QueryContext(ctx, query+" ORDER BY ("+failedEventSQL+") DESC, "+near+" LIMIT ?",
		append(args, c.center, correlateRows+1)...)
	if err != nil {
		return nil, fmt.Errorf("failed to read events: %w", err)
	}
	defer rows.Close()
	var out []correlateItem
	for rows.Next() {
		if len(out) == correlateRows {
			c.truncated = true
			break
		}
		var it correlateItem
		var typ, payload string
		if err := rows.Scan(&it.ID, &typ, &payload, &it.start, &it.Project, &it.TraceID); err != nil {
			return nil, err
		}
		it.end, it.received = it.start, it.start
		describeEvent(&it, typ, []byte(payload))
		out = append(out, it)
	}
	return out, rows.Err()
}

func signalItem(s sentry.Signal) correlateItem {
	return correlateItem{
		Kind: s.Kind, ID: s.ID, Title: s.Title, Level: s.Level, IsError: s.IsError, DurationMS: s.DurationMS,
		Service: s.Service, Project: s.Project, TraceID: s.TraceID,
		start: float64(s.Start.UnixMicro()) / 1e6, end: float64(s.End.UnixMicro()) / 1e6,
		spanID: s.SpanID, parentSpanID: s.ParentSpanID,
	}
}

// failure is the likely cause among the items found so far.
func (c *correlation) failure() *correlateItem {
	items := slices.SortedFunc(maps.Values(c.items), func(a, b *correlateItem) int { return cmp.Compare(a.ID, b.ID) })
	return likelyCause(items)
}

func unixTime(ts float64) time.Time { return time.UnixMicro(int64(ts * 1e6)).UTC() }

// likelyCause is the earliest failure among the strongest matches: an
// exception or a failed span; without one, a failed HTTP call, mail or
// request; then an error log. A span that failed because its child failed is
// no cause. items are sorted by start.
func likelyCause(items []*correlateItem) *correlateItem {
	failedParents := map[string]bool{}
	for _, it := range items {
		if it.Kind == sentry.SignalSpan && it.parentSpanID != "" {
			failedParents[it.TraceID+it.parentSpanID] = true
		}
	}
	rank := func(it *correlateItem) int {
		r := 2
		switch it.Kind {
		case sentry.SignalException:
			r = 0
		case sentry.SignalSpan:
			if r = 0; failedParents[it.TraceID+it.spanID] {
				r = 1
			}
		case sentry.SignalLog:
			r = 3
		}
		if it.MatchedBy == byTime {
			r += 4
		}
		return r
	}
	var best *correlateItem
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
func describeEvent(it *correlateItem, typ string, payload []byte) {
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
			App string `json:"app_name"`
		}
		_ = json.Unmarshal(payload, &p)
		it.Title = p.App
	default:
		var p map[string]any
		_ = json.Unmarshal(payload, &p)
		it.Title = cmp.Or(event.ScalarString(p["title"]), event.ScalarString(p["name"]))
	}
}
