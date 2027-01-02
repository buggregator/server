package mcpdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// ends tells those who wait that calls that are over were stored. Their order is
// that of storing, callRow.EndSeq: several calls can end at one moment, and the
// end of a call in a program is heard of late, with the time of another clock.
type ends struct {
	mu   sync.Mutex
	next chan struct{}
	seq  int64
}

// last is the number of the last end that is stored. Take it before you look:
// what is not seen then comes after it.
func (e *ends) last() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seq
}

// wait is closed with the next end that is stored. Take it before you look.
func (e *ends) wait() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.next == nil {
		e.next = make(chan struct{})
	}
	return e.next
}

func (e *ends) tell(seq int64, items []write) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq = seq
	if !slices.ContainsFunc(items, func(w write) bool { return w.call != nil && !w.call.Service && !w.call.Ended.IsZero() }) {
		return
	}
	if e.next != nil {
		close(e.next)
		e.next = nil
	}
}

// untilStop is ctx that also ends when Buggregator stops: who waits must not
// hold it up.
func (m *Module) untilStop(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.stopped, cancel)
	return ctx, func() { stop(); cancel() }
}

var endStates = []string{stateOK, stateTool, stateProtocol, stateCancelled, stateLost}

// endFilter are the calls a wait is for: those that are over. since is a number
// as in ends, or a time in unix microseconds, nil for any time.
func (m *Module) endFilter(server, tool, state, project string, since *int64) (*conditions, error) {
	f := &conditions{}
	f.add(`c.service = 0 AND c.end_seq IS NOT NULL`)
	if since != nil {
		f.add(`c.end_seq > ?`, *since)
	}
	if state == "failed" {
		f.add(`c.state IN ` + failedStates)
	} else if slices.Contains(endStates, state) {
		f.add(`c.state = ?`, state)
	} else if state != "" {
		return nil, inputError("state must be failed or one a call ends with: " + strings.Join(endStates, ", "))
	}
	f.whose(server, tool, project)
	return f, nil
}

func (f *conditions) whose(server, tool, project string) {
	if server != "" {
		f.add(`c.server_id IN (SELECT id FROM mcp_servers WHERE id = ? OR name = ?)`, server, server)
	}
	if tool != "" {
		f.add(`c.name = ?`, tool)
	}
	if project != "" {
		f.add(`c.project = ?`, project)
	}
}

// waitEnds looks for count calls that are over, now and after each end that is
// stored, until ctx ends: then it returns its error. It gives the newest ones,
// with first the first ones, in the order of ends. Between two looks it
// holds nothing of the database.
func (m *Module) waitEnds(ctx context.Context, f *conditions, count int, first bool) ([]*callRow, error) {
	order := ` DESC`
	if first {
		order = ``
	}
	query := callSelect + ` WHERE ` + f.and() + ` ORDER BY c.end_seq` + order + ` LIMIT ?`
	for {
		more, began := m.ends.wait(), time.Now()
		list, err := m.calls(ctx, query, append(slices.Clone(f.args), count)...)
		if err != nil {
			return nil, err
		}
		if len(list) == count {
			if !first {
				slices.Reverse(list)
			}
			return list, nil
		}
		// A look through many calls leaves room for the writer.
		pause := time.NewTimer(2 * time.Since(began))
		for range 2 {
			select {
			case <-ctx.Done():
				pause.Stop()
				return list, ctx.Err()
			case <-more:
				more = nil
			case <-pause.C:
			}
		}
	}
}

// waitCall answers GET /api/mcp/wait, the long poll for the end of a call. It is
// for tests, so the answer is flat.
func (m *Module) waitCall(w http.ResponseWriter, r *http.Request) {
	q, err := waitapi.Query(r)
	if err == nil {
		err = waitapi.CheckParams(q, "server", "tool", "state", "project", "since", "timeout", "count")
	}
	if err == nil {
		err = waitapi.CheckOnce(q)
	}
	var p waitapi.Params
	if err == nil {
		p, err = waitapi.ParseParams(q, event.Cursor{})
	}
	var f *conditions
	if err == nil {
		var since *int64
		if p.Since != nil {
			since = &p.Since.At
		}
		f, err = m.endFilter(q.Get("server"), q.Get("tool"), q.Get("state"), q.Get("project"), since)
	}
	if err != nil {
		waitapi.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
	defer cancel()
	ctx, stop := m.untilStop(ctx)
	defer stop()
	calls, err := m.waitEnds(ctx, f, p.Count, false)
	items := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		if err != nil { // only their number is told
			items = append(items, nil)
			continue
		}
		var item map[string]any
		if item, err = m.ended(r.Context(), c); err != nil {
			err = fmt.Errorf("cannot read the call: %w", err)
			waitapi.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		items = append(items, item)
	}
	waitapi.Answer(ctx, w, r, p, "calls that are over", items, err)
}

// ended is a call that is over as a test wants it.
func (m *Module) ended(ctx context.Context, c *callRow) (map[string]any, error) {
	m.rec.queue.Flush() // its contents are stored after it
	parts, err := m.parts(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	var arguments, answer, structured any
	cut := false
	for _, p := range parts {
		switch p.kind {
		case "request":
			arguments, cut = raw(p.body), cut || p.cut
		case "answer":
			text, res := answerText(c, p)
			if len(res.Structured) > 0 && string(res.Structured) != "null" {
				structured = json.RawMessage(res.Structured)
				if text == "" {
					text = string(res.Structured)
				}
			}
			shown := cutBytes(text, shownText)
			answer, cut = shown, cut || p.cut || len(shown) < len(text)
		}
	}
	var code any
	if c.ErrorCode != nil {
		code = *c.ErrorCode
	}
	return map[string]any{
		"id": c.ID, "server": c.ServerName, "method": c.Method, "tool": c.Name, "project": c.Project, "source": c.Source,
		"state": c.State, "is_error": isFailed(c.State), "error_code": code, "duration_ms": c.DurationMs, "ended_at": stamp(c.Ended),
		"arguments": arguments, "answer": answer, "structured": structured, "truncated": cut, "changed": raw(c.Changed),
	}, nil
}
