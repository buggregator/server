package mqtt

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// waitBack is how old a message may be for a wait without since. The test sends
// first and asks then; an older one may be of the test before.
const waitBack = 5 * time.Second

// arrivals tells those who wait that messages were stored.
type arrivals struct {
	mu   sync.Mutex
	next chan struct{}
	id   int64
}

// last is the id of the last stored message, and a channel that is closed with
// the next one.
func (a *arrivals) last() (int64, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.next == nil {
		a.next = make(chan struct{})
	}
	return a.id, a.next
}

func (a *arrivals) tell(id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.id = id; a.next != nil {
		close(a.next)
		a.next = nil
	}
}

// waitFilter are the messages a wait is for.
type waitFilter struct {
	topic, client, contains, project string

	from  int64 // in ms, they came then or later
	after int64 // an id
}

// check refuses what no message can fit.
func (f waitFilter) check() error {
	for name, v := range map[string]string{"topic": f.topic, "client": f.client, "contains": f.contains} {
		if len(v) > maxName {
			return inputError(fmt.Sprintf("%s: %d bytes at most", name, maxName))
		}
	}
	if strings.HasPrefix(f.topic, "$share/") {
		return inputError("topic: leave out $share/ and the group: a message has neither")
	}
	return checkFilter(f.topic)
}

// scan looks for count messages among the ids after lo up to hi, the newest
// first or the oldest first, and returns their ids in this order. It reads in
// slices: who writes waits for a read.
func (m *Module) scan(ctx context.Context, f waitFilter, lo, hi int64, newest bool, count int) ([]int64, error) {
	fits, args := `m.at >= ? AND t.id IS NOT NULL`, []any{f.from}
	if f.client != "" {
		fits, args = fits+` AND c.name = ?`, append(args, f.client)
	}
	if f.project != "" {
		fits, args = fits+` AND t.project = ?`, append(args, f.project)
	}
	wild := isFilter(f.topic)
	if f.topic != "" && !wild {
		fits, args = fits+` AND t.name = ?`, append(args, f.topic)
	}
	order := ` ORDER BY m.id`
	if newest {
		order += ` DESC`
	}
	query := `SELECT m.id, m.size, CASE WHEN ` + fits + ` THEN t.name END
		FROM (SELECT id, topic_id, client_id, at, MIN(size, ?) AS size FROM mqtt_messages m WHERE id > ? AND id <= ?` + order + ` LIMIT ?) m
		LEFT JOIN mqtt_topics t ON t.id = m.topic_id LEFT JOIN mqtt_clients c ON c.id = m.client_id` + order
	var found []int64
	for more := true; more && len(found) < count; {
		type row struct{ id, size int64 }
		var fit []row
		looked := 0
		if err := m.query(ctx, func(rows *sql.Rows) error {
			var r row
			var name sql.NullString
			err := rows.Scan(&r.id, &r.size, &name)
			if looked++; newest { // where the next slice ends, or begins
				hi = r.id - 1
			} else {
				lo = r.id
			}
			if name.Valid && (!wild || matches(f.topic, name.String)) {
				fit = append(fit, r)
			}
			return err
		}, query, append(slices.Clone(args), maxStored, lo, hi, sliceRows)...); err != nil {
			return nil, err
		}
		more = looked == sliceRows
		for len(fit) > 0 && len(found) < count {
			var ids []int64
			for size := int64(0); len(fit) > 0 && (len(ids) == 0 || size+fit[0].size <= sliceBytes); fit = fit[1:] {
				ids, size = append(ids, fit[0].id), size+fit[0].size
			}
			if f.contains != "" {
				var err error
				if ids, err = m.ids(ctx, `SELECT m.id FROM mqtt_messages m WHERE m.id IN `+marks(len(ids))+` AND INSTR(m.body, CAST(? AS BLOB)) > 0`+order,
					append(anys(ids), f.contains)...); err != nil {
					return nil, err
				}
			}
			found = append(found, ids...)
		}
	}
	return found[:min(len(found), count)], nil
}

// wait looks for count messages, now and after each batch that is stored, until
// ctx ends: then it returns its error with those that are there. It gives the
// newest ones, with first the first ones, in the order they came.
func (m *Module) wait(ctx context.Context, f waitFilter, count int, first bool) ([]int64, error) {
	var found []int64
	seen := f.after
	if f.from > 0 { // no need to look at those before
		last, _ := m.arrivals.last()
		var id sql.NullInt64
		if err := m.db.QueryRowContext(ctx, `SELECT MIN(id) FROM mqtt_messages WHERE at >= ?`, f.from).Scan(&id); err != nil {
			return nil, err
		}
		if id.Valid {
			last = id.Int64 - 1
		}
		seen = max(seen, last)
	}
	for {
		last, more := m.arrivals.last()
		began := time.Now()
		if last > seen {
			list, err := m.scan(ctx, f, seen, last, !first, count)
			if err != nil {
				return found, err
			}
			if !first {
				slices.Reverse(list)
			}
			if found = append(found, list...); len(found) >= count {
				if first {
					return found[:count], nil
				}
				return found[len(found)-count:], nil
			}
			seen = last
		}
		// A look through many messages leaves room for the writer.
		pause := time.NewTimer(2 * time.Since(began))
		for range 2 {
			select {
			case <-ctx.Done():
				pause.Stop()
				return found, ctx.Err()
			case <-more:
				more = nil
			case <-pause.C:
			}
		}
	}
}

// waitMessage answers GET /api/mqtt/wait, the long poll for a message. It is for
// tests, so the answer is flat. All of the query is checked before it waits.
func (m *Module) waitMessage(w http.ResponseWriter, r *http.Request) {
	q, err := waitapi.Query(r)
	if err == nil {
		err = waitapi.CheckParams(q, "topic", "client", "contains", "project", "since", "timeout", "count")
	}
	if err == nil {
		err = waitapi.CheckOnce(q)
	}
	var p waitapi.Params
	if err == nil {
		p, err = waitapi.ParseParams(q, event.Cursor{})
	}
	f := waitFilter{topic: q.Get("topic"), client: q.Get("client"), contains: q.Get("contains"), project: q.Get("project"), from: time.Now().Add(-waitBack).UnixMilli()}
	if err == nil {
		err = f.check()
	}
	if err != nil {
		waitapi.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if p.Since != nil {
		f.from = p.Since.At / 1000
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
	defer cancel()
	defer context.AfterFunc(m.stopped, cancel)()
	ids, err := m.wait(ctx, f, p.Count, false)
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if err != nil { // only their number is told
			items = append(items, nil)
			continue
		}
		var item map[string]any
		if item, err = m.caught(r.Context(), id); err != nil {
			waitapi.Error(w, "cannot read the message: "+err.Error(), http.StatusInternalServerError)
			return
		}
		items = append(items, item)
	}
	waitapi.Answer(ctx, w, r, p, "messages", items, err)
}

// caught is a message as a test wants it: JSON is parsed.
func (m *Module) caught(ctx context.Context, id int64) (map[string]any, error) {
	list, _, err := m.messages(ctx, `m.id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("it is deleted by now")
	}
	msg := list[0]
	out := map[string]any{"client": msg["from"].(map[string]any)["client"], "payload": msg["text"]}
	for _, k := range []string{"id", "topic", "at", "qos", "retain", "size", "truncated", "base64"} {
		out[k] = msg[k]
	}
	if text, ok := msg["text"].(string); ok && !msg["truncated"].(bool) && json.Valid([]byte(text)) {
		out["payload"] = json.RawMessage(text)
	}
	return out, nil
}

type waitInput struct {
	Topic      string `json:"topic,omitempty" jsonschema:"Exact topic, or a filter with + and #: shop/+/created, shop/#"`
	Client     string `json:"client,omitempty" jsonschema:"Only messages this client publishes (exact name)"`
	Contains   string `json:"contains,omitempty" jsonschema:"Only messages with exactly this text in their content"`
	Since      string `json:"since,omitempty" jsonschema:"Only messages after this: cursor of mqtt_messages or mqtt_wait, RFC 3339 or unix seconds. Without it only what comes from now on counts"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Seconds to wait (default 15, max 60)"`
	Project    string `json:"project,omitempty" jsonschema:"Project key"`
}

// cursorMark begins a cursor: a bare number would be a time.
const cursorMark = "message-"

func (m *Module) cursor(id int64) string {
	return cursorMark + m.mark + "-" + strconv.FormatInt(id, 10)
}

// afterCursor is the id in a cursor. One of a database that is gone would wait
// for ids that come much later, or miss what has come.
func (m *Module) afterCursor(s string) (int64, error) {
	mark, text, _ := strings.Cut(strings.TrimPrefix(s, cursorMark), "-")
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id < 0 {
		return 0, fmt.Errorf("since: not a cursor: %q", s)
	}
	if last, _ := m.arrivals.last(); mark != m.mark || id > last {
		return 0, fmt.Errorf("since: the cursor %q is of before a restart of Buggregator, and the messages of then are gone; take a new one from mqtt_messages, or leave since out", s)
	}
	return id, nil
}

func (m *Module) agentWait(ctx context.Context, in waitInput) (map[string]any, error) {
	f := waitFilter{topic: in.Topic, client: in.Client, contains: in.Contains, project: in.Project}
	if err := f.check(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(in.Since, cursorMark) {
		var err error
		if f.after, err = m.afterCursor(in.Since); err != nil {
			return nil, err
		}
	} else if in.Since != "" {
		t, ok := mcptool.ParseTime(in.Since)
		if !ok {
			return nil, fmt.Errorf("since: not a time: %q (use a cursor, RFC 3339 or unix seconds)", in.Since)
		}
		f.from = int64(math.Floor(t * 1000))
	} else {
		m.queue.Flush() // what came by now does not count
		f.after, _ = m.arrivals.last()
	}
	waiting, cancel := context.WithTimeout(ctx, time.Duration(mcptool.Limit(in.TimeoutSec, 15, 60))*time.Second)
	defer cancel()
	defer context.AfterFunc(m.stopped, cancel)()
	// The first one: the next wait goes on after it.
	ids, err := m.wait(waiting, f, 1, true)
	if err != nil {
		if ctx.Err() != nil || waiting.Err() == nil {
			return nil, err
		}
		out := map[string]any{"timed_out": true, "cursor": in.Since}
		if in.Since == "" {
			out["cursor"] = m.cursor(f.after)
		}
		out["port"], err = m.port(ctx)
		return out, err
	}
	out, err := m.agentMessages(ctx, messagesInput{ID: ids[0]})
	if err != nil {
		return nil, err
	}
	out["timed_out"], out["cursor"] = false, m.cursor(ids[0])
	return out, nil
}
