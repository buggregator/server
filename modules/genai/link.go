package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// How a call finds its chat, the first rule that applies:
//
//  1. the conversation id it carries;
//  2. the answer it names as the one before it (OpenAI Responses, Anthropic);
//  3. its history: it continues the call whose messages and answer are the
//     beginning of its own messages, the longest such beginning. A request that
//     failed has no answer, its messages alone are the beginning;
//  4. a history that lost its beginning: an answer in it, with the message
//     before it, when another chat is unlikely to have both.
//
// Anything else starts a chat of its own: a call left alone does less harm than
// two chats mixed. Sharing a trace is no rule, one trace may hold several chats.

// retryWithin is how soon after a failure the same request is a retry of it and
// not the same question asked again.
const retryWithin = 2 * time.Minute

// twinsWithin: of several calls with the same messages and answer, those
// started this close to the latest may be chats that run side by side.
const twinsWithin = 10 * time.Minute

// chatPlace is where a call belongs.
type chatPlace struct {
	chat, parent string
	known        int // messages the parent has
}

type linker struct {
	ctx context.Context
	tx  *sql.Tx
	c   *Call
}

// link sets the chat and the parent of a call that is about to be stored. A
// call stored before (as another view of it) may leave its chat for another
// one; what continues it moves along: the whole chat when the call began it
// (wasRoot).
func link(ctx context.Context, tx *sql.Tx, c *Call, wasRoot bool) error {
	l := linker{ctx, tx, c}
	old := c.ChatID
	named, err := l.namedChat()
	if err != nil {
		return err
	}
	p, err := l.findPlace()
	if err != nil {
		return err
	}
	if p != nil && p.chat != old {
		clash := named != "" && p.chat != named
		if !clash {
			if clash, err = l.hasOtherConversation(p.chat, c.ConversationID); err != nil {
				return err
			}
		}
		if clash {
			p = nil
		}
	}
	switch {
	case p != nil:
		c.ChatID, c.ParentID, c.knownMessages = p.chat, p.parent, p.known
	case named != "" && named != old:
		c.ChatID, c.ParentID, c.knownMessages = named, "", 0
	}
	if old != "" && old != c.ChatID {
		if err := l.move(old, c.ID, wasRoot, c.ChatID); err != nil {
			return err
		}
	}
	if err := l.adopt(); err != nil {
		return err
	}
	if c.ChatID == "" {
		c.ChatID = c.ID
	}
	return nil
}

func (l *linker) namedChat() (chat string, err error) {
	if l.c.ConversationID == "" {
		return "", nil
	}
	err = l.tx.QueryRowContext(l.ctx, `SELECT chat_id FROM genai_calls
		WHERE conversation_id = ? AND conversation_id != '' AND project = ? AND id != ? ORDER BY started_at LIMIT 1`,
		l.c.ConversationID, l.c.Project, l.c.ID).Scan(&chat)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return chat, err
}

// hasOtherConversation tells whether a chat holds calls of a conversation other
// than id.
func (l *linker) hasOtherConversation(chat, id string) (found bool, err error) {
	if id == "" {
		return false, nil
	}
	err = l.tx.QueryRowContext(l.ctx, `SELECT EXISTS (SELECT 1 FROM genai_calls
		WHERE chat_id = ? AND conversation_id NOT IN ('', ?))`, chat, id).Scan(&found)
	return found, err
}

func (l *linker) findPlace() (*chatPlace, error) {
	c, h := l.c, &l.c.history
	if previous := c.previousResponse(); previous != "" {
		p, err := l.place(0, `SELECT chat_id, id, 0 FROM genai_calls
			WHERE response_id = ? AND response_id != '' AND project = ? AND id != ? AND started_at < ?
			ORDER BY started_at DESC LIMIT 1`, previous, c.Project, c.ID, c.StartedAt.UnixMilli())
		if p != nil && err == nil {
			err = l.goOn(p.parent)
		}
		return p, err
	}
	if h.partial || h.request == 0 {
		return nil, nil
	}
	points := h.points
	if points == nil && h.before != 0 { // read from the database
		points = []point{{hash: h.before, at: h.beforeAt, answer: true}}
	}
	if n := len(points); n == 0 || !points[n-1].answer {
		if p, err := l.retried(); p != nil || err != nil {
			return p, err
		}
	}

	var answered, refused, tails []point // the longest first
	for i := len(points) - 1; i >= 0; i-- {
		p := points[i]
		switch {
		case p.answer:
			answered = append(answered, p)
			if p.tail != 0 {
				tails = append(tails, point{hash: p.tail, at: p.at})
			}
		case i+1 < len(points) && !points[i+1].answer:
			refused = append(refused, p)
		}
	}
	a, err := l.longest("chain_hash", "", answered)
	if err != nil {
		return nil, err
	}
	r, err := l.longest("request_hash", " AND error != ''", refused)
	if err != nil {
		return nil, err
	}
	switch {
	case r != nil && (a == nil || r.at > a.at):
		return l.continued("request_hash", " AND error != ''", *r)
	case a != nil:
		return l.continued("chain_hash", "", *a)
	}
	t, err := l.longest("tail_hash", "", tails)
	if t == nil || err != nil {
		return nil, err
	}
	return l.continued("tail_hash", "", *t)
}

// goOn computes the whole history of a call that sent only what is new: a later
// call of the chat may send all of it again.
func (l *linker) goOn(parent string) error {
	h := &l.c.history
	if len(h.added) == 0 {
		return nil
	}
	if err := l.tx.QueryRowContext(l.ctx, `SELECT chain_hash FROM genai_calls WHERE id = ?`, parent).Scan(&h.chain); err != nil || h.chain == 0 {
		return err
	}
	for _, g := range h.added {
		h.chain = next(h.chain, g)
	}
	return nil
}

func (l *linker) place(known int, query string, args ...any) (*chatPlace, error) {
	p := chatPlace{known: known}
	var own int
	err := l.tx.QueryRowContext(l.ctx, query, args...).Scan(&p.chat, &p.parent, &own)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if own > 0 {
		p.known = own
	}
	return &p, err
}

// retried finds the failed call that this one repeats: its place is this one's.
// Once a retry got its answer, the same question is asked anew.
func (l *linker) retried() (*chatPlace, error) {
	c, started := l.c, l.c.StartedAt.UnixMilli()
	return l.place(0, `SELECT chat_id, parent_id, known_messages FROM genai_calls f
		WHERE request_hash = ? AND request_hash != 0 AND error != '' AND project = ? AND id != ? AND system_hash = ?
			AND started_at < ? AND started_at + duration_ms >= ?
			AND (trace_id IN ('', ?) OR ? = '') AND (conversation_id IN ('', ?) OR ? = '')
			AND NOT EXISTS (SELECT 1 FROM genai_calls r WHERE r.chat_id = f.chat_id AND r.request_hash = f.request_hash
				AND r.error = '' AND r.started_at > f.started_at AND r.started_at < ? AND r.id != ?)
		ORDER BY started_at DESC LIMIT 1`,
		c.history.request, c.Project, c.ID, c.history.system, started, started-retryWithin.Milliseconds(),
		c.TraceID, c.TraceID, c.ConversationID, c.ConversationID, started, c.ID)
}

// before is the condition for a call that this one may continue. It ended before
// this one started, else this one could not hold its answer.
const before = ` AND project = ? AND id != ? AND started_at <= ? AND (error != '' OR started_at + duration_ms <= ?)
	AND (conversation_id IN ('', ?) OR ? = '')`

func (l *linker) beforeArgs() []any {
	c, started := l.c, l.c.StartedAt.UnixMilli()
	return []any{c.Project, c.ID, started, started + alikeSlack.Milliseconds(), c.ConversationID, c.ConversationID}
}

// longest returns the first of the points where an earlier call ended.
func (l *linker) longest(column, cond string, points []point) (*point, error) {
	// Nearly always it is the first one.
	for _, part := range [][]point{points[:min(1, len(points))], points[min(1, len(points)):]} {
		if len(part) == 0 {
			continue
		}
		hashes := make([]int64, len(part))
		for i, p := range part {
			hashes[i] = p.hash
		}
		list, err := json.Marshal(hashes)
		if err != nil {
			return nil, err
		}
		var i int
		err = l.tx.QueryRowContext(l.ctx, `SELECT p.key FROM json_each(?) p WHERE EXISTS (SELECT 1 FROM genai_calls
			WHERE `+column+` = p.value AND `+column+` != 0`+cond+before+`) ORDER BY p.key LIMIT 1`,
			append([]any{string(list)}, l.beforeArgs()...)...).Scan(&i)
		if err == nil {
			return &part[i], nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return nil, nil
}

// continued picks the call that ended at p. Several have the same messages and
// answer when a question is asked again and again: the one of the same
// conversation, trace or system prompt, else the latest. Of chats that run side
// by side it is one that nothing continues yet.
func (l *linker) continued(column, cond string, p point) (*chatPlace, error) {
	c := l.c
	args := append(append([]any{p.hash}, l.beforeArgs()...),
		c.ConversationID, c.TraceID, c.history.system, twinsWithin.Milliseconds())
	return l.place(p.at, `SELECT chat_id, id, 0 FROM (
			SELECT id, chat_id, conversation_id, trace_id, system_hash, started_at, MAX(started_at) OVER () AS latest
			FROM genai_calls WHERE `+column+` = ? AND `+column+` != 0`+cond+before+` ORDER BY started_at DESC LIMIT 50) p
		ORDER BY conversation_id != '' AND conversation_id = ? DESC, trace_id != '' AND trace_id = ? DESC, system_hash = ? DESC,
			started_at < latest - ?, EXISTS (SELECT 1 FROM genai_calls k WHERE k.parent_id = p.id AND k.parent_id != ''),
			started_at DESC LIMIT 1`, args...)
}

// move takes a call that has left the chat old, and what continues it, to
// another chat. A chat is named after one of its calls: when that one leaves,
// the rest takes the name of its first call.
func (l *linker) move(old, id string, all bool, chat string) error {
	if all {
		_, err := l.tx.ExecContext(l.ctx, `UPDATE genai_calls SET chat_id = ? WHERE chat_id = ?`, chat, old)
		return err
	}
	_, err := l.tx.ExecContext(l.ctx, `WITH RECURSIVE tree(id) AS (
			VALUES (?) UNION SELECT k.id FROM genai_calls k JOIN tree ON k.parent_id = tree.id AND k.parent_id != '')
		UPDATE genai_calls SET chat_id = ? WHERE id IN (SELECT id FROM tree) AND chat_id = ?`, id, chat, old)
	if err != nil {
		return err
	}
	_, err = l.tx.ExecContext(l.ctx, `UPDATE genai_calls
		SET chat_id = (SELECT id FROM genai_calls WHERE chat_id = ? ORDER BY started_at, id LIMIT 1)
		WHERE chat_id = ? AND (? OR EXISTS (SELECT 1 FROM genai_calls WHERE id = ? AND chat_id != ?))`,
		old, old, old == id, old, old)
	return err
}

// currentChat rereads the chat of a stored call, which a move may have changed.
func (l *linker) currentChat(k *Call) error {
	return l.tx.QueryRowContext(l.ctx, `SELECT chat_id FROM genai_calls WHERE id = ?`, k.ID).Scan(&k.ChatID)
}

// stored reads calls with their history and detail.
func (l *linker) stored(where string, args ...any) ([]*Call, error) {
	rows, err := l.tx.QueryContext(l.ctx, `SELECT `+callColumns+`, `+historyColumns+`, detail FROM genai_calls k WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []*Call
	for rows.Next() {
		k, err := scanStored(rows)
		if err != nil {
			return nil, err
		}
		calls = append(calls, k)
	}
	return calls, rows.Err()
}

// adopt links the calls that arrived before the one they continue: spans come
// in any order, and a proxied call is stored after its answer went out. Such a
// call may have gone to a twin, a chat that began just alike.
func (l *linker) adopt() error {
	c := l.c
	if c.history.chain == 0 && c.ResponseID == "" {
		return nil
	}
	children, err := l.stored(`history_hash IN (?, ?) AND history_hash != 0 AND (parent_id = '' OR known_messages < history_messages)
			AND project = ? AND id != ? AND started_at >= ? AND (conversation_id IN ('', ?) OR ? = '')
		ORDER BY trace_id != '' AND trace_id = ? DESC, started_at LIMIT 50`,
		c.history.chain, responseHash(c.ResponseID), c.Project, c.ID,
		c.StartedAt.UnixMilli()+max(c.DurationMs-alikeSlack.Milliseconds(), 0), c.ConversationID, c.ConversationID, c.TraceID)
	if err != nil {
		return err
	}
	if len(children) == 0 {
		return l.adoptFromTwin()
	}

	for i, k := range children {
		if err := l.currentChat(k); err != nil {
			return err
		}
		// The others may continue a call just like this one.
		if i > 0 && k.ChatID != c.ChatID && (c.TraceID == "" || k.TraceID != c.TraceID) {
			continue
		}
		if c.ChatID != "" && c.ChatID != k.ChatID {
			if clash, err := l.hasOtherConversation(c.ChatID, k.ConversationID); err != nil {
				return err
			} else if clash {
				continue
			}
		}
		if clash, err := l.hasOtherConversation(k.ChatID, c.ConversationID); err != nil {
			return err
		} else if clash {
			continue
		}
		if c.ChatID == "" {
			c.ChatID = k.ChatID // the chat keeps its id
		} else if c.ChatID != k.ChatID {
			if err := l.move(k.ChatID, k.ID, k.ParentID == "", c.ChatID); err != nil {
				return err
			}
		}
		if err := l.setParent(k); err != nil {
			return err
		}
	}
	return nil
}

// setParent makes the stored call k continue this one.
func (l *linker) setParent(k *Call) error {
	k.ParentID, k.knownMessages = l.c.ID, k.history.beforeAt
	turn, err := turnJSON(k, l.c.history.system)
	if err != nil {
		return err
	}
	_, err = l.tx.ExecContext(l.ctx, `UPDATE genai_calls SET parent_id = ?, known_messages = ?, turn = ? WHERE id = ?`,
		k.ParentID, k.knownMessages, turn, k.ID)
	if err != nil {
		return err
	}
	return saveQuestion(l.ctx, l.tx, k)
}

// adoptFromTwin gives a call that arrived late what continues it, when that had
// to go to a twin: a call with the same messages and answer that two calls with
// different messages continue. More likely those are two chats than a fork.
func (l *linker) adoptFromTwin() error {
	c := l.c
	if c.history.chain == 0 {
		return nil
	}
	found, err := l.stored(`history_hash = ? AND history_hash != 0 AND known_messages = history_messages AND project = ? AND id != ?
			AND started_at BETWEEN ? AND ? AND trace_id IN ('', ?) AND conversation_id IN ('', ?)
			AND NOT EXISTS (SELECT 1 FROM genai_calls WHERE parent_id = ? AND parent_id != '')
			AND EXISTS (SELECT 1 FROM genai_calls o WHERE o.parent_id = k.parent_id AND o.parent_id != ''
				AND o.id != k.id AND o.request_hash != k.request_hash AND o.started_at < k.started_at)
			AND EXISTS (SELECT 1 FROM genai_calls t WHERE t.id = k.parent_id AND t.chain_hash = k.history_hash AND t.system_hash = ?
				AND t.started_at BETWEEN ? AND ?)
		ORDER BY started_at LIMIT 1`,
		c.history.chain, c.Project, c.ID,
		c.StartedAt.UnixMilli()+max(c.DurationMs-alikeSlack.Milliseconds(), 0), c.StartedAt.Add(twinsWithin).UnixMilli(), c.TraceID, c.ConversationID,
		c.ID, c.history.system, c.StartedAt.Add(-twinsWithin).UnixMilli(), c.StartedAt.Add(twinsWithin).UnixMilli())
	if len(found) == 0 || err != nil {
		return err
	}
	// With its retries.
	k := found[0]
	found, err = l.stored(`parent_id = ? AND parent_id != '' AND request_hash = ? AND system_hash = ? AND project = ?
			AND trace_id = ? AND conversation_id = ? AND started_at >= ? ORDER BY started_at`,
		k.ParentID, k.history.request, k.history.system, k.Project, k.TraceID, k.ConversationID, k.StartedAt.UnixMilli())
	if err != nil {
		return err
	}
	if c.ChatID == "" {
		c.ChatID = c.ID
	}
	for _, k := range found {
		if err := l.currentChat(k); err != nil {
			return err
		}
		if c.ChatID != k.ChatID {
			if err := l.move(k.ChatID, k.ID, false, c.ChatID); err != nil {
				return err
			}
		}
		if err := l.setParent(k); err != nil {
			return err
		}
	}
	return nil
}

// turn is what a call adds to the chat: its messages after the parent's answer,
// and its own answer.
type turn struct {
	System      []Message `json:"system"` // only when the parent had another one
	NewMessages []Message `json:"new_messages"`
	Output      []Message `json:"output"`
	// OmittedMessages counts new messages left out of a very long conversation.
	OmittedMessages int  `json:"omitted_messages"`
	Truncated       bool `json:"truncated"`
}

func turnOf(d *Detail, known int, newSystem bool) turn {
	system := leadingSystem(d.Messages)
	t := turn{Output: d.Output, Truncated: d.Truncated}
	if newSystem {
		t.System = d.Messages[:system]
	}
	skip := known - system - d.OmittedMessages
	if skip < 0 {
		t.OmittedMessages = min(-skip, d.OmittedMessages)
		skip = 0
	}
	t.NewMessages = d.Messages[min(system+skip, len(d.Messages)):]
	return t
}

// turnJSON is the turn as stored, so that a chat is read without the history
// every call repeats. It is empty when the call has nothing in common with its
// parent: then the turn is all of its detail.
func turnJSON(c *Call, parentSystem int64) (string, error) {
	if c.ParentID == "" || c.knownMessages == 0 {
		return "", nil
	}
	return searchableJSON(turnOf(&c.Detail, c.knownMessages, c.history.system != parentSystem))
}

func storedTurn(ctx context.Context, tx *sql.Tx, c *Call) (string, error) {
	var system int64
	err := tx.QueryRowContext(ctx, `SELECT system_hash FROM genai_calls WHERE id = ?`, c.ParentID).Scan(&system)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return turnJSON(c, system)
}
