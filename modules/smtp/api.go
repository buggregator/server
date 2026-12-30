package smtp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// MessageFilter holds filter criteria for SMTP message queries.
type MessageFilter struct {
	To              string
	From            string
	Cc              string
	Subject         string
	SubjectContains string
	SubjectRegex    *regexp.Regexp // nil: any subject
	BodyContains    string
	Project         string
	Since           float64 // unix timestamp (seconds)
	Until           float64 // unix timestamp (seconds)
	Limit           int
	Offset          int
	Order           string // "asc" or "desc"
}

// Link represents a URL extracted from a message.
type Link struct {
	URL    string `json:"url"`
	Text   string `json:"text,omitempty"`
	Source string `json:"source"` // "html" or "text"
}

// registerSMTPAPI adds the /api/smtp routes; protect is the API auth middleware.
func registerSMTPAPI(mux *http.ServeMux, store event.Store, mod *Module, protect func(http.Handler) http.Handler) {
	route := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, protect(h)) }
	route("GET /api/smtp/cursor", handleCursor())
	route("GET /api/smtp/stats", handleStats(mod.db))
	route("DELETE /api/smtp/messages", handleDeleteMessages(store))
	// /wait must be registered before the plain /messages pattern.
	route("GET /api/smtp/messages/wait", handleMessagesWait(store, mod))
	route("GET /api/smtp/messages", handleMessages(store, mod))
	route("GET /api/smtp/message/{uuid}/raw", handleRaw(store))
	route("GET /api/smtp/message/{uuid}/links", handleLinks(store))
	route("GET /api/smtp/message/{uuid}/codes", handleCodes(store))
	rl := mod.relay
	if rl == nil {
		rl = newRelay(RelayConfig{})
	}
	route("GET /api/smtp/relay", handleRelayInfo(rl))
	route("POST /api/smtp/release/{uuid}", handleRelease(store, rl))
}

// handleCursor returns the current server time as a cursor token.
// E2E tests grab the cursor before triggering an action, then pass it as
// `since` to the search / wait endpoints to avoid picking up stale messages.
func handleCursor() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cursor := time.Now().UTC().Format(time.RFC3339Nano)
		smtpJSON(w, map[string]string{"cursor": cursor})
	}
}

// handleMessages returns SMTP messages matching the given filter.
func handleMessages(store event.Store, mod *Module) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, err := parseFilter(r)
		if err != nil {
			smtpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		uuids, err := mod.findMails(r.Context(), f, 0)
		if err != nil {
			smtpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if f.Order == "asc" {
			slices.Reverse(uuids)
		}
		total := len(uuids)

		// Only the messages of the page are loaded whole.
		uuids = uuids[min(f.Offset, total):]
		if f.Limit > 0 && len(uuids) > f.Limit {
			uuids = uuids[:f.Limit]
		}
		page := make([]event.Event, 0, len(uuids))
		for _, uuid := range uuids {
			ev, err := store.FindByUUID(r.Context(), uuid)
			if err != nil {
				smtpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if ev != nil { // nil: deleted meanwhile
				page = append(page, *ev)
			}
		}

		smtpJSON(w, map[string]any{
			"data": page,
			"meta": map[string]any{
				"total":  total,
				"limit":  f.Limit,
				"offset": f.Offset,
			},
		})
	}
}

// findMails returns the uuids of the stored messages that match f, newest
// first, at most limit (0: all). Project and time are matched by the
// database. The rest is in the payload: it is read one message at a time, as
// the source of a mail with attachments takes megabytes.
func (m *Module) findMails(ctx context.Context, f MessageFilter, limit int) ([]string, error) {
	query, args := `SELECT uuid FROM events WHERE type = 'smtp'`, []any{}
	if f.Project != "" {
		query += ` AND project = ?`
		args = append(args, f.Project)
	}
	if f.Since > 0 {
		query += ` AND CAST(timestamp AS REAL) >= ?`
		args = append(args, f.Since)
	}
	if f.Until > 0 {
		query += ` AND CAST(timestamp AS REAL) <= ?`
		args = append(args, f.Until)
	}
	uuids, err := m.mailUUIDs(ctx, query+` ORDER BY timestamp DESC`, args...)
	if err != nil {
		return nil, err
	}
	if !f.readsPayload() {
		if limit > 0 && len(uuids) > limit {
			uuids = uuids[:limit]
		}
		return uuids, nil
	}

	stmt, err := m.db.PrepareContext(ctx, `SELECT payload FROM events WHERE uuid = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	var found []string
	for _, uuid := range uuids {
		var payload []byte
		err := stmt.QueryRowContext(ctx, uuid).Scan(&payload)
		if errors.Is(err, sql.ErrNoRows) { // deleted meanwhile
			continue
		}
		if err != nil {
			return nil, err
		}
		if !matchesPayload(payload, f) {
			continue
		}
		if found = append(found, uuid); len(found) == limit {
			break
		}
	}
	return found, nil
}

func (m *Module) mailUUIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var uuids []string
	for rows.Next() {
		var uuid string
		if err := rows.Scan(&uuid); err != nil {
			return nil, err
		}
		uuids = append(uuids, uuid)
	}
	return uuids, rows.Err()
}

// handleMessagesWait long-polls for a matching SMTP message.
// It holds the connection until a match arrives or the timeout expires.
// Returns 200 with the first matching event, or 408 on timeout.
func handleMessagesWait(store event.Store, mod *Module) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, err := parseFilter(r)
		if err != nil {
			smtpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Parse timeout (default 30 s, max 60 s).
		timeout := 30 * time.Second
		if t := r.URL.Query().Get("timeout"); t != "" {
			if d, err := time.ParseDuration(t); err == nil && d > 0 {
				if d > 60*time.Second {
					d = 60 * time.Second
				}
				timeout = d
			}
		}

		ev, err := mod.waitMessage(r.Context(), store, f, timeout)
		switch {
		case err != nil:
			smtpError(w, err.Error(), http.StatusInternalServerError)
		case ev == nil:
			smtpError(w, "timeout waiting for message", http.StatusRequestTimeout)
		default:
			smtpJSON(w, *ev)
		}
	}
}

// waitMessage returns the newest stored message that matches f, or waits for
// one until the timeout; nil when none came.
func (m *Module) waitMessage(ctx context.Context, store event.Store, f MessageFilter, timeout time.Duration) (*event.Event, error) {
	// Subscribe BEFORE checking existing events to avoid the race where a
	// matching event arrives between the check and the wait.
	ch, unsub := m.subscribe(f)
	defer unsub()

	uuids, err := m.findMails(ctx, f, 1)
	if err != nil {
		return nil, err
	}
	if len(uuids) > 0 {
		if ev, err := store.FindByUUID(ctx, uuids[0]); ev != nil || err != nil {
			return ev, err
		}
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case ev := <-ch:
		return &ev, nil
	case <-ctx.Done():
		return nil, nil
	}
}

// handleDeleteMessages purges SMTP messages, optionally filtered by project.
func handleDeleteMessages(store event.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Without a project it cannot decode, it would delete the mails of all.
		q, err := waitapi.Query(r)
		if err != nil {
			smtpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		opts := event.DeleteOptions{Type: "smtp", Project: q.Get("project")}
		if _, err := store.DeleteAll(context.WithoutCancel(r.Context()), opts); err != nil {
			smtpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		smtpJSON(w, map[string]any{"status": true})
	}
}

// handleStats returns count and last_received_at for SMTP messages.
func handleStats(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, args := mailStatsQuery(r.URL.Query().Get("project"))
		var count int
		var last sql.NullFloat64
		if err := db.QueryRowContext(r.Context(), query, args...).Scan(&count, &last); err != nil {
			smtpError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		var lastReceivedAt *string
		if last.Valid {
			t := time.Unix(0, int64(last.Float64*1e9)).UTC().Format(time.RFC3339)
			lastReceivedAt = &t
		}

		smtpJSON(w, map[string]any{
			"count":            count,
			"last_received_at": lastReceivedAt,
		})
	}
}

// mailStatsQuery counts from an index alone, without reading messages.
func mailStatsQuery(project string) (string, []any) {
	query := `SELECT COUNT(*), MAX(CAST(timestamp AS REAL)) FROM events WHERE type = 'smtp'`
	if project == "" {
		return query, nil
	}
	return query + ` AND project = ?`, []any{project}
}

// handleRaw returns the original RFC 822 source of an SMTP message.
func handleRaw(store event.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uuid := r.PathValue("uuid")
		ev, err := store.FindByUUID(r.Context(), uuid)
		if err != nil {
			smtpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ev == nil || ev.Type != "smtp" {
			smtpError(w, "message not found", http.StatusNotFound)
			return
		}

		var email ParsedEmail
		if err := json.Unmarshal(ev.Payload, &email); err != nil {
			smtpError(w, "failed to parse message", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "message/rfc822")
		w.Write([]byte(email.Raw)) //nolint:errcheck
	}
}

// handleLinks extracts every hyperlink from a message's HTML and text parts.
func handleLinks(store event.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uuid := r.PathValue("uuid")
		ev, err := store.FindByUUID(r.Context(), uuid)
		if err != nil {
			smtpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ev == nil || ev.Type != "smtp" {
			smtpError(w, "message not found", http.StatusNotFound)
			return
		}

		var email ParsedEmail
		if err := json.Unmarshal(ev.Payload, &email); err != nil {
			smtpError(w, "failed to parse message", http.StatusInternalServerError)
			return
		}

		links := extractLinks(&email)
		smtpJSON(w, map[string]any{"data": links})
	}
}

// handleCodes extracts codes (e.g. OTP digits) from a message using a regex pattern.
// Default pattern matches 4–8 digit sequences.
func handleCodes(store event.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pattern := r.URL.Query().Get("pattern")
		if pattern == "" {
			pattern = defaultCodePattern
		}

		re, err := regexp.Compile(pattern)
		if err != nil {
			smtpError(w, "invalid pattern: "+err.Error(), http.StatusBadRequest)
			return
		}

		uuid := r.PathValue("uuid")
		ev, err := store.FindByUUID(r.Context(), uuid)
		if err != nil {
			smtpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ev == nil || ev.Type != "smtp" {
			smtpError(w, "message not found", http.StatusNotFound)
			return
		}

		var email ParsedEmail
		if err := json.Unmarshal(ev.Payload, &email); err != nil {
			smtpError(w, "failed to parse message", http.StatusInternalServerError)
			return
		}

		codes := extractCodes(&email, re)
		smtpJSON(w, map[string]any{"data": codes, "pattern": pattern})
	}
}

// defaultCodePattern finds one-time codes: 4 to 8 digits in a row.
const defaultCodePattern = `\b\d{4,8}\b`

// extractCodes returns the unique matches of re in the message's text and in
// the visible text of its HTML (a colour in a stylesheet is no code).
func extractCodes(email *ParsedEmail, re *regexp.Regexp) []string {
	seen := make(map[string]bool)
	codes := []string{}
	for _, s := range []string{email.Text, mcptool.PlainText(email.HTML, " ")} {
		for _, m := range re.FindAllString(s, -1) {
			if !seen[m] {
				seen[m] = true
				codes = append(codes, m)
			}
		}
	}
	return codes
}

// parseFilter extracts MessageFilter fields from query parameters. A
// subject_regex that does not compile is an error, and so is a query that
// cannot be decoded: without that parameter any mail could match.
func parseFilter(r *http.Request) (MessageFilter, error) {
	q, err := waitapi.Query(r)
	if err != nil {
		return MessageFilter{}, err
	}
	f := MessageFilter{
		To:              q.Get("to"),
		From:            q.Get("from"),
		Cc:              q.Get("cc"),
		Subject:         q.Get("subject"),
		SubjectContains: q.Get("subject_contains"),
		BodyContains:    q.Get("body_contains"),
		Project:         q.Get("project"),
		Order:           q.Get("order"),
	}
	if v := q.Get("subject_regex"); v != "" {
		re, err := regexp.Compile(v)
		if err != nil {
			return f, fmt.Errorf("invalid subject_regex: %w", err)
		}
		f.SubjectRegex = re
	}
	if f.Order == "" {
		f.Order = "desc"
	}
	if s := q.Get("since"); s != "" {
		f.Since = parseTimestamp(s)
	}
	if u := q.Get("until"); u != "" {
		f.Until = parseTimestamp(u)
	}
	if l := q.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			f.Limit = n
		}
	}
	if o := q.Get("offset"); o != "" {
		if n, err := strconv.Atoi(o); n >= 0 && err == nil {
			f.Offset = n
		}
	}
	return f, nil
}

// unixFloat converts a time.Time to a float64 unix timestamp with microsecond
// precision (matching the internal event.Event.Timestamp representation).
func unixFloat(t time.Time) float64 {
	return float64(t.UnixMicro()) / 1_000_000
}

// parseTimestamp parses a timestamp from an RFC3339 string, unix-ms integer, or
// plain float (unix seconds). Returns 0 on failure.
func parseTimestamp(s string) float64 {
	s = event.CursorTime(s)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return unixFloat(t)
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return unixFloat(t)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		// Heuristic: values > 1e12 are milliseconds, otherwise seconds.
		if f > 1e12 {
			return f / 1000
		}
		return f
	}
	return 0
}

// matchesFilter returns true if ev satisfies all criteria in f.
func matchesFilter(ev event.Event, f MessageFilter) bool {
	// Stored mail is already filtered by project in the query; new mail for
	// /wait comes here unfiltered.
	if f.Project != "" && ev.Project != f.Project {
		return false
	}
	if f.Since > 0 && ev.Timestamp < f.Since {
		return false
	}
	if f.Until > 0 && ev.Timestamp > f.Until {
		return false
	}

	return !f.readsPayload() || matchesPayload(ev.Payload, f)
}

// readsPayload tells whether f looks into the message itself.
func (f MessageFilter) readsPayload() bool {
	return f.To != "" || f.From != "" || f.Cc != "" || f.Subject != "" ||
		f.SubjectContains != "" || f.SubjectRegex != nil || f.BodyContains != ""
}

// matchesPayload checks the criteria of f that look into the message. It
// decodes only the fields they need, never the raw source.
func matchesPayload(payload []byte, f MessageFilter) bool {
	fields, err := payloadFields(payload)
	if err != nil {
		return false
	}
	text := func(key string) (s string) {
		_ = json.Unmarshal(fields[key], &s)
		return s
	}
	hasAddress := func(key, query string) bool {
		var addrs []EmailAddress
		_ = json.Unmarshal(fields[key], &addrs)
		return matchAddresses(addrs, query)
	}

	if f.To != "" && !hasAddress("to", f.To) {
		return false
	}
	if f.From != "" && !hasAddress("from", f.From) {
		return false
	}
	if f.Cc != "" && !hasAddress("cc", f.Cc) {
		return false
	}
	if f.Subject != "" || f.SubjectContains != "" || f.SubjectRegex != nil {
		subject := text("subject")
		if f.Subject != "" && subject != f.Subject {
			return false
		}
		if !strings.Contains(subject, f.SubjectContains) {
			return false
		}
		if f.SubjectRegex != nil && !f.SubjectRegex.MatchString(subject) {
			return false
		}
	}
	return f.BodyContains == "" ||
		strings.Contains(text("text"), f.BodyContains) ||
		strings.Contains(text("html"), f.BodyContains)
}

func matchAddresses(addrs []EmailAddress, query string) bool {
	lq := strings.ToLower(query)
	for _, a := range addrs {
		if strings.Contains(strings.ToLower(a.Email), lq) ||
			strings.Contains(strings.ToLower(a.Name), lq) {
			return true
		}
	}
	return false
}

// extractLinks gathers all unique URLs from a message's HTML and text parts.
func extractLinks(email *ParsedEmail) []Link {
	var links []Link
	seen := make(map[string]bool)
	add := func(l Link) {
		if !seen[l.URL] {
			seen[l.URL] = true
			links = append(links, l)
		}
	}
	for _, l := range extractHTMLLinks(email.HTML) {
		add(l)
	}
	for _, l := range extractTextLinks(email.Text) {
		add(l)
	}
	if links == nil {
		links = []Link{}
	}
	return links
}

var (
	reHTMLLink = regexp.MustCompile(`(?is)<a[^>]+href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reHTMLTag  = regexp.MustCompile(`<[^>]+>`)
	reTextURL  = regexp.MustCompile(`https?://[^\s<>"']+`)
)

func extractHTMLLinks(htmlContent string) []Link {
	var links []Link
	for _, m := range reHTMLLink.FindAllStringSubmatch(htmlContent, -1) {
		href := html.UnescapeString(m[1]) // "&amp;" in the source is "&" in the URL
		text := strings.TrimSpace(reHTMLTag.ReplaceAllString(m[2], ""))
		links = append(links, Link{URL: href, Text: text, Source: "html"})
	}
	return links
}

func extractTextLinks(text string) []Link {
	var links []Link
	for _, m := range reTextURL.FindAllString(text, -1) {
		links = append(links, Link{URL: m, Source: "text"})
	}
	return links
}

func smtpJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func smtpError(w http.ResponseWriter, msg string, code int) {
	apierror.Write(w, msg, code)
}
