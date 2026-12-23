package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// chatSummary is a chat in the list. Its numbers cover all its calls.
type chatSummary struct {
	ID             string      `json:"id"` // the id of one of its calls
	Project        string      `json:"project"`
	ConversationID string      `json:"conversation_id"`
	Services       []string    `json:"services"`
	Models         []chatModel `json:"models"` // in the order of their first call

	Prompt    string `json:"prompt"`     // how it began
	Answer    string `json:"answer"`     // the last answer with a text
	LastError string `json:"last_error"` // empty when the last call did not fail

	StartedAt  time.Time `json:"started_at"`
	LastAt     time.Time `json:"last_at"`     // the end of the last call
	DurationMs int64     `json:"duration_ms"` // from StartedAt to LastAt
	ModelMs    int64     `json:"model_ms"`    // the calls alone

	sums
	// MatchedCalls is how many of the calls the filters take.
	MatchedCalls int   `json:"matched_calls,omitempty"`
	LastCall     *Call `json:"last_call"`
}

type chatModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Calls    int    `json:"calls"`
}

func (s *chatSummary) add(c *Call) {
	if s.Calls == 0 {
		s.Project, s.StartedAt = c.Project, c.StartedAt
	}
	s.sums.add(c)
	s.ConversationID = first(s.ConversationID, c.ConversationID)
	s.Prompt = first(s.Prompt, c.Prompt)
	s.Answer = first(c.Answer, s.Answer)
	s.LastError = c.Error
	s.ModelMs += c.DurationMs
	if end := c.StartedAt.Add(time.Duration(c.DurationMs) * time.Millisecond); end.After(s.LastAt) {
		s.LastAt = end
	}
	s.DurationMs = s.LastAt.Sub(s.StartedAt).Milliseconds()
	s.LastCall = c

	known := c.Service == ""
	for _, name := range s.Services {
		known = known || name == c.Service
	}
	if !known {
		s.Services = append(s.Services, c.Service)
	}
	for i := range s.Models {
		if m := &s.Models[i]; m.Provider == c.Provider && m.Model == c.Model {
			m.Calls++
			return
		}
	}
	s.Models = append(s.Models, chatModel{c.Provider, c.Model, 1})
}

func listChats(ctx context.Context, db *sql.DB, q url.Values) (map[string]any, error) {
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
	rows, err := db.QueryContext(ctx, `SELECT chat_id, COUNT(*), COUNT(*) OVER () FROM genai_calls`+where+`
		GROUP BY chat_id ORDER BY MAX(started_at) DESC, chat_id LIMIT ? OFFSET ?`, append(args[:len(args):len(args)], limit, (page-1)*limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	total := 0
	chats := []*chatSummary{}
	byID := map[string]*chatSummary{}
	var ids []any
	for rows.Next() {
		s := &chatSummary{Services: []string{}}
		if err := rows.Scan(&s.ID, &s.MatchedCalls, &total); err != nil {
			return nil, err
		}
		chats, ids, byID[s.ID] = append(chats, s), append(ids, s.ID), s
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	meta := map[string]any{"total": total, "page": page, "limit": limit}
	if len(chats) == 0 {
		if page > 1 { // past the end, the total is still known
			if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT chat_id) FROM genai_calls`+where, args...).Scan(&total); err != nil {
				return nil, err
			}
			meta["total"] = total
		}
		return map[string]any{"data": chats, "meta": meta}, nil
	}
	err = eachCall(ctx, db, `chat_id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, ids, func(c *Call, _ history) {
		byID[c.ChatID].add(c)
	})
	return map[string]any{"data": chats, "meta": meta}, err
}

// eachCall reads the calls that cond takes, oldest first.
func eachCall(ctx context.Context, db *sql.DB, cond string, args []any, f func(*Call, history)) error {
	rows, err := db.QueryContext(ctx, `SELECT `+callColumns+`, request_hash, system_hash FROM genai_calls
		WHERE `+cond+` ORDER BY started_at, id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var h history
		c, err := scanCall(rows, &h.request, &h.system)
		if err != nil {
			return err
		}
		f(c, h)
	}
	return rows.Err()
}

// How a call follows the ones before it in its chat.
const (
	LinkFirst = "first" // begins the conversation
	LinkNext  = "next"
	LinkRetry = "retry" // the same request again
	LinkFork  = "fork"  // another continuation of a call that has one
)

// chatCall is a call as a part of its chat, without its messages.
type chatCall struct {
	*Call
	Link string `json:"link"`

	system int64
}

// chat is a chat with all its calls, oldest first.
type chat struct {
	chatSummary
	Turns []chatCall `json:"turns"`

	index map[string]int // of a call in Turns
}

// getChat reads a chat by its id or by the id of any of its calls: a chat that
// turned out to be part of another one is found under its old id.
func getChat(ctx context.Context, db *sql.DB, id string) (*chat, error) {
	ch := &chat{index: map[string]int{}}
	ch.Services = []string{}
	err := db.QueryRowContext(ctx, `SELECT chat_id FROM genai_calls WHERE chat_id = ?
		UNION ALL SELECT chat_id FROM genai_calls WHERE id = ? LIMIT 1`, id, id).Scan(&ch.ID)
	if err == sql.ErrNoRows {
		return nil, notFoundError("chat not found")
	}
	if err != nil {
		return nil, err
	}

	type request struct {
		parent       string
		hash, system int64
	}
	asked, continued := map[request]bool{}, map[string]bool{}
	err = eachCall(ctx, db, `chat_id = ?`, []any{ch.ID}, func(c *Call, h history) {
		t := chatCall{Call: c, Link: LinkNext, system: h.system}
		req := request{c.ParentID, h.request, h.system}
		_, hasParent := ch.index[c.ParentID]
		switch {
		case h.request != 0 && asked[req]:
			t.Link = LinkRetry
		case hasParent && continued[c.ParentID]:
			t.Link = LinkFork
		case !hasParent && (h.request != 0 || len(ch.Turns) == 0):
			t.Link = LinkFirst
		}
		asked[req] = true
		if t.Link != LinkRetry {
			continued[c.ParentID] = true
		}
		ch.index[c.ID] = len(ch.Turns)
		ch.Turns = append(ch.Turns, t)
		ch.add(c)
	})
	if err == nil && len(ch.Turns) == 0 { // deleted in between
		return nil, notFoundError("chat not found")
	}
	return ch, err
}

// chatMessages is what one call adds to the conversation.
type chatMessages struct {
	CallID string `json:"call_id"`
	turn
}

// getMessages reads a page of the conversation of a chat: for every call only
// what is new in it. The page starts at the call number offset or has the call
// around in it.
func getMessages(ctx context.Context, db *sql.DB, ch *chat, q url.Values) (map[string]any, error) {
	limit, err := positive(q, "limit", 50, 200)
	if err != nil {
		return nil, err
	}
	offset := 0
	if v := q.Get("offset"); v != "" {
		if offset, err = strconv.Atoi(v); err != nil || offset < 0 {
			return nil, inputError("offset must be a number, 0 or more")
		}
	}
	if id := q.Get("around"); id != "" {
		i, ok := ch.index[id]
		if !ok {
			return nil, inputError("around must be the id of a call of this chat")
		}
		offset = max(0, min(i-limit/2, len(ch.Turns)-limit))
	}
	from := min(offset, len(ch.Turns))
	page := ch.Turns[from:min(from+limit, len(ch.Turns))]
	data := make([]chatMessages, 0, len(page))
	for _, t := range page {
		// Without its parent, which may have been deleted, a call shows all it has.
		var parent *chatCall
		if i, ok := ch.index[t.ParentID]; ok {
			parent = &ch.Turns[i]
		}
		var stored, detail string
		err := db.QueryRowContext(ctx, `SELECT turn, CASE WHEN turn = '' OR ? THEN detail ELSE '' END FROM genai_calls WHERE id = ?`,
			parent == nil, t.ID).Scan(&stored, &detail)
		if err == sql.ErrNoRows { // deleted in between
			continue
		}
		if err != nil {
			return nil, err
		}
		m := chatMessages{CallID: t.ID}
		if detail == "" {
			err = json.Unmarshal([]byte(stored), &m.turn)
		} else {
			var d Detail
			err = json.Unmarshal([]byte(detail), &d)
			m.turn = turnOf(&d, 0, parent == nil || parent.system != t.system)
		}
		if err != nil {
			return nil, err
		}
		for _, list := range []*[]Message{&m.System, &m.NewMessages, &m.Output} {
			*list = notNull(*list)
		}
		data = append(data, m)
	}
	return map[string]any{"data": data, "meta": map[string]any{"total": len(ch.Turns), "offset": offset, "limit": limit}}, nil
}
