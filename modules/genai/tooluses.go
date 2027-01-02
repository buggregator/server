package genai

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/secrets"
)

const (
	questionRunes = 300
	maxToolUses   = 500 // kept of one answer
	maxToolUseID  = 200 // characters
	// uniqueID is the length from which an id of a tool use is taken for a random
	// one. Local models count: call_0, call_1.
	uniqueID = 16
)

// Answer is a stored answer of a model that asked for tools.
type Answer struct {
	CallID, ChatID string
	Started        time.Time
	// ToolUseIDs are those no other answer has.
	ToolUseIDs []string
	// SharedIDs are the others: they prove nothing, also of earlier answers.
	SharedIDs []string
	Question  Question
}

// Question is what the person wanted when the model asked for a tool.
type Question struct {
	CallID  string // the call that brought it
	Text    string // its beginning, secrets hidden, "" when not known
	Started time.Time
}

// SetAnswerObserver has f called with every stored answer that asks for tools.
func (m *Module) SetAnswerObserver(f func(*Answer)) { m.answered = f }

// saveToolUses keeps what links a call to the uses of tools it asked for.
func saveToolUses(ctx context.Context, tx *sql.Tx, c *Call) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM genai_tool_uses WHERE call_id = ?`, c.ID); err != nil {
		return err
	}
	for i, p := range toolUses(c) {
		if i == maxToolUses {
			break
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO genai_tool_uses (tool_use_id, started_at, call_id, name) VALUES (?, ?, ?, ?)`,
			p.ID, c.StartedAt.UnixMilli(), c.ID, p.Name); err != nil {
			return err
		}
	}
	return saveQuestion(ctx, tx, c)
}

func toolUses(c *Call) (list []Part) {
	for _, m := range c.Detail.Output {
		for _, p := range m.Parts {
			if p.Type == PartToolCall && p.ID != "" && len(p.ID) <= maxToolUseID {
				list = append(list, p)
			}
		}
	}
	return list
}

func saveQuestion(ctx context.Context, tx *sql.Tx, c *Call) error {
	if text := c.question(); text != "" {
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO genai_questions (call_id, text) VALUES (?, ?)`, c.ID, text)
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM genai_questions WHERE call_id = ?`, c.ID)
	return err
}

// reminders are what Claude Code itself adds to the words of the person, or says
// in their place.
var reminders = regexp.MustCompile(`(?s)<system-reminder>.*?(</system-reminder>|$)|^\s*Tool loaded\.\s*$|^\s*Base directory for this skill: .*|\[Request interrupted by user[^\]]*\]`)

// question is the beginning of the last message of the person that the call this
// one continues does not have, "" when there is none.
func (c *Call) question() string {
	msgs := c.Detail.Messages
	if c.ParentID != "" && c.knownMessages > 0 {
		msgs = turnOf(&c.Detail, c.knownMessages, false).NewMessages
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		var words []string
		for _, p := range msgs[i].Parts {
			if p.Type == PartText {
				// Each on its own: one that is cut has no end of a reminder.
				words = append(words, reminders.ReplaceAllString(p.Content, " "))
			}
		}
		text, _ := cutText(strings.Join(words, " "), 64*questionRunes)
		// Hidden first, then cut: half a key is not known for one.
		if text = strings.Join(strings.Fields(secrets.Text(text)), " "); text == "" {
			continue
		}
		if r := []rune(text); len(r) > questionRunes {
			text = string(r[:questionRunes-1]) + "…"
		}
		return text
	}
	return ""
}

// answerWithTools is what the observer is told about a stored call, nil when it
// asked for no tool. The question is known when one can be told from others.
func answerWithTools(ctx context.Context, db *sql.DB, c *Call) (*Answer, error) {
	a := &Answer{CallID: c.ID, ChatID: c.ChatID, Started: c.StartedAt}
	for _, p := range toolUses(c) {
		uses, err := ToolUses(ctx, db, p.ID, time.Time{})
		if err != nil {
			return nil, err
		}
		if IsCertain(uses) {
			a.ToolUseIDs = append(a.ToolUseIDs, p.ID)
		} else {
			a.SharedIDs = append(a.SharedIDs, p.ID)
		}
	}
	if len(a.ToolUseIDs) == 0 {
		if len(a.SharedIDs) == 0 {
			return nil, nil
		}
		return a, nil
	}
	var started int64
	err := db.QueryRowContext(ctx, `WITH RECURSIVE way(id, n) AS (
			VALUES (?, 0) UNION ALL
			SELECT c.parent_id, n + 1 FROM way JOIN genai_calls c ON c.id = way.id
			WHERE c.parent_id != '' AND n < 10000 AND NOT EXISTS (SELECT 1 FROM genai_questions WHERE call_id = way.id))
		SELECT c.id, c.started_at, COALESCE(q.text, '') FROM way JOIN genai_calls c ON c.id = way.id
			LEFT JOIN genai_questions q ON q.call_id = c.id ORDER BY n DESC LIMIT 1`, c.ID).
		Scan(&a.Question.CallID, &started, &a.Question.Text)
	if err == sql.ErrNoRows { // deleted meanwhile
		return nil, nil
	}
	a.Question.Started = time.UnixMilli(started)
	return a, err
}

// ToolUse is a use of a tool that an answer asked for.
type ToolUse struct {
	ID, Name, CallID string
	Started, Ended   time.Time // of the call
	responseID       string
}

// ToolUses are the newest uses with this id, the newest first: of the calls
// begun up to a time, of all when it is zero.
func ToolUses(ctx context.Context, db *sql.DB, id string, until time.Time) ([]ToolUse, error) {
	last := int64(1) << 62
	if !until.IsZero() {
		last = until.UnixMilli()
	}
	rows, err := db.QueryContext(ctx, `SELECT u.name, c.id, c.started_at, c.duration_ms, c.response_id FROM genai_tool_uses u JOIN genai_calls c ON c.id = u.call_id
		WHERE u.tool_use_id = ? AND u.started_at <= ? ORDER BY u.started_at DESC LIMIT 50`, id, last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []ToolUse
	for rows.Next() {
		u := ToolUse{ID: id}
		var started, took int64
		if err := rows.Scan(&u.Name, &u.CallID, &started, &took, &u.responseID); err != nil {
			return nil, err
		}
		u.Started, u.Ended = time.UnixMilli(started), time.UnixMilli(started+took)
		list = append(list, u)
	}
	return list, rows.Err()
}

// counted is the end of an id that is a number in a talk: functions.find:0.
var counted = regexp.MustCompile(`[^0-9A-Za-z][0-9]{1,6}$`)

// IsCertain tells whether the uses with one id are of one answer, and the id is
// one that no other answer will have.
func IsCertain(uses []ToolUse) bool {
	if len(uses) == 0 || len(uses[0].ID) < uniqueID || counted.MatchString(uses[0].ID) {
		return false
	}
	if name := uses[0].Name; name != "" && strings.Contains(uses[0].ID, name) {
		return false
	}
	for _, u := range uses[1:] {
		// One answer may be two calls: seen by the proxy and by a span.
		if u.CallID != uses[0].CallID && (u.responseID == "" || u.responseID != uses[0].responseID) {
			return false
		}
	}
	return true
}

// TurnCalls are the calls that worked on a question, without their messages,
// the oldest first: from the one that brought it up to the next question. The
// calls with the ids in more are among them. At most limit.
func TurnCalls(ctx context.Context, db *sql.DB, question string, more []string, limit int) ([]*Call, error) {
	ids, err := json.Marshal(more)
	if err != nil {
		return nil, err
	}
	// A question sent again after a failure is another call with the same request.
	rows, err := db.QueryContext(ctx, `WITH RECURSIVE turn(id) AS (
			SELECT ?1 UNION
			SELECT c.id FROM turn JOIN genai_calls c ON c.parent_id = turn.id AND c.parent_id != ''
			WHERE NOT EXISTS (SELECT 1 FROM genai_questions WHERE call_id = c.id))
		SELECT `+callColumns+` FROM genai_calls WHERE id IN (
			SELECT id FROM turn UNION SELECT value FROM json_each(?2) UNION
			SELECT f.id FROM genai_calls q JOIN genai_calls f ON f.chat_id = q.chat_id AND f.request_hash = q.request_hash
			WHERE q.id = ?1 AND q.request_hash != 0 AND f.error != '' AND f.started_at BETWEEN q.started_at - ?3 AND q.started_at)
		ORDER BY started_at, id LIMIT ?4`, question, string(ids), retryWithin.Milliseconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []*Call
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			return nil, err
		}
		calls = append(calls, c)
	}
	return calls, rows.Err()
}

// ProxiedDumps are those of the HTTP dumps that are calls to a model.
func ProxiedDumps(ctx context.Context, db *sql.DB, events []string) (map[string]bool, error) {
	ids, err := json.Marshal(events)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT event_uuid FROM genai_calls WHERE event_uuid != '' AND event_uuid IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		found[id] = true
	}
	return found, rows.Err()
}

// deleteCalls deletes the calls that cond takes, with what links them to tools.
func deleteCalls(ctx context.Context, db *sql.DB, cond string, args ...any) (int, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, table := range []string{"genai_tool_uses", "genai_questions"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE call_id IN (SELECT id FROM genai_calls WHERE `+cond+`)`, args...); err != nil {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM genai_calls WHERE `+cond, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}
