package sentry

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
)

// A traceView is a trace as GET /api/traces/find, /text and /spans give it: with
// or without a root transaction, over the projects asked for. The rules are
// those of Buggregator Trap's MCP tools traces_list and trace_get.

// traceNode is a span or a transaction of a trace.
type traceNode struct {
	spanID, parentID, op, description, status string
	source, service, project                  string
	peerType, peerAddress                     string
	start, end                                *int64 // unix microseconds, nil when unknown
	isError                                   bool
	txnID                                     string // of a transaction
	profile                                   string
	attributes                                map[string]any
}

type traceView struct {
	id           string
	changedAt    int64             // unix microseconds
	nodes        []traceNode       // in the order they came; the spans first
	root         *traceNode        // the root transaction, nil while none has come
	transactions map[string]string // their names by id
	summary      traceSummary
	logs         int // of every source

	start, end       *int64
	sources          []string // Sentry first
	services         []string // in the order they started
	projects         []string
	projectSQL       string // what narrows the other queries to the projects
	projectArguments []any
}

// projectsClause is " AND …" for the rows of any of projects; "" for none.
func projectsClause(projects []string, column string) (string, []any) {
	if len(projects) == 0 {
		return "", nil
	}
	args := make([]any, len(projects))
	for i, p := range projects {
		args[i] = p
	}
	return " AND COALESCE(NULLIF(" + column + ", ''), 'default') IN (?" + strings.Repeat(", ?", len(projects)-1) + ")", args
}

// loadTraceView reads the part of a trace that projects have (none: all of it);
// nil when there is none.
func loadTraceView(ctx context.Context, db *sql.DB, traceID string, projects []string) (*traceView, error) {
	v := &traceView{id: traceID, sources: []string{}, services: []string{}, projects: []string{}, transactions: map[string]string{}}
	v.projectSQL, v.projectArguments = projectsClause(projects, "project_id")
	args := append([]any{traceID}, v.projectArguments...)

	err := db.QueryRowContext(ctx, `SELECT `+traceStoredSQL+` FROM sentry_traces WHERE trace_id = ?`, traceID).Scan(&v.changedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	read := func(query string, add func(n traceNode)) error {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n traceNode
			var spanID, parent, op, description, status, start, end, service, project, peerType, peerAddress, profile, attributes sql.NullString
			var duration sql.NullInt64
			if err := rows.Scan(&spanID, &parent, &op, &description, &status, &start, &end, &duration, &n.source, &service, &project,
				&peerType, &peerAddress, &n.isError, &n.txnID, &profile, &attributes); err != nil {
				return err
			}
			n.spanID, n.parentID, n.op, n.description, n.status = spanID.String, parent.String, op.String, description.String, status.String
			n.service, n.project, n.peerType, n.peerAddress, n.profile = service.String, projectKey(project.String), peerType.String, peerAddress.String, profile.String
			n.start, n.end = storedMicros(start.String), storedMicros(end.String)
			if n.end == nil && n.start != nil && duration.Valid {
				after := *n.start + duration.Int64*1000
				n.end = &after
			}
			_ = json.Unmarshal([]byte(attributes.String), &n.attributes)
			add(n)
		}
		return rows.Err()
	}
	if err := read(`SELECT span_id, parent_span_id, op, description, status, start_ts, end_ts, duration_ms, source, service_name, project_id,
			peer_type, peer_address, is_error <> 0, '', NULL, attributes
		FROM sentry_spans WHERE trace_id = ?`+v.projectSQL+` ORDER BY rowid`, func(n traceNode) {
		seen[n.spanID] = true
		v.nodes = append(v.nodes, n)
	}); err != nil {
		return nil, err
	}
	// A transaction and a span of the same id are one span, the span; the root
	// keeps the fields of the transaction.
	var root *traceNode
	if err := read(`SELECT `+txnSpanIDSQL+`, parent_span_id, op, transaction_name, status, start_ts, end_ts, duration_ms, source, service_name, project_id,
			NULL, NULL, status IS NOT NULL AND status IN `+errorStatusSQL+`, id, (SELECT e.uuid FROM events e WHERE e.uuid = t.profile_uuid),
			COALESCE(json_extract(payload, '$.attributes'), json_extract(payload, '$.data'), json_extract(payload, '$.contexts.trace.data'))
		FROM sentry_transactions t WHERE trace_id = ?`+v.projectSQL+` ORDER BY rowid`, func(n traceNode) {
		v.transactions[n.txnID] = n.description
		if !seen[n.spanID] {
			v.nodes = append(v.nodes, n)
		}
		if root == nil || rootBefore(n, *root) {
			r := n
			root = &r
		}
	}); err != nil {
		return nil, err
	}
	if len(v.nodes) == 0 {
		return nil, nil
	}
	v.root = root
	v.sum()
	return v, v.count(ctx, db)
}

// rootBefore is rootOrder: no parent first, then the earlier start, a known one
// before an unknown one, then the lower id.
func rootBefore(a, b traceNode) bool {
	if (a.parentID == "") != (b.parentID == "") {
		return a.parentID == ""
	}
	return cmp.Or(compareStart(a, b), cmp.Compare(a.txnID, b.txnID)) < 0
}

func compareStart(a, b traceNode) int {
	switch {
	case a.start == nil && b.start == nil:
		return 0
	case a.start == nil:
		return 1
	case b.start == nil:
		return -1
	}
	return cmp.Compare(*a.start, *b.start)
}

// storedMicros is a stored time in unix microseconds, nil for none.
func storedMicros(s string) *int64 {
	t, err := parseRFC3339(s)
	if err != nil {
		return nil
	}
	at := t.UnixMicro()
	return &at
}

// sum works out what the nodes tell of the trace.
func (v *traceView) sum() {
	started := map[string]*traceNode{}
	for i := range v.nodes {
		n := &v.nodes[i]
		if n.isError {
			v.summary.FailedSpans++
		}
		if n.start != nil && (v.start == nil || *n.start < *v.start) {
			v.start = n.start
		}
		if n.start != nil && n.end != nil && (v.end == nil || *n.end > *v.end) {
			v.end = n.end
		}
		if !slices.Contains(v.sources, n.source) {
			v.sources = append(v.sources, n.source)
		}
		if !slices.Contains(v.projects, n.project) {
			v.projects = append(v.projects, n.project)
		}
		if n.service == "" {
			continue
		}
		if first, ok := started[n.service]; !ok {
			v.services = append(v.services, n.service)
			started[n.service] = n
		} else if compareStart(*n, *first) < 0 {
			started[n.service] = n
		}
	}
	v.summary.SpanCount = len(v.nodes)
	slices.SortStableFunc(v.services, func(a, b string) int {
		return cmp.Or(compareStart(*started[a], *started[b]), strings.Compare(a, b))
	})
	slices.SortFunc(v.sources, func(a, b string) int { return strings.Compare(b, a) }) // sentry, otel
	slices.Sort(v.projects)
}

// count reads the errors and the log lines of the trace. Monolog records are
// found by the facet of their trace.
func (v *traceView) count(ctx context.Context, db *sql.DB) error {
	monolog, monologArgs := strings.Replace(v.projectSQL, "project_id", "e.project", 1), v.projectArguments
	var args []any
	for range 2 {
		args = append(append(args, v.id), v.projectArguments...)
	}
	args = append(append(args, v.id), monologArgs...)
	var monologLines, monologErrors int
	err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sentry_error_events WHERE trace_id = ?`+v.projectSQL+`),
			l.n, l.errors, m.n, m.errors
		FROM (SELECT COUNT(*) AS n, COALESCE(SUM(level IN `+errorLogLevelsSQL+`), 0) AS errors FROM sentry_logs WHERE trace_id = ?`+v.projectSQL+`) l,
			(SELECT COUNT(*) AS n, COALESCE(SUM(lower(COALESCE(json_extract(e.payload, '$.level_name'), ''))
					IN ('error', 'critical', 'alert', 'emergency', 'fatal')), 0) AS errors
				FROM event_facets f CROSS JOIN events e ON e.uuid = f.uuid
				WHERE f.key = 'trace' AND f.value = ? AND +e.type = 'monolog'`+monolog+`) m`, args...).
		Scan(&v.summary.Exceptions, &v.logs, &v.summary.ErrorLogs, &monologLines, &monologErrors)
	if err != nil {
		return err
	}
	v.logs += monologLines
	v.summary.ErrorLogs += monologErrors
	return nil
}

// head is the root, or the span that stands for it while no transaction has
// come: the earliest without a parent, else the earliest whose parent is not
// there.
func (v *traceView) head() *traceNode {
	if v.root != nil {
		return v.root
	}
	ids := map[string]bool{}
	for _, n := range v.nodes {
		ids[n.spanID] = true
	}
	var best *traceNode
	rank := func(n *traceNode) int {
		switch {
		case n.parentID == "":
			return 0
		case !ids[n.parentID]:
			return 1
		}
		return 2
	}
	for i := range v.nodes {
		n := &v.nodes[i]
		if best == nil || cmp.Or(rank(n)-rank(best), compareStart(*n, *best)) < 0 {
			best = n
		}
	}
	return best
}

func (v *traceView) durationMS() any { return millisBetween(v.start, v.end) }

func millisBetween(from, to *int64) any {
	if from == nil || to == nil {
		return nil
	}
	return float64(max(*to-*from, 0)) / 1000
}

// unixOrNil is a time in unix seconds.
func unixOrNil(at *int64) any {
	if at == nil {
		return nil
	}
	return float64(*at) / 1e6
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (v *traceView) nPlusOne(db *sql.DB) []map[string]any {
	return loadNPlusOne(db, v.id, v.projectSQL, v.projectArguments)
}

// row is the trace in a list.
func (v *traceView) row(nPlusOne int) map[string]any {
	head := v.head()
	res := v.summary.fields(head.status)
	delete(res, "status")
	for k, x := range map[string]any{
		"trace_id": v.id, "transaction_id": nil, "transaction_name": orNil(head.description), "op": orNil(head.op),
		"status": v.summary.status(head.status), "root_status": head.status, "timestamp": unixOrNil(head.start),
		"updated_timestamp": float64(v.changedAt) / 1e6, "duration_ms": v.durationMS(),
		"services": v.services, "sources": v.sources, "projects": v.projects, "n_plus_one_count": nPlusOne,
	} {
		res[k] = x
	}
	if v.root != nil {
		res["transaction_id"] = v.root.txnID
	}
	return res
}

// span is a node as an item of the flat list; its offset counts from base.
func (n traceNode) span(base *int64) map[string]any {
	res := map[string]any{
		"span_id": cmp.Or(n.spanID, n.txnID), "parent_span_id": orNil(n.parentID), "op": orNil(n.op), "description": orNil(n.description),
		"status": orNil(n.status), "start_offset_ms": nil, "duration_ms": millisBetween(n.start, n.end), "is_error": n.isError,
		"source": n.source, "service_name": orNil(n.service), "peer_type": orNil(n.peerType), "peer_address": orNil(n.peerAddress),
		"attributes": nil,
	}
	if n.start != nil && base != nil {
		res["start_offset_ms"] = float64(*n.start-*base) / 1000
	}
	if len(n.attributes) > 0 {
		res["attributes"] = n.attributes
	}
	if n.txnID != "" {
		res["is_transaction"], res["transaction_id"] = true, n.txnID
	}
	return res
}

// others are the nodes but the root transaction, the earliest start first.
func (v *traceView) others() []traceNode {
	nodes := slices.Clone(v.nodes)
	if v.root != nil {
		nodes = slices.DeleteFunc(nodes, func(n traceNode) bool { return n.txnID == v.root.txnID })
	}
	slices.SortStableFunc(nodes, compareStart)
	return nodes
}

// object is the trace for code, with at most maxSpans spans.
func (v *traceView) object(db *sql.DB, maxSpans int) map[string]any {
	base := v.start
	var transaction any
	rootStatus := v.head().status
	if r := v.root; r != nil {
		if r.start != nil {
			base = r.start
		}
		t := map[string]any{
			"id": r.txnID, "transaction_name": orNil(r.description), "op": orNil(r.op), "status": r.status, "is_error": r.isError,
			"timestamp": unixOrNil(r.start), "end_timestamp": unixOrNil(r.end), "duration_ms": millisBetween(r.start, r.end),
			"sources": v.sources, "span_id": orNil(r.spanID), "parent_span_id": orNil(r.parentID), "source": r.source,
			"service_name": orNil(r.service), "profile_uuid": orNil(r.profile), "attributes": nil,
		}
		if len(r.attributes) > 0 {
			t["attributes"] = r.attributes
		}
		transaction = t
	}
	nodes := v.others()
	spans := make([]map[string]any, 0, min(len(nodes), maxSpans))
	for _, n := range nodes[:min(len(nodes), maxSpans)] {
		spans = append(spans, n.span(base))
	}
	res := map[string]any{
		"trace_id": v.id, "duration_ms": v.durationMS(), "transaction": transaction, "summary": v.summary.fields(rootStatus),
		"spans": spans, "n_plus_one": v.nPlusOne(db), "related_errors": v.errors(db), "related_log_count": v.logs,
	}
	if len(nodes) > maxSpans {
		res["spans_omitted"] = map[string]any{"reason": "too_many", "count": len(nodes), "limit": maxSpans}
	}
	return res
}

// errors are the Sentry errors of the trace, the newest first.
func (v *traceView) errors(db *sql.DB) []map[string]any {
	found := loadRelatedErrors(db, v.id, v.projectSQL, v.projectArguments)
	for i, e := range found {
		var at any
		if t, err := time.Parse(time.RFC3339Nano, e["event_ts"].(string)); err == nil {
			at = math.Round(float64(t.UnixMicro())) / 1e6
		}
		str := func(k string) any { s, _ := e[k].(string); return orNil(s) }
		res := map[string]any{
			"uuid": e["id"], "span_id": str("span_id"), "exception_type": str("exception_type"), "exception_value": str("exception_value"),
			"frame": e["frame"], "timestamp": at,
		}
		if frame, _ := e["frame"].(map[string]any); frame == nil {
			res["frame"] = nil // and no nil map
		}
		found[i] = res
	}
	return found
}
