// Package waitapi is the long-poll half of the testing API: one parser of
// since, timeout and count and one way to answer, for GET /api/events/wait
// and the modules' own wait endpoints.
package waitapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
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
	WaitEvents(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) ([]event.Event, error)
	// WaitChanges waits for the first count events changed after opts.Since
	// that fit, in the order of their changes. The cursor of the page goes on
	// after the last event checked; with ctx's error too.
	WaitChanges(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) (event.Page, error)
}

// Serve answers a long-poll request. opts.Since comes from ?since=. Without
// ?count= the answer is the event itself, with it {"data": [...]}. On timeout
// it is 408. ?order=oldest waits for the first count changes after since and
// answers {"data": [...], "meta": {...}} always, on timeout too.
func Serve(w http.ResponseWriter, r *http.Request, waiter Waiter, opts event.FindOptions, match func(event.Event) bool) {
	q := r.URL.Query()
	now, err := waiter.Cursor(r.Context())
	if err != nil {
		Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if opts.Since, err = event.SinceParam(q, now); err != nil {
		Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	timeout, err := parseTimeout(q.Get("timeout"))
	if err != nil {
		Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	count := 1
	if v := q.Get("count"); v != "" {
		if count, err = strconv.Atoi(v); err != nil || count < 1 || count > MaxCount {
			Error(w, fmt.Sprintf("count: a number from 1 to %d", MaxCount), http.StatusBadRequest)
			return
		}
	}

	oldest, err := OldestFirst(q)
	if err != nil {
		Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if oldest {
		page, err := waiter.WaitChanges(ctx, opts, count, match)
		if page.Events == nil {
			page.Events = []event.Event{}
		}
		AnswerPage(ctx, w, r, page.Events, page.Cursor, page.HasMore, timedOut("events", len(page.Events), count, timeout), err)
		return
	}
	events, err := waiter.WaitEvents(ctx, opts, count, match)
	switch {
	case r.Context().Err() != nil:
		// The client has gone: nobody to answer.
	case ctx.Err() != nil && err != nil:
		Error(w, timedOut("events", len(events), count, timeout), http.StatusRequestTimeout)
	case err != nil:
		Error(w, err.Error(), http.StatusInternalServerError)
	case q.Get("count") == "":
		JSON(w, http.StatusOK, events[0])
	default:
		JSON(w, http.StatusOK, map[string]any{"data": events})
	}
}

func timedOut(what string, got, count int, timeout time.Duration) string {
	return fmt.Sprintf("timeout: %d of %d matching %s after %s", got, count, what, timeout)
}

// AnswerPage writes the answer of a wait with order=oldest: the items with the
// cursor to go on from, as a 408 with message when ctx ended the wait.
func AnswerPage(ctx context.Context, w http.ResponseWriter, r *http.Request, data any, at event.Cursor, hasMore bool, message string, err error) {
	body := map[string]any{"data": data, "meta": map[string]any{"cursor": at.String(), "has_more": hasMore}}
	switch {
	case r.Context().Err() != nil:
	case err != nil && ctx.Err() != nil:
		body["message"], body["code"] = message, http.StatusRequestTimeout
		JSON(w, http.StatusRequestTimeout, body)
	case err != nil:
		Error(w, err.Error(), http.StatusInternalServerError)
	default:
		JSON(w, http.StatusOK, body)
	}
}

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
	JSON(w, code, map[string]any{"message": msg, "code": code})
}
