// Package waitapi is the long-poll half of the testing API: one parser of
// since, timeout and count and one way to answer, for GET /api/events/wait
// and the modules' own wait endpoints.
package waitapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	// WaitEvents returns count events that fit opts (Type, Project, From and
	// Filters) and match, oldest first: the newest stored ones, else it waits
	// for new ones until ctx ends. Then it returns those found so far with
	// ctx's error. A nil match accepts every event.
	WaitEvents(ctx context.Context, opts event.FindOptions, count int, match func(event.Event) bool) ([]event.Event, error)
}

// Serve answers a long-poll request. opts.From comes from ?since=. Without
// ?count= the answer is the event itself, with it {"data": [...]}. On timeout
// it is 408.
func Serve(w http.ResponseWriter, r *http.Request, waiter Waiter, opts event.FindOptions, match func(event.Event) bool) {
	q := r.URL.Query()
	since, err := ParseSince(q)
	if err != nil {
		Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	opts.From = since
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

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	events, err := waiter.WaitEvents(ctx, opts, count, match)
	switch {
	case r.Context().Err() != nil:
		// The client has gone: nobody to answer.
	case ctx.Err() != nil && err != nil:
		Error(w, fmt.Sprintf("timeout: %d of %d matching events after %s", len(events), count, timeout), http.StatusRequestTimeout)
	case err != nil:
		Error(w, err.Error(), http.StatusInternalServerError)
	case q.Get("count") == "":
		JSON(w, http.StatusOK, events[0])
	default:
		JSON(w, http.StatusOK, map[string]any{"data": events})
	}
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

// ParseTime reads a moment from query parameter name: RFC 3339 (a cursor),
// unix seconds or unix milliseconds. Absent is 0. Unlike the feed's from/to,
// an unreadable value is an error: a test must not pass or fail on a window
// it did not ask for.
func ParseTime(q url.Values, name string) (float64, error) {
	v := strings.TrimSpace(q.Get(name))
	if v == "" {
		return 0, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return Unix(t), nil
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && !math.IsInf(f, 0) {
		if f > 1e12 { // milliseconds: JavaScript's Date.now()
			f /= 1000
		}
		return f, nil
	}
	return 0, fmt.Errorf("%s: not a time: %q (a cursor, RFC 3339 or unix seconds)", name, v)
}

// ParseSince reads ?since=. A moment later than the server's clock is an
// error: no event can be that new, so nothing would ever be found.
func ParseSince(q url.Values) (float64, error) {
	since, err := ParseTime(q, "since")
	if err == nil && since > Unix(time.Now()) {
		err = fmt.Errorf("since: %q is later than the server's clock; take it from /api/events/cursor", q.Get("since"))
	}
	return since, err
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
