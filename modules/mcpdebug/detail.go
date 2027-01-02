package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
)

// shownText is how much of an answer's text one call shows; the rest is a
// download.
const shownText = 64 << 10

func (m *Module) oneCall(ctx context.Context, id string) (*callRow, []part, error) {
	c, err := scanCall(m.db.QueryRowContext(ctx, callSelect+` WHERE c.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, notFoundError("there is no such call")
	}
	if err != nil {
		return nil, nil, err
	}
	parts, err := m.parts(ctx, c.ID)
	return c, parts, err
}

func (m *Module) parts(ctx context.Context, id string) ([]part, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT seq, at, kind, size, truncated, body FROM mcp_parts WHERE call_id = ? ORDER BY at, seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []part
	for rows.Next() {
		var p part
		var at int64
		if err := rows.Scan(&p.seq, &at, &p.kind, &p.size, &p.cut, &p.body); err != nil {
			return nil, err
		}
		p.at = time.UnixMilli(at)
		parts = append(parts, p)
	}
	return parts, rows.Err()
}

// raw is stored JSON as it is, null when it is none.
func raw(s string) any {
	if !json.Valid([]byte(s)) {
		return nil
	}
	return json.RawMessage(s)
}

type question struct {
	Key          string `json:"key"`
	Text         string `json:"text"`
	Schema       any    `json:"schema"`
	AskedAfterMs int64  `json:"asked_after_ms"`
	Action       any    `json:"action"`
	Reply        any    `json:"reply"`
}

func (m *Module) getCall(r *http.Request) (any, error) {
	c, parts, err := m.oneCall(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var request, answer, headers any
	questions, progress, log := []*question{}, []any{}, []any{}
	after := func(p part) int64 { return p.at.Sub(c.Started).Milliseconds() }
	var known sizes
	var head headerPart
	for _, p := range parts {
		switch p.kind {
		case "headers":
			_ = json.Unmarshal([]byte(p.body), &head)
			headers = head.Headers
		case "sizes":
			_ = json.Unmarshal([]byte(p.body), &known)
		case "question":
			questions = append(questions, readQuestions(p.body, after(p))...)
		case "reply":
			readReplies(p.body, questions)
		case "progress":
			var v map[string]any
			if json.Unmarshal([]byte(p.body), &v) == nil {
				v["at_ms"] = after(p)
				progress = append(progress, v)
			}
		case "log":
			var v map[string]any
			if json.Unmarshal([]byte(p.body), &v) == nil {
				v["at_ms"] = after(p)
				log = append(log, v)
			}
		}
	}
	if !c.Content && c.State == stateWaiting {
		questions = m.own.questions(c)
	}
	if head.Hidden == nil {
		head.Hidden = []string{}
	}
	for _, p := range parts {
		switch p.kind {
		case "request":
			request = map[string]any{"arguments": raw(p.body), "size": p.size, "truncated": p.cut, "hidden": head.Hidden}
		case "answer":
			answer = answerJSON(c, p, known)
		}
	}

	var explain, nextOK any
	if c.State == stateProtocol && c.ErrorCode != nil && c.Changed == "" {
		there := false
		if c.Method == "tools/call" && *c.ErrorCode == -32602 {
			if there, err = m.isTool(r.Context(), c); err != nil {
				return nil, err
			}
		}
		explain = map[string]any{"code": c.ErrorCode, "key": explainKey(c, there)}
	}
	if c.Source == byAgents && (c.State == stateTool || c.State == stateProtocol) {
		if nextOK, err = m.nextOK(r.Context(), c); err != nil {
			return nil, err
		}
	}
	repeat, err := m.repeatJSON(r.Context(), c, parts)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"call": callJSON(c), "request": request, "answer": answer, "questions": questions, "progress": progress, "log": log,
		"headers": headers, "client": clientJSON(c.Client, c.ClientTitle, c.ClientVersion), "protocol": orNull(c.Protocol),
		"trace": map[string]any{"id": orNull(c.TraceID), "by": orNull(c.TraceBy)}, "tool_use_id": orNull(c.ToolUseID),
		"explain": explain, "next_ok": nextOK,
		"repeat": repeat,
	}, nil
}

func readQuestions(body string, after int64) []*question {
	var asked map[string]struct {
		Params struct {
			Message string          `json:"message"`
			Schema  json.RawMessage `json:"requestedSchema"`
			// Of a question to the model of the person.
			Messages []struct{ Content block } `json:"messages"`
		} `json:"params"`
	}
	_ = json.Unmarshal([]byte(body), &asked)
	var list []*question
	for _, key := range sortedKeys(asked) {
		q := &question{Key: key, Text: asked[key].Params.Message, AskedAfterMs: after}
		if list := asked[key].Params.Messages; q.Text == "" && len(list) > 0 {
			q.Text = list[len(list)-1].Content.text()
		}
		if s := asked[key].Params.Schema; s != nil {
			q.Schema = s
		}
		list = append(list, q)
	}
	return list
}

// readReplies puts the person's answers to the questions they are for: the
// last ones of that key.
func readReplies(body string, questions []*question) {
	var replies map[string]struct {
		Action  string          `json:"action"`
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal([]byte(body), &replies)
	for key, reply := range replies {
		for i := len(questions) - 1; i >= 0; i-- {
			if q := questions[i]; q.Key == key {
				q.Action = orNull(reply.Action)
				if reply.Content != nil {
					q.Reply = reply.Content
				}
				break
			}
		}
	}
}

// answerText is the text of a stored answer, whole.
func answerText(c *callRow, p part) (text string, res result) {
	if c.State == stateProtocol {
		var e struct{ Message string }
		if json.Unmarshal([]byte(p.body), &e) == nil && e.Message != "" {
			return e.Message, res
		}
		return p.body, res // an answer over HTTP that is no JSON-RPC
	}
	if json.Unmarshal([]byte(p.body), &res) != nil {
		return p.body, result{} // too long to be read
	}
	if c.Service {
		return p.body, res
	}
	return res.text(), res
}

func answerJSON(c *callRow, p part, known sizes) any {
	text, res := answerText(c, p)
	if known.Blocks == nil {
		known = sizesOf(&res)
		known.Chars = utf8.RuneCountInString(text)
	}
	var structured any
	switch {
	case c.State == stateProtocol:
		var e struct{ Data json.RawMessage }
		if json.Unmarshal([]byte(p.body), &e) == nil && e.Data != nil {
			structured = e.Data
		}
	case len(res.Structured) > 0 && string(res.Structured) != "null":
		structured = res.Structured
	}
	chars := known.Chars
	if chars == 0 && structured != nil {
		chars = utf8.RuneCount(res.Structured)
	}
	shown := cutBytes(text, shownText)
	return map[string]any{
		"text": shown, "structured": structured, "blocks": known.Blocks, "size": p.size, "chars": known.Chars,
		"tokens_about": (chars + 3) / 4, "truncated": p.cut, "twice": twice(&res),
	}
}

// twice: the server sent the same data as a text and as a structure, and the
// model may pay for both.
func twice(r *result) bool {
	if len(r.Structured) == 0 {
		return false
	}
	var a, b any
	return json.Unmarshal(r.Structured, &a) == nil && a != nil && json.Unmarshal([]byte(r.text()), &b) == nil && reflect.DeepEqual(a, b)
}

// isTool: the server has the tool of the call, by its newest list. A call that
// went well says so too when it is newer than the list, when there is none, and
// when the list names not all tools.
func (m *Module) isTool(ctx context.Context, c *callRow) (bool, error) {
	servers, err := m.serverRows(ctx, `id = ?`, c.ServerID)
	if err != nil || len(servers) == 0 {
		return false, err
	}
	marks, err := m.toolMarks(ctx, &servers[0])
	if err != nil || marks[c.Name] != nil {
		return err == nil, err
	}
	var worked bool
	err = m.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_calls WHERE server_id = ? AND service = 0 AND method = ? AND name = ? AND state = 'ok'
		AND started_at > COALESCE((SELECT iif(count > json_array_length(items), 0, last_seen) FROM mcp_lists
			WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC LIMIT 1), 0))`,
		c.ServerID, c.Method, c.Name, c.ServerID, tools.name, servers[0].listTarget()).Scan(&worked)
	return worked, err
}

// explainKey names a protocol error; the words are the page's. there: the server
// has the tool, so that something else was not found.
func explainKey(c *callRow, there bool) string {
	switch *c.ErrorCode {
	case -32602:
		text := strings.ToLower(c.Error)
		about := strings.Contains(text, "tool") || strings.Contains(text, strings.ToLower(c.Name))
		if c.Method == "tools/call" && !there && about && (strings.Contains(text, "not found") || strings.Contains(text, "unknown")) {
			return "unknown_tool"
		}
		return "invalid_params"
	case -32601:
		return "method_not_found"
	case -32020:
		return "header_mismatch"
	case -32021:
		return "missing_capability"
	case -32022:
		return "unsupported_version"
	}
	return "other"
}

// nextOK is the next call of the same tool in the run that went well: what the
// model tried after the error.
func (m *Module) nextOK(ctx context.Context, c *callRow) (any, error) {
	if c.RunID == "" {
		return nil, nil
	}
	var id string
	var body sql.NullString
	err := m.db.QueryRowContext(ctx, `SELECT c.id, (SELECT body FROM mcp_parts WHERE call_id = c.id AND seq = 0) FROM mcp_calls c
		WHERE c.run_id = ? AND c.run_id != '' AND (c.started_at, c.id) > (?, ?) AND c.server_id = ? AND c.method = ? AND c.name = ? AND c.state = 'ok'
		ORDER BY c.started_at, c.id LIMIT 1`, c.RunID, c.Started.UnixMilli(), c.ID, c.ServerID, c.Method, c.Name).Scan(&id, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "arguments": raw(body.String)}, nil
}

// downloadAnswer is the whole stored text of an answer.
func (m *Module) downloadAnswer(w http.ResponseWriter, r *http.Request) {
	c, parts, err := m.oneCall(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i].kind != "answer" {
			continue
		}
		text, res := answerText(c, parts[i])
		if text == "" {
			text = string(res.Structured)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", `attachment; filename="mcp-answer-`+c.ID+`.txt"`)
		_, _ = io.WriteString(w, text)
		return
	}
	writeError(w, notFoundError("no answer of this call is kept"))
}
