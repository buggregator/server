package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/module"
)

// EventType is the type of the cards in the feed. Only failures have one: a run
// with a failed call, a program that did not start. The calls themselves are no
// events.
const EventType = "mcp"

// cardDelay: a call without an answer may still get one on another stream, and
// a server may close its streams by design. Its card waits so long.
const cardDelay = 10 * time.Second

// card asks the writer for the card of a run or of a start, once their rows are
// stored.
type card struct {
	run   string
	start *startRow
	back  bool // a failure was taken back: a card that is there changes, none is made
}

// SetEventService implements module.EventServiceAware.
func (m *Module) SetEventService(es module.EventStorer) { m.events = es }

// EventType implements module.EventTyper.
func (m *Module) EventType() string { return EventType }

func (m *Module) PreviewMapper() event.PreviewMapper { return previewMapper{} }

// cards writes the cards a batch asks for, each once.
func (m *Module) cards(items []write) {
	if m.events == nil {
		return
	}
	runs := map[string]bool{} // whether a new card may be made
	starts := map[string]*startRow{}
	ctx := context.Background()
	for _, w := range items {
		if w.moved != nil {
			had, err := m.cardMoved(ctx, w.moved)
			if err != nil {
				slog.Warn("mcp-debug: the card of a call stays with its old run", "err", err)
			}
			runs[w.moved.to] = runs[w.moved.to] || runs[w.moved.from] || had
			runs[w.moved.from] = runs[w.moved.from] || had
		}
		switch {
		case w.card == nil:
		case w.card.start != nil:
			starts[w.card.start.ServerID] = w.card.start
		default:
			runs[w.card.run] = runs[w.card.run] || !w.card.back
		}
	}
	for id, create := range runs {
		if err := m.runCard(ctx, id, create); err != nil {
			slog.Warn("mcp-debug: no card of a failed call", "err", err)
		}
	}
	for _, s := range starts {
		if err := m.startCard(ctx, s); err != nil {
			slog.Warn("mcp-debug: no card of a server that did not start", "err", err)
		}
	}
}

// cardMoved says whether the run a call has left has a card. The card of a run
// that is deleted with its last call goes too: the new run gets one.
func (m *Module) cardMoved(ctx context.Context, w *moved) (bool, error) {
	old, err := m.feed.FindByReplaceKey(ctx, w.project, EventType, "mcp:run:"+w.from)
	if err != nil || old == nil {
		return false, err
	}
	var left bool
	if err := m.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mcp_runs WHERE id = ?)`, w.from).Scan(&left); err != nil || left {
		return true, err
	}
	return true, m.dropCard(ctx, old)
}

func (m *Module) runCard(ctx context.Context, id string, create bool) error {
	rows, err := m.db.QueryContext(ctx, `SELECT `+runColumns+` FROM mcp_runs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	list, err := scanRuns(rows)
	if err != nil || len(list) == 0 { // deleted by now
		return err
	}
	run, key := list[0], "mcp:run:"+id
	if run.By == "person" { // they see the answer where they made the call
		return nil
	}
	c, err := scanCall(m.db.QueryRowContext(ctx, callSelect+` WHERE c.run_id = ? AND c.state IN `+failedStates+`
		ORDER BY c.started_at + COALESCE(c.duration_ms, 0) DESC, c.id DESC LIMIT 1`, id))
	none := errors.Is(err, sql.ErrNoRows)
	if err != nil && !none {
		return err
	}
	if none || !create {
		old, err := m.feed.FindByReplaceKey(ctx, run.Project, EventType, key)
		if err != nil || old == nil {
			return err
		}
		if none {
			return m.dropCard(ctx, old)
		}
	}
	var text any
	if c.Content {
		text = orNull(c.Error)
	}
	card := map[string]any{
		"kind": "run", "run_id": id, "call_id": c.ID, "server": c.ServerName, "tool": c.Name, "state": c.State, "code": c.ErrorCode, "text": text,
		"client": clientJSON(run.Client, run.ClientTitle, run.ClientVersion), "failed": run.Failed, "calls_total": run.Calls,
	}
	if c.Changed != "" {
		card["changed"] = raw(c.Changed)
	}
	return m.putCard(ctx, run.Project, key, card)
}

// dropCard takes back a card whose only failure was none. A pinned one stays:
// the person wants it.
func (m *Module) dropCard(ctx context.Context, ev *event.Event) error {
	d, ok := m.events.(interface {
		Delete(ctx context.Context, uuid string) error
	})
	if !ok || ev.IsPinned {
		return nil
	}
	if err := d.Delete(ctx, ev.UUID); !errors.Is(err, event.ErrNotFound) {
		return err
	}
	return nil
}

func (m *Module) startCard(ctx context.Context, s *startRow) error {
	var name string
	var starts, failed int
	err := m.db.QueryRowContext(ctx, `SELECT s.name, COUNT(*), SUM(t.ended_at IS NOT NULL AND t.first_answer_ms IS NULL)
		FROM mcp_servers s JOIN mcp_starts t ON t.server_id = s.id WHERE s.id = ? GROUP BY s.id`, s.ServerID).Scan(&name, &starts, &failed)
	if errors.Is(err, sql.ErrNoRows) { // deleted by now
		return nil
	}
	if err != nil {
		return err
	}
	var text any
	if s.Content {
		said := s.Error
		if said == "" {
			said = tellingLine(s.Stderr)
		}
		text = orNull(start(said, startLen))
	}
	return m.putCard(ctx, s.Project, "mcp:start:"+s.ServerID, map[string]any{
		"kind": "start", "server_id": s.ServerID, "server": name, "state": startDidNotStart, "client": orNull(s.Client),
		"exit_code": s.ExitCode, "signal": orNull(s.Signal), "text": text, "starts": starts, "starts_failed": failed,
	})
}

func (m *Module) putCard(ctx context.Context, project, key string, payload map[string]any) error {
	return m.events.HandleIncoming(ctx, &event.Incoming{Type: EventType, Project: project, ReplaceKey: key, Payload: marshal(payload)})
}

// complaint: «Error: connect ECONNREFUSED», «ValueError: …», «panic: …». Below
// it stand the stack and the version of the runtime. The page has the same.
var complaint = regexp.MustCompile(`(?i)^\S*(error|exception|panic|fatal)\b`)

// tellingLine is the line of stderr that says what went wrong, else the last.
func tellingLine(stderr string) string {
	last, telling := "", ""
	for line := range strings.Lines(stderr) {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		last = line
		if complaint.MatchString(line) {
			telling = line
		}
	}
	if telling != "" {
		return telling
	}
	return last
}

type previewMapper struct{}

func (previewMapper) ToPreview(payload json.RawMessage) (json.RawMessage, error) { return payload, nil }

// ToSearchableText is also the summary of the event in the API.
func (previewMapper) ToSearchableText(payload json.RawMessage) string {
	var p struct {
		Server, Tool, State, Text string
		Changed                   *mcpwire.Change
	}
	_ = json.Unmarshal(payload, &p)
	name, said := p.Server, p.Text
	if p.Tool != "" {
		name += " " + p.Tool
	}
	if said == "" {
		said = strings.ReplaceAll(p.State, "_", " ")
	}
	if p.Changed != nil {
		by := "a rule in Buggregator: "
		if p.Changed.What == didMock {
			by = "a mock in Buggregator: "
		}
		said += " (" + by + p.Changed.Name + ")"
	}
	return name + ": " + said
}

func (p previewMapper) SearchText(payload json.RawMessage) string { return p.ToSearchableText(payload) }
