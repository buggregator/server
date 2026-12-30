package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/apierror"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/waitapi"
)

//	GET    /api/genai/calls          calls, newest first
//	GET    /api/genai/calls/{id}     one call with its conversation
//	GET    /api/genai/chats          chats, the last active first
//	GET    /api/genai/chats/{id}     one chat with its calls
//	GET    /api/genai/chats/{id}/messages  its conversation, by call
//	GET    /api/genai/stats          totals and models
//	DELETE /api/genai/calls          delete the calls (of ?project)

func registerAPI(mux *http.ServeMux, db *sql.DB, protect func(http.Handler) http.Handler) {
	mux.Handle("GET /api/genai/calls", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := listCalls(r.Context(), db, r.URL.Query())
		respond(w, res, err)
	})))
	mux.Handle("GET /api/genai/calls/{id}", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := getCall(r.Context(), db, r.PathValue("id"))
		respond(w, res, err)
	})))
	mux.Handle("GET /api/genai/chats", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := listChats(r.Context(), db, r.URL.Query())
		respond(w, res, err)
	})))
	mux.Handle("GET /api/genai/chats/{id}", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := getChat(r.Context(), db, r.PathValue("id"))
		respond(w, res, err)
	})))
	mux.Handle("GET /api/genai/chats/{id}/messages", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch, err := getChat(r.Context(), db, r.PathValue("id"))
		if err != nil {
			respond(w, nil, err)
			return
		}
		res, err := getMessages(r.Context(), db, ch, r.URL.Query())
		respond(w, res, err)
	})))
	mux.Handle("GET /api/genai/stats", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := stats(r.Context(), db, r.URL.Query())
		respond(w, res, err)
	})))
	mux.Handle("DELETE /api/genai/calls", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Without a project it cannot decode, it would delete the calls of all.
		q, err := waitapi.Query(r)
		if err != nil {
			respond(w, nil, inputError(err.Error()))
			return
		}
		where, args := "", []any{}
		if p := strings.TrimSpace(q.Get("project")); p != "" {
			where, args = " WHERE project = ?", append(args, p)
		}
		_, err = db.ExecContext(r.Context(), `DELETE FROM genai_calls`+where, args...)
		respond(w, map[string]any{"status": true}, err)
	})))
}

// notFoundError says what there is none of.
type notFoundError string

func (e notFoundError) Error() string { return string(e) }

// inputError is a filter that cannot be read.
type inputError string

func (e inputError) Error() string { return string(e) }

func respond(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusInternalServerError
		var bad inputError
		var missing notFoundError
		switch {
		case errors.As(err, &missing):
			code = http.StatusNotFound
		case errors.As(err, &bad):
			code = http.StatusBadRequest
		}
		w.WriteHeader(code)
		v = apierror.Body(err.Error(), code)
	}
	json.NewEncoder(w).Encode(v)
}

// filters are the conditions the list and the stats share.
func filters(q url.Values) (string, []any, error) {
	var conds []string
	var args []any
	add := func(cond string, v ...any) {
		conds, args = append(conds, cond), append(args, v...)
	}
	for param, column := range map[string]string{
		"project": "project", "provider": "provider", "trace_id": "trace_id", "conversation_id": "conversation_id",
		"service": "service", "source": "source", "event_uuid": "event_uuid", "chat_id": "chat_id",
	} {
		if v := strings.TrimSpace(q.Get(param)); v != "" {
			if param == "trace_id" {
				v = strings.ToLower(v)
			}
			// != '' lets SQLite use the indexes on the rows with a value.
			add(column+" = ? AND "+column+" != ''", v)
		}
	}
	if v := strings.TrimSpace(q.Get("model")); v != "" {
		add("(model = ? OR request_model = ?)", v, v)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		// The conversation is stored as JSON: a text with quotes or line breaks
		// is escaped there, tool arguments are not.
		quoted, err := searchableJSON(v)
		if err != nil {
			return "", nil, err
		}
		add(`(detail LIKE ? ESCAPE '\' OR detail LIKE ? ESCAPE '\' OR error LIKE ? ESCAPE '\')`,
			like(v), like(quoted[1:len(quoted)-1]), like(v))
	}
	for param, cond := range map[string]string{"has_error": "error != ''", "has_tool_calls": "tool_calls > 0"} {
		switch q.Get(param) {
		case "":
		case "true", "1":
			add(cond)
		case "false", "0":
			add("NOT (" + cond + ")")
		default:
			return "", nil, inputError(param + " must be true or false")
		}
	}
	for param, cond := range map[string]string{"from": "started_at >= ?", "to": "started_at <= ?"} {
		if v := strings.TrimSpace(q.Get(param)); v != "" {
			t, ok := parseTime(v)
			if !ok {
				return "", nil, inputError(param + " must be unix seconds or a time like 2026-12-23T10:00:00Z")
			}
			add(cond, t.UnixMilli())
		}
	}
	if v := strings.TrimSpace(q.Get("window")); v != "" && v != "all" && v != "0" && q.Get("from") == "" && q.Get("to") == "" {
		d, err := httpserver.ParseWindow(v)
		if err != nil || d <= 0 {
			return "", nil, inputError("window must be a period like 15m, 24h or 7d")
		}
		add("started_at >= ?", time.Now().Add(-d).UnixMilli())
	}
	if len(conds) == 0 {
		return "", nil, nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args, nil
}

func like(v string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v) + "%"
}

func parseTime(v string) (time.Time, bool) {
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
		return time.UnixMilli(int64(f * 1000)), true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func positive(q url.Values, name string, def, most int) (int, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, inputError(name + " must be a positive number")
	}
	return min(n, most), nil
}

func listCalls(ctx context.Context, db *sql.DB, q url.Values) (map[string]any, error) {
	limit, err := positive(q, "limit", 50, 500)
	if err != nil {
		return nil, err
	}
	page, err := positive(q, "page", 1, 1<<30)
	if err != nil {
		return nil, err
	}
	where, args, err := filters(q)
	if err != nil {
		return nil, err
	}
	var total int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM genai_calls`+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+callColumns+` FROM genai_calls`+where+` ORDER BY started_at DESC, id LIMIT ? OFFSET ?`,
		append(args, limit, (page-1)*limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	calls := []*Call{}
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"data": calls, "meta": map[string]any{"total": total, "page": page, "limit": limit}}, nil
}

// callDetail is a call with its conversation.
type callDetail struct {
	*Call
	Detail
}

func getCall(ctx context.Context, db *sql.DB, id string) (*callDetail, error) {
	var raw string
	c, err := scanCall(db.QueryRowContext(ctx, `SELECT `+callColumns+`, detail FROM genai_calls WHERE id = ?`, id), &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFoundError("call not found")
	}
	if err != nil {
		return nil, err
	}
	res := &callDetail{Call: c}
	if err := json.Unmarshal([]byte(raw), &res.Detail); err != nil {
		return nil, err
	}
	d := &res.Detail
	for _, list := range []*[]Message{&d.Messages, &d.Output} {
		*list = notNull(*list)
	}
	if d.Tools == nil {
		d.Tools = []Tool{}
	}
	if d.Params == nil {
		d.Params = object{}
	}
	return res, nil
}

// notNull makes the lists of messages and parts empty instead of null in JSON.
func notNull(msgs []Message) []Message {
	if msgs == nil {
		return []Message{}
	}
	for i := range msgs {
		if msgs[i].Parts == nil {
			msgs[i].Parts = []Part{}
		}
	}
	return msgs
}

// sums adds up calls. Tokens and cost cover only the calls that report them:
// UntokenedCalls and UnpricedCalls say how many are missing. CostUSD is null
// when no call has a price.
type sums struct {
	Calls          int      `json:"calls"`
	Errors         int      `json:"errors"`
	ToolCalls      int      `json:"tool_calls"`
	Input          int64    `json:"input_tokens"`
	Output         int64    `json:"output_tokens"`
	Cached         int64    `json:"cached_tokens"`
	CacheWrite     int64    `json:"cache_write_tokens"`
	Reasoning      int64    `json:"reasoning_tokens"`
	UntokenedCalls int      `json:"untokened_calls"`
	CostUSD        *float64 `json:"cost_usd"`
	UnpricedCalls  int      `json:"unpriced_calls"`
}

type totals struct {
	sums
	Chats int `json:"chats"`

	TTFT     percentiles `json:"ttft_ms"`
	Duration percentiles `json:"duration_ms"`

	ttft, duration []int64
	chats          map[string]bool
}

// percentiles are null without measurements.
type percentiles struct {
	P50 *int64 `json:"p50"`
	P95 *int64 `json:"p95"`
}

type modelTotals struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	totals
}

func (t *sums) add(c *Call) {
	t.Calls++
	if c.Error != "" {
		t.Errors++
	}
	t.ToolCalls += c.ToolCalls
	t.Input += val(c.Input)
	t.Output += val(c.Output)
	t.Cached += val(c.Cached)
	t.CacheWrite += val(c.CacheWrite)
	t.Reasoning += val(c.Reasoning)
	if c.Input == nil && c.Output == nil {
		t.UntokenedCalls++
	}
	if c.CostUSD != nil {
		sum := t.cost() + *c.CostUSD
		t.CostUSD = &sum
	} else {
		t.UnpricedCalls++
	}
}

func (t *totals) add(c *Call) {
	t.sums.add(c)
	if t.chats == nil {
		t.chats = map[string]bool{}
	}
	t.chats[c.ChatID] = true
	if c.TTFTMs != nil {
		t.ttft = append(t.ttft, *c.TTFTMs)
	}
	t.duration = append(t.duration, c.DurationMs)
}

func (t *sums) cost() float64 {
	if t.CostUSD == nil {
		return 0
	}
	return *t.CostUSD
}

func (t *totals) finish() {
	t.Chats = len(t.chats)
	t.TTFT, t.Duration = percentilesOf(t.ttft), percentilesOf(t.duration)
}

func percentilesOf(v []int64) percentiles {
	if len(v) == 0 {
		return percentiles{}
	}
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	at := func(p int) *int64 { return &v[(len(v)*p+99)/100-1] } // nearest rank
	return percentiles{P50: at(50), P95: at(95)}
}

func stats(ctx context.Context, db *sql.DB, q url.Values) (map[string]any, error) {
	where, args, err := filters(q)
	if err != nil {
		return nil, err
	}
	switch q.Get("by") {
	case "", "call":
	case "chat": // all calls of the chats, as in the list of chats
		where = ` WHERE chat_id IN (SELECT chat_id FROM genai_calls` + where + `)`
	default:
		return nil, inputError("by must be call or chat")
	}
	rows, err := db.QueryContext(ctx, `SELECT chat_id, provider, model, error, input_tokens, output_tokens, cached_tokens,
		cache_write_tokens, reasoning_tokens, cost_usd, ttft_ms, duration_ms, tool_calls FROM genai_calls`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var all totals
	byModel := map[[2]string]*modelTotals{}
	for rows.Next() {
		var c Call
		if err := rows.Scan(&c.ChatID, &c.Provider, &c.Model, &c.Error, &c.Input, &c.Output, &c.Cached,
			&c.CacheWrite, &c.Reasoning, &c.CostUSD, &c.TTFTMs, &c.DurationMs, &c.ToolCalls); err != nil {
			return nil, err
		}
		all.add(&c)
		key := [2]string{c.Provider, c.Model}
		if byModel[key] == nil {
			byModel[key] = &modelTotals{Provider: c.Provider, Model: c.Model}
		}
		byModel[key].add(&c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	all.finish()
	models := make([]*modelTotals, 0, len(byModel))
	for _, t := range byModel {
		t.finish()
		models = append(models, t)
	}
	sort.Slice(models, func(i, j int) bool {
		a, b := models[i], models[j]
		if a.cost() != b.cost() {
			return a.cost() > b.cost()
		}
		if a.Calls != b.Calls {
			return a.Calls > b.Calls
		}
		return a.Provider+a.Model < b.Provider+b.Model
	})
	return map[string]any{"total": all, "models": models}, nil
}
