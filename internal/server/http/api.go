package http

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// AuthSettings holds auth info exposed via /api/settings.
type AuthSettings struct {
	Enabled  bool
	LoginURL string
}

// MCPSettings tells the UI, via /api/settings, how an agent connects to /mcp.
type MCPSettings struct {
	State    string // "on", "off", "token_required" (sign-in on, no token set: closed)
	Auth     string // "none" or "token"
	ReadOnly bool
}

// ListLimits bounds what /api/events and /api/events/preview return.
//
// Both endpoints used to return every event matching type/project: Limit and
// Offset existed in FindOptions but were never filled in. On a busy project
// that is a very large response — measured on a production instance, a single
// project preview weighed 25.8 MB — which the frontend then filters in the
// browser.
type ListLimits struct {
	DefaultLimit  int           // how many events to return when limit is absent; 0 = unlimited
	MaxLimit      int           // ceiling for an explicit limit; 0 = no ceiling
	DefaultWindow time.Duration // time window applied when neither from/to nor window is given; 0 = no window
}

// parseListOptions builds FindOptions from query parameters.
//
//	type, project — unchanged;
//	limit         — how many events to return (capped by MaxLimit);
//	offset / page — offset (page is counted from limit, 1-based);
//	from, to      — window bounds: unix seconds or RFC3339 ("2026-09-01T10:00:00Z");
//	window        — window relative to now: "24h", "15m", "7d";
//	                "all" or "0" opt out of DefaultWindow.
func parseListOptions(r *http.Request, lim ListLimits) event.FindOptions {
	q := r.URL.Query()
	opts := event.FindOptions{
		Limit:       lim.DefaultLimit,
		PinnedFirst: true,
	}

	opts.Type, opts.Types = oneOrMore(q["type"])
	opts.Project, opts.Projects = oneOrMore(q["project"])
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.Limit = n
		}
	}
	if lim.MaxLimit > 0 && opts.Limit > lim.MaxLimit {
		opts.Limit = lim.MaxLimit
	}

	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.Offset = n
		}
	} else if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 1 {
			opts.Offset = (n - 1) * opts.Limit
		}
	}

	opts.From = parseTimeParam(q.Get("from"))
	opts.To = parseTimeParam(q.Get("to"))

	// The default window only applies when the caller set no bounds itself.
	if opts.From == 0 && opts.To == 0 {
		switch w := strings.TrimSpace(q.Get("window")); w {
		case "":
			if lim.DefaultWindow > 0 {
				opts.From = epochSeconds(time.Now().Add(-lim.DefaultWindow))
			}
		case "all", "0":
			// explicit opt-out
		default:
			if d, err := ParseWindow(w); err == nil && d > 0 {
				opts.From = epochSeconds(time.Now().Add(-d))
			} else if lim.DefaultWindow > 0 {
				opts.From = epochSeconds(time.Now().Add(-lim.DefaultWindow))
			}
		}
	}

	opts.Filters = parseFacetFilters(q)
	opts.Search = strings.TrimSpace(strings.ReplaceAll(q.Get("q"), "\x00", ""))

	return opts
}

// oneOrMore splits the values of a repeated parameter for FindOptions: one
// value, or the several of which any will do. Empty ones are none.
func oneOrMore(values []string) (one string, more []string) {
	values = slices.DeleteFunc(slices.Clone(values), func(v string) bool { return v == "" })
	if len(values) == 1 {
		return values[0], nil
	}
	return "", values
}

// parseTimeParam reads a window bound: unix seconds (fraction allowed) or
// RFC3339. Returns 0 for an empty or unreadable value, which leaves the bound
// unset instead of failing the request.
func parseTimeParam(v string) float64 {
	v = event.CursorTime(strings.TrimSpace(v))
	if v == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
		return f
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return epochSeconds(t)
		}
	}
	return 0
}

// ParseWindow is time.ParseDuration plus the "d" suffix for days, which Go does
// not support but is the most common unit in a UI ("7d").
func ParseWindow(v string) (time.Duration, error) {
	if strings.HasSuffix(v, "d") {
		if n, err := strconv.ParseFloat(strings.TrimSuffix(v, "d"), 64); err == nil {
			return time.Duration(n * float64(24*time.Hour)), nil
		}
	}
	return time.ParseDuration(v)
}

func epochSeconds(t time.Time) float64 {
	return float64(t.UnixMicro()) / 1e6
}

// listMeta reports the applied limits, so a client can tell a truncated
// response from an exhausted one.
func listMeta(opts event.FindOptions, returned int) map[string]any {
	meta := map[string]any{
		"limit":    opts.Limit,
		"offset":   opts.Offset,
		"returned": returned,
	}
	if opts.From > 0 {
		meta["from"] = opts.From
	}
	if opts.To > 0 {
		meta["to"] = opts.To
	}
	return meta
}

// listEvents is the page of GET /api/events. With conditions, which no index
// knows, it checks the events one by one for at most eventmatch.ListTime;
// incomplete tells that some were left unchecked. Oldest first it is the events
// after opts.Since in the order of their changes, and the cursor goes on after
// the last one checked.
func listEvents(ctx context.Context, store event.Store, opts event.FindOptions, conditions *eventmatch.Conditions, oldest bool) (page event.Page, incomplete bool, err error) {
	if conditions == nil && !oldest {
		page, err = store.List(ctx, opts)
		return page, false, err
	}
	var match event.MatchFunc
	var stopAt time.Time
	limit, skip := opts.Limit, opts.Offset
	if conditions != nil {
		conditions.Narrow(&opts)
		match, stopAt = conditions.Match, time.Now().Add(eventmatch.ListTime)
	}
	fits, failed := matcher(match)
	full := false
	add := func(ev *event.Event) bool {
		if !fits(ev) {
			return *failed == nil
		}
		if skip > 0 {
			skip--
			return true
		}
		if limit > 0 && len(page.Events) == limit {
			full = true
			return false
		}
		page.Events = append(page.Events, *ev)
		return true
	}
	var end bool
	if oldest {
		skip = 0
		page.Cursor, end, err = store.Walk(ctx, opts, stopAt, func(_ string, ev *event.Event) bool { return add(ev) })
	} else {
		opts.Limit, opts.Offset = 0, 0
		page.Cursor, end, err = store.Scan(ctx, opts, stopAt, func(ev event.Event) bool { return add(&ev) })
	}
	page.HasMore = !end
	return page, !end && !full, cmp.Or(*failed, err)
}

// RegisterAPI registers core API routes on the given mux.
// authMiddleware wraps protected routes; pass a no-op when auth is disabled.
// updateStatus gives the new-version check result for /api/settings; nil when
// the check is off. ports are the listen ports shown in /api/settings
// (name → port, only listeners that are on).
func RegisterAPI(mux *http.ServeMux, store event.Store, previews *event.PreviewRegistry, es *EventService, version string, db *sql.DB, enabledEvents []string, authSettings AuthSettings, authMiddleware func(http.Handler) http.Handler, listLimits ListLimits, updateStatus func() any, ports map[string]int, mcp MCPSettings) {
	// Public routes (no auth required).
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"version": version})
	})

	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var update any // null: the check is off
		if updateStatus != nil {
			update = updateStatus()
		}
		writeJSON(w, map[string]any{
			"auth": map[string]any{
				"enabled":   authSettings.Enabled,
				"login_url": authSettings.LoginURL,
			},
			"version": version,
			"events":  enabledEvents,
			"update":  update,
			"ports":   ports,
			"mcp": map[string]any{
				"state":     mcp.State,
				"path":      "/mcp",
				"auth":      mcp.Auth,
				"read_only": mcp.ReadOnly,
			},
		})
	})

	// Protected routes (require auth when enabled).
	protect := func(pattern string, handler http.HandlerFunc) {
		mux.Handle(pattern, authMiddleware(handler))
	}

	// List events.
	protect("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		opts := parseListOptions(r, listLimits)
		conditions, err := eventmatch.Parse(r.URL.Query(), previews)
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		now, err := store.Cursor(r.Context())
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if opts.Since, err = event.SinceParam(r.URL.Query(), now); err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		oldest, err := waitapi.OldestFirst(r.URL.Query())
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		page, incomplete, err := listEvents(r.Context(), store, opts, conditions, oldest)
		var limit *eventmatch.LimitError
		if errors.As(err, &limit) {
			writeError(w, limit.Error(), http.StatusBadRequest)
			return
		}
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		events := es.Describe(page.Events)
		meta := listMeta(opts, len(events))
		if incomplete && !oldest {
			meta["incomplete"] = true
		}
		meta["cursor"] = page.Cursor.String()
		meta["has_more"] = page.HasMore
		writeJSON(w, map[string]any{"data": events, "meta": meta})
	})

	registerTestingAPI(protect, store, previews, es)
	registerEventViews(protect, db, previews, es)

	// Facet values with counts for feed filters.
	protect("GET /api/events/facets", facetsHandler(store, listLimits))
	protect("GET /api/events/histogram", histogramHandler(store, listLimits))

	// List event previews.
	protect("GET /api/events/preview", func(w http.ResponseWriter, r *http.Request) {
		opts := parseListOptions(r, listLimits)
		events, err := store.FindAll(r.Context(), opts)
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		result := make([]event.Preview, 0, len(events))
		for _, ev := range events {
			result = append(result, previews.BuildPreview(ev))
		}
		writeJSON(w, map[string]any{"data": result, "meta": listMeta(opts, len(result))})
	})

	// Get single event.
	protect("GET /api/event/{uuid}", func(w http.ResponseWriter, r *http.Request) {
		uuid := r.PathValue("uuid")
		ev, err := store.FindByUUID(r.Context(), uuid)
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ev == nil {
			writeError(w, "event not found", http.StatusNotFound)
			return
		}
		writeJSON(w, previews.Described(*ev))
	})

	// Delete single event.
	protect("DELETE /api/event/{uuid}", func(w http.ResponseWriter, r *http.Request) {
		err := es.Delete(r.Context(), r.PathValue("uuid"))
		if errors.Is(err, event.ErrNotFound) {
			writeError(w, err.Error(), http.StatusNotFound)
			return
		}
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"status": true})
	})

	// Clear events.
	protect("DELETE /api/events", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Type       string   `json:"type"`
			Project    string   `json:"project"`
			UUIDs      []string `json:"uuids"`
			KeepPinned bool     `json:"keep_pinned"`
			// Raw: a null (a NaN in JavaScript) must not read as "no bound".
			Until json.RawMessage `json:"until"`
		}
		// No body deletes everything; a body that does not parse must not.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
			return
		}
		var until event.Until
		if body.Until != nil {
			var err error
			if until, err = event.ParseUntil(string(body.Until)); err != nil {
				writeError(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		opts := event.DeleteOptions{
			Type:       body.Type,
			Project:    body.Project,
			UUIDs:      body.UUIDs,
			KeepPinned: body.KeepPinned,
			Until:      until,
		}
		// A page that is closed meanwhile must not leave the clear half done.
		deleted, err := store.DeleteAll(context.WithoutCancel(r.Context()), opts)
		if err != nil {
			if len(deleted) > 0 { // a part is gone: the open pages drop those cards
				part := opts
				part.UUIDs = deleted
				if part.Until == 0 { // only a notice with a bound names its events
					part.Until = event.Until(time.Now().UnixMicro())
				}
				es.BroadcastCleared(part, deleted)
			}
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		es.BroadcastCleared(opts, deleted)
		writeJSON(w, map[string]any{"status": true})
	})

	// Pin event.
	protect("POST /api/event/{uuid}/pin", func(w http.ResponseWriter, r *http.Request) {
		uuid := r.PathValue("uuid")
		if err := store.Pin(r.Context(), uuid); err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"status": "pinned"})
	})

	// Unpin event.
	protect("DELETE /api/event/{uuid}/pin", func(w http.ResponseWriter, r *http.Request) {
		uuid := r.PathValue("uuid")
		if err := store.Unpin(r.Context(), uuid); err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"status": "unpinned"})
	})

	// List projects.
	protect("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.QueryContext(r.Context(), `SELECT key, name FROM projects`)
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var projects []map[string]any
		for rows.Next() {
			var key, name string
			if err := rows.Scan(&key, &name); err != nil {
				writeError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			projects = append(projects, map[string]any{
				"key":        key,
				"name":       name,
				"is_default": key == "default",
			})
		}
		if projects == nil {
			projects = []map[string]any{}
		}
		writeJSON(w, map[string]any{"data": projects, "meta": map[string]any{}})
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"message": msg, "code": code})
}
