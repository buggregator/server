package sms

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

type handler struct{}

func (h *handler) Priority() int { return 35 }

func (h *handler) Match(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	if r.Header.Get("X-Buggregator-Detected-Type") == "sms" {
		return true
	}
	if _, ok := twilioAccountSID(r.URL.Path); ok {
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/sms")
}

func (h *handler) Handle(r *http.Request) (*event.Incoming, error) {
	body, err := parseBody(r)
	if err != nil {
		return nil, err
	}

	if sid, ok := twilioAccountSID(r.URL.Path); ok {
		return handleTwilioSend(sid, body), nil
	}

	// Parse URL segments: /sms, /sms/{gateway}, /sms/{gateway}/{project}
	segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	segment1 := "" // gateway or project
	segment2 := "" // project (if gateway in segment1)
	if len(segments) >= 2 {
		segment1 = segments[1]
	}
	if len(segments) >= 3 {
		segment2 = segments[2]
	}

	// Determine project.
	project := ""

	// Try explicit gateway mode: /sms/{gateway}
	if segment1 != "" {
		if gw := findByName(segment1); gw != nil {
			// Explicit gateway mode — validate and always store.
			project = segment2
			return handleExplicitGateway(gw, body, project)
		}
		// segment1 is not a known gateway — treat as project.
		project = segment1
	}

	// Auto-detect mode: /sms or /sms/{project}
	return handleAutoDetect(body, project)
}

// handleExplicitGateway validates and always stores (even with warnings).
func handleExplicitGateway(gw *gateway, body map[string]any, project string) (*event.Incoming, error) {
	var list []SmsMessage
	eachMessage(gw, body, func(b map[string]any) {
		msg := gw.parse(b)
		msg.Warnings = gw.validate(b)
		list = append(list, msg)
	})
	return incoming(list, project), nil
}

// handleAutoDetect finds matching gateway and only stores if to or message is non-empty.
func handleAutoDetect(body map[string]any, project string) (*event.Incoming, error) {
	gw := detectGatewayFromBody(body)
	var list []SmsMessage
	eachMessage(gw, body, func(b map[string]any) {
		if msg := gw.parse(b); msg.To != "" || msg.Message != "" {
			list = append(list, msg)
		}
	})
	return incoming(list, project), nil
}

// incoming makes one event per message, nil for none.
func incoming(list []SmsMessage, project string) *event.Incoming {
	var first *event.Incoming
	for _, msg := range list {
		payload, _ := json.Marshal(msg)
		inc := &event.Incoming{Type: "sms", Payload: payload, Project: project}
		if first == nil {
			first = inc
		} else {
			first.More = append(first.More, inc)
		}
	}
	return first
}

// maxBatch is how many messages of one request are stored; ClickSend takes
// 1000 in a call.
const maxBatch = 1000

// eachMessage calls fn with a body that holds one message. A batch request
// (Infobip, ClickSend, MessageMedia, iqsms) carries independent SMS in
// "messages"; any other body is one message as it is. fn must not keep the
// body: it is reused for the next message.
func eachMessage(gw *gateway, body map[string]any, fn func(map[string]any)) {
	var messages []any
	if gw.takesBatch() {
		list, _ := body["messages"].([]any)
		for _, m := range list {
			if _, ok := m.(map[string]any); ok {
				messages = append(messages, m)
			}
		}
	}
	if len(messages) == 0 {
		fn(body)
		return
	}
	if len(messages) > maxBatch {
		slog.Warn("sms: batch too large, the rest is not stored", "messages", len(messages), "stored", maxBatch)
		messages = messages[:maxBatch]
	}
	one := maps.Clone(body)
	for _, m := range messages {
		one["messages"] = []any{m}
		fn(one)
	}
}

// SmsMessage is the stored payload matching PHP SmsMessage.
type SmsMessage struct {
	From     string   `json:"from"`
	To       string   `json:"to"`
	Message  string   `json:"message"`
	Gateway  string   `json:"gateway"`
	Warnings []string `json:"warnings,omitempty"`
}

// --- Body parsing helpers ---

func parseBody(r *http.Request) (map[string]any, error) {
	ct := r.Header.Get("Content-Type")

	if strings.Contains(ct, "application/json") {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		defer r.Body.Close()

		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil, err
		}
		return fields, nil
	}

	// Form-encoded.
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	return formFields(r.Form), nil
}

// formFields turns a form into the shape its JSON twin has, PHP's nested keys
// included: recipients[0]=1&sms[text]=Hi is {"recipients": ["1"], "sms": {"text": "Hi"}}.
func formFields(form url.Values) map[string]any {
	fields := make(map[string]any)
	for _, k := range slices.Sorted(maps.Keys(form)) {
		var val any = form[k][0]
		path := formKeyPath(k)
		last := len(path) - 1
		if list := last > 0 && path[last] == ""; list || len(form[k]) > 1 {
			all := make([]any, len(form[k]))
			for i, v := range form[k] {
				all[i] = v
			}
			val = all
			if list {
				path = path[:last]
				last--
			}
		}
		at := fields
		for _, p := range path[:last] {
			next, ok := at[p].(map[string]any)
			if !ok {
				next = make(map[string]any)
				at[p] = next
			}
			at = next
		}
		at[path[last]] = val
	}
	for k, v := range fields {
		fields[k] = numberedToList(v)
	}
	return fields
}

// formKeyPath splits a[b][0] into a, b, 0. A key of another form, or nested
// deeper than any provider does, stays one name.
func formKeyPath(key string) []string {
	base, rest, ok := strings.Cut(key, "[")
	if !ok || base == "" || !strings.HasSuffix(rest, "]") {
		return []string{key}
	}
	parts := strings.Split(strings.TrimSuffix(rest, "]"), "][")
	if len(parts) > 6 {
		return []string{key}
	}
	return append([]string{base}, parts...)
}

// numberedToList turns {"0": a, "1": b} into [a, b], at any level.
func numberedToList(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	var index []int
	for k, e := range m {
		m[k] = numberedToList(e)
		if n, err := strconv.Atoi(k); err == nil && n >= 0 && strconv.Itoa(n) == k {
			index = append(index, n)
		}
	}
	if len(index) != len(m) {
		return m
	}
	slices.Sort(index)
	list := make([]any, len(index))
	for i, n := range index {
		list[i] = m[strconv.Itoa(n)]
	}
	return list
}

// hasField reports whether body has the field, whatever its value; "a|b" is
// either.
func hasField(body map[string]any, field string) bool {
	for _, f := range strings.Split(field, "|") {
		if hasPath(body, strings.Split(f, ".")) {
			return true
		}
	}
	return false
}

func hasPath(v any, path []string) bool {
	if len(path) == 0 {
		return true
	}
	switch val := v.(type) {
	case map[string]any:
		next, ok := val[path[0]]
		return ok && hasPath(next, path[1:])
	case []any:
		return slices.ContainsFunc(val, func(e any) bool { return hasPath(e, path) })
	}
	return false
}

// pathValues returns the non-empty texts and numbers at path, going through
// every element of a list on the way.
func pathValues(v any, path []string) []string {
	switch val := v.(type) {
	case []any:
		var all []string
		for _, e := range val {
			all = append(all, pathValues(e, path)...)
		}
		return all
	case map[string]any:
		if len(path) > 0 {
			return pathValues(val[path[0]], path[1:])
		}
	case string:
		if len(path) == 0 && val != "" {
			return []string{val}
		}
	case float64:
		if len(path) == 0 {
			// Not %v: a phone number sent as a number would read 3.1612345678e+10.
			return []string{strconv.FormatFloat(val, 'f', -1, 64)}
		}
	}
	return nil
}

// extractAll returns every value of the first candidate field that has any.
func extractAll(body map[string]any, keys []string) []string {
	for _, k := range keys {
		if all := pathValues(body, strings.Split(k, ".")); len(all) > 0 {
			return all
		}
	}
	return nil
}

// extractFirst returns the first non-empty value from body matching candidate keys.
func extractFirst(body map[string]any, keys []string) string {
	if all := extractAll(body, keys); len(all) > 0 {
		return all[0]
	}
	return ""
}

func joinFields(fields []string) string {
	return strings.Join(fields, "|")
}
