package mqtt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
	// A card is written once a second at most, and a moment after the news: a
	// short connection makes one card, not three.
	cardsEvery = time.Second
	cardSettle = 300 * time.Millisecond
	// cardQuiet is how often a card is written when only its counters have
	// changed: each time the feed, the webhooks and the log hear of it.
	cardQuiet = 10 * time.Second
	// cardPause follows each card at least. On a disk one takes 30 ms of the
	// only connection, and as long a pause: half of the time is for others.
	cardPause = 25 * time.Millisecond
	maxCards  = 10_000 // that wait
)

// feed keeps a card per client in the feed of events. Messages are no events.
type feed struct {
	m      *Module
	events module.EventStorer // nil: no cards
	store  event.Store
	quiet  time.Duration

	mu      sync.Mutex
	waiting map[string]waitingCard // by cardKey
	told    map[string]toldCard    // of the clients there are
	begun   bool
	running bool // cards are being written
	timer   *time.Timer
	closed  bool
}

type waitingCard struct {
	project string
	client  int64 // it may be gone by the time of writing
	due     time.Time
	news    bool // not only counters
	// left: from before the start. Only a card that is there and says «online»
	// is changed.
	left bool
}

// toldCard is what the card of a client was last written for.
type toldCard struct {
	client int64
	at     time.Time
	cardNews
}

type cardNews struct {
	online, broke   bool
	refused, breaks int64
}

// SetEventService implements module.EventServiceAware.
func (m *Module) SetEventService(es module.EventStorer) { m.feed.events = es }

// RegisterRoutes implements module.Module.
func (m *Module) RegisterRoutes(mux *http.ServeMux, store event.Store) {
	m.feed.store = store
	if m.cfg.ServeCA && m.cfg.TLSAddr != "" {
		mux.Handle("GET /api/proxy/ca.crt", m.cfg.CA)
	}
}

func (m *Module) PreviewMapper() event.PreviewMapper { return previewMapper{} }

// stored takes over what the recorder has just written.
func (f *feed) stored(r *recorder) {
	if f.events == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	cleared := slices.Contains(r.cleared, "") || slices.Contains(r.cleared, r.project)
	if cleared || len(r.goneClients) > 0 {
		maps.DeleteFunc(f.told, func(key string, t toldCard) bool {
			if !cleared && !slices.Contains(r.goneClients, t.client) {
				return false
			}
			// It may have ended in this very batch, and its card says «online».
			if _, waits := f.waiting[key]; !waits && t.online {
				f.waiting[key] = waitingCard{project: r.project, client: t.client, due: now, news: true}
			}
			return true
		})
	}
	for c := range r.dirtyClients {
		if c.gone || c.source != sourceApp {
			continue
		}
		key := cardKey(c.name)
		news := cardNews{c.live > 0, c.broke, c.refused, c.breaks}
		old, known := f.told[key]
		w := waitingCard{project: r.project, client: c.id, due: old.at.Add(f.quiet)}
		if !known || news != old.cardNews {
			w.news, w.due = true, latest(now.Add(cardSettle), old.at.Add(cardsEvery))
		}
		f.told[key] = toldCard{client: c.id, at: old.at, cardNews: news}
		before, waits := f.waiting[key]
		if !waits && len(f.waiting) >= maxCards {
			continue
		}
		if waits && !before.left {
			w.news = w.news || before.news
			if before.due.Before(w.due) {
				w.due = before.due
			}
		}
		f.waiting[key] = w
	}
	f.plan()
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// begin starts the writing. All modules must be there by now: a card goes
// through the whole service of events. Nobody is connected yet, so a card that
// says so is from before the start.
func (f *feed) begin(ctx context.Context) {
	if f.events == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.begun {
		return
	}
	f.begun = true
	if err := f.m.query(ctx, func(rows *sql.Rows) error {
		var key string
		w := waitingCard{left: true}
		err := rows.Scan(&key, &w.project, &w.client)
		if _, waits := f.waiting[key]; !waits {
			f.waiting[key] = w
		}
		return err
	}, `SELECT replace_key, project, COALESCE(json_extract(payload, '$.client_id'), 0) FROM events
		WHERE type = ? AND replace_key IS NOT NULL AND json_extract(payload, '$.state') = 'online'`, f.m.Type()); err != nil {
		slog.Warn("mqtt: cards from before the start may still say online", "err", err)
	}
	f.plan()
}

// plan has the next card written when it is time. f.mu is held.
func (f *feed) plan() {
	if !f.begun || f.running || f.closed || len(f.waiting) == 0 {
		return
	}
	first := time.Time{}
	for _, w := range f.waiting {
		if first.IsZero() || w.due.Before(first) {
			first = w.due
		}
		if w.due.IsZero() {
			first = time.Now()
			break
		}
	}
	if f.timer != nil {
		f.timer.Stop() // it may be for a later card
	}
	f.timer = time.AfterFunc(max(0, time.Until(first)), f.tick)
}

// next takes the card that is to be written now: news before counters, then
// the longest due. f.mu is held.
func (f *feed) next() (key string, card waitingCard, ok bool) {
	now := time.Now()
	for k, w := range f.waiting {
		if w.due.After(now) || ok && (card.news && !w.news || card.news == w.news && !w.due.Before(card.due)) {
			continue
		}
		key, card, ok = k, w, true
	}
	if ok {
		delete(f.waiting, key)
		if t, has := f.told[key]; has {
			t.at = now
			f.told[key] = t
		}
	}
	return key, card, ok
}

// tick writes the cards that are due, one after the other.
func (f *feed) tick() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running {
		return
	}
	f.running = true
	for !f.closed {
		key, card, ok := f.next()
		if !ok {
			break
		}
		f.mu.Unlock()
		start := time.Now()
		err := f.put(key, card)
		if err != nil {
			slog.Warn("mqtt: no card of a client, tried again later", "err", err)
		}
		time.Sleep(max(cardPause, time.Since(start)))
		f.mu.Lock()
		if _, waits := f.waiting[key]; err != nil && !waits {
			card.due = time.Now().Add(f.quiet)
			f.waiting[key] = card
		}
	}
	f.running = false
	f.plan()
}

func (f *feed) close() {
	f.mu.Lock()
	f.closed = true
	if f.timer != nil {
		f.timer.Stop()
	}
	f.mu.Unlock()
}

// cardKey is the same for a client after a clearing, which gives it a new id. A
// name may be long or hold a secret.
func cardKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "mqtt:" + hex.EncodeToString(sum[:8])
}

func (f *feed) put(key string, card waitingCard) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id := card.client
	list, _, err := f.m.clients(ctx, `c.id = ?`, 1, id)
	if err != nil {
		return err
	}
	// An id may be given again after a start.
	gone := len(list) == 0 || cardKey(list[0]["name"].(string)) != key
	if gone || card.left {
		old, err := f.store.FindByReplaceKey(ctx, card.project, f.m.Type(), key)
		if err != nil || old == nil {
			return err
		}
		var was map[string]any
		if json.Unmarshal(old.Payload, &was) != nil || was["state"] != "online" {
			return nil
		}
		if gone { // deleted with what was known of it: the card keeps the rest
			was["state"], was["since"] = "offline", was["last_at"]
			return f.write(ctx, card.project, key, was)
		}
	}
	c := list[0]
	name := c["name"].(string)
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
	return f.write(ctx, c["project"].(string), key, payload)
}

func (f *feed) write(ctx context.Context, project, key string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return f.events.HandleIncoming(ctx, &event.Incoming{Type: f.m.Type(), Project: project, ReplaceKey: key, Payload: raw})
}

// problem is the last thing that went wrong with a client, without contents;
// null when it is not kept any more. An app that leaves with an error of its own
// has said goodbye: no connection broke.
func (m *Module) problem(ctx context.Context, client int64) (any, error) {
	list, err := m.packets(ctx, `p.client_id = ? AND p.bad = 1 AND NOT (p.type = 'DISCONNECT' AND p.dir = 'up') ORDER BY p.id DESC LIMIT 2`, client)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	p := list[0]
	// A refusal says more than the end of the connection right after it. The
	// DISCONNECT of a broker is that end, and «closed» has its reason.
	if p.kind == "closed" && len(list) > 1 && list[1].link == p.link && list[1].kind != "DISCONNECT" &&
		(list[1].kind == "CONNACK" || p.at-list[1].at <= beforeTime.Milliseconds()) {
		p = list[1]
	}
	kind, by, reason, topic := "refused", p.info.Note["by"], p.info.Note["reason"], p.topic.String
	switch {
	case p.kind == "closed", p.kind == "DISCONNECT":
		kind = "broke"
	case p.info.Error != "":
		kind, reason = "faulty", p.info.Error
	}
	if p.kind != "closed" && kind != "faulty" {
		side := "broker"
		if p.kind == "PUBLISH" && p.dir == "down" { // the app answers a delivery
			side = "app"
		}
		by = cmp.Or(by, any(side))
		reason = cmp.Or(reason, p.info.Props["reason"])
	}
	if p.kind == "SUBACK" {
		err := m.db.QueryRowContext(ctx, `SELECT filter FROM mqtt_subs WHERE link_id = ? AND at = ? AND granted = ? ORDER BY filter LIMIT 1`, p.link, p.at, p.code).Scan(&topic)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	text := func(v any) any {
		s, _ := v.(string)
		return orNull(secrets.Text(s))
	}
	return map[string]any{"kind": kind, "type": p.kind, "topic": text(topic), "code": nullInt(p.code), "by": text(by),
		"reason": text(reason), "at": stamp(time.UnixMilli(p.at))}, nil
}

type previewMapper struct{}

func (previewMapper) ToPreview(payload json.RawMessage) (json.RawMessage, error) { return payload, nil }

// ToSearchableText is also the summary of the event in the API.
func (previewMapper) ToSearchableText(payload json.RawMessage) string {
	var p struct {
		Name, State string
		Problem     *struct {
			Kind, Type, Topic, By, Reason string
			Code                          int
		}
	}
	_ = json.Unmarshal(payload, &p)
	said := p.Name + ": " + p.State
	if b := p.Problem; b != nil {
		said += ", " + map[string]string{"refused": b.Type + " refused", "broke": "connection broke", "faulty": "faulty " + b.Type}[b.Kind]
		if b.By == "app" {
			said += " by the app"
		}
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
