package sms

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// defaultCodePattern finds one-time codes: 4 to 8 digits in a row, as in
// GET /api/smtp/message/{uuid}/codes.
const defaultCodePattern = `\b\d{4,8}\b`

// RegisterProtectedRoutes adds the SMS testing API behind the API auth.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	route := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, protect(h)) }
	route("GET /api/sms/messages/wait", m.handleWait)
	route("GET /api/sms/message/{uuid}/codes", m.handleCodes)
}

func (m *Module) handleWait(w http.ResponseWriter, r *http.Request) {
	if m.waiter == nil {
		waitapi.Error(w, "waiting for events is not available", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	if err := waitapi.CheckParams(q, "to", "from", "message_contains", "gateway", "project", "since", "timeout", "count"); err != nil {
		waitapi.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	waitapi.Serve(w, r, m.waiter, event.FindOptions{Type: "sms", Project: q.Get("project")}, func(ev event.Event) (bool, error) {
		return matchMessage(ev.Payload, q), nil
	})
}

// matchMessage filters by to, from, message_contains and gateway.
func matchMessage(payload json.RawMessage, q url.Values) bool {
	var msg SmsMessage
	if json.Unmarshal(payload, &msg) != nil {
		return false
	}
	gateway := q.Get("gateway")
	return matchNumber(msg.To, q.Get("to")) && matchNumber(msg.From, q.Get("from")) &&
		strings.Contains(msg.Message, q.Get("message_contains")) &&
		(gateway == "" || strings.EqualFold(msg.Gateway, gateway))
}

// matchNumber: got contains want, any case (senders may be names). An
// unencoded "+" in a query arrives as a space, so both are dropped.
func matchNumber(got, want string) bool {
	clean := strings.NewReplacer("+", "", " ", "")
	return strings.Contains(strings.ToLower(clean.Replace(got)), strings.ToLower(clean.Replace(want)))
}

func (m *Module) handleCodes(w http.ResponseWriter, r *http.Request) {
	pattern := r.URL.Query().Get("pattern")
	if pattern == "" {
		pattern = defaultCodePattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		waitapi.Error(w, "invalid pattern: "+err.Error(), http.StatusBadRequest)
		return
	}
	ev, err := m.store.FindByUUID(r.Context(), r.PathValue("uuid"))
	if err != nil {
		waitapi.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if ev == nil || ev.Type != "sms" {
		waitapi.Error(w, "message not found", http.StatusNotFound)
		return
	}
	var msg SmsMessage
	if err := json.Unmarshal(ev.Payload, &msg); err != nil {
		waitapi.Error(w, "failed to parse message", http.StatusInternalServerError)
		return
	}
	codes := []string{}
	seen := map[string]bool{}
	for _, c := range re.FindAllString(msg.Message, -1) {
		if !seen[c] {
			seen[c] = true
			codes = append(codes, c)
		}
	}
	waitapi.JSON(w, http.StatusOK, map[string]any{"data": codes, "pattern": pattern})
}
