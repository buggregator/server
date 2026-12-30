package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// maxViolations caps the violations listed by /api/assert/no-errors;
// error_count counts them all.
const maxViolations = 100

// failurePage is how many events the check of them reads at once.
const failurePage = 100

// failureSources are the values of ?include= and the event type each one
// checks; what a failure is, the type's module says (event.FailureDetector).
var failureSources = map[string]string{
	"sentry":        "sentry",
	"monolog_error": "monolog",
	"proxy_5xx":     "http-dump",
}

type violation struct {
	Source    string  `json:"source"`
	UUID      string  `json:"uuid"`
	Type      string  `json:"type"`
	Project   string  `json:"project"`
	Timestamp float64 `json:"timestamp"`
	Message   string  `json:"message"`
}

// registerTestingAPI adds the endpoints end-to-end tests use: take a cursor,
// act, wait for the events, assert there were no errors.
func registerTestingAPI(protect func(string, http.HandlerFunc), store event.Store, previews *event.PreviewRegistry, es *EventService) {
	protect("GET /api/events/cursor", func(w http.ResponseWriter, r *http.Request) {
		now, err := store.Cursor(r.Context())
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"cursor": now.String(), "timestamp": now.Seconds()})
	})

	protect("GET /api/events/wait", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		conditions, err := eventmatch.Parse(q, previews)
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := checkWaitParams(eventmatch.Without(q)); err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		opts := event.FindOptions{Filters: parseFacetFilters(q),
			From: parseTimeParam(q.Get("from")), To: parseTimeParam(q.Get("to"))}
		opts.Project, opts.Projects = oneOrMore(q["project"])
		switch types := q["type"]; {
		case len(types) == 0:
			writeError(w, "type: required, an event type or * for any", http.StatusBadRequest)
			return
		case slices.Contains(types, "*"):
		default:
			opts.Type, opts.Types = oneOrMore(types)
		}
		var match event.MatchFunc
		if conditions != nil {
			conditions.Narrow(&opts)
			match = conditions.Match
		}
		if words := q.Get("q"); strings.TrimSpace(words) != "" {
			more := match
			match = func(ev event.Event) (bool, error) {
				if !event.PayloadContains(ev.Payload, words) {
					return false, nil
				}
				if more == nil {
					return true, nil
				}
				return more(ev)
			}
		}
		waitapi.Serve(w, r, es, opts, match)
	})

	protect("GET /api/assert/no-errors", noErrorsHandler(store, previews))
}

// checkWaitParams also refuses a tag that is not name:value, which
// parseFacetFilters skips, and a from or to that is given twice or no time.
func checkWaitParams(q url.Values) error {
	allowed := []string{"type", "project", "since", "q", "timeout", "count", "order", "from", "to"}
	for _, key := range append([]string{"tag"}, facetParams...) {
		allowed = append(allowed, key, "not."+key)
	}
	if err := waitapi.CheckParams(q, allowed...); err != nil {
		return err
	}
	for _, name := range []string{"q", "timeout", "count"} {
		if len(q[name]) > 1 {
			return fmt.Errorf("%s: given twice", name)
		}
	}
	for _, name := range []string{"from", "to"} {
		if values := q[name]; len(values) > 1 || (len(values) == 1 && parseTimeParam(values[0]) == 0) {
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

// noErrorsHandler answers whether the app stayed clean in a time window.
// Every bad parameter is 400: a typo must not read as "no errors".
func noErrorsHandler(store event.Store, previews *event.PreviewRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if err := waitapi.CheckParams(q, "since", "until", "project", "include", "fail_status"); err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		now, err := store.Cursor(r.Context())
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		since, err := event.SinceParam(q, now)
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		var until *event.Cursor
		if q.Has("until") {
			c, err := event.ParseCursor("until", q.Get("until"))
			if err != nil {
				writeError(w, err.Error(), http.StatusBadRequest)
				return
			}
			until = &c
		}
		if since != nil && until != nil && until.Before(*since) {
			writeError(w, "until: earlier than since", http.StatusBadRequest)
			return
		}
		failStatus := http.StatusOK
		if v := q.Get("fail_status"); v != "" {
			if failStatus, err = strconv.Atoi(v); err != nil || failStatus < 400 || failStatus > 599 {
				writeError(w, "fail_status: an HTTP status from 400 to 599", http.StatusBadRequest)
				return
			}
		}
		include := q.Get("include")
		if include == "" {
			include = "sentry"
		}

		count := 0
		violations := []violation{}
		seen := map[string]bool{}
		for _, source := range strings.Split(include, ",") {
			source = strings.TrimSpace(source)
			eventType, ok := failureSources[source]
			if !ok {
				writeError(w, "include: "+strconv.Quote(source)+" is not one of sentry, monolog_error, proxy_5xx", http.StatusBadRequest)
				return
			}
			if previews.Get(eventType) == nil {
				// Its events are not stored, so "ok" would say nothing.
				writeError(w, "include: "+source+" cannot be checked, the "+eventType+" module is off", http.StatusBadRequest)
				return
			}
			if seen[source] {
				continue
			}
			seen[source] = true

			check := func(project string, only func(event.Event) bool) error {
				opts := event.FindOptions{Type: eventType, Project: project, Since: since, UpTo: until, Limit: failurePage}
				for ; ; opts.Offset += failurePage {
					page, err := store.FindAll(r.Context(), opts)
					if err != nil {
						return err
					}
					for _, ev := range page {
						msg, failed := previews.Failure(ev.Type, ev.Payload)
						if !failed || (only != nil && !only(ev)) {
							continue
						}
						count++
						if len(violations) < maxViolations {
							violations = append(violations, violation{
								Source: source, UUID: ev.UUID, Type: ev.Type, Project: ev.Project,
								Timestamp: ev.Timestamp, Message: event.TruncateText(msg, 500),
							})
						}
					}
					if len(page) < failurePage {
						return nil
					}
				}
			}
			project := q.Get("project")
			err := check(project, nil)
			if err == nil && source == "proxy_5xx" && project != "" && project != defaultProject {
				// The HTTP proxy knows no project: its calls are in the
				// default one, whichever app made them.
				err = check(defaultProject, isProxied)
			}
			if err != nil {
				writeError(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}

		status := http.StatusOK
		if count > 0 {
			status = failStatus
		}
		waitapi.JSON(w, status, map[string]any{"ok": count == 0, "error_count": count, "violations": violations})
	}
}

// isProxied reports whether an HTTP dump came through the HTTP proxy.
func isProxied(ev event.Event) bool {
	var p struct {
		Proxy bool `json:"proxy"`
	}
	return json.Unmarshal(ev.Payload, &p) == nil && p.Proxy
}
