package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// maxClearNotice is how many uuids a notice of a clear by filters names at
// most; past it the open pages only learn that they have to load again.
const maxClearNotice = 10_000

// registerDeleteAPI adds the deletes and the pin. A delete is strict: read as
// absent, whatever it cannot read would widen it.
func registerDeleteAPI(protect func(string, http.HandlerFunc), store event.Store, previews *event.PreviewRegistry, es *EventService) {
	protect("DELETE /api/event/{uuid}", func(w http.ResponseWriter, r *http.Request) {
		deleted := 1
		if err := es.Delete(r.Context(), r.PathValue("uuid")); errors.Is(err, event.ErrNotFound) {
			deleted = 0
		} else if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"status": true, "deleted": deleted})
	})

	protect("DELETE /api/events", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, "the body did not come in full: "+err.Error(), http.StatusBadRequest)
			return
		}
		opts, err := parseClearBody(body)
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		var now event.Cursor
		if r.URL.Query().Has("since") {
			if now, err = store.Cursor(r.Context()); err != nil {
				writeError(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		filter, err := parseClearFilter(r.URL.RawQuery, previews, now)
		if err == nil && filter != nil && len(opts.UUIDs) > 0 {
			err = errors.New("uuids: the listed events, without filters in the query")
		}
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		var removed, kept int
		if filter != nil {
			removed, kept, err = es.clearMatching(r.Context(), *filter, opts)
		} else {
			removed, kept, err = es.clear(r.Context(), opts)
		}
		var limit *eventmatch.LimitError
		if errors.As(err, &limit) {
			writeError(w, limit.Error(), http.StatusBadRequest)
			return
		}
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"status": true, "removed": removed, "kept_pinned": kept})
	})

	pin := func(status string, pinned bool, set func(context.Context, string) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ev, err := es.Find(r.Context(), r.PathValue("uuid"))
			if err == nil && ev != nil {
				err = set(r.Context(), ev.UUID)
			}
			switch {
			case err != nil:
				writeError(w, err.Error(), http.StatusInternalServerError)
			case ev == nil:
				writeError(w, eventNotFound, http.StatusNotFound)
			default:
				writeJSON(w, map[string]any{"status": status, "uuid": ev.UUID, "is_pinned": pinned})
			}
		}
	}
	protect("POST /api/event/{uuid}/pin", pin("pinned", true, store.Pin))
	protect("DELETE /api/event/{uuid}/pin", pin("unpinned", false, store.Unpin))
}

// parseClearBody reads the body of DELETE /api/events. None deletes everything.
func parseClearBody(body []byte) (event.DeleteOptions, error) {
	var opts event.DeleteOptions
	if len(bytes.TrimSpace(body)) == 0 {
		return opts, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return opts, fmt.Errorf("invalid JSON body: %w", err)
	}
	if fields == nil {
		return opts, errors.New("invalid JSON body: null, not an object")
	}
	for name, raw := range fields {
		var err error
		isNull := string(raw) == "null"
		switch name {
		case "type": // null is any, as an empty one
			err = json.Unmarshal(raw, &opts.Type)
		case "project":
			err = json.Unmarshal(raw, &opts.Project)
		case "keep_pinned":
			if err = json.Unmarshal(raw, &opts.KeepPinned); isNull {
				err = errors.New("null")
			}
		case "uuids":
			var uuids []*string
			err = json.Unmarshal(raw, &uuids)
			if err == nil && (len(uuids) == 0 || slices.Contains(uuids, nil)) {
				err = errors.New("empty")
			}
			for _, u := range uuids {
				if err == nil {
					opts.UUIDs = append(opts.UUIDs, *u)
				}
			}
		case "until":
			if opts.Until, err = event.ParseUntil(string(raw)); err != nil {
				return opts, err
			}
		default:
			return opts, fmt.Errorf("%s: not a field of the body, which takes type, project, uuids, keep_pinned and until; other filters go in the query", name)
		}
		if err != nil {
			return opts, fmt.Errorf("%s: not %s", name, map[string]string{
				"type": "an event type", "project": "a project key", "keep_pinned": "true or false", "uuids": "a list of event uuids with one at least",
			}[name])
		}
	}
	return opts, nil
}

// clearFilter are the filters of GET /api/events in the query of a clear.
type clearFilter struct {
	opts  event.FindOptions
	match event.MatchFunc
}

// parseClearFilter reads the query of DELETE /api/events; nil when it narrows
// nothing.
func parseClearFilter(rawQuery string, previews *event.PreviewRegistry, now event.Cursor) (*clearFilter, error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("the query is not readable: %w", err)
	}
	conditions, err := eventmatch.Parse(q, previews)
	if err != nil {
		return nil, err
	}
	rest := eventmatch.Without(q)
	if err := checkFilterParams(rest, "window"); err != nil {
		return nil, err
	}
	if window := q.Get("window"); window == "all" {
		q.Del("window")
	} else if window != "" {
		if d, err := ParseWindow(window); err != nil || d <= 0 {
			return nil, errors.New("window: all, or a period as 15m, 1h or 7d")
		}
		if q.Has("from") || q.Has("to") {
			return nil, errors.New("window: a period, or from and to, not both")
		}
	}
	if len(q) == 0 {
		return nil, nil
	}
	f := &clearFilter{opts: listOptions(q, ListLimits{})}
	f.opts.PinnedFirst = false
	if q.Has("q") && len(strings.Fields(f.opts.Search)) == 0 {
		return nil, errors.New("q: no word in it, leave it out instead")
	}
	if f.opts.Since, err = event.SinceParam(q, now); err != nil {
		return nil, err
	}
	if conditions != nil {
		conditions.Narrow(&f.opts)
		f.match = conditions.Match
	}
	return f, nil
}

// clear deletes the events of a request without filters in its query.
func (s *EventService) clear(ctx context.Context, opts event.DeleteOptions) (removed, kept int, err error) {
	// A page that is closed meanwhile must not leave the clear half done.
	ctx = context.WithoutCancel(ctx)
	asked := map[string]bool{}
	for i, u := range opts.UUIDs {
		// An event that replaced another by key is stored under that one's uuid.
		if _, ok := replacedUUIDs.get(u); ok {
			ev, err := s.Find(ctx, u)
			if err != nil {
				return 0, 0, err
			}
			if ev != nil {
				opts.UUIDs[i] = ev.UUID
			}
		}
		asked[opts.UUIDs[i]] = true
	}
	if len(asked) < len(opts.UUIDs) {
		opts.UUIDs = slices.DeleteFunc(opts.UUIDs, func(u string) bool {
			first := asked[u]
			asked[u] = false
			return !first
		})
	}
	if opts.KeepPinned {
		if kept, err = s.store.CountPinned(ctx, opts); err != nil {
			return 0, 0, err
		}
	}
	deleted, err := s.store.DeleteAll(ctx, opts)
	if err != nil {
		s.broadcastRemoved(opts, deleted)
		return len(deleted), kept, err
	}
	s.BroadcastCleared(opts, deleted)
	return len(deleted), kept, nil
}

// clearMatching deletes the events of filter that opts, the body, leaves in.
// Everything is checked before the first one goes.
func (s *EventService) clearMatching(ctx context.Context, filter clearFilter, opts event.DeleteOptions) (removed, kept int, err error) {
	find := filter.opts
	for _, part := range []struct {
		one  *string
		more *[]string
		body string
	}{{&find.Type, &find.Types, opts.Type}, {&find.Project, &find.Projects, opts.Project}} {
		if part.body == "" {
			continue
		}
		if (*part.one != "" || len(*part.more) > 0) && *part.one != part.body && !slices.Contains(*part.more, part.body) {
			return 0, 0, nil // the query and the body have no event in common
		}
		*part.one, *part.more = part.body, nil
	}

	fits, failed := matcher(filter.match)
	var uuids []string
	newest := 0.0
	checked, _, err := s.store.Scan(ctx, find, time.Time{}, func(ev event.Event) bool {
		switch {
		// The index of the facets may lack old events for a while after an
		// update: to it, not.level=error fits an error then.
		case len(find.Filters) > 0 && !event.MatchFacets(find.Filters, s.registry.Previews().Facets(ev.Type, ev.Payload)):
		case !fits(&ev):
			return *failed == nil
		case opts.Until > 0 && ev.Timestamp > opts.Until.Seconds():
		case opts.KeepPinned && ev.IsPinned:
			kept++
		default:
			uuids = append(uuids, ev.UUID)
			newest = max(newest, ev.Timestamp)
		}
		return true
	})
	if *failed != nil {
		err = *failed
	}
	if err != nil || len(uuids) == 0 {
		return 0, kept, err
	}
	deleted, err := s.store.DeleteAll(context.WithoutCancel(ctx), event.DeleteOptions{
		UUIDs: uuids, Bulk: true, KeepPinned: opts.KeepPinned,
		// An event replaced by key or changed in place meanwhile is another one:
		// it was not checked.
		Until: event.Until(math.Round(newest * 1e6)), Checked: &checked,
	})
	s.broadcastRemoved(event.DeleteOptions{Project: find.Project, KeepPinned: opts.KeepPinned}, deleted)
	return len(deleted), kept, err
}

// broadcastRemoved names the events that went to the open pages, for a clear
// they cannot work out by themselves.
func (s *EventService) broadcastRemoved(opts event.DeleteOptions, deleted []string) {
	if len(deleted) == 0 {
		return
	}
	if len(deleted) > maxClearNotice {
		s.BroadcastCleared(event.DeleteOptions{Project: opts.Project}, nil)
		return
	}
	opts.UUIDs = deleted
	if opts.Until == 0 { // only a notice with a bound names its events
		opts.Until = event.Until(time.Now().UnixMicro())
	}
	s.BroadcastCleared(opts, deleted)
}

// checkFilterParams refuses what the filters of the feed cannot read, and a
// parameter that is none of them nor of also. It takes the query without the
// conditions of eventmatch.
func checkFilterParams(q url.Values, also ...string) error {
	allowed := append([]string{"type", "project", "since", "q", "from", "to"}, also...)
	for _, key := range append([]string{"tag"}, facetParams...) {
		allowed = append(allowed, key, "not."+key)
	}
	if err := waitapi.CheckParams(q, allowed...); err != nil {
		return err
	}
	for _, name := range []string{"q", "window", "timeout", "count"} {
		if len(q[name]) > 1 {
			return fmt.Errorf("%s: given twice", name)
		}
	}
	for _, name := range []string{"from", "to"} {
		values := q[name]
		if len(values) == 0 {
			continue
		}
		// Past the year 9999 it is a time in milliseconds, or no time at all.
		if t := parseTimeParam(values[0]); len(values) > 1 || t == 0 || t >= 253402300800 {
			return fmt.Errorf("%s: once, as unix seconds or an RFC 3339 time", name)
		}
	}
	for _, v := range slices.Concat(q["tag"], q["not.tag"]) {
		name, value, _ := strings.Cut(v, ":")
		if strings.TrimSpace(name) == "" || strings.TrimSpace(value) == "" {
			return fmt.Errorf("tag: %q is not name:value", v)
		}
	}
	return nil
}
