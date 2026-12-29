package sentry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// nPlusOneThreshold is how many spans of one transaction must run the same
// normalized query before the trace reports it as an N+1 pattern.
const nPlusOneThreshold = 5

var (
	sqlStringLit   = regexp.MustCompile(`'(?:[^']|'')*'`)
	sqlPgParam     = regexp.MustCompile(`\$\d+\b`)
	sqlNumberLit   = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	sqlInList      = regexp.MustCompile(`(?i)\bIN\s*\(\s*\?(?:\s*,\s*\?)*\s*\)`)
	sqlValuesList  = regexp.MustCompile(`(?i)\bVALUES\s*\(\s*\?(?:\s*,\s*\?)*\s*\)(?:\s*,\s*\(\s*\?(?:\s*,\s*\?)*\s*\))*`)
	sqlWhitespaces = regexp.MustCompile(`\s+`)
)

// normalizeSQL turns a query into its shape: string and number literals and
// numbered placeholders become ?, an IN list or a VALUES list of any length
// becomes one ?, whitespace collapses. Two queries that differ only in their
// parameters normalize to the same text.
func normalizeSQL(q string) string {
	q = sqlStringLit.ReplaceAllString(q, "?")
	q = sqlPgParam.ReplaceAllString(q, "?")
	q = sqlNumberLit.ReplaceAllString(q, "?")
	q = sqlInList.ReplaceAllString(q, "IN (?)")
	q = sqlValuesList.ReplaceAllString(q, "VALUES (?)")
	q = sqlWhitespaces.ReplaceAllString(q, " ")
	return strings.TrimSpace(q)
}

// nPlusOneSpan is the part of a database span the detector reads.
type nPlusOneSpan struct {
	SpanID        string
	TransactionID string
	Request       string // the span of the request, when the transaction does not tell
	Description   string
	DurationMS    float64
	Attributes    string // JSON object, may be empty
	Scope         string // the OpenTelemetry instrumentation that wrote it
}

// detectNPlusOne groups database spans by transaction and normalized query
// and returns the groups of at least nPlusOneThreshold spans, most repeated
// first. origin is the code place (code.filepath:code.lineno) of the first
// span that has one; sentry-laravel writes it only for queries slower than
// SENTRY_TRACE_SQL_ORIGIN_THRESHOLD_MS (100 ms by default).
func detectNPlusOne(spans []nPlusOneSpan) []map[string]any {
	type group struct {
		txn, query string
		count      int
		totalMS    float64
		origin     string
		spanIDs    []string
		first      int
	}
	groups := map[string]*group{}
	// A library over a driver (SQLAlchemy over psycopg2) writes each query
	// twice, once per instrumentation: only the one that saw most counts.
	most := map[string]*group{}
	for i, s := range spans {
		q := normalizeSQL(s.Description)
		if q == "" {
			continue
		}
		key := s.TransactionID + "\x00" + s.Request + "\x00" + q
		g := groups[key+"\x00"+s.Scope]
		if g == nil {
			g = &group{txn: s.TransactionID, query: q, first: i}
			groups[key+"\x00"+s.Scope] = g
		}
		g.count++
		if m := most[key]; m == nil || g.count > m.count {
			most[key] = g
		}
		g.totalMS += s.DurationMS
		g.spanIDs = append(g.spanIDs, s.SpanID)
		if g.origin == "" {
			g.origin = spanOrigin(s.Attributes)
		}
	}

	var found []*group
	for _, g := range most {
		if g.count >= nPlusOneThreshold {
			found = append(found, g)
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].count != found[j].count {
			return found[i].count > found[j].count
		}
		if found[i].totalMS != found[j].totalMS {
			return found[i].totalMS > found[j].totalMS
		}
		return found[i].first < found[j].first
	})

	result := make([]map[string]any, 0, len(found))
	for _, g := range found {
		result = append(result, map[string]any{
			"transaction_id": nullIfEmpty(g.txn),
			"query":          g.query,
			"count":          g.count,
			"total_ms":       math.Round(g.totalMS*100) / 100,
			"origin":         nullIfEmpty(g.origin),
			"span_ids":       g.spanIDs,
		})
	}
	return result
}

// spanOrigin reads code.filepath and code.lineno from a span's attributes.
func spanOrigin(attrsJSON string) string {
	if attrsJSON == "" {
		return ""
	}
	var attrs map[string]any
	if json.Unmarshal([]byte(attrsJSON), &attrs) != nil {
		return ""
	}
	file, _ := attrs["code.filepath"].(string)
	if file == "" {
		return ""
	}
	switch line := attrs["code.lineno"].(type) {
	case float64:
		return fmt.Sprintf("%s:%d", file, int(line))
	case string:
		if line != "" {
			return file + ":" + line
		}
	}
	return file
}

// sqlTxnControl matches START TRANSACTION, COMMIT WORK, SAVEPOINT x and the like.
var sqlTxnControl = regexp.MustCompile(`(?i)^\s*(?:(?:start|begin|end|set)\s+(?:work|tran|transaction|deferred|immediate|exclusive|isolation|read)\b|(?:commit|rollback|savepoint|release)\b)`)

// spanQuery is the query a database span ran, "" when it names none.
//
// A db.* op has it in the description. A plain "db" may hold anything: an
// OpenTelemetry span is named "SELECT" or "SELECT shop" whatever it asked, and
// both OpenTelemetry and Sentry Python send "connect". So the query attribute
// goes first, an OpenTelemetry name never counts, nor does a single word or a
// statement that only opens or closes a database transaction. A
// key-value store's statement has its keys masked ("GET ?"): different reads
// look the same.
func spanQuery(op, source, description, attrsJSON string) string {
	if op != "db" {
		return description
	}
	var attrs map[string]any
	_ = json.Unmarshal([]byte(attrsJSON), &attrs)
	attr := func(key string) string { s, _ := attrs[key].(string); return s }
	switch firstNonEmpty(attr("db.system.name"), attr("db.system")) {
	case "redis", "valkey", "memcached":
		return ""
	}
	q := firstNonEmpty(attr("db.query.text"), attr("db.statement"))
	if q == "" && source != sourceOTel {
		q = description
	}
	if len(strings.Fields(q)) < 2 || sqlTxnControl.MatchString(q) {
		return ""
	}
	return q
}

// spanScope is the name of the OpenTelemetry instrumentation that wrote a span.
func spanScope(source, attrsJSON string) string {
	if source != sourceOTel {
		return ""
	}
	var attrs struct {
		Scope struct {
			Name string `json:"name"`
		} `json:"otel.scope"`
	}
	_ = json.Unmarshal([]byte(attrsJSON), &attrs)
	return attrs.Scope.Name
}

// handleOp matches the span of a request or a message that the service handles.
// OpenTelemetry sends it with its caller's span in one batch, when the service
// called itself: then it is no transaction.
var handleOp = regexp.MustCompile(`^(http\.server|server|consumer)$|^queue\.(process|receive|consume|settle|task)`)

// setTransactions gives the spans stored without a transaction (OTLP, streamed
// Sentry spans) the nearest one above them, and the request they belong to. A
// trace may hold many requests, and the same query once in each is no N+1. A
// request that a service sent to itself is no transaction (handleOp).
func setTransactions(db *sql.DB, spans []nPlusOneSpan, traceID, projectClause string, projectArgs []any) error {
	args := append([]any{traceID}, projectArgs...)
	type node struct{ parent, op string }
	nodes := map[string]node{}
	txns := map[string]string{}
	read := func(query string, add func(a, b, c string)) error {
		rows, err := db.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a, b, c string
			if err := rows.Scan(&a, &b, &c); err != nil {
				return err
			}
			add(a, b, c)
		}
		return rows.Err()
	}
	if err := read(`SELECT span_id, COALESCE(parent_span_id, ''), COALESCE(op, '') FROM sentry_spans
		WHERE trace_id = ? AND span_id IS NOT NULL`+projectClause,
		func(id, parent, op string) { nodes[id] = node{parent, op} }); err != nil {
		return err
	}
	if err := read(`SELECT COALESCE(CASE WHEN json_valid(t.payload) THEN `+txnSpanIDSQL+` END, ''), t.id, ''
		FROM sentry_transactions t WHERE t.trace_id = ?`+projectClause,
		func(id, txn, _ string) { txns[id] = txn }); err != nil {
		return err
	}

	// Each span is walked once; a loop of parents ends at a span seen before.
	type owner struct{ txn, request string }
	owners := map[string]owner{}
	var path []string
	for i := range spans {
		if spans[i].TransactionID != "" {
			continue
		}
		path = path[:0]
		var found owner
		for id := spans[i].SpanID; id != ""; id = nodes[id].parent {
			if o, ok := owners[id]; ok {
				found = o
				break
			}
			if txn := txns[id]; txn != "" {
				found = owner{txn, id}
				owners[id] = found
				break
			}
			owners[id] = owner{}
			path = append(path, id)
		}
		// Down again: a handler starts a request of its own.
		for j := len(path) - 1; j >= 0; j-- {
			if handleOp.MatchString(nodes[path[j]].op) {
				found.request = path[j]
			}
			owners[path[j]] = found
		}
		spans[i].TransactionID, spans[i].Request = found.txn, found.request
	}
	return nil
}

// loadNPlusOne runs detectNPlusOne over a trace's database spans.
func loadNPlusOne(db *sql.DB, traceID string, projectClause string, projectArgs []any) []map[string]any {
	rows, err := db.Query(
		`SELECT span_id, transaction_id, COALESCE(op, ''), source, description, start_ts, end_ts, duration_ms, attributes
		FROM sentry_spans WHERE trace_id = ? AND peer_type = 'db'`+projectClause+` ORDER BY start_ts`,
		append([]any{traceID}, projectArgs...)...,
	)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	var spans []nPlusOneSpan
	orphans := 0 // spans stored without a transaction
	for rows.Next() {
		var (
			spanID, op, source string
			txnID, desc, attrs sql.NullString
			startTS, endTS     sql.NullString
			durationMS         sql.NullInt64
		)
		if rows.Scan(&spanID, &txnID, &op, &source, &desc, &startTS, &endTS, &durationMS, &attrs) != nil {
			continue
		}
		// duration_ms is whole milliseconds, and a repeated query often takes
		// less than one: sum the precise span times when both are known.
		dur := float64(durationMS.Int64)
		if st, err := parseRFC3339(startTS.String); err == nil {
			if et, err := parseRFC3339(endTS.String); err == nil && !et.Before(st) {
				dur = float64(et.Sub(st).Microseconds()) / 1000
			}
		}
		spans = append(spans, nPlusOneSpan{
			SpanID:        spanID,
			TransactionID: txnID.String,
			Description:   spanQuery(op, source, desc.String, attrs.String),
			DurationMS:    dur,
			Attributes:    attrs.String,
			Scope:         spanScope(source, attrs.String),
		})
		if txnID.String == "" {
			orphans++
		}
	}
	rows.Close() // one connection: the next queries need it
	if orphans >= nPlusOneThreshold {
		if err := setTransactions(db, spans, traceID, projectClause, projectArgs); err != nil {
			return []map[string]any{}
		}
	}
	return detectNPlusOne(spans)
}
