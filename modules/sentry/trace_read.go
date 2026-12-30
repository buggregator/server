package sentry

import (
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// handleTraceRead answers GET /api/traces/{traceId}/text and /spans: one trace,
// with or without a root transaction. own is the parameter of the route beside
// project; answer reads it before the trace is looked for.
func handleTraceRead(db *sql.DB, own string, answer func(q url.Values) (func(http.ResponseWriter, *traceView), error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, err := waitapi.Query(r)
		if err == nil {
			err = waitapi.CheckParams(q, "project", own)
		}
		if err == nil {
			err = waitapi.CheckOnce(q)
		}
		var write func(http.ResponseWriter, *traceView)
		if err == nil {
			write, err = answer(q)
		}
		if err != nil {
			waitapi.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id, in := r.PathValue("traceId"), ""
		var v *traceView
		for _, id := range slices.Compact([]string{id, strings.ToLower(id), strings.ToUpper(id)}) {
			if v, err = loadTraceView(r.Context(), db, id, q["project"]); v != nil || err != nil {
				break
			}
		}
		if err != nil {
			waitapi.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if v == nil {
			if q.Has("project") {
				in = " in project " + strconv.Quote(q.Get("project"))
			}
			waitapi.Error(w, fmt.Sprintf("no trace %q%s: it may have been deleted, GET /api/traces/find lists the current ones", id, in), http.StatusNotFound)
			return
		}
		write(w, v)
	}
}

func handleTraceText(db *sql.DB) http.HandlerFunc {
	return handleTraceRead(db, "max_length", func(q url.Values) (func(http.ResponseWriter, *traceView), error) {
		maxLength, err := httpserver.MaxLengthParam(q)
		return func(w http.ResponseWriter, v *traceView) {
			httpserver.WriteText(w, httpserver.CutText(v.text(db), maxLength))
		}, err
	})
}

func handleTraceSpans(db *sql.DB) http.HandlerFunc {
	return handleTraceRead(db, "max_spans", func(q url.Values) (func(http.ResponseWriter, *traceView), error) {
		maxSpans := agentSpansDefault
		if q.Has("max_spans") {
			n, err := strconv.ParseUint(q.Get("max_spans"), 10, 31)
			if err != nil || n < 1 || n > agentSpansMax {
				return nil, fmt.Errorf("max_spans: a whole number from 1 to %d", agentSpansMax)
			}
			maxSpans = int(n)
		}
		return func(w http.ResponseWriter, v *traceView) { waitapi.JSON(w, http.StatusOK, v.object(db, maxSpans)) }, nil
	})
}

const (
	textIndentMax    = 40  // levels of the tree that still move to the right
	textAttributeMax = 300 // characters of one attribute
)

// text is the trace to read: what it is, the repeated queries, the tree of the
// spans with their attributes, and the errors.
func (v *traceView) text(db *sql.DB) string {
	var b strings.Builder
	names := func(one string, values []string) string {
		if len(values) > 1 {
			one += "s"
		}
		if len(values) == 0 {
			return ""
		}
		return ", " + one + " " + strings.Join(values, "/")
	}
	fmt.Fprintf(&b, "trace %s, %s%s%s%s, status %s, updated at %s\n", v.id, plural(len(v.nodes), "span"), names("service", v.services),
		names("source", v.sources), names("project", v.projects), v.summary.status(v.head().status),
		time.UnixMicro(v.changedAt).UTC().Format("2006-01-02T15:04:05.000Z"))
	if v.root == nil {
		b.WriteString("the root transaction has not arrived\n")
	}

	if groups := v.nPlusOne(db); len(groups) > 0 {
		slices.SortStableFunc(groups, func(a, b map[string]any) int {
			return int(b["total_ms"].(float64)*100) - int(a["total_ms"].(float64)*100)
		})
		b.WriteString("\nfindings, the heaviest first:\n")
		for _, g := range groups {
			fmt.Fprintf(&b, "- n_plus_one: %s, %.2f ms in total", plural(g["count"].(int), "span"), g["total_ms"])
			if id, _ := g["transaction_id"].(*string); id != nil && v.transactions[*id] != "" {
				fmt.Fprintf(&b, ", in transaction \"%s\"", event.Shorten(v.transactions[*id]))
			}
			if origin, _ := g["origin"].(*string); origin != nil {
				b.WriteString(", from " + *origin)
			}
			fmt.Fprintf(&b, ", first id:%s\n  %s\n", g["span_ids"].([]string)[0], g["query"])
		}
	}
	if errors := v.errors(db); len(errors) > 0 {
		b.WriteString("\nerrors, the newest first:\n")
		for _, e := range errors {
			kind, _ := e["exception_type"].(string)
			value, _ := e["exception_value"].(string)
			fmt.Fprintf(&b, "- %s", event.Shorten(event.Labeled(kind, value)))
			if frame, ok := e["frame"].(map[string]any); ok {
				fmt.Fprintf(&b, " at %v:%v", frame["file"], frame["line"])
			}
			fmt.Fprintf(&b, ", event %s\n", e["uuid"])
		}
	}
	b.WriteString("\n")
	v.writeTree(&b)
	return b.String()
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// writeTree writes every node once, under its parent; one whose parent is not in
// the trace, or is below it itself, is at the top.
func (v *traceView) writeTree(b *strings.Builder) {
	nodes := slices.Clone(v.nodes)
	slices.SortStableFunc(nodes, compareStart)
	base := v.start
	ids := map[string]bool{}
	children := map[string][]int{}
	for i, n := range nodes {
		if n.spanID != "" {
			ids[n.spanID] = true
		}
		if n.parentID != "" && n.parentID != n.spanID {
			children[n.parentID] = append(children[n.parentID], i)
		}
	}
	written := make([]bool, len(nodes))
	var write func(i, depth int)
	write = func(i, depth int) {
		if written[i] {
			return
		}
		written[i] = true
		n := nodes[i]
		indent := strings.Repeat("  ", min(depth, textIndentMax))
		b.WriteString(indent + "- " + event.Shorten(n.name()))
		if from, ok := millisBetween(base, n.start).(float64); ok {
			fmt.Fprintf(b, " [+%.2f ms", from)
			if took, ok := millisBetween(n.start, n.end).(float64); ok {
				fmt.Fprintf(b, ", %.2f ms", took)
			}
			b.WriteString("]")
		}
		if n.isError {
			b.WriteString(" ERROR " + n.status)
		}
		if n.service != "" {
			b.WriteString(" service:" + n.service)
		}
		b.WriteString(" id:" + n.spanID + "\n")
		for _, key := range slices.Sorted(maps.Keys(n.attributes)) {
			value := n.attributes[key]
			if key == "otel.resource" || key == "otel.scope" || value == nil || value == "" {
				continue // the same on every span of a service
			}
			text, ok := value.(string)
			if !ok {
				text = event.JSONText(value)
			}
			text = strings.Join(strings.Fields(text), " ")
			if r := []rune(text); len(r) > textAttributeMax {
				text = string(r[:textAttributeMax]) + "…"
			}
			b.WriteString(indent + "    " + key + "=" + text + "\n")
		}
		if n.spanID == "" {
			return
		}
		for _, child := range children[n.spanID] {
			write(child, depth+1)
		}
	}
	for i, n := range nodes {
		if n.parentID == "" || n.parentID == n.spanID || !ids[n.parentID] {
			write(i, 0)
		}
	}
	for i := range nodes { // a loop of parents
		write(i, 0)
	}
}
