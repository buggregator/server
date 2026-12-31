package sentry

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/waitapi"
)

const (
	findTracesDefault = 20
	findTracesMax     = 100
)

// traceFindParams are the arguments of Buggregator Trap's MCP tool traces_list
// that choose traces.
var (
	traceFindParams = []string{"trace_id", "project", "source", "has_errors", "n_plus_one", "service", "name", "min_duration_ms", "spans",
		"min_spans", "has_root", "from", "to", "search", "regex"}
	traceFindLists = []string{"trace_id", "project", "service"} // any of the values
)

// traceFind are the conditions of a request on the traces. All must hold.
type traceFind struct {
	traceIDs, projects  []string
	source              string
	hasErrors, nPlusOne bool
	hasRoot             *bool
	services            []*regexp.Regexp
	name                *regexp.Regexp
	minDurationMS       *float64
	minSpans            int
	spans               []spanCondition
	from, to            *int64 // of the last change, unix microseconds
	search              *eventmatch.Text
}

func parseTraceFind(q url.Values, now time.Time) (*traceFind, error) {
	if err := waitapi.CheckOnce(q, traceFindLists...); err != nil {
		return nil, err
	}
	f := &traceFind{projects: q["project"], source: q.Get("source")}
	for _, id := range q["trace_id"] {
		f.traceIDs = append(f.traceIDs, id, strings.ToLower(id), strings.ToUpper(id))
	}
	if q.Has("source") && f.source != sourceSentry && f.source != sourceOTel {
		return nil, errors.New("source: sentry or otel")
	}
	var regex bool
	for name, to := range map[string]*bool{"has_errors": &f.hasErrors, "n_plus_one": &f.nPlusOne, "regex": &regex, "has_root": nil} {
		if !q.Has(name) {
			continue
		}
		var v bool
		switch q.Get(name) {
		case "true", "1":
			v = true
		case "false", "0":
		default:
			return nil, fmt.Errorf("%s: true or false", name)
		}
		if to == nil {
			f.hasRoot = &v
		} else {
			*to = v
		}
	}
	for _, v := range q["service"] {
		re, err := eventmatch.Wildcard(v)
		if err != nil {
			return nil, fmt.Errorf("service: %w", err)
		}
		f.services = append(f.services, re)
	}
	var err error
	if q.Has("name") {
		if f.name, err = eventmatch.Wildcard(q.Get("name")); err != nil {
			return nil, fmt.Errorf("name: %w", err)
		}
	}
	if q.Has("min_duration_ms") {
		n, err := strconv.ParseFloat(q.Get("min_duration_ms"), 64)
		if err != nil || !(n >= 0) || math.IsInf(n, 0) {
			return nil, errors.New("min_duration_ms: milliseconds, a number from 0")
		}
		f.minDurationMS = &n
	}
	if q.Has("min_spans") {
		if f.minSpans, err = strconv.Atoi(q.Get("min_spans")); err != nil || f.minSpans < 1 {
			return nil, errors.New("min_spans: a whole number from 1")
		}
	}
	if q.Has("spans") {
		if f.spans, err = parseSpanConditions(q.Get("spans")); err != nil {
			return nil, err
		}
	}
	for name, to := range map[string]**int64{"from": &f.from, "to": &f.to} {
		if q.Has(name) {
			at, ok := changeTime(q.Get(name), now, name == "to")
			if !ok {
				return nil, fmt.Errorf("%s: unix seconds, an ISO 8601 time or a duration back from now, as 5m", name)
			}
			*to = &at
		}
	}
	if f.from != nil && f.to != nil && *f.from > *f.to {
		return nil, errors.New("from: later than to")
	}
	switch {
	case regex && !q.Has("search"):
		return nil, errors.New("regex: there is no search to read as a regular expression")
	case regex:
		if f.search, err = eventmatch.Pattern(q.Get("search")); err != nil {
			return nil, fmt.Errorf("search: %s", strings.TrimPrefix(err.Error(), "match: "))
		}
	case q.Has("search"):
		if f.search, err = eventmatch.ParseText(url.Values{"search": q["search"]}); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// changeTime reads a bound of the time of the last change, in unix
// microseconds. A date alone is the start of its day, the end of it with end.
func changeTime(v string, now time.Time, end bool) (int64, bool) {
	v = event.CursorTime(strings.TrimSpace(v))
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return int64(math.Round(f * 1e6)), f >= 0 && f < 253402300800
	}
	for _, form := range []struct {
		layout string
		span   time.Duration
	}{
		{"2006-01-02", 24 * time.Hour}, {"2006-01-02T15:04", time.Minute}, {"2006-01-02T15:04Z07:00", time.Minute},
		{"2006-01-02T15:04:05", time.Second}, {time.RFC3339, time.Second},
	} {
		t, err := time.Parse(form.layout, v)
		if err != nil {
			continue
		}
		if end {
			span := form.span
			if _, fraction, ok := strings.Cut(v, "."); ok { // its last digit is the unit
				digits := len(fraction) - len(strings.TrimLeft(fraction, "0123456789"))
				span = max(time.Microsecond, time.Duration(math.Pow10(9-min(digits, 9))))
			}
			t = t.Add(span - time.Microsecond)
		}
		return t.UnixMicro(), true
	}
	if weeks, ok := strings.CutSuffix(v, "w"); ok {
		if n, err := strconv.ParseFloat(weeks, 64); err == nil && n > 0 && n <= 5200 {
			return now.Add(-time.Duration(n * float64(7*24*time.Hour))).UnixMicro(), true
		}
	}
	if d, err := httpserver.ParseWindow(v); err == nil && d > 0 {
		return now.Add(-d).UnixMicro(), true
	}
	return 0, false
}

// valueCheck is one expected value: a text for the whole value in any case,
// with * for any characters, or a number.
type valueCheck func(value any) bool

func parseValueCheck(v any) (valueCheck, bool) {
	switch v := v.(type) {
	case float64:
		return func(value any) bool {
			switch value := value.(type) {
			case float64:
				return value == v
			case string:
				f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				return err == nil && f == v
			}
			return false
		}, true
	case string:
		if v == "" {
			return nil, false
		}
		re, err := eventmatch.Wildcard(v)
		return func(value any) bool {
			switch value.(type) {
			case string, float64, bool:
				return re.MatchString(event.ScalarString(value))
			}
			return false
		}, err == nil
	}
	return nil, false
}

// spanCondition is an object of the spans parameter: any of the values of each
// field and attribute, all of the fields.
type spanCondition struct {
	fields, attributes map[string][]valueCheck
	isError            *bool
}

// spanChoices are the fields of a condition; those with a list take its values
// only.
var spanChoices = map[string][]string{
	"op": nil, "description": nil, "service_name": nil,
	"source": {sourceSentry, sourceOTel}, "peer_type": {"db", "http", "cache", "queue", "unknown"},
}

func parseSpanConditions(raw string) ([]spanCondition, error) {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return nil, errors.New("spans: a JSON object or a list of them")
	}
	list, isList := v.([]any)
	if !isList {
		list = []any{v}
	}
	if len(list) == 0 {
		return nil, errors.New("spans: an empty list, leave it out instead")
	}
	checks := func(name string, v any, choices []string) ([]valueCheck, error) {
		values, isList := v.([]any)
		if !isList {
			values = []any{v}
		}
		var out []valueCheck
		for _, value := range values {
			check, ok := parseValueCheck(value)
			if s, _ := value.(string); choices != nil && !slices.Contains(choices, s) {
				return nil, fmt.Errorf("spans: %s: one of %s", name, strings.Join(choices, ", "))
			}
			if !ok {
				return nil, fmt.Errorf("spans: %s: a text that is not empty, a number, or a list of these", name)
			}
			out = append(out, check)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("spans: %s: an empty list", name)
		}
		return out, nil
	}
	var conditions []spanCondition
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok || len(object) == 0 {
			return nil, errors.New("spans: a condition is an object with a field at least")
		}
		c := spanCondition{fields: map[string][]valueCheck{}, attributes: map[string][]valueCheck{}}
		for _, name := range slices.Sorted(maps.Keys(object)) {
			choices, isField := spanChoices[name]
			var err error
			switch {
			case isField:
				c.fields[name], err = checks(name, object[name], choices)
			case name == "is_error":
				b, ok := object[name].(bool)
				if !ok {
					err = errors.New("spans: is_error: true or false")
				}
				c.isError = &b
			case name == "attributes":
				attributes, _ := object[name].(map[string]any)
				if len(attributes) == 0 {
					err = errors.New("spans: attributes: an object with an attribute at least")
				}
				for key, v := range attributes {
					if err == nil {
						c.attributes[key], err = checks("attributes: "+key, v, nil)
					}
				}
			default:
				err = fmt.Errorf("spans: a span has no field %q: op, description, service_name, source, peer_type, is_error, attributes", name)
			}
			if err != nil {
				return nil, err
			}
		}
		conditions = append(conditions, c)
	}
	return conditions, nil
}

func (c spanCondition) matches(n traceNode) bool {
	if c.isError != nil && n.isError != *c.isError {
		return false
	}
	anyOf := func(checks []valueCheck, value any) bool {
		values, isList := value.([]any)
		if !isList {
			values = []any{value}
		}
		return slices.ContainsFunc(checks, func(check valueCheck) bool { return slices.ContainsFunc(values, check) })
	}
	for name, checks := range c.fields {
		value := map[string]string{"op": n.op, "description": n.description, "service_name": n.service, "source": n.source, "peer_type": n.peerType}[name]
		if value == "" || !anyOf(checks, value) {
			return false
		}
	}
	for key, checks := range c.attributes {
		if value, ok := n.attributes[key]; !ok || !anyOf(checks, value) {
			return false
		}
	}
	return true
}

// matches reports whether the trace meets the conditions, and how many groups of
// repeated queries it has.
func (f *traceFind) matches(db *sql.DB, v *traceView) (ok bool, groups int, err error) {
	head := v.head()
	switch {
	case f.hasErrors && v.summary.errorCount() == 0,
		f.source != "" && !slices.Contains(v.sources, f.source),
		f.from != nil && v.changedAt < *f.from, f.to != nil && v.changedAt > *f.to,
		f.hasRoot != nil && (v.root != nil) != *f.hasRoot,
		len(v.nodes) < f.minSpans,
		f.name != nil && !f.name.MatchString(head.description):
		return false, 0, nil
	}
	if f.minDurationMS != nil {
		if d, known := v.durationMS().(float64); !known || d < *f.minDurationMS {
			return false, 0, nil
		}
	}
	if len(f.services) > 0 {
		services := v.services
		if len(services) == 0 {
			services = []string{""} // * takes a trace without services too
		}
		if !slices.ContainsFunc(f.services, func(re *regexp.Regexp) bool { return slices.ContainsFunc(services, re.MatchString) }) {
			return false, 0, nil
		}
	}
	for _, c := range f.spans {
		if !slices.ContainsFunc(v.nodes, c.matches) {
			return false, 0, nil
		}
	}
	if f.search != nil {
		if ok, err := f.search.Matches(v.searchText); !ok || err != nil {
			var limit *eventmatch.LimitError
			if errors.As(err, &limit) {
				err = &eventmatch.LimitError{Param: "search"}
			}
			return false, 0, err
		}
	}
	groups = len(v.nPlusOne(db))
	return !f.nPlusOne || groups > 0, groups, nil
}

// searchText is what search looks through: the names of the spans, their status
// messages, attributes and events, one "key=value" a line.
func (v *traceView) searchText() string {
	var b strings.Builder
	var add func(key string, value any)
	add = func(key string, value any) {
		switch value := value.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(value)) {
				add(k, value[k])
			}
		case []any:
			for _, item := range value {
				add(key, item)
			}
		case nil:
		default:
			b.WriteString(key + "=" + event.ScalarString(value) + "\n")
		}
	}
	for _, n := range v.nodes {
		b.WriteString(n.name() + "\n")
		add("", n.attributes)
	}
	return b.String()
}

// name is how a text names a span: a Sentry one "op: description".
func (n traceNode) name() string {
	if n.source == sourceOTel {
		return cmp.Or(n.description, n.op)
	}
	return event.Labeled(n.op, n.description)
}

// where narrows sentry_traces to the traces that may match, by what the indexes
// know.
func (f *traceFind) where() (string, []any) {
	conds := ""
	var args []any
	if len(f.traceIDs) > 0 {
		conds += " AND trace_id IN (?" + strings.Repeat(", ?", len(f.traceIDs)-1) + ")"
		for _, id := range f.traceIDs {
			args = append(args, id)
		}
	}
	if f.from != nil {
		conds, args = conds+" AND "+traceStoredSQL+" >= ?", append(args, *f.from)
	}
	if f.to != nil {
		conds, args = conds+" AND "+traceStoredSQL+" <= ?", append(args, *f.to)
	}
	return conds, args
}

// skip is an SQL expression: the trace cannot match, so it need not be read.
func (f *traceFind) skip() (string, []any) {
	if len(f.projects) == 0 && f.source == "" {
		return "0", nil
	}
	cond, args := projectsClause(f.projects, "project_id")
	if f.source != "" {
		cond, args = cond+" AND source = ?", append(args, f.source)
	}
	return `NOT (EXISTS (SELECT 1 FROM sentry_transactions x WHERE x.trace_id = sentry_traces.trace_id` + cond + `)
		OR EXISTS (SELECT 1 FROM sentry_spans x WHERE x.trace_id = sentry_traces.trace_id` + cond + `))`, slices.Concat(args, args)
}

// read returns the rows of the traces of changes that match, by id.
func (f *traceFind) read(ctx context.Context, db *sql.DB, changes []storage.Change) (map[string]map[string]any, error) {
	rows := map[string]map[string]any{}
	for _, c := range changes {
		if c.Skip {
			continue
		}
		v, err := loadTraceView(ctx, db, c.ID, f.projects)
		if err != nil {
			return nil, err
		}
		if v == nil {
			continue
		}
		ok, groups, err := f.matches(db, v)
		if err != nil {
			return nil, err
		}
		if ok {
			rows[c.ID] = v.row(groups)
		}
	}
	return rows, nil
}

// walk visits the traces changed after since, the least recently changed first;
// row is nil for one that does not match. See storage.Walker.
func (f *traceFind) walk(ctx context.Context, db *sql.DB, since *event.Cursor, stopAt time.Time, visit func(id string, row map[string]any) bool) (event.Cursor, bool, error) {
	now, err := storage.Now(ctx, db)
	if err != nil {
		if since != nil {
			now = *since // nothing was read: go on from there
		}
		return now, false, err
	}
	skip, skipArgs := f.skip()
	where, whereArgs := f.where()
	limit := " LIMIT " + strconv.Itoa(storage.WalkWindow)
	w := storage.Walker[map[string]any]{
		Place: func(c *event.Cursor) *event.Place { return &c.Traces },
		Next: func(ctx context.Context, place event.Place, minAt, upTo int64) ([]storage.Change, error) {
			query := `SELECT seq, changed_at, trace_id, ` + skip + ` FROM sentry_traces
				WHERE seq > ? AND seq <= ? AND changed_at >= ?` + where + ` ORDER BY seq` + limit
			args := []any{place.Seq, upTo, minAt}
			if place.IsOld() {
				query = `SELECT 0, ` + traceStoredSQL + `, trace_id, ` + skip + ` FROM sentry_traces
					WHERE seq IS NULL AND (` + traceStoredSQL + `, trace_id) > (?, ?)` + where + ` ORDER BY ` + traceStoredSQL + `, trace_id` + limit
				args = []any{place.OldTime, place.OldID}
			}
			rows, err := db.QueryContext(ctx, query, slices.Concat(skipArgs, args, whereArgs)...)
			if err != nil {
				return nil, err
			}
			return storage.ScanChanges(rows, place.IsOld())
		},
		Read: func(ctx context.Context, changes []storage.Change) (map[string]map[string]any, error) {
			return f.read(ctx, db, changes)
		},
	}
	return w.Walk(ctx, now, since, stopAt, visit)
}

// newest lists the traces changed last, the last change first. more tells that
// older ones were left out, or were not looked at by stopAt.
func (f *traceFind) newest(ctx context.Context, db *sql.DB, since *event.Cursor, limit int, stopAt time.Time) (rows []map[string]any, now event.Cursor, more bool, err error) {
	if now, err = storage.Now(ctx, db); err != nil {
		return nil, now, false, err
	}
	skip, skipArgs := f.skip()
	where, whereArgs := f.where()
	if since != nil {
		cond, args := sinceSQL(*since, now, since.Traces, traceStoredSQL, "trace_id")
		where, whereArgs = where+" AND "+cond, append(whereArgs, args...)
	}
	const window = 50
	last := storage.Change{Place: event.Place{Seq: now.Events.Seq + 1}}
	for old := false; ; {
		query := `SELECT seq, changed_at, trace_id, ` + skip + ` FROM sentry_traces WHERE seq < ?` + where + ` ORDER BY seq DESC LIMIT ` + strconv.Itoa(window)
		args := []any{last.Place.Seq}
		if old {
			query = `SELECT 0, ` + traceStoredSQL + `, trace_id, ` + skip + ` FROM sentry_traces
				WHERE seq IS NULL AND (` + traceStoredSQL + `, trace_id) < (?, ?)` + where + `
				ORDER BY ` + traceStoredSQL + ` DESC, trace_id DESC LIMIT ` + strconv.Itoa(window)
			args = []any{last.At, last.ID}
		}
		found, err := db.QueryContext(ctx, query, slices.Concat(skipArgs, args, whereArgs)...)
		if err != nil {
			return nil, now, false, err
		}
		changes, err := storage.ScanChanges(found, old)
		if err != nil {
			return nil, now, false, err
		}
		for part := range slices.Chunk(changes, 10) {
			matching, err := f.read(ctx, db, part)
			if err != nil {
				return nil, now, false, err
			}
			for _, c := range part {
				if row := matching[c.ID]; row != nil {
					if len(rows) == limit {
						return rows, now, true, nil
					}
					rows = append(rows, row)
				}
			}
			if time.Now().After(stopAt) {
				return rows, now, true, nil
			}
		}
		switch {
		case len(changes) == window:
			last = changes[len(changes)-1]
		case old:
			return rows, now, false, nil
		default:
			old, last = true, storage.Change{At: math.MaxInt64}
		}
	}
}

// handleTracesFind is GET /api/traces/find.
func handleTracesFind(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now, err := storage.Now(r.Context(), db)
		if err != nil {
			waitapi.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var f *traceFind
		var since *event.Cursor
		q, err := waitapi.Query(r)
		if err == nil {
			err = waitapi.CheckParams(q, append([]string{"since", "order", "limit"}, traceFindParams...)...)
		}
		if err == nil {
			if f, err = parseTraceFind(q, time.Now()); err == nil {
				since, err = event.SinceParam(q, now)
			}
		}
		limit := findTracesDefault
		if v := q.Get("limit"); err == nil && v != "" {
			if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > findTracesMax {
				err = fmt.Errorf("limit: a number from 1 to %d", findTracesMax)
			}
		}
		if order := q.Get("order"); err == nil && order != "" && order != "oldest" && order != "newest" {
			err = errors.New("order: oldest or newest")
		}
		if err != nil {
			waitapi.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rows, stopAt := []map[string]any{}, time.Now().Add(eventmatch.ListTime)
		var at event.Cursor
		var more bool
		if q.Get("order") == "newest" {
			var found []map[string]any
			found, at, more, err = f.newest(r.Context(), db, since, limit, stopAt)
			rows = append(rows, found...)
		} else {
			var end bool
			at, end, err = f.walk(r.Context(), db, since, stopAt, func(_ string, row map[string]any) bool {
				if row == nil {
					return true
				}
				if len(rows) == limit {
					return false
				}
				rows = append(rows, row)
				return true
			})
			more = !end
		}
		if err != nil {
			waitapi.Fail(w, err, http.StatusInternalServerError)
			return
		}
		waitapi.JSON(w, http.StatusOK, map[string]any{"data": rows, "meta": map[string]any{"cursor": at.String(), "has_more": more}})
	}
}

// parseFindWait reads the query of a wait for traces; now is the store's cursor.
func parseFindWait(q url.Values, now event.Cursor) (f *traceFind, p waitapi.Params, err error) {
	if err = waitapi.CheckParams(q, append([]string{"since", "count", "timeout"}, traceFindParams...)...); err != nil {
		return nil, p, err
	}
	if f, err = parseTraceFind(q, time.Now()); err != nil {
		return nil, p, err
	}
	p, err = waitapi.ParseParams(q, now)
	return f, p, err
}

// wait waits until p.Count traces that change after p.Since, by default after
// now, match. With ctx's error too it returns those that came and the cursor to
// go on from.
func (f *traceFind) wait(ctx context.Context, db *sql.DB, p waitapi.Params, now event.Cursor) (rows []map[string]any, at event.Cursor, more bool, err error) {
	at = now
	if p.Since != nil {
		at = *p.Since
	}
	found := waitapi.Collector[map[string]any]{Count: p.Count}
	end := false
	err = waitLooks(ctx, db, func() (bool, error) {
		since := at
		var err error
		at, end, err = f.walk(ctx, db, &since, time.Time{}, func(id string, row map[string]any) bool {
			return found.Visit(id, row, row != nil)
		})
		if found.Full() {
			return true, nil // also when the time ran out looking for more
		}
		return false, err
	})
	return found.Items, at, !end, err
}

// handleTracesFindWait is GET /api/traces/find/wait: the first count traces that
// change after since, by default from now on, and match.
func handleTracesFindWait(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now, err := storage.Now(r.Context(), db)
		if err != nil {
			waitapi.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var f *traceFind
		var p waitapi.Params
		q, err := waitapi.Query(r)
		if err == nil {
			f, p, err = parseFindWait(q, now)
		}
		if err != nil {
			waitapi.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
		defer cancel()
		rows, at, more, err := f.wait(ctx, db, p, now)
		waitapi.AnswerPage(ctx, w, r, p, "traces", rows, at, more, err)
	}
}

// WaitTracesForAgent is the MCP tool traces_wait: q is the query of
// GET /api/traces/find/wait. A wait that ran out of time is no error.
func WaitTracesForAgent(ctx context.Context, db *sql.DB, q url.Values) (map[string]any, error) {
	now, err := storage.Now(ctx, db)
	if err != nil {
		return nil, err
	}
	f, p, err := parseFindWait(q, now)
	if err != nil {
		return nil, err
	}
	waiting, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	rows, at, more, err := f.wait(waiting, db, p, now)
	var limit *eventmatch.LimitError
	if err != nil && (errors.As(err, &limit) || waiting.Err() == nil || ctx.Err() != nil) {
		return nil, err
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return map[string]any{"data": rows, "timed_out": err != nil, "meta": map[string]any{"cursor": at.String(), "has_more": more}}, nil
}
