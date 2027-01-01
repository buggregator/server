package mqtt

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/secrets"
)

const (
	cardsEvery = time.Second
	cardsMost  = 20 // at once
	// cardQuiet is how often a card is written when only its counters have
	// changed: each time the feed, the webhooks and the log hear of it.
	cardQuiet = 10 * time.Second
	maxCards  = 10_000 // that wait, or are remembered
)

// feed keeps a card per client in the feed of events. Messages are no events.
type feed struct {
	m      *Module
	events module.EventStorer // nil: no cards
	store  event.Store
	quiet  time.Duration

	mu      sync.Mutex
	waiting map[int64]waitingCard // by the id of the client
	told    map[int64]toldCard
	running bool // a tick is on its way
	last    time.Time
	closed  bool
}

type waitingCard struct {
	due time.Time
	// left: it was connected when Buggregator stopped. Only a card that still
	// says so is changed.
	left bool
}

// toldCard is what the card of a client was last written for.
type toldCard struct {
	at              time.Time
	online, broke   bool
	refused, breaks int64
}

// SetEventService implements module.EventServiceAware.
func (m *Module) SetEventService(es module.EventStorer) { m.feed.events = es }

// RegisterRoutes has no routes to add: it keeps the store of the feed.
func (m *Module) RegisterRoutes(_ *http.ServeMux, store event.Store) { m.feed.store = store }

func (m *Module) PreviewMapper() event.PreviewMapper { return previewMapper{} }

// stored takes over what the recorder has just written.
func (f *feed) stored(r *recorder) {
	if f.events == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for _, id := range r.goneClients {
		delete(f.told, id)
		delete(f.waiting, id)
	}
	for c := range r.dirtyClients {
		if c.gone {
			continue
		}
		news := toldCard{now, c.live > 0, c.broke, c.refused, c.breaks}
		old, known := f.told[c.id]
		due := now
		if news.at = old.at; known && news == old {
			due = old.at.Add(f.quiet)
		}
		w, waits := f.waiting[c.id]
		if !waits && len(f.waiting) >= maxCards {
			continue
		}
		if waits && !w.left && w.due.Before(due) {
			due = w.due
		}
		f.waiting[c.id] = waitingCard{due: due}
		if known || len(f.told) < maxCards {
			if !known || news != old {
				news.at = now
			}
			f.told[c.id] = news
		}
	}
	f.plan()
}

// restored asks for the cards of those who were connected when Buggregator
// stopped: they say so still.
func (f *feed) restored(ctx context.Context) error {
	if f.events == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.m.query(ctx, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		f.waiting[id] = waitingCard{left: true}
		return err
	}, `SELECT c.id FROM mqtt_clients c JOIN mqtt_links l ON l.id = (SELECT MAX(id) FROM mqtt_links WHERE client_id = c.id) WHERE l.ended_by = 'buggregator'`)
	f.plan()
	return err
}

// plan has the cards that are due written, each second while some wait. f.mu is held.
func (f *feed) plan() {
	if f.running || f.closed || len(f.waiting) == 0 {
		return
	}
	// Also when none is due yet: news may make one due before its time.
	f.running = true
	time.AfterFunc(max(0, cardsEvery-time.Since(f.last)), f.tick)
}

func (f *feed) tick() {
	f.mu.Lock()
	now := time.Now()
	ids := []int64{}
	for id, w := range f.waiting {
		if !w.due.After(now) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b int64) int { return f.waiting[a].due.Compare(f.waiting[b].due) })
	ids = ids[:min(len(ids), cardsMost)]
	left := map[int64]bool{}
	for _, id := range ids {
		left[id] = f.waiting[id].left
		delete(f.waiting, id)
		if t, ok := f.told[id]; ok {
			t.at = now
			f.told[id] = t
		}
	}
	f.mu.Unlock()

	for _, id := range ids {
		f.mu.Lock()
		closed := f.closed
		f.mu.Unlock()
		if closed {
			break
		}
		start := time.Now()
		if err := f.put(id, left[id]); err != nil {
			slog.Warn("mqtt: no card of a client", "err", err)
		}
		// On a disk a card takes 30 ms of the one connection: half of the time
		// is for others.
		time.Sleep(max(10*time.Millisecond, time.Since(start)))
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = time.Now()
	f.running = false
	f.plan()
}

func (f *feed) close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

// cardKey is the same for a client after a clearing, which gives it a new id. A
// name may be long or hold a secret.
func cardKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "mqtt:" + hex.EncodeToString(sum[:8])
}

func (f *feed) put(id int64, left bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, _, err := f.m.clients(ctx, `c.id = ?`, 1, id)
	if err != nil || len(list) == 0 { // deleted by now
		return err
	}
	c := list[0]
	name, project := c["name"].(string), c["project"].(string)
	if left {
		old, err := f.store.FindByReplaceKey(ctx, project, f.m.Type(), cardKey(name))
		if err != nil || old == nil {
			return err
		}
		var was struct{ State string }
		if _ = json.Unmarshal(old.Payload, &was); was.State != "online" {
			return nil
		}
	}
	state := c["state"]
	if state == "loop" { // true for a minute only, and the card would keep it
		state = "offline"
		if err := f.m.db.QueryRowContext(ctx, `SELECT CASE online WHEN 1 THEN 'online' ELSE 'offline' END FROM mqtt_clients WHERE id = ?`, id).Scan(&state); err != nil {
			return err
		}
	}
	bad := c["refused"].(int64) > 0
	if !bad {
		if err := f.m.db.QueryRowContext(ctx, `SELECT broke FROM mqtt_clients WHERE id = ?`, id).Scan(&bad); err != nil {
			return err
		}
	}
	var problem any
	if bad {
		if problem, err = f.m.problem(ctx, id); err != nil {
			return err
		}
	}
	payload := map[string]any{"client_id": id, "name": secrets.Text(name), "state": state, "bad": bad, "problem": problem}
	for _, k := range []string{"version", "addresses", "since", "sent", "recv", "refused", "breaks", "links", "subs", "last_at"} {
		payload[k] = c[k]
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return f.events.HandleIncoming(ctx, &event.Incoming{Type: f.m.Type(), Project: project, ReplaceKey: cardKey(name), Payload: raw})
}

// problem is the last thing that went wrong with a client, without contents;
// null when it is not kept any more.
func (m *Module) problem(ctx context.Context, client int64) (any, error) {
	list, err := m.packets(ctx, `p.client_id = ? AND p.bad = 1 ORDER BY p.id DESC LIMIT 2`, client)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	p := list[0]
	// A refusal says more than the end of the connection right after it.
	if p.kind == "closed" && len(list) > 1 && list[1].link == p.link && (list[1].kind == "CONNACK" || p.at-list[1].at <= beforeTime.Milliseconds()) {
		p = list[1]
	}
	kind := "refused"
	switch {
	case p.kind == "closed":
		kind = "broke"
	case p.info.Error != "":
		kind = "faulty"
	}
	text := func(v any) any {
		s, _ := v.(string)
		return orNull(secrets.Text(s))
	}
	return map[string]any{"kind": kind, "type": p.kind, "topic": text(p.topic.String), "code": nullInt(p.code), "by": text(p.info.Note["by"]),
		"reason": text(p.info.Note["reason"]), "at": stamp(time.UnixMilli(p.at))}, nil
}

type previewMapper struct{}

func (previewMapper) ToPreview(payload json.RawMessage) (json.RawMessage, error) { return payload, nil }

// ToSearchableText is also the summary of the event in the API.
func (previewMapper) ToSearchableText(payload json.RawMessage) string {
	var p struct {
		Name, State string
		Problem     *struct {
			Kind, Type, Topic, Reason string
			Code                      int
		}
	}
	_ = json.Unmarshal(payload, &p)
	said := p.Name + ": " + p.State
	if b := p.Problem; b != nil {
		said += ", " + map[string]string{"refused": b.Type + " refused", "broke": "connection broke", "faulty": "faulty " + b.Type}[b.Kind]
		if b.Topic != "" {
			said += " " + b.Topic
		}
		if b.Code != 0 {
			said += fmt.Sprintf(" (code %d)", b.Code)
		}
		if b.Reason != "" {
			said += ": " + b.Reason
		}
	}
	return strings.TrimSpace(said)
}

func (p previewMapper) SearchText(payload json.RawMessage) string { return p.ToSearchableText(payload) }
