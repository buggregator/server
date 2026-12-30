// Package waitapi is the long-poll half of the testing API: one parser of
// since, timeout and count and one way to answer, for GET /api/events/wait
// and the modules' own wait endpoints.
package waitapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/apierror"
	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
)

const (
	DefaultTimeout = 15 * time.Second
	MaxTimeout     = 60 * time.Second
	MaxCount       = 100
)

// Waiter waits for stored events: the HTTP EventService.
type Waiter interface {
	// Cursor is the cursor of now.
	Cursor(ctx context.Context) (event.Cursor, error)
	// WaitEvents returns count events that fit opts (Type, Project, Since and
	// Filters) and match, oldest first: the newest stored ones, else it waits
	// for new ones until ctx ends. Then it returns those found so far with
	// ctx's error. A nil match accepts every event.
	WaitEvents(ctx context.Context, opts event.FindOptions, count int, match event.MatchFunc) ([]event.Event, error)
	// WaitChanges waits for the first count events changed after opts.Since
	// that fit, in the order of their changes. The cursor of the page goes on
	// after the last event checked; with ctx's error too.
	WaitChanges(ctx context.Context, opts event.FindOptions, count int, match event.MatchFunc) (event.Page, error)
	// Describe adds the summary and the fields to events for the answer.
	Describe(events []event.Event) []event.Described
}

// Serve answers a long-poll request. opts.Since comes from ?since=. Without
// ?count= the answer is the event itself, with it {"data": [...]}. On timeout
// it is 408. ?order=oldest waits for the first count changes after since and
// answers {"data": [...], "meta": {...}} always, on timeout too.
func Serve(w http.ResponseWriter, r *http.Request, waiter Waiter, opts event.FindOptions, match event.MatchFunc) {
	now, err := waiter.Cursor(r.Context())
	if err != nil {
		Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	q, err := Query(r)
	if err != nil {
		Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p, err := ParseParams(q, now)
	if err != nil {
		Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	opts.Since = p.Since
	ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
	defer cancel()
	if p.Oldest {
		page, err := waiter.WaitChanges(ctx, opts, p.Count, match)
		AnswerPage(ctx, w, r, p, "events", waiter.Describe(page.Events), page.Cursor, page.HasMore, err)
		return
	}
	events, err := waiter.WaitEvents(ctx, opts, p.Count, match)
	Answer(ctx, w, r, p, "events", waiter.Describe(events), err)
}

// Params are the parameters every wait takes.
type Params struct {
	Since   *event.Cursor
	Timeout time.Duration
	Count   int  // 1 when not given
	One     bool // no ?count=: the answer is the item itself
	Oldest  bool // ?order=oldest
}

// ParseParams reads since, timeout, count and order; now is the store's cursor.
func ParseParams(q url.Values, now event.Cursor) (Params, error) {
	p := Params{Count: 1, One: q.Get("count") == ""}
	var err error
	if p.Since, err = event.SinceParam(q, now); err != nil {
		return p, err
	}
	if p.Timeout, err = parseTimeout(q.Get("timeout")); err != nil {
		return p, err
	}
	if !p.One {
		if p.Count, err = strconv.Atoi(q.Get("count")); err != nil || p.Count < 1 || p.Count > MaxCount {
			return p, fmt.Errorf("count: a number from 1 to %d", MaxCount)
		}
	}
	p.Oldest, err = OldestFirst(q)
	return p, err
}

// Answer writes the answer of a wait: the item, or with ?count= the items as
// {"data": [...]}; 408 when ctx ended the wait. what names the items.
func Answer[T any](ctx context.Context, w http.ResponseWriter, r *http.Request, p Params, what string, items []T, err error) {
	switch {
	case r.Context().Err() != nil:
		// The client has gone: nobody to answer.
	case ctx.Err() != nil && err != nil && !tooLong(err):
		Error(w, timedOut(what, len(items), p), http.StatusRequestTimeout)
	case err != nil:
		Fail(w, err, http.StatusInternalServerError)
	case p.One:
		JSON(w, http.StatusOK, items[0])
	default:
		JSON(w, http.StatusOK, map[string]any{"data": items})
	}
}

// tooLong tells the error of a pattern that took too long.
func tooLong(err error) bool {
	var limit *eventmatch.LimitError
	return errors.As(err, &limit)
}

// Fail answers err with code; a pattern that took too long is a bad request of
// a kind of its own.
func Fail(w http.ResponseWriter, err error, code int) {
	if tooLong(err) {
		apierror.WriteKind(w, err.Error(), http.StatusBadRequest, apierror.LimitExceeded)
		return
	}
	Error(w, err.Error(), code)
}

func timedOut(what string, got int, p Params) string {
	return fmt.Sprintf("timeout: %d of %d matching %s after %s", got, p.Count, what, p.Timeout)
}

// AnswerPage writes the answer of a wait with order=oldest: the items with the
// cursor to go on from, in a 408 too, when ctx ended the wait.
func AnswerPage[T any](ctx context.Context, w http.ResponseWriter, r *http.Request, p Params, what string, items []T, at event.Cursor, hasMore bool, err error) {
	if items == nil {
		items = []T{}
	}
	body := map[string]any{"data": items, "meta": map[string]any{"cursor": at.String(), "has_more": hasMore}}
	switch {
	case r.Context().Err() != nil:
	case err != nil && ctx.Err() != nil && !tooLong(err):
		maps.Copy(body, apierror.Body(timedOut(what, len(items), p), http.StatusRequestTimeout))
		JSON(w, http.StatusRequestTimeout, body)
	case err != nil:
		Fail(w, err, http.StatusInternalServerError)
	default:
		JSON(w, http.StatusOK, body)
	}
}

// Collector gathers the first Count items of a walk in the order of changes,
// each at its last change.
type Collector[T any] struct {
	Count int
	Items []T
	ids   []string
}

// Visit takes the next change: of an item that fits, or of one that does not
// (any more). False: Count items are there and one more is left.
func (c *Collector[T]) Visit(id string, item T, fits bool) bool {
	i := slices.Index(c.ids, id)
	if fits && i < 0 && len(c.ids) == c.Count {
		return false
	}
	if i >= 0 {
		c.ids, c.Items = slices.Delete(c.ids, i, i+1), slices.Delete(c.Items, i, i+1)
	}
	if fits {
		c.ids, c.Items = append(c.ids, id), append(c.Items, item)
	}
	return true
}

// Full reports whether Count items are there.
func (c *Collector[T]) Full() bool { return len(c.Items) == c.Count }

// OldestFirst reads ?order=: newest (the default) or oldest. Oldest first goes
// by the cursor, so a page parameter with it is an error.
func OldestFirst(q url.Values) (bool, error) {
	values, ok := q["order"]
	if !ok {
		return false, nil
	}
	if len(values) > 1 {
		return false, errors.New("order: given twice")
	}
	switch values[0] {
	case "newest":
		return false, nil
	case "oldest":
		if q.Has("offset") || q.Has("page") {
			return false, errors.New("order: oldest has no pages, go on with meta.cursor as since")
		}
		return true, nil
	}
	return false, errors.New("order: newest or oldest")
}

// Query is the query of r. Unlike URL.Query it does not drop what it cannot
// decode: without that parameter the request would find more than it asks for.
func Query(r *http.Request) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("the query cannot be read: %w", err)
	}
	return q, nil
}

// CheckParams refuses a query parameter that is not in allowed, or is empty
// (?since=$CURSOR with the variable unset): ignored, either would widen what
// the test sees, and it could pass on the wrong event.
func CheckParams(q url.Values, allowed ...string) error {
	for name, values := range q {
		if !slices.Contains(allowed, name) {
			return fmt.Errorf("%s: unknown parameter", name)
		}
		for _, v := range values {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("%s: empty, leave it out instead", name)
			}
			if !utf8.ValidString(v) {
				return fmt.Errorf("%s: not UTF-8", name)
			}
		}
	}
	return nil
}

// CheckOnce refuses a parameter given twice, but those of repeated: one of its
// values would be dropped.
func CheckOnce(q url.Values, repeated ...string) error {
	for name, values := range q {
		if len(values) > 1 && !slices.Contains(repeated, name) {
			return fmt.Errorf("%s: given twice", name)
		}
	}
	return nil
}

// Unix is t as event timestamps are stored: seconds with microseconds.
func Unix(t time.Time) float64 { return float64(t.UnixMicro()) / 1_000_000 }

// parseTimeout reads "10s", "500ms" or plain seconds, capped at MaxTimeout.
func parseTimeout(v string) (time.Duration, error) {
	if v == "" {
		return DefaultTimeout, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		d, err = time.ParseDuration(v + "s")
	}
	if err != nil || d <= 0 {
		return 0, errors.New(`timeout: a duration like "15s" or "500ms"`)
	}
	return min(d, MaxTimeout), nil
}

// JSON writes v with a status code.
func JSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Error writes the API's error shape.
func Error(w http.ResponseWriter, msg string, code int) {
	apierror.Write(w, msg, code)
}
